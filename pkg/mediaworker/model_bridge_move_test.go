package mediaworker

// ADR 0021 slice 2b-i at the worker: the model bridge across a planned move.
// Freeze at export, confirmed revocation or permit expiry before the
// target's new generation, restored history, the projected model-input
// cursor and queued caller audio in the move payload.

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/relaishq/relais/internal/agenthost"
	"github.com/relaishq/relais/internal/realtime"
	"github.com/relaishq/relais/internal/realtime/realtimetest"
	legacy "github.com/relaishq/relais/pkg/agent"
	agent "github.com/relaishq/relais/pkg/agent/v2"
	"github.com/relaishq/relais/pkg/relay"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// modelMoveRig is relayed workers sharing one store, each with its own
// script adapter, and one call on the first.
type modelMoveRig struct {
	store    *hostRecordingStore
	workers  []*Worker
	adapters []*scriptAdapter
	source   *session
}

// moveRigOptions: workers defaults to two; wrap, when set, puts a store in
// front of the recording store for the workers; prepare adjusts each
// adapter before its worker starts.
type moveRigOptions struct {
	workers int
	budget  ModelBridgeConfig
	wrap    func(*hostRecordingStore) sessionstore.Store
	bounds  agenthost.Bounds
	prepare func(int, *scriptAdapter)
}

func startModelMoveRig(t *testing.T, budget ModelBridgeConfig, wrap ...func(*hostRecordingStore) sessionstore.Store) *modelMoveRig {
	t.Helper()
	o := moveRigOptions{budget: budget}
	if len(wrap) > 0 {
		o.wrap = wrap[0]
	}
	return startMoveRig(t, o)
}

func startMoveRig(t *testing.T, o moveRigOptions) *modelMoveRig {
	t.Helper()
	if o.workers == 0 {
		o.workers = 2
	}
	rig := &modelMoveRig{store: &hostRecordingStore{Memory: sessionstore.NewMemory()}, workers: make([]*Worker, o.workers), adapters: make([]*scriptAdapter, o.workers)}
	var owners sessionstore.Store = rig.store
	if o.wrap != nil {
		owners = o.wrap(rig.store)
	}
	r, err := relay.New(relay.Config{Owners: rig.store})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, r.Close()) })
	for i := range rig.workers {
		rig.adapters[i] = newScriptAdapter(opusModelCaps())
		rig.adapters[i].caps.History = realtime.HistoryLimits{MaxItems: 128, MaxBytes: 6144}
		if o.prepare != nil {
			o.prepare(i, rig.adapters[i])
		}
		f := agenthost.Factory(agenthost.Registration{Name: "model/v1", Factory: agenthost.ModelBridgeFactory, Bounds: o.bounds, Model: &agenthost.ModelBridge{Adapter: rig.adapters[i]}})
		w, err := New(Config{Name: "worker", SplitCheckpoints: true, Agent: AgentConfig{Factory: f, Registrations: map[string]legacy.Factory{"model/v1": f}, ModelBridge: o.budget},
			Relay: &RelayConfig{Owners: owners, Addr: r.WorkerAddr(), PublicAddr: r.PublicAddr()}})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, w.Close()) })
		require.NoError(t, r.RegisterOwner(w.OwnerID(), w.LocalAddr()))
		rig.workers[i] = w
	}
	call, _ := dialDTLSCaller(t, rig.workers[0])
	rig.source = rig.workers[0].session(call.id)
	return rig
}

// move runs the control plane's planned move by hand: export from the
// source, transfer the lease, resume the exact bytes on the target. edit,
// when set, rewrites the export before the resume.
func (r *modelMoveRig) move(t *testing.T, edit func([]byte) []byte) *session {
	t.Helper()
	return r.moveBetween(t, 0, 1, edit)
}

func (r *modelMoveRig) moveBetween(t *testing.T, from, to int, edit func([]byte) []byte) *session {
	t.Helper()
	id := r.source.id
	state, err := r.workers[from].ExportSession(id)
	require.NoError(t, err)
	if edit != nil {
		state = edit(state)
	}
	target, err := r.resumeOn(to, state)
	require.NoError(t, err)
	return target
}

