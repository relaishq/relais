package mediaworker

// ADR 0021 slice 2b-i at the worker: the model bridge across a planned move.
// Freeze at export, confirmed revocation or permit expiry before the
// target's new generation, restored history, the projected model-input
// cursor and queued caller audio in the move payload.

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/relaishq/relais/internal/agenthost"
	"github.com/relaishq/relais/internal/realtime"
	legacy "github.com/relaishq/relais/pkg/agent"
	"github.com/relaishq/relais/pkg/relay"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// modelMoveRig is two relayed workers sharing one store, each with its own
// script adapter, and one call on the first.
type modelMoveRig struct {
	store    *hostRecordingStore
	workers  [2]*Worker
	adapters [2]*scriptAdapter
	source   *session
}

// startModelMoveRig starts the rig; wrap, when set, puts a store in front
// of the recording store for the workers.
func startModelMoveRig(t *testing.T, budget ModelBridgeConfig, wrap ...func(*hostRecordingStore) sessionstore.Store) *modelMoveRig {
	t.Helper()
	rig := &modelMoveRig{store: &hostRecordingStore{Memory: sessionstore.NewMemory()}}
	var owners sessionstore.Store = rig.store
	for _, w := range wrap {
		owners = w(rig.store)
	}
	r, err := relay.New(relay.Config{Owners: rig.store})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, r.Close()) })
	for i := range rig.workers {
		rig.adapters[i] = newScriptAdapter(opusModelCaps())
		rig.adapters[i].caps.History = realtime.HistoryLimits{MaxItems: 128, MaxBytes: 6144}
		f := agenthost.Factory(agenthost.Registration{Name: "model/v1", Factory: agenthost.ModelBridgeFactory, Model: &agenthost.ModelBridge{Adapter: rig.adapters[i]}})
		w, err := New(Config{Name: "worker", SplitCheckpoints: true, Agent: AgentConfig{Factory: f, Registrations: map[string]legacy.Factory{"model/v1": f}, ModelBridge: budget},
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
	lease, err := r.store.Get(context.Background(), id)
	require.NoError(t, err)
	lease, err = r.store.Transfer(context.Background(), lease, r.workers[to].OwnerID(), time.Minute)
	require.NoError(t, err)
	_, err = r.workers[to].ResumeSession(state, ResumeOptions{Kind: legacy.PlannedMove, Lease: lease})
	require.NoError(t, err)
	target := r.workers[to].session(id)
	require.NotNil(t, target)
	return target
}

// handAudio stands in for an authenticated caller audio packet: the
// transport counters advance as decryption advances them, then the packet
// takes the model path, all under the packet lock.
func handAudio(s *session, ssrc uint32, seq uint16) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.SRTP.noteInbound(ssrc, seq)
	s.forwardModelAudioLocked(&rtp.Packet{Header: rtp.Header{Version: 2, SSRC: ssrc, SequenceNumber: seq, Timestamp: uint32(seq) * 960}, Payload: audioPayload(seq)})
}

// audioPayload is a valid 20 ms Opus packet unique to seq.
func audioPayload(seq uint16) []byte { return []byte{0xf8, byte(seq >> 8), byte(seq)} }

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
	require.Equal(t, []uint64{1, 2, 3}, seqs(open.session.received()), "the same session goes on, queued audio first")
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
		"absent":        func(m *modelMove) { m.Revoked = nil },
		"other-scope":   func(m *modelMove) { m.Revoked.Generation-- },
		"older-payload": nil, // a source that sends no model move-only state
	} {
		t.Run(name, func(t *testing.T) {
			rig := startModelMoveRig(t, ModelBridgeConfig{})
			liveModel(t, rig.adapters[0], rig.source)
			rewrite := func(state []byte) []byte {
				snap, err := decodeSnapshot(state)
				require.NoError(t, err)
				require.NotNil(t, snap.AgentMoveOnly.Model.Revoked, "precondition: the source confirmed its revocation")
				if edit == nil {
					snap.AgentMoveOnly.Model = nil
				} else {
					edit(snap.AgentMoveOnly.Model)
				}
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
	next := rig.adapters[1].next(t)
	t.Cleanup(next.session.Close)
	handAudio(target, 42, 7)
	require.Equal(t, []uint64{3, 4, 5, 6, 7}, seqs(next.session.received()), "queued audio first, each packet once")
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
// transcribes.
type cursorStore struct {
	*hostRecordingStore
	mu      sync.Mutex
	checked int
	behind  []string
}

func (c *cursorStore) CommitComponents(ctx context.Context, lease sessionstore.Lease, commit sessionstore.ComponentCommit) (sessionstore.ComponentTuple, error) {
	tuple, err := c.hostRecordingStore.CommitComponents(ctx, lease, commit)
	if err != nil {
		return tuple, err
	}
	stored, readErr := c.ReadComponents(ctx, lease.SessionID)
	if readErr != nil {
		return tuple, err
	}
	data, readErr := ComponentSnapshot(stored)
	if readErr != nil {
		return tuple, err
	}
	snap, readErr := decodeSnapshot(data)
	if readErr != nil {
		return tuple, err
	}
	c.check("checkpoint", snap)
	return tuple, err
}

func (c *cursorStore) check(what string, snap *snapshot) {
	var items []modelHistoryItem
	if snap.split != nil && len(snap.split.history) > 0 {
		_ = json.Unmarshal(snap.split.history, &items)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.checked++
	for _, it := range items {
		index, err := strconv.ParseUint(it.Text, 10, 64)
		if err == nil && (snap.State.Agent.Progress.Consumed == 0 || index > snap.State.Agent.Progress.Index) {
			c.behind = append(c.behind, fmt.Sprintf("%s: cursor %d behind transcript of %d", what, snap.State.Agent.Progress.Index, index))
		}
	}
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
	for ; len(durableModelHistory(t, s)) < 3; seq++ {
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
	store.check("export", snap)
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Positive(t, store.checked)
	require.Empty(t, store.behind)
	var items []modelHistoryItem
	require.NoError(t, json.Unmarshal(snap.split.history, &items))
	require.NotEmpty(t, items, "precondition: the export holds transcripts")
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
