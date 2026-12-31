package controlplane

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

func (*idleTestRelay) RemoveOwner(context.Context, sessionstore.OwnerID, netip.AddrPort) error {
	return nil
}

func TestIdleWorkerLostReceiptKeepsPlacementFenced(t *testing.T) {
	forBudgetRetryStores(t, func(t *testing.T, s sessionstore.Store) {
		ctx := t.Context()
		addr := netip.MustParseAddrPort("127.0.0.1:24494")
		var mismatch atomic.Bool
		var loseNext atomic.Bool
		var lost atomic.Bool
		lost.Store(true)
		worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/status" {
				privateapi.Write(w, mediaworker.WorkerStatus{StoreProfile: true, Instance: "old", Address: addr, InventoryKnown: true})
				return
			}
			var c mediaworker.IdleWorkerCommand
			require.NoError(t, json.NewDecoder(r.Body).Decode(&c))
			if lost.Load() || loseNext.Swap(false) || c.Close {
				http.Error(w, "receipt lost", http.StatusServiceUnavailable)
				return
			}
			if mismatch.Load() {
				c.Target.DeathCycle++
			}
			privateapi.Write(w, c.Target)
		}))
		t.Cleanup(worker.Close)
		relay := &idleRevokeRelay{}
		p := NewWithConfig(relay, s, Config{IdleQuietInterval: time.Minute})
		authorizeLongControl(t, p)
		_, err := p.EnableStoreProfile(ctx)
		require.NoError(t, err)
		p.SetRelayReady(true)
		require.NoError(t, p.register("w", addr, &RemoteWorker{URL: worker.URL}, "old", "", true))
		guard := p.restart.guard.Load().lease
		gate := s.(sessionstore.IdleStore)
		obs, err := gate.ObserveIdle(ctx, guard)
		require.NoError(t, err)
		_, err = gate.ProposeIdle(ctx, guard, obs, time.Now().Add(time.Minute))
		require.NoError(t, err)
		read := func() mediaworker.IdleWorkerRecord {
			rows, err := p.restart.store.ControlRecords(ctx, guard)
			require.NoError(t, err)
			var record mediaworker.IdleWorkerRecord
			require.NoError(t, json.Unmarshal(rows["idle-worker:w"], &record))
			return record
		}
		var quiet idleWindow
		require.Error(t, p.checkIdle(ctx, nil, &quiet))
		require.False(t, read().Confirmed)
		require.False(t, p.workers["w"].observation.knowledge().eligible)
		w := p.workers["w"]
		w.observation.lastHeartbeat = time.Now().Add(-time.Hour)
		_, _ = p.remoteHeartbeat(ctx, "w", HeartbeatRequest{Address: addr, Instance: "old"})
		require.False(t, w.observation.detect(time.Now(), time.Minute).newDeath, "a lost command reply cannot hide a fresh independent heartbeat")
		quiet.stopSince = quiet.stopSince.Add(time.Second - p.idleStopLimit())
		require.Error(t, p.checkIdle(ctx, nil, &quiet))
		obs, err = gate.ObserveIdle(ctx, guard)
		require.NoError(t, err)
		require.True(t, obs.Proposed, "failed attempts keep the proposal until its limit")
		lost.Store(false)
		mismatch.Store(true)
		require.Error(t, p.checkIdle(ctx, nil, &quiet))
		require.False(t, read().Confirmed)
		mismatch.Store(false)
		loseNext.Store(true)
		require.NoError(t, p.checkIdle(ctx, nil, &quiet), "a lost close acknowledgement cannot undo the durable receipt")
		require.True(t, read().Confirmed)
		require.Equal(t, 2, relay.attempts)
		require.Equal(t, addr, relay.revoked)
		require.Equal(t, "old", relay.instance)
		require.False(t, p.workers["w"].observation.dead)

		quiet.stopSince = quiet.stopSince.Add(-p.idleStopLimit())
		require.ErrorContains(t, p.checkIdle(ctx, nil, &quiet), "made no progress")
		next, err := gate.ObserveIdle(ctx, guard)
		require.NoError(t, err)
		require.False(t, next.Proposed)
		require.Greater(t, next.Sequence, obs.Sequence)
	})
}

