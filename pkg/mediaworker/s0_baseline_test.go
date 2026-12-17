package mediaworker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/cryptotest"
	"testing/synctest"
	"time"

	"github.com/relaishq/relais/internal/agenthost"
	legacy "github.com/relaishq/relais/pkg/agent"
	agent "github.com/relaishq/relais/pkg/agent/v2"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// S0 baseline fixtures (ADR 0020 section 2, issue #170 slice S0.0). They pin
// the bytes a live session produces through the public resume, checkpoint,
// takeover and export paths, and the ordered store calls on a fake clock, so
// the session split (S0.1-S0.6) must reproduce them exactly. Regenerate only
// for an intended format change:
// RELAIS_UPDATE_S0_FIXTURES=1 go test ./pkg/mediaworker -run '^TestS0Baseline'
//
// Carrier record writes with a held carrier and the pendingRestart export
// refusal are pinned in s0_carrier_baseline_test.go, recorded before S0.5
// split the carrier guard from carrier ICE.
//
// cryptotest.SetGlobalRandom makes crypto/rand deterministic for the whole
// process, so no test in this package may call t.Parallel before these run.
const s0UpdateEnv = "RELAIS_UPDATE_S0_FIXTURES"

var s0Slot = RelaySlot{ID: "r1", Leg: netip.MustParseAddrPort("127.0.0.1:9"), Public: netip.MustParseAddrPort("192.0.2.1:3478")}

// s0Seed derives fixed input states from the v7 golden snapshot (fixed
// certificate, key, DTLS connection state and track numbering), with non-zero
// media counters, receive windows and agent progress. It edits the JSON form
// only, so the inputs do not depend on Go struct layout.
func s0Seed(t *testing.T, relayed bool) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/v7-787127e.json")
	require.NoError(t, err)
	var snap map[string]any
	require.NoError(t, json.Unmarshal(data, &snap))
	state := snap["State"].(map[string]any)
	version := 8
	if relayed {
		version = agentRelayStateVersion
		ice := state["ICE"].(map[string]any)
		ice["LocalUfrag"] = state["ID"].(string) + "+1"
		ice["Relay"] = s0Slot
		state["RestartIdentity"] = strings.Repeat("5a", 32)
	}
	snap["Version"], state["Version"] = version, version
	var v2 map[string]any
	require.NoError(t, json.Unmarshal([]byte(`{"Name":"unit/v1","Contract":"agent/v2","limits":{"MaxStateBytes":0,"MaxPendingBytes":0,"MaxMailboxBytes":0,"MaxActiveTasks":0,"MaxAudioBytes":0,"MaxAudioDuration":0}}`), &v2))
	a := state["Agent"].(map[string]any)
	a["V2"], a["State"], a["Revision"] = v2, map[string]any{"Version": 1}, 2
	a["Progress"] = map[string]any{"SSRC": 123, "Index": 70, "Timestamp": 9600, "Consumed": 50}
	audio := state["Audio"].(map[string]any)
	for k, v := range map[string]any{"Anchored": true, "InboundSSRC": 123, "SeqOffset": 13278, "TSOffset": 2668233157, "Packets": 50, "HighestSentIndex": 13398, "ReplayFloor": 13360, "SRTCPIndex": 4, "LastTimestamp": 2668250757} {
		audio[k] = v
	}
	video := state["Video"].(map[string]any)
	for k, v := range map[string]any{"Anchored": true, "InboundSSRC": 456, "SeqOffset": 26316, "TSOffset": 820765310, "Packets": 30, "HighestSentIndex": 26386, "SRTCPIndex": 2, "LastTimestamp": 820945310} {
		video[k] = v
	}
	state["SRTP"] = map[string]any{"Profile": 7, "Inbound": map[string]any{"123": 70, "456": 40}, "Received": map[string]any{"123": 7, "456": 1}}
	seed, err := json.Marshal(snap)
	require.NoError(t, err)
	return seed
}

// s0ComponentSeed is the relayed seed as a v10 component envelope.
func s0ComponentSeed(t *testing.T) []byte {
	t.Helper()
	snap, err := decodeSnapshot(s0Seed(t, true))
	require.NoError(t, err)
	snap.split = &componentSnapshotState{history: []byte("s0 baseline history")}
	seed, err := encodeComponentSnapshot(*snap)
	require.NoError(t, err)
	return seed
}

