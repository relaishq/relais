package controlplane

import (
	"context"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

type relayProtocolWorker struct {
	*fakeWorker
	abortErr            error
	abortBlock          bool
	noDelivery          atomic.Bool // withhold C, as a caller whose reports never arrive
	relayConfigurations atomic.Int64
}

func (w *relayProtocolWorker) ConfigureRelays(context.Context, mediaworker.RelaySetRequest) error {
	w.relayConfigurations.Add(1)
	return nil
}
func (w *relayProtocolWorker) RestartSession(context.Context, string, mediaworker.RestartRequest) (string, error) {
	return "answer", nil
}
func (w *relayProtocolWorker) AbortRelayRestart(ctx context.Context, _ string, _ uint64) error {
	if w.abortBlock {
		<-ctx.Done()
		return ctx.Err()
	}
	return w.abortErr
}

// RelayDelivery is a fake C contract: the committed generation's required
// track is delivered as soon as control observes the commit.
func (w *relayProtocolWorker) RelayDelivery(ctx context.Context, id string, generation uint64) (mediaworker.RelayDeliveryReport, error) {
	lease, a, err := w.store.(sessionstore.RelayAssignments).RelayOwner(ctx, id)
	if err != nil {
		return mediaworker.RelayDeliveryReport{}, err
	}
	report := mediaworker.RelayDeliveryReport{Generation: generation, Epoch: lease.Epoch, Slot: a.Slot, Required: []string{"0"}}
	if a.Pending == "" && a.Generation == generation {
		report.Switched = true
		if !w.noDelivery.Load() {
			report.Delivered = []string{"0"}
		}
	}
	return report, nil
}
func (w *relayProtocolWorker) CreateSessionAtRelay(ctx context.Context, offer, slot string) (string, string, sessionstore.Lease, error) {
	id, answer, err := w.CreateSession(ctx, offer)
	if err != nil {
		return "", "", sessionstore.Lease{}, err
	}
	lease, err := w.store.Get(ctx, id)
	if err == nil {
		err = w.store.(sessionstore.RelayAssignments).CASRelay(ctx, lease, sessionstore.RelayAssignment{}, sessionstore.RelayAssignment{Slot: slot})
	}
	return id, answer, lease, err
}

// relayFailurePlane creates one relay-capable call; its mode (delivery by
// default) is saved as create would save it.
func relayFailurePlane(t *testing.T, store sessionstore.Store, modes ...string) (*Plane, *relayProtocolWorker, *fakeWorker, string) {
	t.Helper()
	p := New(&fakeRelay{}, store)
	a := &relayProtocolWorker{fakeWorker: &fakeWorker{name: "a", store: store, addr: netip.MustParseAddrPort("127.0.0.1:17001"), running: map[string]bool{}}}
	b := &relayProtocolWorker{fakeWorker: &fakeWorker{name: "b", store: store, addr: netip.MustParseAddrPort("127.0.0.1:17002"), running: map[string]bool{}}}
	require.NoError(t, p.Register("a", a.addr, a))
	require.NoError(t, p.Register("b", b.addr, b))
	configureRelayFixture(t, p, relayTestSlots())
	id, _, err := p.Create(context.Background(), "offer", "a")
	require.NoError(t, err)
	c, err := p.lookup(id)
	require.NoError(t, err)
	mode := sessionstore.RelayConfirmDelivery
	if len(modes) > 0 {
		mode = modes[0]
	}
	if mode != "" { // "" leaves an ordinary call with no saved mode
		require.NoError(t, p.acceptRelayMode(context.Background(), c, mode))
	}
	return p, a, b.fakeWorker, id
}

// relayTestSlots is the two-slot set r1, r2.
func relayTestSlots() []RelayBinding {
	var slots []RelayBinding
	for i, id := range []string{"r1", "r2"} {
		addr := netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(18001+i))
		slots = append(slots, RelayBinding{Slot: mediaworker.RelaySlot{ID: id, Leg: addr, Public: addr}, Relay: &fakeRelay{}})
	}
	return slots
}