// resumeOn transfers the lease to worker to and resumes state there.
func (r *modelMoveRig) resumeOn(to int, state []byte) (*session, error) {
	id := r.source.id
	lease, err := r.store.Get(context.Background(), id)
	if err != nil {
		return nil, err
	}
	lease, err = r.store.Transfer(context.Background(), lease, r.workers[to].OwnerID(), time.Minute)
	if err != nil {
		return nil, err
	}
	if _, err := r.workers[to].ResumeSession(state, ResumeOptions{Kind: legacy.PlannedMove, Lease: lease}); err != nil {
		return nil, err
	}
	return r.workers[to].session(id), nil
}

// rollback resumes state on worker at the call's current lease, as the
// control plane's rollback does after a transfer that failed: same worker,
// same epoch, the exact export.
func (r *modelMoveRig) rollback(worker int, state []byte) error {
	lease, err := r.store.Get(context.Background(), r.source.id)
	if err != nil {
		return err
	}
	_, err = r.workers[worker].ResumeSession(state, ResumeOptions{Kind: legacy.PlannedMove, Lease: lease})
	return err
}

// rewriteExport decodes an export, edits it and encodes it again.
func rewriteExport(t *testing.T, state []byte, edit func(*snapshot)) []byte {
	t.Helper()
	snap, err := decodeSnapshot(state)
	require.NoError(t, err)
	edit(snap)
	out, err := encodeComponentSnapshot(*snap)
	require.NoError(t, err)
	return out
}

// noOpen fails if the adapter opens a model session within d.
func noOpen(t *testing.T, a *scriptAdapter, d time.Duration, why string) {
	t.Helper()
	select {
	case o := <-a.opened:
		o.session.Close()
		t.Fatalf("%s: a model session opened for generation %d", why, o.req.Scope.Generation)
	case <-time.After(d):
	}
}

// handAudio stands in for an authenticated caller audio packet: the
// transport counters advance as decryption advances them, then the packet
// takes the model path, all under the packet lock.
func handAudio(s *session, ssrc uint32, seq uint16) {
	handPayload(s, ssrc, seq, audioPayload(seq))
}

// handPayload anchors the audio track on its first packet, as the packet
// path's rewrite does.
func handPayload(s *session, ssrc uint32, seq uint16, payload []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	header := rtp.Header{Version: 2, SSRC: ssrc, SequenceNumber: seq, Timestamp: uint32(seq) * 960}
	if _, ok := s.state.Audio.rewrite(&header); !ok {
		panic("caller audio on another SSRC")
	}
	s.state.SRTP.noteInbound(ssrc, seq)
	s.forwardModelAudioLocked(&rtp.Packet{Header: header, Payload: payload})
}

// audioPayload is a valid 20 ms Opus packet unique to seq.
func audioPayload(seq uint16) []byte { return []byte{0xf8, byte(seq >> 8), byte(seq)} }

// audio10ms is a valid 10 ms Opus packet unique to seq.
func audio10ms(seq uint16) []byte { return []byte{0x00, byte(seq >> 8), byte(seq)} }

// heard waits until the session holds want and reports what it holds.
func heard(t *testing.T, o scriptOpen, want []uint64) {
	t.Helper()
	require.Eventually(t, func() bool { return len(o.session.received()) >= len(want) }, 5*time.Second, 5*time.Millisecond)
	time.Sleep(50 * time.Millisecond) // a duplicate would arrive by now
	require.Equal(t, want, seqs(o.session.received()))
}

func seqs(packets []realtime.Packet) []uint64 {
	out := make([]uint64, len(packets))
	for i, p := range packets {
		out[i] = p.Seq
	}
	return out
}

// Freeze at export. The fence stops forwarding but keeps the model session
// open; a cleared fence (a failed export) goes on with the same session and
// generation. A successful export ends the source's session: its scope is
// invalid and the model session is closed. This pinned the slice 2a
// behavior before slice 2b-i; the one change is that audio authenticated
// under the fence is queued for the same session instead of dropped (the
// real packet path authenticates none while paused or fenced).
func TestModelBridgeFreezeAtExport(t *testing.T) {
	rig := startModelMoveRig(t, ModelBridgeConfig{})
	s := rig.source
	open := liveModel(t, rig.adapters[0], s)
	handAudio(s, 42, 1)
	placeFence(s, true)
	handAudio(s, 42, 2)
	require.Equal(t, []uint64{1}, seqs(open.session.received()), "nothing is forwarded under the fence")
	select {
	case <-open.session.Done():
		t.Fatal("the fence closed the model session")
	default:
	}
	placeFence(s, false) // the export failed
	handAudio(s, 42, 3)
	heard(t, open, []uint64{1, 2, 3}) // the same session goes on, queued audio first
	var generation uint64
	readModel(s, func(m *modelHost) { generation = m.state.Generation })
	require.Equal(t, uint64(1), generation)

	_, err := rig.workers[0].ExportSession(s.id)
	require.NoError(t, err)
	select {
	case <-open.session.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("a successful export leaves the model session open")
	}
	require.Eventually(t, func() bool {
		var current realtime.Scope
		readModel(s, func(m *modelHost) { current = m.current })
		return current == realtime.Scope{}
	}, 5*time.Second, 5*time.Millisecond, "the source's scope is invalid")
}

