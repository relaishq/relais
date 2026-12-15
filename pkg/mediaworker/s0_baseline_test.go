package mediaworker

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/relaishq/relais/internal/agenthost"
	legacy "github.com/relaishq/relais/pkg/agent"
	agent "github.com/relaishq/relais/pkg/agent/v2"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// S0 baseline fixtures (ADR 0020 section 2, issue #170 slice S0.0). They pin
// the bytes a live session produces through the public resume, checkpoint and
// export paths, so the session split (S0.1-S0.6) must reproduce them exactly.
// Regenerate only for an intended format change:
// RELAIS_UPDATE_S0_FIXTURES=1 go test ./pkg/mediaworker -run '^TestS0Baseline'
const s0UpdateEnv = "RELAIS_UPDATE_S0_FIXTURES"

var s0Slot = RelaySlot{ID: "r1", Leg: netip.MustParseAddrPort("127.0.0.1:9"), Public: netip.MustParseAddrPort("192.0.2.1:3478")}

// s0Seed derives fixed input states from the v7 golden snapshot (fixed
// certificate, key, DTLS connection state and track numbering). It edits the
// JSON form only, so the inputs do not depend on Go struct layout.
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

// s0Store records every write the worker asks the store to make. Its clock
// reads UTC, so encoded times do not depend on the machine's time zone.
type s0Store struct {
	*sessionstore.Memory
	mu     sync.Mutex
	states [][]byte
	writes []string
}

func (s *s0Store) Clock(ctx context.Context, id string) (time.Time, error) {
	now, err := s.Memory.Clock(ctx, id)
	return now.UTC(), err
}

func (s *s0Store) PutState(ctx context.Context, l sessionstore.Lease, b []byte) error {
	err := s.Memory.PutState(ctx, l, b)
	if err == nil {
		s.mu.Lock()
		s.states = append(s.states, bytes.Clone(b))
		s.writes = append(s.writes, fmt.Sprintf("state version=%d length=%d", s0Version(b), len(b)))
		s.mu.Unlock()
	}
	return err
}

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
	if err == nil {
		s.mu.Lock()
		for _, part := range [][]byte{final.Setup, final.Transport, final.Work, final.History} {
			s.writes = append(s.writes, fmt.Sprintf("component kind=%d format=%d length=%d", part[1], part[0], len(part)))
		}
		s.writes = append(s.writes, fmt.Sprintf("commit state_version=%d written=%d", c.StateVersion, tuple.WrittenBytes))
		s.mu.Unlock()
	}
	return tuple, err
}

func (s *s0Store) record(event string) {
	s.mu.Lock()
	s.writes = append(s.writes, event)
	s.mu.Unlock()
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

func s0Worker(t *testing.T, store *s0Store, split bool) *Worker {
	t.Helper()
	a := &v2UnitAgent{state: agent.State{Version: 1}}
	w, err := New(Config{Name: "worker", SplitCheckpoints: split,
		Agent: AgentConfig{Factory: agenthost.Factory(agenthost.Registration{Name: "unit/v1", Factory: func(agent.FactoryArgs) agent.Agent { return a }})},
		Relay: &RelayConfig{Owners: store, Addr: s0Slot.Leg, PublicAddr: s0Slot.Public}})
	require.NoError(t, err)
	require.NoError(t, w.ConfigureRelays(context.Background(), relayEnrollment([]RelaySlot{s0Slot}, 1)))
	require.NoError(t, w.conn.Close())
	<-w.readDone
	w.conn = discardConn{}
	t.Cleanup(func() { require.NoError(t, w.Close()) })
	return w
}

// s0Random replaces the session randomness seam with a fixed stream.
func s0Random(t *testing.T) {
	t.Helper()
	previous := randomSource
	randomSource = rand.NewChaCha8([32]byte{'s', '0'})
	t.Cleanup(func() { randomSource = previous })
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

// s0DTLSFields replaces the DTLSConnection bytes with their decoded fields.
// Pion encodes DTLS state with encoding/gob, whose type IDs depend on which
// types the process encoded first, so those bytes differ between test
// selections. Every other byte of the snapshot stays exact.
func s0DTLSFields(t *testing.T, data []byte) []byte {
	t.Helper()
	snap, err := decodeSnapshot(data)
	require.NoError(t, err)
	encoded, err := json.Marshal(snap.DTLSConnection)
	require.NoError(t, err)
	state, err := decodeDTLSSerializedState(snap.DTLSConnection)
	require.NoError(t, err)
	fields, err := json.Marshal(state)
	require.NoError(t, err)
	require.Equal(t, 1, bytes.Count(data, encoded))
	return bytes.Replace(data, encoded, fields, 1)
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

func TestS0BaselineSnapshots(t *testing.T) {
	for _, tc := range []struct {
		name    string
		relayed bool
		state   int
	}{{"direct", false, 8}, {"relay", true, agentRelayStateVersion}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s0Random(t)
				store := &s0Store{Memory: sessionstore.NewMemory()}
				w := s0Worker(t, store, false)
				var lease sessionstore.Lease
				id := s0Resume(t, w, store, s0Seed(t, tc.relayed), &lease)
				store.mu.Lock()
				require.NotEmpty(t, store.states)
				persisted := store.states[0]
				store.mu.Unlock()
				require.Equal(t, tc.state, s0Version(persisted))
				exported := s0Export(t, w, id)
				require.Equal(t, tc.state, s0Version(exported))
				for name, data := range map[string][]byte{"persisted": persisted, "export": exported} {
					s0Golden(t, fmt.Sprintf("v%d-%s.json", tc.state, name), s0DTLSFields(t, data))
					s0RoundTrip(t, data)
				}
			})
		})
	}
}