// Any progress on the same proposal starts the limit again. A long stop with many
// workers is no reason to withdraw.
func TestIdleStopWithoutProgressIsWithdrawn(t *testing.T) {
	var w idleWindow
	require.False(t, w.stalled(1, 0, time.Minute))
	w.stopSince = w.stopSince.Add(-time.Minute)
	w.reset()
	require.True(t, w.stalled(1, 0, time.Minute))
	require.False(t, w.stalled(1, 1, time.Minute), "another worker confirmed")
	w.stopSince = w.stopSince.Add(-time.Minute)
	require.False(t, w.stalled(2, 1, time.Minute), "a new proposal")
}

// The first revoke fails before taking effect. The recorded address and process
// identify the registration that the second request actually removed.
type idleRevokeRelay struct {
	idleTestRelay
	attempts int
	revoked  netip.AddrPort
	instance string
}

func (r *idleRevokeRelay) RemoveOwner(_ context.Context, owner sessionstore.OwnerID, addr netip.AddrPort) error {
	r.attempts++
	if r.attempts == 1 {
		return sessionstore.ErrTransient
	}
	r.revoked, r.instance = addr, owner.Instance
	return nil
}

func TestWakeReenrollsReusedAddressAndRejectsRetiredHeartbeat(t *testing.T) {
	forBudgetRetryStores(t, func(t *testing.T, s sessionstore.Store) {
		ctx := t.Context()
		addr := netip.MustParseAddrPort("127.0.0.1:24494")
		status := mediaworker.WorkerStatus{StoreProfile: true, Instance: "old", Address: addr, InventoryKnown: true}
		var reply atomic.Value
		reply.Store(status)
		worker := fixtureServer("w", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/status" {
				s := reply.Load().(mediaworker.WorkerStatus)
				if s.Instance == "" {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				privateapi.Write(w, s)
				return
			}
			var cmd mediaworker.IdleWorkerCommand
			require.NoError(t, json.NewDecoder(r.Body).Decode(&cmd))
			privateapi.Write(w, cmd.Target)
		}))
		t.Cleanup(worker.Close)
		r := &idleEnrollmentRelay{}
		p := NewWithConfig(r, s, Config{IdleQuietInterval: time.Minute})
		p.ConfigureWorkerRegistration(fixtureCredential, false)
		authorizeLongControl(t, p)
		_, err := p.EnableStoreProfile(ctx)
		require.NoError(t, err)
		require.NoError(t, p.register("w", addr, p.HTTPWorker("w", worker.URL, nil), "old", "", true))
		registry := RelayWorkerRegistry{}
		require.NoError(t, registry.Sync(ctx, p, r))
		require.Equal(t, 1, r.enrolled)
		guard := p.restart.guard.Load().lease
		gate := s.(sessionstore.IdleStore)
		obs, err := gate.ObserveIdle(ctx, guard)
		require.NoError(t, err)
		_, err = gate.ProposeIdle(ctx, guard, obs, time.Now().Add(time.Second))
		require.NoError(t, err)
		require.NoError(t, p.checkIdle(ctx, nil, &idleWindow{}))
		// An open, entirely quiet deployment still has an outstanding worker fence.
		require.NoError(t, gate.WithdrawIdle(ctx, guard, obs))
		var quiet idleWindow
		require.NoError(t, p.checkIdle(ctx, nil, &quiet))
		quiet.start = time.Now().Add(-2 * p.config.IdleQuietInterval)
		require.NoError(t, p.checkIdle(ctx, nil, &quiet))
		active, err := gate.ObserveIdle(ctx, guard)
		require.NoError(t, err)
		require.False(t, active.Busy)
		require.False(t, active.Proposed, "a retired worker awaiting wake prevents re-proposal")
		// A new control must finish rebuilding with the worker still offline.
		// Neither a saved address nor a cached relay ack grants eligibility.
		require.NoError(t, p.ReleaseControl(ctx))
		p = NewWithConfig(r, s, Config{IdleQuietInterval: time.Minute})
		p.ConfigureWorkerRegistration(fixtureCredential, false)
		p.BeginBootstrap([]string{"w"})
		authorizeLongControl(t, p)
		_, err = p.EnableStoreProfile(ctx)
		require.NoError(t, err)
		p.SetRelayReady(true)
		reply.Store(mediaworker.WorkerStatus{})
		require.NoError(t, p.rebuild(ctx, []FixedWorker{{Name: "w", URL: worker.URL}}))
		require.False(t, p.workers["w"].observation.knowledge().eligible)
		_, err = s.(sessionstore.WakeStore).ReserveWake(ctx, sessionstore.WakeRequest{ID: "wake"}, 10*time.Second)
		require.NoError(t, err)
		status.Instance = "new"
		hb := HeartbeatRequest{Address: addr, Instance: "new"}
		requirePending := func() { require.False(t, p.workers["w"].observation.knowledge().eligible) }
		for _, bad := range []mediaworker.WorkerStatus{{Instance: "new", Address: addr, StoreProfile: true}, {Instance: "new", Address: addr, InventoryKnown: true, StoreProfile: true, Sessions: 1}} {
			reply.Store(bad)
			_, err = p.remoteHeartbeat(ctx, "w", hb)
			require.Error(t, err)
			requirePending()
		}
		reply.Store(status)
		challenge, err := p.remoteHeartbeat(ctx, "w", hb)
		require.NoError(t, err)
		require.NotEmpty(t, challenge.Token)
		requirePending()
		hb.Token = "stale"
		repeated, err := p.remoteHeartbeat(ctx, "w", hb)
		require.NoError(t, err)
		require.Equal(t, challenge.Token, repeated.Token)
		requirePending()
		hb.Token = challenge.Token
		status.Address = netip.MustParseAddrPort("127.0.0.1:24495")
		hb.Address = status.Address
		reply.Store(status)
		changed, err := p.remoteHeartbeat(ctx, "w", hb)
		require.NoError(t, err)
		require.NotEmpty(t, changed.Token, "changing the registration requires a new acknowledgement")
		require.NotEqual(t, hb.Token, changed.Token)
		requirePending()
		status.Address, hb.Address = addr, addr
		reply.Store(status)
		challenge, err = p.remoteHeartbeat(ctx, "w", hb)
		require.NoError(t, err)
		require.NotEmpty(t, challenge.Token)
		hb.Token = challenge.Token
		_, err = p.remoteHeartbeat(ctx, "w", hb)
		require.NoError(t, err)
		requirePending()
		probe := sessionstore.WakeReservation{RequestID: "create:enrollment"}
		begin := func() error {
			return s.(sessionstore.WakeCreateStore).BeginWakeCreate(ctx, p.restart.guard.Load().lease, probe, "digest", json.RawMessage(`{}`))
		}
		require.ErrorIs(t, begin(), sessionstore.ErrDispatchFenced, "fresh inventory and rejoin alone cannot open dispatch")
		// The relay ACK and the durable retirement-fence clear are separate.
		// A pool sample between them must still agree with dispatch.
		p.workers["w"].observation.relayRegistered()
		require.NoError(t, p.SamplePool(ctx))
		require.Zero(t, p.PoolSnapshot().Ready)
		require.False(t, p.AdmissionReady())
		_, _, err = p.Create(ctx, "offer", "w")
		require.ErrorIs(t, err, ErrNoTarget)
		require.NoError(t, registry.Sync(ctx, p, r))
		require.NoError(t, begin(), "fresh leg enrollment clears the worker fence")
		require.Equal(t, 2, r.enrolled, "same address still needs a fresh relay acknowledgement")
		require.True(t, p.workers["w"].observation.knowledge().eligible)
		require.NoError(t, p.SamplePool(ctx))
		require.Equal(t, 1, p.PoolSnapshot().Ready)
		_, err = p.remoteHeartbeat(ctx, "w", HeartbeatRequest{Address: addr, Instance: "old", Token: challenge.Token})
		require.Error(t, err)
		require.True(t, p.workers["w"].observation.knowledge().eligible)
	})
}