// s0Store records the worker's lease, clock and state calls in order, with
// fake-clock time. Its times read UTC, so they do not depend on the
// machine's time zone.
type s0Store struct {
	*sessionstore.Memory
	start  time.Time
	mu     sync.Mutex
	states [][]byte
	calls  []string
}

func s0NewStore() *s0Store {
	return &s0Store{Memory: sessionstore.NewMemory(), start: time.Now()}
}

func (s *s0Store) record(format string, args ...any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, fmt.Sprintf("+%s ", time.Since(s.start))+fmt.Sprintf(format, args...))
}

func (s *s0Store) sequence() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return []byte(strings.Join(s.calls, "\n") + "\n")
}

func s0Outcome(err error) string {
	if err != nil {
		return "err=" + err.Error()
	}
	return "ok"
}

func s0Hash(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:8])
}

func (s *s0Store) Claim(ctx context.Context, id string, worker sessionstore.OwnerID, ttl time.Duration) (sessionstore.Lease, error) {
	l, err := s.Memory.Claim(ctx, id, worker, ttl)
	s.record("claim epoch=%d %s", l.Epoch, s0Outcome(err))
	return l, err
}

func (s *s0Store) Transfer(ctx context.Context, from sessionstore.Lease, to sessionstore.OwnerID, ttl time.Duration) (sessionstore.Lease, error) {
	l, err := s.Memory.Transfer(ctx, from, to, ttl)
	s.record("transfer epoch=%d %s", l.Epoch, s0Outcome(err))
	return l, err
}

func (s *s0Store) Renew(ctx context.Context, lease sessionstore.Lease, ttl time.Duration) (sessionstore.Lease, error) {
	l, err := s.Memory.Renew(ctx, lease, ttl)
	s.record("renew epoch=%d ttl=%s %s", lease.Epoch, ttl, s0Outcome(err))
	return l, err
}

func (s *s0Store) Release(ctx context.Context, lease sessionstore.Lease) error {
	err := s.Memory.Release(ctx, lease)
	s.record("release epoch=%d %s", lease.Epoch, s0Outcome(err))
	return err
}

func (s *s0Store) Clock(ctx context.Context, id string) (time.Time, error) {
	now, err := s.Memory.Clock(ctx, id)
	s.record("clock %s", s0Outcome(err))
	return now.UTC(), err
}

func (s *s0Store) Checkpoint(ctx context.Context, id string, state []byte) (sessionstore.Checkpoint, error) {
	c, err := s.Memory.Checkpoint(ctx, id, state)
	c.StoredAt, c.Now = c.StoredAt.UTC(), c.Now.UTC()
	s.record("checkpoint length=%d age=%s %s", len(state), c.Age, s0Outcome(err))
	return c, err
}

func (s *s0Store) CASCarrier(ctx context.Context, guard sessionstore.ControlLease, at, next sessionstore.RelayAssignment, from, to sessionstore.CarrierRecord) error {
	err := s.Memory.CASCarrier(ctx, guard, at, next, from, to)
	s.record("cas-carrier %s", s0Outcome(err))
	return err
}

func (s *s0Store) PutState(ctx context.Context, l sessionstore.Lease, b []byte) error {
	err := s.Memory.PutState(ctx, l, b)
	canonical, canonicalErr := s0DTLSFields(b)
	if canonicalErr != nil {
		canonical = b
	}
	s.mu.Lock()
	if err == nil {
		s.states = append(s.states, bytes.Clone(b))
	}
	s.mu.Unlock()
	s.record("put-state epoch=%d version=%d length=%d sha256=%s %s", l.Epoch, s0Version(b), len(b), s0Hash(canonical), s0Outcome(errors.Join(err, canonicalErr)))
	return err
}

// CommitComponents records each plaintext component as the store receives it
// (transport after finalization): kind, format, length and a hash.
func (s *s0Store) CommitComponents(ctx context.Context, l sessionstore.Lease, c sessionstore.ComponentCommit) (sessionstore.ComponentTuple, error) {
	final := c.Components
	if finalize := c.FinalizeTransport; finalize != nil {
		c.FinalizeTransport = func(written int) ([]byte, error) {
			transport, err := finalize(written)
			final.Transport = transport
			return transport, err
		}
	}
	tuple, err := s.Memory.CommitComponents(ctx, l, c)
	parts := make([]string, 0, 4)
	for _, part := range [][]byte{final.Setup, final.Transport, final.Work, final.History} {
		parts = append(parts, fmt.Sprintf("[kind=%d format=%d length=%d sha256=%s]", part[1], part[0], len(part), s0Hash(part)))
	}
	s.record("commit epoch=%d state_version=%d written=%d %s %s", l.Epoch, c.StateVersion, tuple.WrittenBytes, strings.Join(parts, " "), s0Outcome(err))
	return tuple, err
}

