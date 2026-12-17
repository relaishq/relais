//go:build turnspike

package callharness

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/stun/v4"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/relay"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// There is no Relais server on the cold path. Supply just the control shape
// that today's relay registry requires, including a synthetic process tenure.
type spikeColdSlot struct{ status relay.RelayStatus }

func (s spikeColdSlot) Status(context.Context) (relay.RelayStatus, error) { return s.status, nil }
func (spikeColdSlot) AddWorker(context.Context, netip.AddrPort) error     { return nil }
func (spikeColdSlot) HoldSession(context.Context, string, netip.AddrPort) error {
	return mediaworker.ErrRelayUnsupported
}
func (spikeColdSlot) MoveSession(string, netip.AddrPort, netip.AddrPort) error {
	return mediaworker.ErrRelayUnsupported
}
func (spikeColdSlot) ReleaseSession(string, netip.AddrPort) (int, error) {
	return 0, mediaworker.ErrRelayUnsupported
}
func (spikeColdSlot) ForgetSession(string) {}

// Enroll the original worker via an outbound tokenized UDP hello, never an
// unconditional R1 AddWorker. All addresses are stable on this loopback test.
type spikeR1Registry struct {
	*controlplane.RemoteRelay
	public netip.AddrPort
	donor  *mediaworker.Worker
	r      *relay.Relay
	bound  netip.AddrPort
	epoch  uint64
}