func exportedModel(t *testing.T, state []byte) (*snapshot, *modelMove) {
	t.Helper()
	snap, err := decodeSnapshot(state)
	require.NoError(t, err)
	require.NotNil(t, snap.AgentMoveOnly)
	return snap, snap.AgentMoveOnly.Model
}

// frozenClock pins the target's worker clock, so only a confirmed
// revocation can let it activate before the permit expiry.
func frozenClock(s *session) *fakeClock {
	c := &fakeClock{}
	c.set(time.Now())
	useClock(s, c)
	return c
}

// A planned move's target opens the next generation in its own epoch, with
// the restored history and spend counters, as soon as it holds a permit:
// the export confirms the source's revocation, so no expiry wait. Before
// slice 2b-i this test pinned the opposite (the target never opened a
// model session and the export carried no cursor); ADR 0021 requires both
// changes.
func TestModelBridgeMoveConfirmedRevocation(t *testing.T) {
	rig := startModelMoveRig(t, ModelBridgeConfig{})
	open := liveModel(t, rig.adapters[0], rig.source)
	say(open, realtime.SpeakerUser, "hello", 0, 400)
	say(open, realtime.SpeakerAssistant, "hi there", 450, 900)
	require.Eventually(t, func() bool { return len(durableModelHistory(t, rig.source)) == 2 }, 5*time.Second, 10*time.Millisecond)
	handAudio(rig.source, 42, 1)
	handAudio(rig.source, 42, 2)
	var sourceEpoch uint64
	readModel(rig.source, func(m *modelHost) { sourceEpoch = m.state.Epoch })
	target := rig.move(t, nil)
	frozenClock(target)
	next := rig.adapters[1].next(t)
	t.Cleanup(next.session.Close)
	require.Equal(t, uint64(2), next.req.Scope.Generation)
	require.Greater(t, next.req.Scope.Epoch, sourceEpoch)
	require.Equal(t, []realtime.HistoryItem{
		{Speaker: realtime.SpeakerUser, Text: "hello", Generation: 1},
		{Speaker: realtime.SpeakerAssistant, Text: "hi there", Generation: 1, StartMS: 450},
	}, next.req.History, "the restored history, partial prefixes as ordinary items")
	status, err := rig.workers[1].ModelBridgeStatus(target.id)
	require.NoError(t, err)
	require.Equal(t, uint64(2), status.Creates)
	require.Equal(t, uint64(2), status.DurableGeneration, "the generation was durable before the create")
	_, progress, err := rig.workers[1].SessionAgent(target.id)
	require.NoError(t, err)
	require.Equal(t, legacy.Progress{SSRC: 42, Index: 2, Timestamp: 2 * 960, Consumed: 2}, progress, "the restored cursor")
}

// Without a confirmed revocation for the restored (epoch, generation), the
// target waits for the predecessor's permit to expire: the transfer's store
// time plus the permit cap, on the worker clock.
func TestModelBridgeMoveExpiryWait(t *testing.T) {
	for name, edit := range map[string]func(*modelMove){
		"absent":      func(m *modelMove) { m.Revoked = nil },
		"other-scope": func(m *modelMove) { m.Revoked.Generation-- },
	} {
		t.Run(name, func(t *testing.T) {
			rig := startModelMoveRig(t, ModelBridgeConfig{})
			liveModel(t, rig.adapters[0], rig.source)
			rewrite := func(state []byte) []byte {
				snap, err := decodeSnapshot(state)
				require.NoError(t, err)
				require.NotNil(t, snap.AgentMoveOnly.Model.Revoked, "precondition: the source confirmed its revocation")
				edit(snap.AgentMoveOnly.Model)
				out, err := encodeComponentSnapshot(*snap)
				require.NoError(t, err)
				return out
			}
			target := rig.move(t, rewrite)
			clock := frozenClock(target)
			select {
			case <-rig.adapters[1].opened:
				t.Fatal("the target opened before the predecessor's permit expired")
			case <-time.After(2500 * time.Millisecond): // two renewal intervals
			}
			var view struct {
				generation uint64
				permit     bool
				started    bool
			}
			target.mu.Lock()
			view.generation = target.unit.agent.v2.model.state.Generation
			view.permit = target.modelPermitLocked(1, time.Now())
			view.started = target.modelStartedDurableLocked()
			target.mu.Unlock()
			require.True(t, view.permit && view.started, "precondition: only the predecessor gate is missing")
			require.Equal(t, uint64(1), view.generation, "no generation intent while the predecessor may hold a permit")
			clock.add(BridgePermitCap)
			next := rig.adapters[1].next(t)
			t.Cleanup(next.session.Close)
			require.Equal(t, uint64(2), next.req.Scope.Generation)
		})
	}
}