func TestS0BaselineComponents(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s0Random(t)
		store := &s0Store{Memory: sessionstore.NewMemory()}
		w := s0Worker(t, store, true)
		var lease sessionstore.Lease
		id := s0Resume(t, w, store, s0ComponentSeed(t), &lease)
		tuple, err := store.ReadComponents(context.Background(), id)
		require.NoError(t, err)
		for name, data := range map[string][]byte{"setup": tuple.Components.Setup, "transport": tuple.Components.Transport, "work": tuple.Components.Work, "history": tuple.Components.History} {
			s0Golden(t, "v10-"+name+".hex", []byte(hex.EncodeToString(data)+"\n"))
		}
		c := sessionComponents(tuple.Components)
		restored, history, err := assembleSessionComponents(c, tuple.Metadata.StateVersion)
		require.NoError(t, err)
		again, err := splitSessionComponents(restored, history, c.Setup)
		require.NoError(t, err)
		require.Equal(t, c, again, "assemble then split must reproduce the components")
		exported := s0Export(t, w, id)
		require.Equal(t, 10, s0Version(exported))
		s0Golden(t, "v10-export.json", exported)
		s0RoundTrip(t, exported)
	})
}

// TestS0BaselineComponentWrites pins the ordered component writes of one
// call's life on a fake clock: adoption, idle checkpoint ticks, one agent
// control message, a planned move to a second worker, ticks there, and the
// end of the call.
func TestS0BaselineComponentWrites(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s0Random(t)
		store := &s0Store{Memory: sessionstore.NewMemory()}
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
		store.record(fmt.Sprintf("control receipt checkpointed=%v", receipt.Checkpointed))
		time.Sleep(2 * source.cfg.SnapshotInterval)
		synctest.Wait()
		store.record("export source")
		blob := s0Export(t, source, id)
		target := s0Worker(t, store, true)
		store.record("resume target")
		s0Resume(t, target, store, blob, &lease)
		store.record("ticks target")
		time.Sleep(5 * target.cfg.SnapshotInterval)
		synctest.Wait()
		store.record("end target")
		require.NoError(t, target.Close())
		synctest.Wait()
		store.mu.Lock()
		writes := strings.Join(store.writes, "\n") + "\n"
		store.mu.Unlock()
		s0Golden(t, "component-writes.txt", []byte(writes))
	})
}

// TestS0BaselineNewSession pins the state a new relayed call draws from the
// randomness seam: session ID, ICE password and outbound track numbering.
// The DTLS certificate and key come from Pion's generator and are left out.
func TestS0BaselineNewSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s0Random(t)
		store := &s0Store{Memory: sessionstore.NewMemory()}
		w := s0Worker(t, store, false)
		id, _, err := w.CreateSession(context.Background(), testOffer(testOfferAttrs{}))
		require.NoError(t, err)
		synctest.Wait()
		s := w.session(id)
		s.mu.Lock()
		state := s.state
		state.DTLS.Certificate, state.DTLS.PrivateKey = nil, nil
		data, err := json.Marshal(state)
		s.mu.Unlock()
		require.NoError(t, err)
		s0Golden(t, "v12-new-session.json", data)
	})
}