func (s *spikeR1Registry) Status(ctx context.Context) (relay.RelayStatus, error) {
	v, e := s.RemoteRelay.Status(ctx)
	v.Public = s.public
	return v, e
}
func (s *spikeR1Registry) AddWorker(ctx context.Context, a netip.AddrPort) error {
	if a != s.donor.LocalAddr() {
		return s.RemoteRelay.AddWorker(ctx, a)
	}
	slot := mediaworker.RelaySlot{ID: "r1", Leg: s.r.WorkerAddr(), Public: s.public}
	if e := s.donor.ConfigureRelays(ctx, mediaworker.RelaySetRequest{Slots: []mediaworker.RelaySlot{slot}, Epochs: map[string]uint64{"r1": s.epoch}}); e != nil {
		return e
	}
	const token = "00112233445566778899aabbccddeeff"
	if e := s.r.ExpectWorker(token); e != nil {
		return e
	}
	bounded, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	seen, e := s.donor.SpikeBindTarget(bounded, slot.Leg, token)
	if e != nil {
		return e
	}
	s.bound = seen
	return s.r.AddBoundWorker(seen, token)
}
func spikeTrackProgress(t *testing.T, call *Call) {
	t.Helper()
	before := call.rec.report()
	require.Eventually(t, func() bool {
		after := call.rec.report()
		for _, kind := range []string{"audio", "video"} {
			a, b := after.Track(kind), before.Track(kind)
			if a == nil || b == nil || a.Packets <= b.Packets {
				return false
			}
		}
		return true
	}, 2*time.Second, 20*time.Millisecond)
}
func spikeGaps(t *testing.T, call *Call, what string, since time.Duration) {
	t.Helper()
	r := call.rec.report()
	for _, track := range r.Tracks {
		var maxGap time.Duration
		for i := 1; i < len(track.Arrivals); i++ {
			if track.Arrivals[i] >= since {
				maxGap = max(maxGap, track.Arrivals[i]-track.Arrivals[i-1])
			}
		}
		require.Positive(t, maxGap)
		t.Logf("%s %s max inter-arrival gap %s", what, track.Kind, maxGap)
	}
}
func TestTURNSpikeChange(t *testing.T) {
	for _, fault := range []string{"success", "drop-checks", "stale-after-switch"} {
		t.Run(fault, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 32*time.Second)
			defer cancel()
			store, s, w, p, target, r1api, _ := spikeChangeFixture(t, ctx, false)
			h := spikeCaller(t, s, p.Handler())
			call, e := h.Dial(ctx, CallOptions{Video: true, RelayChange: true})
			require.NoError(t, e)
			require.Equal(t, s.public.String(), call.selectedRemoteAddr())
			mediaCtx, stopMedia := context.WithCancel(ctx)
			sent := make(chan error, 1)
			go func() { sent <- call.SendMedia(mediaCtx, 28*time.Second) }()
			defer func() { stopMedia(); <-sent }()
			require.Eventually(t, func() bool { r := call.rec.report(); return r.Track("audio") != nil && r.Track("video") != nil }, 2*time.Second, 20*time.Millisecond)
			r1 := newHarnessRelay(t, store, "r1")
			target.Store(r1)
			var drops atomic.Uint64
			public := spikeFaultAddr(t, r1, fault, &drops)
			r1Lease, e := store.GetRelay(ctx, "r1")
			require.NoError(t, e)
			enroll := &spikeR1Registry{RemoteRelay: r1api, public: public, donor: w, r: r1, epoch: r1Lease.Epoch}
			r1reg := controlplane.RelayWorkerRegistry{Slot: "r1"}
			require.NoError(t, r1reg.Sync(ctx, p, enroll))
			require.Equal(t, w.LocalAddr(), enroll.bound)
			time.Sleep(time.Second)
			changeStart := time.Since(call.rec.start)
			changeDone := make(chan error, 1)
			go func() { changeDone <- p.ChangeRelay(ctx, call.SessionID(), "r1") }()
			seenPending, seenCommit := false, false
			var err error
			tick := time.NewTicker(10 * time.Millisecond)
		trace:
			for {
				select {
				case err = <-changeDone:
					break trace
				case <-tick.C:
					_, a, e := store.RelayOwner(ctx, call.SessionID())
					if e == nil {
						seenPending = seenPending || a.Slot == "turn" && a.Pending == "r1"
						seenCommit = seenCommit || a.Slot == "r1" && a.Generation == 1
					}
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			tick.Stop()
			if fault != "success" {
				require.True(t, seenPending)
				require.Equal(t, fault == "stale-after-switch", seenCommit)
				t.Logf("fault=%s sampled durable pending=%t R1 generation-1 commit=%t", fault, seenPending, seenCommit)
			}
			elapsed := time.Since(call.rec.start) - changeStart
			_, assignment, e := store.RelayOwner(ctx, call.SessionID())
			require.NoError(t, e)
			if fault == "stale-after-switch" {
				require.ErrorContains(t, err, "unconfirmed")
				require.Eventually(t, func() bool {
					at, rec, e := store.RelayConfirmation(ctx, call.SessionID())
					return e == nil && at.Generation == 2 && at.Slot == "turn" && rec.Confirmed(at)
				}, 5*time.Second, 10*time.Millisecond)
				_, assignment, e = store.RelayOwner(ctx, call.SessionID())
				require.NoError(t, e)
				elapsed = time.Since(call.rec.start) - changeStart
			}
			require.Empty(t, assignment.Pending)
			at, confirmation, e := store.RelayConfirmation(ctx, call.SessionID())
			require.NoError(t, e)
			require.Equal(t, sessionstore.RelayConfirmDelivery, confirmation.Mode)
			require.True(t, confirmation.Confirmed(at))
			require.ElementsMatch(t, []string{"0", "1"}, confirmation.Attempt.Delivered)
			if fault != "success" {
				if fault == "drop-checks" {
					require.ErrorIs(t, err, controlplane.ErrRelayRolledBack)
				}
				require.Positive(t, drops.Load())
				require.Equal(t, "turn", assignment.Slot)
				require.GreaterOrEqual(t, assignment.Generation, uint64(2))
				require.Equal(t, s.public.String(), call.selectedRemoteAddr())
			} else {
				require.NoError(t, err)
				require.Equal(t, "r1", assignment.Slot)
				require.Equal(t, public.String(), call.selectedRemoteAddr())
				require.NoError(t, s.allocation.Close())
				require.Eventually(t, func() bool { return s.server.AllocationCount() == 0 }, time.Second, 5*time.Millisecond)
			}
			spikeTrackProgress(t, call)
			t.Logf("change=%s elapsed=%s generation=%d drops=%d", fault, elapsed, assignment.Generation, drops.Load())
			spikeGaps(t, call, "change "+fault, changeStart)
			failures, e := w.SessionDecryptFailures(call.SessionID())
			require.NoError(t, e)
			require.Zero(t, failures)
			if fault == "success" {
				b, e := mediaworker.New(mediaworker.Config{Relay: &mediaworker.RelayConfig{Addr: r1.WorkerAddr(), PublicAddr: r1.PublicAddr(), Owners: store}})
				require.NoError(t, e)
				t.Cleanup(func() { _ = b.Close() })
				require.NoError(t, p.Register("1", b.LocalAddr(), b))
				require.NoError(t, r1reg.Sync(ctx, p, enroll))
				moveStart := time.Since(call.rec.start)
				res, e := p.Move(ctx, call.SessionID(), "1")
				require.NoError(t, e)
				owner, at, e := store.RelayOwner(ctx, call.SessionID())
				require.NoError(t, e)
				require.Equal(t, b.LocalAddr(), owner.Worker)
				require.Equal(t, "r1", at.Slot)
				require.Zero(t, w.SessionCount())
				require.Equal(t, 1, b.SessionCount())
				spikeTrackProgress(t, call)
				spikeGaps(t, call, "planned move", moveStart)
				failures, e = b.SessionDecryptFailures(call.SessionID())
				require.NoError(t, e)
				require.Zero(t, failures)
				t.Logf("move %s->%s elapsed=%s", res.From, res.To, res.End.Sub(res.Start))
			}
			connected := 0
			for _, event := range call.RelayDTLSStates() {
				if event.State == "connected" {
					connected++
				}
			}
			require.Equal(t, 1, connected)
			stopMedia()
			rep, e := call.Hangup(ctx)
			require.NoError(t, e)
			require.Zero(t, rep.DecryptionFailures.Total())
			require.Zero(t, rep.Track("audio").UnmatchedPayloads)
			require.Zero(t, rep.Track("video").Video.UnmatchedFrames)
			for _, track := range rep.Tracks {
				require.Zero(t, track.DuplicatePackets)
			}
		})
	}
}