type idleEnrollmentRelay struct {
	idleTestRelay
	enrolled int
}

func (r *idleEnrollmentRelay) RegisterOwner(context.Context, sessionstore.OwnerID, netip.AddrPort) error {
	r.enrolled++
	return nil
}

// Model the state a later deployment stop can leave behind. Creating the new
// generation is outside worker retirement. Its acknowledgements are not.
func TestIdleWorkerWakeRequiresCurrentGeneration(t *testing.T) {
	forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
		ctx := t.Context()
		addr := netip.MustParseAddrPort("127.0.0.1:24496")
		retiredAddr := netip.MustParseAddrPort("127.0.0.1:24495")
		p := NewWithConfig(&idleTestRelay{}, store, Config{IdleQuietInterval: time.Minute})
		p.ConfigureWorkerRegistration(fixtureCredential, false)
		authorizeLongControl(t, p)
		_, err := p.EnableStoreProfile(ctx)
		require.NoError(t, err)
		guard := p.restart.guard.Load().lease
		gate, err := store.(sessionstore.IdleStore).ObserveIdle(ctx, guard)
		require.NoError(t, err)
		retired := mediaworker.IdleWorkerRecord{Confirmed: true, Target: mediaworker.IdleWorkerTarget{
			Name: "w", Instance: "old", Address: retiredAddr, Generation: "previous", Sequence: 1,
		}}
		require.NotEqual(t, retired.Target.Generation, gate.Generation)
		require.NoError(t, p.putControlRecord(ctx, guard, "idle-worker:w", retired))
		var burst atomic.Bool
		srv := fixtureServer("w", http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
			if burst.Swap(false) {
				for _, id := range []string{"a", "b", "c"} {
					_, reserveErr := store.(sessionstore.WakeStore).ReserveWake(ctx, sessionstore.WakeRequest{ID: id}, 10*time.Second)
					if reserveErr != nil {
						t.Errorf("reserve wake: %v", reserveErr)
						rw.WriteHeader(http.StatusInternalServerError)
						return
					}
				}
			}
			privateapi.Write(rw, mediaworker.WorkerStatus{StoreProfile: true, Instance: "current", Address: addr, InventoryKnown: true})
		}))
		t.Cleanup(srv.Close)
		require.NoError(t, p.register("w", retiredAddr, p.HTTPWorker("w", srv.URL, nil), "old", "", true))
		w := p.workers["w"]
		w.wakeChallenge = workerWakeChallenge{generation: "previous", instance: "current", address: addr, token: "previous-token"}
		hb := HeartbeatRequest{Instance: "current", Address: addr, Token: "previous-token"}
		fresh, err := p.remoteHeartbeat(ctx, "w", hb)
		require.NoError(t, err)
		require.NotEmpty(t, fresh.Token)
		require.NotEqual(t, hb.Token, fresh.Token)
		require.False(t, w.observation.knowledge().eligible)
		hb.Token = fresh.Token
		for _, owner := range []sessionstore.OwnerID{{Name: "w", Instance: "old"}, {Name: "w", Instance: "current"}} {
			claim, err := store.Claim(ctx, "incoming", owner, time.Minute)
			require.NoError(t, err)
			_, err = p.remoteHeartbeat(ctx, "w", hb)
			require.ErrorIs(t, err, ErrNotReady, "an incoming recovery claim for %s must block an acknowledged wake", owner)
			require.False(t, p.workers["w"].observation.knowledge().eligible)
			require.NoError(t, store.Release(ctx, claim))
		}
		burst.Store(true) // reservations land during the command-path inventory poll
		_, err = p.remoteHeartbeat(ctx, "w", hb)
		require.NoError(t, err)
		require.Nil(t, p.workers["w"].observation.idle)
		require.True(t, p.workers["w"].observation.relayPending)
	})
}