// A source still waiting out its predecessor's permit cannot vouch for it:
// its own export confirms no revocation, so its target waits for expiry
// too, from its own transfer.
func TestModelBridgeMoveChainedExpiryWait(t *testing.T) {
	rig := startModelMoveRig(t, ModelBridgeConfig{})
	liveModel(t, rig.adapters[0], rig.source)
	middle := rig.move(t, func(state []byte) []byte {
		snap, err := decodeSnapshot(state)
		require.NoError(t, err)
		snap.AgentMoveOnly.Model.Revoked = nil // the confirmation was lost
		out, err := encodeComponentSnapshot(*snap)
		require.NoError(t, err)
		return out
	})
	frozenClock(middle)
	time.Sleep(1500 * time.Millisecond) // a renewal interval: the middle owner is waiting
	var exported *modelMove
	target := rig.moveBetween(t, 1, 0, func(state []byte) []byte {
		_, exported = exportedModel(t, state)
		return state
	})
	require.Nil(t, exported.Revoked, "the middle owner reports no revocation")
	clock := frozenClock(target)
	select {
	case <-rig.adapters[0].opened:
		t.Fatal("the target opened before the first owner's permit expired")
	case <-time.After(2500 * time.Millisecond):
	}
	clock.add(BridgePermitCap)
	next := rig.adapters[0].next(t)
	t.Cleanup(next.session.Close)
	require.Equal(t, uint64(2), next.req.Scope.Generation)
}

// ADR 0021 gate: a packet queued at export reaches the target's model
// session exactly once, before the target's own audio. The source's model
// session dropped and waits out its backoff, so the caller audio it
// authenticates is queued; the move payload carries it.
func TestModelBridgeMoveQueuedAudioExactlyOnce(t *testing.T) {
	rig := startModelMoveRig(t, ModelBridgeConfig{Backoff: []time.Duration{time.Hour}})
	open := liveModel(t, rig.adapters[0], rig.source)
	handAudio(rig.source, 42, 1)
	handAudio(rig.source, 42, 2)
	open.session.drop(realtime.NewFailure(realtime.ReasonConnectionLost, "test_drop"))
	require.Eventually(t, func() bool {
		var live bool
		readModel(rig.source, func(m *modelHost) { live = m.live != nil })
		return !live
	}, 5*time.Second, 5*time.Millisecond)
	for seq := uint16(3); seq <= 5; seq++ {
		handAudio(rig.source, 42, seq)
	}
	var exported *modelMove
	target := rig.move(t, func(state []byte) []byte {
		snap, move := exportedModel(t, state)
		exported = move
		require.Equal(t, legacy.Progress{SSRC: 42, Index: 2, Timestamp: 2 * 960, Consumed: 2}, snap.State.Agent.Progress, "the cursor: queued audio was never handed over")
		return state
	})
	require.Equal(t, []uint64{3, 4, 5}, seqs(packetsOf(exported.Audio)))
	handAudio(target, 42, 6) // the target's own audio, before it is live
	next := liveModel(t, rig.adapters[1], target)
	heard(t, next, []uint64{3, 4, 5, 6})
	handAudio(target, 42, 7)
	heard(t, next, []uint64{3, 4, 5, 6, 7}) // queued audio first, each packet once
	for i, p := range next.session.received()[:3] {
		require.Equal(t, audioPayload(uint16(3+i)), p.Payload)
	}
	require.Equal(t, []uint64{1, 2}, seqs(open.session.received()), "the source handed none of it over")
	_, progress, err := rig.workers[1].SessionAgent(target.id)
	require.NoError(t, err)
	require.Equal(t, legacy.Progress{SSRC: 42, Index: 7, Timestamp: 7 * 960, Consumed: 7}, progress)
}