func TestTURNSpikeNativeRefusals(t *testing.T) {
	s := spikeAllocate(t, time.Hour, 10*time.Minute, nil)
	store := sessionstore.NewMemory()
	leg := spikeUDP(t)
	defer leg.Close()
	addr := leg.LocalAddr().(*net.UDPAddr).AddrPort()
	w, e := mediaworker.New(mediaworker.Config{Relay: &mediaworker.RelayConfig{Owners: store, Addr: addr, PublicAddr: s.public, DialOut: true}})
	require.NoError(t, e)
	defer w.Close()
	set := mediaworker.RelaySetRequest{Slots: []mediaworker.RelaySlot{{ID: "turn", Leg: addr, Public: s.public}}, Epochs: map[string]uint64{"turn": 1}}
	require.ErrorIs(t, w.ConfigureRelays(t.Context(), set), mediaworker.ErrRelayUnsupported)
	_, _, e = w.CreateSession(t.Context(), "")
	require.ErrorIs(t, e, mediaworker.ErrNotEstablished)
	t.Log("dial-out worker: ConfigureRelays -> ErrRelayUnsupported; admission before BindRelay -> ErrNotEstablished")
}

func spikeChangeFixture(t *testing.T, ctx context.Context, d1 bool, filters ...spikeBridgeFilter) (*sessionstore.Memory, *spikeTURN, *mediaworker.Worker, *controlplane.Plane, *atomic.Pointer[relay.Relay], *controlplane.RemoteRelay, string) {
	t.Helper()
	store := sessionstore.NewMemory()
	s := spikeAllocate(t, time.Hour, 10*time.Minute, nil)
	var filter spikeBridgeFilter
	if len(filters) > 0 {
		filter = filters[0]
	}
	w, leg := spikeWorkerWith(t, s, store, d1, filter)
	slot := "turn"
	if d1 {
		slot = "turn:" + s.public.String()
	}
	proc := sessionstore.RelayProcess{Owner: slot, PID: 1, Start: "S0", Host: "local", Namespace: "S0", Executable: "fixture"}
	lease, e := store.ClaimRelay(ctx, slot, proc, time.Hour)
	require.NoError(t, e)
	_, e = store.ActivateRelay(ctx, lease)
	require.NoError(t, e)
	cold := spikeColdSlot{relay.RelayStatus{Instance: slot, Private: leg, Public: s.public, Continuity: &relay.ContinuityStatus{Epoch: lease.Epoch}}}
	p := controlplane.New(cold, store)
	// Configure both slot IDs before creating calls. Start R1 only after
	// TURN is carrying media. A stable API endpoint models its known name.
	var target atomic.Pointer[relay.Relay]
	api := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		r := target.Load()
		if r == nil {
			http.Error(rw, "asleep", 503)
			return
		}
		r.PrivateHandler().ServeHTTP(rw, req)
	}))
	t.Cleanup(api.Close)
	r1api := &controlplane.RemoteRelay{URL: api.URL, Client: api.Client()}
	require.NoError(t, p.Register("0", w.LocalAddr(), w))
	require.NoError(t, p.ConfigureRelaySet(ctx, []controlplane.RelayBinding{
		{Slot: mediaworker.RelaySlot{ID: slot}, Relay: cold}, {Slot: mediaworker.RelaySlot{ID: "r1"}, Relay: r1api},
	}))
	coldReg := controlplane.RelayWorkerRegistry{Slot: slot}
	require.NoError(t, coldReg.Sync(ctx, p, cold))

	return store, s, w, p, &target, r1api, slot
}
func spikeFaultAddr(t *testing.T, r1 *relay.Relay, fault string, drops *atomic.Uint64) netip.AddrPort {
	t.Helper()
	public := r1.PublicAddr()

	if fault == "drop-checks" {
		blackhole := spikeUDP(t)
		public = blackhole.LocalAddr().(*net.UDPAddr).AddrPort()
		done := make(chan struct{})
		go func() {
			defer close(done)
			b := make([]byte, 2048)
			for {
				n, _, err := blackhole.ReadFrom(b)
				if err != nil {
					return
				}
				if _, ok := stunMessage(b[:n], uint16(stun.BindingRequest.Value())); ok {
					drops.Add(1)
				}
			}
		}()
		t.Cleanup(func() { _ = blackhole.Close(); <-done })
	}
	if fault == "stale-after-switch" {
		public = staleReturnProxy(t, r1.PublicAddr(), drops)
	}

	return public
}