// Existing protocol tests use acknowledged fake relay and worker boundaries.
// Admission integration tests below exercise the real lease/status checks.
func configureRelayFixture(t *testing.T, p *Plane, bindings []RelayBinding) {
	t.Helper()
	require.NoError(t, p.ConfigureRelaySet(t.Context(), bindings))
	req := mediaworker.RelaySetRequest{Epochs: map[string]uint64{}}
	for _, b := range bindings {
		req.Slots = append(req.Slots, b.Slot)
		req.Epochs[b.Slot.ID] = 1
	}
	for _, w := range p.workers {
		require.NoError(t, w.worker.(relayChangeWorker).ConfigureRelays(t.Context(), req))
	}
	for id, b := range p.relaySet {
		b.epoch, b.instance, b.pending = 1, id+"-first", false
		for _, w := range p.workers {
			b.pairs[w] = relayPairAck{epoch: 1, instance: w.instance}
			w.observation.relayRegistered()
		}
		p.relaySet[id] = b
	}
}

// Protocol-only tests treat r3's fake enrollment as already acknowledged.
func acknowledgedRelayFixture(p *Plane, b RelayBinding) RelayBinding {
	b.epoch, b.instance, b.pending, b.syncMu = 1, b.Slot.ID+"-first", false, &sync.Mutex{}
	if b.Slot.ID == "r3" {
		addr := netip.MustParseAddrPort("127.0.0.1:18003")
		b.Slot.Leg, b.Slot.Public = addr, addr
	}
	b.pairs = map[*registration]relayPairAck{}
	for _, w := range p.workers {
		b.pairs[w] = relayPairAck{epoch: 1, instance: w.instance}
	}
	return b
}

func TestConfigureRelaySetRefusesWithLiveCalls(t *testing.T) {
	p, a, _, id := relayFailurePlane(t, sessionstore.NewMemory())
	b := p.workers["b"].worker.(*relayProtocolWorker)
	configuredA, configuredB := a.relayConfigurations.Load(), b.relayConfigurations.Load()
	before := relayStatusOf(t, p, id)
	bindings := relayTestSlots()
	bindings[1].Slot.ID = "r3"
	require.ErrorIs(t, p.ConfigureRelaySet(t.Context(), bindings), ErrMoveInProgress)
	require.Equal(t, configuredA, a.relayConfigurations.Load(), "refusal sends no relay configuration to worker a")
	require.Equal(t, configuredB, b.relayConfigurations.Load(), "refusal sends no relay configuration to worker b")
	require.Equal(t, before, relayStatusOf(t, p, id), "refusal preserves the live call assignment")
	status, err := p.Status(t.Context())
	require.NoError(t, err)
	require.Equal(t, []RelayStatus{{Name: "r1", Calls: 1}, {Name: "r2"}}, status.Relays)
}

func waitRelayPending(t *testing.T, store sessionstore.Store, id string) (sessionstore.Lease, sessionstore.RelayAssignment) {
	t.Helper()
	var lease sessionstore.Lease
	var assignment sessionstore.RelayAssignment
	require.Eventually(t, func() bool {
		var err error
		lease, assignment, err = store.(sessionstore.RelayAssignments).RelayOwner(context.Background(), id)
		return err == nil && assignment.Pending != ""
	}, time.Second, time.Millisecond)
	return lease, assignment
}
func TestRelayOwnerDeathClearsPending(t *testing.T) {
	forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
		p, a, _, id := relayFailurePlane(t, store)
		a.abortErr = mediaworker.ErrUnknownSession
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- p.ChangeRelay(ctx, id, "r2") }()
		waitRelayPending(t, store, id)
		cancel()
		require.Error(t, <-done)
		_, assignment, err := store.(sessionstore.RelayAssignments).RelayOwner(context.Background(), id)
		require.NoError(t, err)
		require.Equal(t, sessionstore.RelayAssignment{Slot: "r1", Generation: 1}, assignment, "dead owner must not leave permanent pending state")
	})
}
func TestTakeoverPreemptsRelayChange(t *testing.T) {
	for _, blocked := range []bool{false, true} {
		t.Run(map[bool]string{false: "absent", true: "unreachable"}[blocked], func(t *testing.T) {
			forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
				p, a, b, id := relayFailurePlane(t, store)
				a.abortErr = mediaworker.ErrUnknownSession
				a.abortBlock = blocked
				p.workers["b"].worker = &takeoverWorker{fakeWorker: b}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				lease, err := store.Get(ctx, id)
				require.NoError(t, err)
				require.NoError(t, store.PutState(ctx, lease, takeoverSnapshot(t, id, 0)))
				done := make(chan error, 1)
				go func() { done <- p.ChangeRelay(ctx, id, "r2") }()
				waitRelayPending(t, store, id)
				// Always settle the old operation, including on the pre-fix red run.
				defer func() {
					cancel()
					select {
					case <-done:
					case <-time.After(12 * time.Second):
						t.Error("relay operation did not stop")
					}
				}()
				source := p.workers["a"]
				p.mu.Lock()
				expireObservedWorker(t, source)
				p.mu.Unlock()
				start := time.Now()
				p.recovery.recover(ctx, source, lease, start)
				require.Less(t, time.Since(start), takeoverBudget)
				current, err := store.Get(context.Background(), id)
				require.NoError(t, err)
				require.Equal(t, b.OwnerID(), current.Worker)
				_, assignment, err := store.(sessionstore.RelayAssignments).RelayOwner(context.Background(), id)
				require.NoError(t, err)
				require.Empty(t, assignment.Pending)
				require.True(t, b.runs(id))
			})
		})
	}
}