func packetsOf(in []modelInput) []realtime.Packet {
	out := make([]realtime.Packet, len(in))
	for i, p := range in {
		out[i] = realtime.Packet{Payload: p.Payload, Seq: p.Index}
	}
	return out
}

// Queued audio is bounded: at most 2 s and 32 KiB, the oldest dropped and
// counted. 120 packets of 20 ms keep the newest 100.
func TestModelBridgeQueuedAudioBounds(t *testing.T) {
	m := &modelHost{}
	for seq := range uint16(120) {
		m.queueLocked(modelInput{SSRC: 42, Index: uint64(seq), Payload: audioPayload(seq)})
	}
	require.Len(t, m.input, 100)
	require.Equal(t, uint64(20), m.input[0].Index)
	require.Equal(t, uint64(20), m.dropped)
	require.Equal(t, 2*time.Second, m.inputTime)
	m = &modelHost{}
	big := make([]byte, 1000)
	for seq := range uint64(40) {
		m.queueLocked(modelInput{SSRC: 42, Index: seq, Payload: big}) // no readable duration: bytes only
	}
	require.LessOrEqual(t, m.inputBytes, modelInputBytes)
	require.Len(t, m.input, modelInputBytes/(1000+modelInputCharge))
	require.Equal(t, uint64(39), m.input[len(m.input)-1].Index)
}

// cursorStore checks every durable checkpoint as it commits: the stored
// cursor is never behind a caller packet whose transcript the stored history
// contains. A transcript's text is the decimal index of the packet it
// transcribes. inspected counts the checkpoints that held transcripts and
// passed the check; errs holds every failure to inspect one.
type cursorStore struct {
	*hostRecordingStore
	mu        sync.Mutex
	inspected int
	errs      []error
	behind    []string
}

func (c *cursorStore) CommitComponents(ctx context.Context, lease sessionstore.Lease, commit sessionstore.ComponentCommit) (sessionstore.ComponentTuple, error) {
	tuple, err := c.hostRecordingStore.CommitComponents(ctx, lease, commit)
	if err != nil {
		return tuple, err
	}
	n, inspectErr := c.inspect(ctx, lease.SessionID)
	c.mu.Lock()
	defer c.mu.Unlock()
	if inspectErr != nil {
		c.errs = append(c.errs, inspectErr)
	} else if n > 0 {
		c.inspected++
	}
	return tuple, nil
}

func (c *cursorStore) inspect(ctx context.Context, id string) (int, error) {
	stored, err := c.ReadComponents(ctx, id)
	if err != nil {
		return 0, err
	}
	data, err := ComponentSnapshot(stored)
	if err != nil {
		return 0, err
	}
	snap, err := decodeSnapshot(data)
	if err != nil {
		return 0, err
	}
	return c.check("checkpoint", snap)
}