func s0Version(data []byte) int {
	var v struct{ Version int }
	_ = json.Unmarshal(data, &v)
	return v.Version
}

// discardConn replaces the worker's UDP socket once its read loop has
// stopped. No caller exists in these tests; detaching the socket leaves only
// goroutines that the synctest bubble can see blocking, so time is fake and
// every background checkpoint settles before the next step.
type discardConn struct{}

func (discardConn) ReadFromUDPAddrPort([]byte) (int, netip.AddrPort, error) {
	return 0, netip.AddrPort{}, net.ErrClosed
}
func (discardConn) WriteToUDPAddrPort(b []byte, _ netip.AddrPort) (int, error) { return len(b), nil }
func (discardConn) Close() error                                               { return nil }

// s0Worker renews leases every 330 ms, so renewals never share a fake-clock
// instant with the 100 ms checkpoint ticks and the recorded order is fixed.
func s0Worker(t *testing.T, store *s0Store, split bool) *Worker {
	t.Helper()
	a := &v2UnitAgent{state: agent.State{Version: 1}}
	w, err := New(Config{Name: "worker", SplitCheckpoints: split,
		Agent: AgentConfig{Factory: agenthost.Factory(agenthost.Registration{Name: "unit/v1", Factory: func(agent.FactoryArgs) agent.Agent { return a }})},
		Relay: &RelayConfig{Owners: store, Addr: s0Slot.Leg, PublicAddr: s0Slot.Public, LeaseRenewInterval: 330 * time.Millisecond}})
	require.NoError(t, err)
	require.NoError(t, w.ConfigureRelays(context.Background(), relayEnrollment([]RelaySlot{s0Slot}, 1)))
	require.NoError(t, w.conn.Close())
	<-w.readDone
	w.conn = discardConn{}
	t.Cleanup(func() { require.NoError(t, w.Close()) })
	return w
}

// s0Random makes crypto/rand deterministic for this test: session IDs, ICE
// passwords, DTLS certificates, track numbering, store keys and nonces.
// A goroutine leaked by an earlier test that still reads crypto/rand shifts
// the stream: if only the new-session or takeover fixtures fail, look for a
// leaked reader before suspecting a behaviour change.
func s0Random(t *testing.T) {
	t.Helper()
	cryptotest.SetGlobalRandom(t, 0x5300)
}

func s0Resume(t *testing.T, w *Worker, store *s0Store, seed []byte, lease *sessionstore.Lease) string {
	t.Helper()
	snap, err := decodeSnapshot(seed)
	require.NoError(t, err)
	if lease.SessionID == "" {
		*lease, err = store.Claim(context.Background(), snap.State.ID, w.OwnerID(), time.Hour)
	} else {
		*lease, err = store.Transfer(context.Background(), *lease, w.OwnerID(), time.Hour)
	}
	require.NoError(t, err)
	var id string
	s0Quiet(w, func() {
		id, err = w.ResumeSession(seed, ResumeOptions{Kind: legacy.PlannedMove, Lease: *lease})
	})
	require.NoError(t, err)
	return id
}

func s0Export(t *testing.T, w *Worker, id string) []byte {
	t.Helper()
	var data []byte
	var err error
	s0Quiet(w, func() { data, err = w.ExportSession(id) })
	require.NoError(t, err)
	return data
}

// s0Quiet runs f with the worker's periodic checkpoint loop paused, then
// waits until every goroutine in the bubble is idle. Agent events request a
// checkpoint while the loop may be mid-write; whether two requests coalesce
// depends on scheduling, not on the code under test. Pausing keeps the
// recorded writes to the ones f makes itself and to fake-clock ticks.
func s0Quiet(w *Worker, f func()) {
	w.paused.Store(true)
	f()
	synctest.Wait()
	w.paused.Store(false)
}

// s0Golden compares data with a fixture file, or writes it under s0UpdateEnv.
func s0Golden(t *testing.T, name string, data []byte) {
	t.Helper()
	path := "testdata/s0-" + name
	if os.Getenv(s0UpdateEnv) == "1" {
		require.NoError(t, os.WriteFile(path, data, 0600))
	}
	golden, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, string(golden), string(data), "S0 baseline fixture %s changed", path)
}