func TestCreateDuringRelayDrain(t *testing.T) {
	forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
		p, _, _, id := relayFailurePlane(t, store)
		drained := make(chan error, 1)
		go func() { drained <- p.DrainRelay(context.Background(), "r1") }()
		lease, assignment := waitRelayPending(t, store, id)
		defer func() {
			// The owning worker's switch commit (not a retirement).
			require.NoError(t, store.(sessionstore.RelayAssignments).CommitRelay(context.Background(), lease, assignment, sessionstore.RelayAssignment{Slot: "r2", Generation: 1}))
			require.NoError(t, <-drained)
		}()
		created := make(chan error, 1)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		go func() { _, _, err := p.Create(ctx, "offer", "a"); created <- err }()
		select {
		case err := <-created:
			require.NoError(t, err)
		case <-ctx.Done():
			t.Fatal("Create stalled behind relay drain")
		}
	})
}

func TestRelayCancellationKeepsSwitchedAssignment(t *testing.T) {
	forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
		p, a, _, id := relayFailurePlane(t, store)
		a.abortErr = mediaworker.ErrRelaySwitched
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- p.ChangeRelay(ctx, id, "r2") }()
		lease, pending := waitRelayPending(t, store, id)
		c, err := p.lookup(id)
		require.NoError(t, err)
		// Takeover cancels the operation; request cancellation now repairs ICE.
		require.NoError(t, c.lockOperator(ctx, true))
		defer c.mu.Unlock()
		require.Error(t, <-done)
		_, got, err := store.(sessionstore.RelayAssignments).RelayOwner(context.Background(), id)
		require.NoError(t, err)
		require.Equal(t, pending, got, "an uncommitted switched path stays authorized; cancellation cannot roll it back")
		require.NoError(t, store.(sessionstore.RelayAssignments).CASRelay(context.Background(), lease, pending, sessionstore.RelayAssignment{Slot: "r2", Generation: 1}))
	})
}

func TestTakeoverPreemptsRelayRecovery(t *testing.T) {
	forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
		p, _, b, id := relayFailurePlane(t, store)
		p.workers["b"].worker = &takeoverWorker{fakeWorker: b}
		ctx := context.Background()
		lease, err := store.Get(ctx, id)
		require.NoError(t, err)
		require.NoError(t, store.PutState(ctx, lease, takeoverSnapshot(t, id, 0)))
		request, disconnect := context.WithCancel(ctx)
		defer disconnect()
		done := make(chan error, 1)
		go func() { done <- p.ChangeRelay(request, id, "r2") }()
		c, err := p.lookup(id)
		require.NoError(t, err)
		defer func() {
			c.controlMu.Lock()
			if c.relayCancel != nil {
				c.relayCancel()
			}
			c.controlMu.Unlock()
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Error("relay recovery did not stop")
			}
		}()
		waitRelayPending(t, store, id)
		disconnect()
		require.Eventually(t, func() bool {
			_, a, e := store.(sessionstore.RelayAssignments).RelayOwner(ctx, id)
			return e == nil && a.Generation == 1 && a.Pending == "r1"
		}, time.Second, time.Millisecond)
		source := p.workers["a"]
		p.mu.Lock()
		expireObservedWorker(t, source)
		p.mu.Unlock()
		start := time.Now()
		p.recovery.recover(ctx, source, lease, start)
		require.Less(t, time.Since(start), takeoverBudget)
		current, assignment, err := store.(sessionstore.RelayAssignments).RelayOwner(ctx, id)
		require.NoError(t, err)
		require.Equal(t, b.OwnerID(), current.Worker)
		require.Empty(t, assignment.Pending)
		require.Equal(t, uint64(2), assignment.Generation)
		require.True(t, b.runs(id))
	})
}