// check reports how many transcripts snap holds, after recording each one
// above its cursor.
func (c *cursorStore) check(what string, snap *snapshot) (int, error) {
	var items []modelHistoryItem
	if snap.split != nil && len(snap.split.history) > 0 {
		if err := json.Unmarshal(snap.split.history, &items); err != nil {
			return 0, err
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, it := range items {
		index, err := strconv.ParseUint(it.Text, 10, 64)
		if err != nil {
			return 0, err
		}
		if snap.State.Agent.Progress.Consumed == 0 || index > snap.State.Agent.Progress.Index {
			c.behind = append(c.behind, fmt.Sprintf("%s: cursor %d behind transcript of %d", what, snap.State.Agent.Progress.Index, index))
		}
	}
	return len(items), nil
}

// ADR 0021 gate: an export racing a transcript commit keeps the cursor and
// the history consistent. Each caller packet is handed to the model, then
// the model transcribes it; history transactions commit the transcript
// while packets go on, and the export lands among them. No durable
// checkpoint and not the export holds a transcript of a packet above its
// cursor.
func TestModelBridgeExportRacesTranscriptCommit(t *testing.T) {
	var store *cursorStore
	rig := startModelMoveRig(t, ModelBridgeConfig{}, func(h *hostRecordingStore) sessionstore.Store {
		store = &cursorStore{hostRecordingStore: h}
		return store
	})
	s := rig.source
	open := liveModel(t, rig.adapters[0], s)
	speak := func(seq uint16) {
		handAudio(s, 42, seq)
		start := int64(seq) * 2000 // each commits the one before
		say(open, realtime.SpeakerUser, strconv.Itoa(int(seq)), start, start+10)
	}
	seq := uint16(1)
	for deadline := time.Now().Add(10 * time.Second); len(durableModelHistory(t, s)) < 3; seq++ {
		require.True(t, time.Now().Before(deadline), "precondition: transcripts never became durable")
		speak(seq)
		time.Sleep(20 * time.Millisecond)
	}
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for next := seq; ; next++ {
			select {
			case <-stop:
				return
			default:
			}
			speak(next)
			time.Sleep(time.Millisecond)
		}
	}()
	time.Sleep(300 * time.Millisecond)
	state, err := rig.workers[0].ExportSession(s.id)
	close(stop)
	<-done
	require.NoError(t, err)
	snap, err := decodeSnapshot(state)
	require.NoError(t, err)
	exported, err := store.check("export", snap)
	require.NoError(t, err)
	require.Positive(t, exported, "precondition: the export holds transcripts")
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Empty(t, store.errs)
	require.Positive(t, store.inspected, "durable checkpoints holding transcripts were checked")
	require.Empty(t, store.behind)
}

// A non-model v2 planned move is unchanged: its move payload has no model
// part, and its export keeps the published pair's Progress.
func TestModelBridgeNonModelMoveUnchanged(t *testing.T) {
	store := &hostRecordingStore{Memory: sessionstore.NewMemory()}
	w := splitV2Workers(t, store, characterizationFactory(&characterizationAgent{}), 1)[0]
	call, _ := dialDTLSCaller(t, w)
	s := w.session(call.id)
	require.Eventually(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.unit.checkpoint.durableAgent.V2 != nil && s.unit.checkpoint.durableAgent.V2.Started
	}, 5*time.Second, 5*time.Millisecond)
	_, want, err := w.SessionAgent(call.id)
	require.NoError(t, err)
	state, err := w.ExportSession(call.id)
	require.NoError(t, err)
	snap, move := exportedModel(t, state)
	require.Nil(t, move)
	require.Equal(t, want, snap.State.Agent.Progress)
	require.NotContains(t, string(state), "model_bridge/v1")
}

// dropModel ends the live model session; with a one-hour backoff the host
// stays without one, so caller audio is queued.
func dropModel(t *testing.T, s *session, o scriptOpen) {
	t.Helper()
	o.session.drop(realtime.NewFailure(realtime.ReasonConnectionLost, "test_drop"))
	require.Eventually(t, func() bool {
		var live bool
		readModel(s, func(m *modelHost) { live = m.live != nil })
		return !live
	}, 5*time.Second, 5*time.Millisecond)
}

// The source fits the queued audio to the restore-side allowance, so a
// target or a rollback source with the same registration accepts the
// move. A 4 KiB mailbox and ten 160-byte packets: the payload's ten would
// need 4,480 bytes; the export keeps the newest nine (4,032) and counts the
// oldest as dropped.
func TestModelBridgeExportFitsRestoreMailbox(t *testing.T) {
	rig := startMoveRig(t, moveRigOptions{budget: ModelBridgeConfig{Backoff: []time.Duration{time.Hour}}, bounds: agenthost.Bounds{MaxMailboxBytes: 4 << 10}})
	dropModel(t, rig.source, liveModel(t, rig.adapters[0], rig.source))
	for seq := uint16(1); seq <= 10; seq++ {
		payload := make([]byte, 160)
		payload[0], payload[1], payload[2] = 0xf8, byte(seq>>8), byte(seq)
		handPayload(rig.source, 42, seq, payload)
	}
	var exported *modelMove
	target := rig.move(t, func(state []byte) []byte {
		_, exported = exportedModel(t, state)
		return state
	})
	require.Equal(t, []uint64{2, 3, 4, 5, 6, 7, 8, 9, 10}, seqs(packetsOf(exported.Audio)))
	readModel(rig.source, func(m *modelHost) { require.Equal(t, uint64(1), m.dropped, "the oldest is dropped and counted") })
	heard(t, liveModel(t, rig.adapters[1], target), []uint64{2, 3, 4, 5, 6, 7, 8, 9, 10})
}

