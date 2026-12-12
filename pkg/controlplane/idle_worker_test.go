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

func (*idleTestRelay) removeInstance(context.Context, netip.AddrPort, string) error { return nil }

func TestIdleWorkerLostReceiptKeepsPlacementFenced(t *testing.T) {
	forBudgetRetryStores(t, func(t *testing.T, s sessionstore.Store) {
		ctx := t.Context()
		addr := netip.MustParseAddrPort("127.0.0.1:24494")
		var mismatch atomic.Bool
		var lost atomic.Bool
		lost.Store(true)
		worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/status" {
				privateapi.Write(w, mediaworker.WorkerStatus{StoreProfile: true, Instance: "old", Address: addr, InventoryKnown: true})
				return
			}
			var c mediaworker.IdleWorkerCommand
			require.NoError(t, json.NewDecoder(r.Body).Decode(&c))
			if lost.Load() || c.Close {
				http.Error(w, "receipt lost", http.StatusServiceUnavailable)
				return
			}
			if mismatch.Load() {
				c.Target.DeathCycle++
			}
			privateapi.Write(w, c.Target)
		}))
		t.Cleanup(worker.Close)
		p := NewWithConfig(&idleTestRelay{}, s, Config{IdleQuietInterval: time.Minute})
		authorizeLongControl(t, p)
		_, err := p.EnableStoreProfile(ctx)
		require.NoError(t, err)
		p.SetRelayReady(true)
		require.NoError(t, p.register("w", addr, &RemoteWorker{URL: worker.URL}, "old", true))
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
		lost.Store(false)
		mismatch.Store(true)
		require.Error(t, p.checkIdle(ctx, nil, &quiet))
		require.False(t, read().Confirmed)
		mismatch.Store(false)
		require.NoError(t, p.checkIdle(ctx, nil, &quiet), "a lost close acknowledgement cannot undo the durable receipt")
		require.True(t, read().Confirmed)
		require.False(t, p.workers["w"].observation.dead)
	})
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
		require.NoError(t, p.register("w", addr, p.HTTPWorker("w", worker.URL, nil), "old", true))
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
		require.NoError(t, registry.Sync(ctx, p, r))
		require.Equal(t, 2, r.enrolled, "same address still needs a fresh relay acknowledgement")
		require.True(t, p.workers["w"].observation.knowledge().eligible)
		_, err = p.remoteHeartbeat(ctx, "w", HeartbeatRequest{Address: addr, Instance: "old", Token: challenge.Token})
		require.Error(t, err)
		require.True(t, p.workers["w"].observation.knowledge().eligible)
	})
}

type idleEnrollmentRelay struct {
	idleTestRelay
	enrolled int
}

func (r *idleEnrollmentRelay) AddWorker(context.Context, netip.AddrPort) error {
	r.enrolled++
	return nil
}

// Model the state a later deployment stop can leave behind. Creating the new
// generation is outside worker retirement. Its acknowledgements are not.
func TestIdleWorkerWakeRequiresCurrentGeneration(t *testing.T) {
	forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
		ctx := t.Context()
		addr := netip.MustParseAddrPort("127.0.0.1:24496")
		p := NewWithConfig(&idleTestRelay{}, store, Config{IdleQuietInterval: time.Minute})
		p.ConfigureWorkerRegistration(fixtureCredential, false)
		authorizeLongControl(t, p)
		_, err := p.EnableStoreProfile(ctx)
		require.NoError(t, err)
		guard := p.restart.guard.Load().lease
		gate, err := store.(sessionstore.IdleStore).ObserveIdle(ctx, guard)
		require.NoError(t, err)
		retired := mediaworker.IdleWorkerRecord{Confirmed: true, Target: mediaworker.IdleWorkerTarget{
			Name: "w", Instance: "old", Address: addr, Generation: "previous", Sequence: 1,
		}}
		require.NotEqual(t, retired.Target.Generation, gate.Generation)
		require.NoError(t, p.putControlRecord(ctx, guard, "idle-worker:w", retired))
		srv := fixtureServer("w", http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
			privateapi.Write(rw, mediaworker.WorkerStatus{StoreProfile: true, Instance: "current", Address: addr, InventoryKnown: true})
		}))
		t.Cleanup(srv.Close)
		require.NoError(t, p.register("w", addr, p.HTTPWorker("w", srv.URL, nil), "old", true))
		w := p.workers["w"]
		w.wakeChallenge = workerWakeChallenge{generation: "previous", instance: "current", address: addr, token: "previous-token"}
		hb := HeartbeatRequest{Instance: "current", Address: addr, Token: "previous-token"}
		fresh, err := p.remoteHeartbeat(ctx, "w", hb)
		require.NoError(t, err)
		require.NotEmpty(t, fresh.Token)
		require.NotEqual(t, hb.Token, fresh.Token)
		require.False(t, w.observation.knowledge().eligible)
		hb.Token = fresh.Token
		_, err = p.remoteHeartbeat(ctx, "w", hb)
		require.NoError(t, err)
		require.Nil(t, p.workers["w"].observation.idle)
		require.True(t, p.workers["w"].observation.relayPending)
	})
}