// A control can lose both the confirm reply and its immediate readback before
// a reservation withdraws the proposal. It still holds the exact pending record.
func TestWorkerWakeAfterUnknownConfirm(t *testing.T) {
	forBudgetRetryStores(t, func(t *testing.T, s sessionstore.Store) {
		ctx := t.Context()
		p := NewWithConfig(&idleTestRelay{}, s, Config{IdleQuietInterval: time.Minute})
		authorizeLongControl(t, p)
		guard := p.restart.guard.Load().lease
		idle := s.(sessionstore.IdleStore)
		obs, err := idle.ObserveIdle(ctx, guard)
		require.NoError(t, err)
		ok, err := idle.ProposeIdle(ctx, guard, obs, guard.ExpiresAt)
		require.NoError(t, err)
		require.True(t, ok)
		obs.Proposed = true
		pending := mediaworker.IdleWorkerRecord{Target: mediaworker.IdleWorkerTarget{Name: "w", Instance: "retired", Generation: obs.Generation, Sequence: obs.Sequence, Address: netip.MustParseAddrPort("127.0.0.1:24495")}}
		journal := s.(sessionstore.WorkerIdleStore)
		confirmed := pending
		confirmed.Confirmed = true
		require.NoError(t, journal.SwapWorkerIdle(ctx, guard, obs, "w", nil, pending.Bytes()))
		require.NoError(t, journal.SwapWorkerIdle(ctx, guard, obs, "w", pending.Bytes(), confirmed.Bytes()))
		require.NoError(t, idle.WithdrawIdle(ctx, guard, obs))
		gate, err := idle.ObserveIdle(ctx, guard)
		require.NoError(t, err)
		w := &registration{name: "w", instance: "successor", observation: workerObservation{rejoinedIdle: &workerRejoin{record: &pending, gate: gate}}}
		p.workers[w.name] = w
		w.instance = pending.Target.Instance
		require.ErrorIs(t, p.finishWorkerWake(ctx, w), sessionstore.ErrWakeConflict, "the retired incarnation cannot consume a confirmed receipt")
		w.instance = "successor"
		w.observation.rejoinedIdle.gate.Generation = "superseded"
		require.ErrorIs(t, p.finishWorkerWake(ctx, w), sessionstore.ErrWakeConflict, "a stale generation cannot clear a confirmed worker target")
		w.observation.rejoinedIdle.gate = gate
		changed := pending
		changed.Target.Sequence++
		w.observation.rejoinedIdle.record = &changed
		require.ErrorIs(t, p.finishWorkerWake(ctx, w), sessionstore.ErrWakeConflict, "a different target cannot clear the fence")
		w.observation.rejoinedIdle.record = &pending
		require.NoError(t, p.finishWorkerWake(ctx, w))
		require.Nil(t, w.observation.rejoinedIdle)
		rows, err := p.restart.store.ControlRecords(ctx, guard)
		require.NoError(t, err)
		require.NotContains(t, rows, "idle-worker:w")
	})
}