// An Open authorized before the export completes after the capture: the
// export fence holds the queue, so the captured packets reach exactly one
// model session. After a successful export that is the target's; after a
// failed one, the unfrozen source's.
func TestModelBridgeOpenCompletingAfterCapture(t *testing.T) {
	for _, exported := range []bool{true, false} {
		t.Run(map[bool]string{true: "export", false: "failed-export"}[exported], func(t *testing.T) {
			hold := make(chan struct{})
			rig := startMoveRig(t, moveRigOptions{prepare: func(i int, a *scriptAdapter) {
				if i == 0 {
					a.hold = hold
				}
			}})
			s := rig.source
			open := rig.adapters[0].next(t) // authorized; Open has not returned
			t.Cleanup(open.session.Close)
			for seq := uint16(1); seq <= 3; seq++ {
				handAudio(s, 42, seq)
			}
			state, release, err := s.export()
			require.NoError(t, err)
			close(hold)
			require.Eventually(t, func() bool {
				var live bool
				readModel(s, func(m *modelHost) { live = m.live != nil })
				return live
			}, 5*time.Second, 5*time.Millisecond, "the Open completed under the fence")
			time.Sleep(100 * time.Millisecond)
			require.Empty(t, open.session.received(), "the fence holds the captured queue")
			if !exported {
				s.mu.Lock()
				s.fenced.Store(false)
				s.unit.agent.paused = false
				s.mu.Unlock()
				release()
				heard(t, open, []uint64{1, 2, 3})
				return
			}
			rig.workers[0].rememberExport(s, state)
			s.endModelAtExport()
			s.close()
			release()
			target, err := rig.resumeOn(1, state)
			require.NoError(t, err)
			heard(t, liveModel(t, rig.adapters[1], target), []uint64{1, 2, 3})
			require.Empty(t, open.session.received())
		})
	}
}

// sentAudio reads the caller audio track's send counters.
func sentAudio(s *session) (packets uint64, last uint32, index uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state.Audio.Packets, s.state.Audio.LastTimestamp, s.state.Audio.HighestSentIndex
}

// The caller's RTP timestamps go on across a move: the target's first model
// packet is later than the source's last, as its sequence number is.
func TestModelBridgeMoveContinuesCallerTimestamps(t *testing.T) {
	rig := startModelMoveRig(t, ModelBridgeConfig{})
	open := liveModel(t, rig.adapters[0], rig.source)
	for _, p := range realtimetest.FixtureM(5, realtimetest.TOC20ms) {
		open.sink.Audio(open.req.Scope, realtime.Packet{Payload: p})
	}
	require.Eventually(t, func() bool { n, _, _ := sentAudio(rig.source); return n == 5 }, 5*time.Second, 5*time.Millisecond)
	_, sourceTS, sourceIndex := sentAudio(rig.source)
	time.Sleep(300 * time.Millisecond) // the caller hears silence
	target := rig.move(t, nil)
	next := liveModel(t, rig.adapters[1], target)
	next.sink.Audio(next.req.Scope, realtime.Packet{Payload: realtimetest.FixtureM(1, realtimetest.TOC20ms)[0]})
	require.Eventually(t, func() bool { n, _, _ := sentAudio(target); return n == 6 }, 5*time.Second, 5*time.Millisecond)
	_, targetTS, targetIndex := sentAudio(target)
	require.Equal(t, sourceIndex+1, targetIndex)
	require.Greater(t, int32(targetTS-sourceTS), int32(300*48), "the timestamp moved on by at least the silence")
}

// The rolling spend window counts the source's creates: with one create
// per window, a move inside the window gives the target none. Past the
// budget the bridge is unavailable, as for a same-tenure drop.
func TestModelBridgeMoveKeepsSpendWindow(t *testing.T) {
	rig := startModelMoveRig(t, ModelBridgeConfig{CreatesPerWindow: 1})
	liveModel(t, rig.adapters[0], rig.source)
	target := rig.move(t, nil)
	require.Eventually(t, func() bool {
		status, err := rig.workers[1].ModelBridgeStatus(target.id)
		return err == nil && status.Unavailable == "spend_budget"
	}, 10*time.Second, 10*time.Millisecond)
	noOpen(t, rig.adapters[1], 500*time.Millisecond, "a full window")
}