// s0DTLSFields replaces the DTLSConnection bytes of a JSON snapshot with their
// decoded fields. Pion encodes DTLS state with encoding/gob, whose type IDs
// depend on which types the process encoded first, so those bytes differ
// between test selections. Every other byte of the snapshot stays exact.
func s0DTLSFields(data []byte) ([]byte, error) {
	snap, err := decodeSnapshot(data)
	if err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(snap.DTLSConnection)
	if err != nil {
		return nil, err
	}
	state, err := decodeDTLSSerializedState(snap.DTLSConnection)
	if err != nil {
		return nil, err
	}
	fields, err := json.Marshal(state)
	if err != nil {
		return nil, err
	}
	if n := bytes.Count(data, encoded); n != 1 {
		return nil, fmt.Errorf("DTLS connection bytes appear %d times", n)
	}
	return bytes.Replace(data, encoded, fields, 1), nil
}

func s0Canonical(t *testing.T, data []byte) []byte {
	t.Helper()
	canonical, err := s0DTLSFields(data)
	require.NoError(t, err)
	return canonical
}

// s0RoundTrip checks that decoding and encoding again gives the same bytes.
func s0RoundTrip(t *testing.T, data []byte) {
	t.Helper()
	snap, err := decodeSnapshot(data)
	require.NoError(t, err)
	again, err := json.Marshal(snap)
	require.NoError(t, err)
	require.Equal(t, string(data), string(again), "decode then encode must reproduce the fixture")
}

// s0GoldenComponents pins the plaintext components the store holds for id,
// and checks that assembling and splitting them again gives the same bytes.
func s0GoldenComponents(t *testing.T, store *s0Store, id, prefix string) {
	t.Helper()
	tuple, err := store.ReadComponents(context.Background(), id)
	require.NoError(t, err)
	for name, data := range map[string][]byte{"setup": tuple.Components.Setup, "transport": tuple.Components.Transport, "work": tuple.Components.Work, "history": tuple.Components.History} {
		s0Golden(t, prefix+name+".hex", []byte(hex.EncodeToString(data)+"\n"))
	}
	c := sessionComponents(tuple.Components)
	restored, history, err := assembleSessionComponents(c, tuple.Metadata.StateVersion)
	require.NoError(t, err)
	again, err := splitSessionComponents(restored, history, c.Setup)
	require.NoError(t, err)
	require.Equal(t, c, again, "assemble then split must reproduce the components")
}

// TestS0BaselineSnapshots pins the legacy-layout (v8 direct, v12 relay-path)
// adoption snapshot, the planned-move export blob and the store calls.
func TestS0BaselineSnapshots(t *testing.T) {
	for _, tc := range []struct {
		name    string
		relayed bool
		state   int
	}{{"direct", false, 8}, {"relay", true, agentRelayStateVersion}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s0Random(t)
				store := s0NewStore()
				w := s0Worker(t, store, false)
				var lease sessionstore.Lease
				id := s0Resume(t, w, store, s0Seed(t, tc.relayed), &lease)
				store.mu.Lock()
				require.NotEmpty(t, store.states)
				persisted := store.states[0]
				store.mu.Unlock()
				require.Equal(t, tc.state, s0Version(persisted))
				store.record("ticks")
				time.Sleep(5 * w.cfg.SnapshotInterval)
				synctest.Wait()
				store.record("export")
				exported := s0Export(t, w, id)
				require.Equal(t, tc.state, s0Version(exported))
				for name, data := range map[string][]byte{"persisted": persisted, "export": exported} {
					s0Golden(t, fmt.Sprintf("v%d-%s.json", tc.state, name), s0Canonical(t, data))
					s0RoundTrip(t, data)
				}
				s0Golden(t, fmt.Sprintf("v%d-writes.txt", tc.state), store.sequence())
			})
		})
	}
}

func TestS0BaselineComponents(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s0Random(t)
		store := s0NewStore()
		w := s0Worker(t, store, true)
		var lease sessionstore.Lease
		id := s0Resume(t, w, store, s0ComponentSeed(t), &lease)
		s0GoldenComponents(t, store, id, "v10-")
		exported := s0Export(t, w, id)
		require.Equal(t, 10, s0Version(exported))
		s0Golden(t, "v10-export.json", exported)
		s0RoundTrip(t, exported)
	})
}