func TestWorkerWakeUsesPlaceableRelay(t *testing.T) {
	ctx := t.Context()
	s := sessionstore.NewMemory()
	p := New(&idleTestRelay{}, s)
	authorizeLongControl(t, p)
	guard := p.restart.guard.Load().lease
	obs, err := s.ObserveIdle(ctx, guard)
	require.NoError(t, err)
	ok, err := s.ProposeIdle(ctx, guard, obs, guard.ExpiresAt)
	require.NoError(t, err)
	require.True(t, ok)
	obs.Proposed = true
	record := &mediaworker.IdleWorkerRecord{Target: mediaworker.IdleWorkerTarget{Name: "w", Instance: "old", Sequence: obs.Sequence, Generation: obs.Generation}}
	require.NoError(t, s.SwapWorkerIdle(ctx, guard, obs, "w", nil, record.Bytes()))
	require.NoError(t, s.WithdrawIdle(ctx, guard, obs))
	gate, err := s.ObserveIdle(ctx, guard)
	require.NoError(t, err)
	w := &registration{name: "w", instance: "new", observation: workerObservation{rejoinedIdle: &workerRejoin{record: record, gate: gate}}}
	p.workers[w.name] = w
	slot := RelayBinding{epoch: 2, draining: true, pairs: map[*registration]relayPairAck{w: {epoch: 2, instance: "new"}}}
	p.relaySet = map[string]RelayBinding{"unreachable": {lost: true}, "paired": slot}
	require.NoError(t, p.finishWorkerWake(ctx, w))
	require.NotNil(t, w.observation.rejoinedIdle, "a drained pair cannot serve the racing call")
	slot.draining = false
	p.relaySet["paired"] = slot
	require.NoError(t, p.finishWorkerWake(ctx, w))
	require.Nil(t, w.observation.rejoinedIdle, "one fresh placeable pair is enough")
}