// ADR 0021 backlog: queued audio goes to the model at up to 2x real time,
// and a packet the adapter's full queue refuses stays queued, so none is
// lost. 200 packets of 10 ms (the 2 s bound) against a 100-slot queue.
func TestModelBridgeBacklogPacedAndKept(t *testing.T) {
	hold := make(chan struct{})
	rig := startMoveRig(t, moveRigOptions{prepare: func(i int, a *scriptAdapter) {
		if i == 0 {
			a.hold, a.capacity = hold, 100
		}
	}})
	s := rig.source
	open := rig.adapters[0].next(t)
	t.Cleanup(open.session.Close)
	want := make([]uint64, 200)
	for i := range want {
		seq := uint16(i + 1)
		handPayload(s, 42, seq, audio10ms(seq))
		want[i] = uint64(seq)
	}
	close(hold)
	require.Eventually(t, func() bool {
		open.session.mu.Lock()
		defer open.session.mu.Unlock()
		return open.session.refused > 0
	}, 5*time.Second, 5*time.Millisecond, "the adapter queue filled")
	open.session.mu.Lock()
	at := slices.Clone(open.session.at)
	open.session.mu.Unlock()
	require.Len(t, at, 100)
	for k := range at {
		require.GreaterOrEqual(t, at[k].Sub(at[0]), time.Duration(k)*5*time.Millisecond-time.Millisecond, "packet %d ahead of 2x real time", k)
	}
	open.session.consume()
	heard(t, open, want)
	readModel(s, func(m *modelHost) {
		require.Zero(t, m.dropped)
		require.Empty(t, m.input)
		require.Equal(t, legacy.Progress{SSRC: 42, Index: 200, Timestamp: 200 * 960, Consumed: 200}, m.cursor)
	})
}

// Restore checks the move's model state: malformed queued audio, cursor,
// window creates or history speakers refuse the move before any model work.
func TestModelBridgeMoveRejectsMalformedModelState(t *testing.T) {
	for name, edit := range map[string]func(*snapshot){
		"missing":         func(s *snapshot) { s.AgentMoveOnly.Model = nil },
		"duplicate-audio": func(s *snapshot) { m := s.AgentMoveOnly.Model; m.Audio = append(m.Audio, m.Audio[0]) },
		"other-ssrc":      func(s *snapshot) { s.AgentMoveOnly.Model.Audio[0].SSRC = 43 },
		"above-high":      func(s *snapshot) { s.AgentMoveOnly.Model.Audio[1].Index = 6 },
		"not-received":    func(s *snapshot) { s.AgentMoveOnly.Model.Audio[0].Index = 4 },
		"at-cursor":       func(s *snapshot) { s.AgentMoveOnly.Model.Audio[0].Index = 2 },
		"future-create":   func(s *snapshot) { s.AgentMoveOnly.Model.Recent[0] = -time.Second },
		"extra-creates": func(s *snapshot) {
			m := s.AgentMoveOnly.Model
			m.Recent = append(m.Recent, 0, 0)
		},
		"speaker": func(s *snapshot) {
			var items []modelHistoryItem
			if err := json.Unmarshal(s.split.history, &items); err != nil {
				panic(err)
			}
			items[0].Speaker = "system"
			s.split.history, _ = json.Marshal(items)
		},
	} {
		t.Run(name, func(t *testing.T) {
			rig := startModelMoveRig(t, ModelBridgeConfig{Backoff: []time.Duration{time.Hour}})
			open := liveModel(t, rig.adapters[0], rig.source)
			say(open, realtime.SpeakerUser, "hello", 0, 400)
			say(open, realtime.SpeakerAssistant, "hi there", 450, 900)
			require.Eventually(t, func() bool { return len(durableModelHistory(t, rig.source)) == 2 }, 5*time.Second, 10*time.Millisecond)
			handAudio(rig.source, 42, 1)
			handAudio(rig.source, 42, 2)
			dropModel(t, rig.source, open)
			handAudio(rig.source, 42, 3)
			handAudio(rig.source, 42, 5) // 4 never arrives
			state, err := rig.workers[0].ExportSession(rig.source.id)
			require.NoError(t, err)
			_, move := exportedModel(t, state)
			require.Equal(t, []uint64{3, 5}, seqs(packetsOf(move.Audio)), "precondition")
			require.Len(t, move.Recent, 1, "precondition")
			_, err = rig.resumeOn(1, rewriteExport(t, state, edit))
			require.ErrorIs(t, err, agent.ErrIncompatibleAgent)
			noOpen(t, rig.adapters[1], 100*time.Millisecond, "a refused restore")
		})
	}
}