// TestS0BaselineComponentWrites pins the ordered store calls of one call's
// life on a fake clock: adoption, idle checkpoint ticks and lease renewals,
// one agent control message, a planned move to a second worker (its export
// blob is pinned too), ticks there, and the end of the call.
func TestS0BaselineComponentWrites(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s0Random(t)
		store := s0NewStore()
		source := s0Worker(t, store, true)
		var lease sessionstore.Lease
		store.record("resume source")
		id := s0Resume(t, source, store, s0ComponentSeed(t), &lease)
		store.record("ticks source")
		time.Sleep(5 * source.cfg.SnapshotInterval)
		synctest.Wait()
		store.record("control source")
		receipt, err := source.AgentControl(context.Background(), id, agent.ControlMessage{ID: "c1", Sequence: 1, Name: "s0", Data: []byte("baseline")})
		require.NoError(t, err)
		synctest.Wait()
		store.record("control receipt event=%s checkpointed=%v", receipt.EventID, receipt.Checkpointed)
		time.Sleep(2 * source.cfg.SnapshotInterval)
		synctest.Wait()
		store.record("export source")
		blob := s0Export(t, source, id)
		s0Golden(t, "v10-move-export.json", blob)
		s0RoundTrip(t, blob)
		target := s0Worker(t, store, true)
		store.record("resume target")
		s0Resume(t, target, store, blob, &lease)
		store.record("ticks target")
		time.Sleep(5 * target.cfg.SnapshotInterval)
		synctest.Wait()
		store.record("end target")
		require.NoError(t, target.Close())
		synctest.Wait()
		s0Golden(t, "component-writes.txt", store.sequence())
	})
}

// TestS0BaselineTakeover pins a crash takeover: the source worker is killed
// after a few checkpoints, and the target resumes the recovery snapshot that
// ReadRecoverySnapshot assembles from the stored components, with the
// checkpoint age and sequence and SRTCP index margins a takeover applies.
func TestS0BaselineTakeover(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s0Random(t)
		store := s0NewStore()
		source := s0Worker(t, store, true)
		var lease sessionstore.Lease
		store.record("resume source")
		id := s0Resume(t, source, store, s0ComponentSeed(t), &lease)
		store.record("ticks source")
		time.Sleep(3 * source.cfg.SnapshotInterval)
		synctest.Wait()
		store.record("kill source")
		require.NoError(t, source.kill())
		synctest.Wait()
		time.Sleep(250 * time.Millisecond)
		recovery, checkpoint, err := ReadRecoverySnapshot(context.Background(), store, id)
		require.NoError(t, err)
		require.NotNil(t, checkpoint)
		s0Golden(t, "takeover-recovery.json", recovery)
		target := s0Worker(t, store, true)
		lease, err = store.Transfer(context.Background(), lease, target.OwnerID(), time.Hour)
		require.NoError(t, err)
		store.record("takeover target age=%s", checkpoint.Age)
		s0Quiet(target, func() {
			_, err = target.ResumeSession(recovery, ResumeOptions{Kind: legacy.Takeover, Lease: lease, SequenceMargin: 512, SRTCPIndexMargin: 64,
				CheckpointAge: checkpoint.Age, CheckpointStoredAt: checkpoint.StoredAt.UTC()})
		})
		require.NoError(t, err)
		s0GoldenComponents(t, store, id, "takeover-v10-")
		store.record("ticks target")
		time.Sleep(3 * target.cfg.SnapshotInterval)
		synctest.Wait()
		s0Golden(t, "takeover-writes.txt", store.sequence())
	})
}

// TestS0BaselineNewSession pins the state and answer of a new relayed call:
// session ID, ICE password, DTLS certificate and key, and outbound track
// numbering. It reaches into s.state and pins the order of random draws, so
// an S0 PR that moves s.state must adapt how this test reads the state
// without changing the expected bytes.
func TestS0BaselineNewSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s0Random(t)
		store := s0NewStore()
		w := s0Worker(t, store, false)
		id, answer, err := w.CreateSession(context.Background(), testOffer(testOfferAttrs{}))
		require.NoError(t, err)
		synctest.Wait()
		s := w.session(id)
		s.mu.Lock()
		data, err := json.Marshal(s.snapshotState())
		s.mu.Unlock()
		require.NoError(t, err)
		s0Golden(t, "v12-new-session.json", data)
		s0Golden(t, "v12-new-session-answer.sdp", []byte(answer))
	})
}