// When the stop reply is missing, a new incarnation must still remove the
// predecessor's routes. A lost slot may not block enrollment on a usable one.
func TestIdleReplacementJournalsLostRelayCleanup(t *testing.T) {
	ctx := t.Context()
	s := sessionstore.NewMemory()
	_, remote, down := outageRelay(t, s, "", "lost", 1)
	down.Store(true)
	p := NewWithConfig(remote, s, Config{IdleQuietInterval: time.Minute})
	authorizeLongControl(t, p)
	guard := p.restart.guard.Load().lease
	gate, err := s.ObserveIdle(ctx, guard)
	require.NoError(t, err)
	ok, err := s.ProposeIdle(ctx, guard, gate, guard.ExpiresAt)
	require.NoError(t, err)
	require.True(t, ok)
	gate.Proposed = true
	addr := netip.MustParseAddrPort("127.0.0.1:24495")
	record := &mediaworker.IdleWorkerRecord{Target: mediaworker.IdleWorkerTarget{Generation: gate.Generation, Sequence: gate.Sequence, Instance: "old", Name: "w", Address: addr}}
	require.NoError(t, s.SwapWorkerIdle(ctx, guard, gate, "w", nil, record.Bytes()))
	require.NoError(t, s.WithdrawIdle(ctx, guard, gate))
	status := mediaworker.WorkerStatus{Address: addr, Instance: "new", StoreProfile: true, InventoryKnown: true}
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/status" {
			privateapi.Write(rw, status)
			return
		}
		rw.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	p.relaySet = map[string]RelayBinding{"lost": {Relay: remote, instance: "lost", lost: true}}
	w := &registration{name: "w", addr: addr, instance: "old", worker: &RemoteWorker{URL: srv.URL}, observation: workerObservation{idle: record}}
	p.workers[w.name] = w
	hb := HeartbeatRequest{Instance: "new", Address: addr}
	challenge, err := p.wakeHeartbeat(ctx, w, hb)
	require.NoError(t, err)
	require.NotEmpty(t, challenge.Token)
	hb.Token = challenge.Token
	_, err = p.wakeHeartbeat(ctx, w, hb)
	require.NoError(t, err)
	rows, err := s.ControlRecords(ctx, guard)
	require.NoError(t, err)
	removal := routeRemoval{Slot: "lost", RelayInstance: "lost", Owner: sessionstore.OwnerID{Name: "w", Instance: "old"}, Address: addr}
	require.Contains(t, rows, removal.key())
	require.Contains(t, rows, "idle-worker:w", "registration alone cannot clear the idle record")
}

// A control started with idle off still honours a worker stop inherited from a
// control that used idle. A store without idle history keeps local probes.
func TestIdleOffControlKeepsInheritedWorkerFence(t *testing.T) {
	start := func(t *testing.T, s sessionstore.Store, fence func(*Plane)) *Plane {
		t.Helper()
		w, _ := newWakeCreateWorker(t, s)
		p := controlForWakeTest(t, s, w)
		p.SetRelayReady(true)
		fence(p)
		require.NoError(t, p.rebuild(t.Context(), nil))
		return p
	}
	forBudgetRetryStores(t, func(t *testing.T, s sessionstore.Store) {
		ctx := t.Context()
		p := start(t, s, func(*Plane) {})
		require.True(t, p.AdmissionReady())
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		require.True(t, p.admissionReady(canceled), "a deployment without idle history must not read the fence")
		require.NoError(t, p.ReleaseControl(ctx))

		var obs sessionstore.IdleObservation
		var record mediaworker.IdleWorkerRecord
		p = start(t, s, func(next *Plane) {
			guard := next.restart.guard.Load().lease
			var err error
			obs, err = s.(sessionstore.IdleStore).ObserveIdle(ctx, guard)
			require.NoError(t, err)
			ok, err := s.(sessionstore.IdleStore).ProposeIdle(ctx, guard, obs, guard.ExpiresAt)
			require.NoError(t, err)
			require.True(t, ok)
			obs.Proposed = true
			record = mediaworker.IdleWorkerRecord{Target: mediaworker.IdleWorkerTarget{Name: "retired", Instance: "old", Generation: obs.Generation, Sequence: obs.Sequence, Address: netip.MustParseAddrPort("127.0.0.1:24496")}}
			require.NoError(t, s.(sessionstore.WorkerIdleStore).SwapWorkerIdle(ctx, guard, obs, "retired", nil, record.Bytes()))
			require.NoError(t, s.(sessionstore.IdleStore).WithdrawIdle(ctx, guard, obs))
		})
		require.False(t, p.AdmissionReady(), "an inherited worker stop keeps readiness closed with idle off")
		guard := p.restart.guard.Load().lease
		gate, err := s.(sessionstore.IdleStore).ObserveIdle(ctx, guard)
		require.NoError(t, err)
		require.NoError(t, s.(sessionstore.WorkerIdleStore).SwapWorkerIdle(ctx, guard, gate, "retired", record.Bytes(), nil))
		require.True(t, p.AdmissionReady(), "only the fence closed readiness")
	})
}
