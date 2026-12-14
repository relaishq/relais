package controlplane

import (
	"context"
	"crypto/rand"
	"net/netip"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/workerauth"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"

	"github.com/stretchr/testify/require"
)

func TestReturningWorkerAtSameAddressReceivesNewCallsAfterTakeover(t *testing.T) {
	ctx := context.Background()
	r := newAdmissionRig(t, nil)
	r.p.SetRelay(&fakeRelay{})
	source := &fakeWorker{name: "a", instance: "dial-out:before-crash", store: r.p.store, addr: r.addr, running: map[string]bool{}}
	stream, err := r.open(t, "before-crash", 1, 0, r.addr)
	require.NoError(t, err)
	peer := stream.run(unitWorkerHandler(source))
	t.Cleanup(peer.Close)
	target := &takeoverWorker{fakeWorker: &fakeWorker{name: "b", store: r.p.store, addr: netip.MustParseAddrPort("127.0.0.1:17002"), running: map[string]bool{}}}
	require.NoError(t, r.p.Register("b", target.addr, target))
	// The ready frame confirms the address before control publishes the command link.
	require.NoError(t, r.p.waitWorkerLink(ctx, r.addr))
	id, _, err := r.p.Create(ctx, "offer", "a")
	require.NoError(t, err)
	lease, err := r.p.store.Get(ctx, id)
	require.NoError(t, err)
	require.NoError(t, r.p.store.PutState(ctx, lease, takeoverSnapshot(t, id, 0)))
	peer.Close()
	r.p.mu.Lock()
	old := r.p.workers["a"]
	o := &old.observation
	deadline := o.lastHeartbeat.Add(r.p.config.DeadAfter)
	require.False(t, o.detect(deadline.Add(-time.Nanosecond), r.p.config.DeadAfter).recover)
	first := o.detect(deadline, r.p.config.DeadAfter)
	require.True(t, first.newDeath && first.recover)
	require.False(t, o.detect(deadline, r.p.config.DeadAfter).recover, "a recovery already owns this cycle")
	o.recoveryFinished(false)
	retry := o.detect(deadline.Add(r.p.config.CheckInterval), r.p.config.DeadAfter)
	require.True(t, retry.recover)
	require.False(t, retry.newDeath)
	require.EqualValues(t, 1, o.deathCycle)
	r.p.mu.Unlock()
	// A replacement can arrive while the detector retries. Its refused hello
	// must leave the predecessor's lease and the replacement's sequence intact.
	_, err = r.open(t, "after-crash", 1, 0, r.addr)
	require.Error(t, err)
	pending, err := r.p.store.Get(ctx, id)
	require.NoError(t, err)
	require.Equal(t, lease, pending)
	require.True(t, r.p.recoverWorker(ctx, old, time.Now()))
	r.p.mu.Lock()
	old.observation.recoveryFinished(true)
	r.p.mu.Unlock()
	require.True(t, target.runs(id), "takeover completes before the worker returns")
	leases, err := r.p.store.ListByWorker(ctx, source.OwnerID())
	require.NoError(t, err)
	require.Empty(t, leases)

	// A fresh instance's hello must invoke Replace even at the same address.
	// No operator replace request or manual heartbeat acknowledgement is sent.
	returning := &fakeWorker{name: "a", instance: "dial-out:after-crash", store: r.p.store, addr: r.addr, next: 100, running: map[string]bool{}}
	stream, err = r.open(t, "after-crash", 1, 0, r.addr)
	require.NoError(t, err)
	peer = stream.run(unitWorkerHandler(returning))
	t.Cleanup(peer.Close)
	r.p.mu.Lock()
	replacement := r.p.workers["a"]
	r.p.mu.Unlock()
	require.NotSame(t, old, replacement)
	require.Equal(t, r.addr, replacement.addr)
	require.NoError(t, r.p.waitWorkerLink(ctx, replacement.addr))
	newID, _, err := r.p.Create(ctx, "new offer", "a")
	require.NoError(t, err)
	require.True(t, returning.runs(newID))
	lease, err = r.p.store.Get(ctx, newID)
	require.NoError(t, err)
	require.Equal(t, returning.OwnerID(), lease.Worker)
	oldLease, err := r.p.store.Get(ctx, id)
	require.NoError(t, err)
	require.Equal(t, target.OwnerID(), oldLease.Worker)
	status, err := r.p.Status(ctx)
	require.NoError(t, err)
	require.Len(t, status.Takeovers, 1)
	require.False(t, status.Takeovers[0].Lost)
	require.Zero(t, status.LostCount)
}

func TestDynamicWorkerRecoveryWaitsForReservations(t *testing.T) {
	ctx := t.Context()
	p := New(&fakeRelay{}, sessionstore.NewMemory())
	t.Setenv("RELAIS_WORKER_CREDENTIAL", rand.Text())
	credential, err := workerauth.Load()
	require.NoError(t, err)
	p.ConfigureWorkerRegistration(credential, true)
	authorizeLongControl(t, p)
	addr := netip.MustParseAddrPort("127.0.0.1:24156")
	require.NoError(t, p.RegisterObservedWorker("dynamic", p.HTTPWorker("dynamic", "http://127.0.0.1:24157", nil), mediaworker.WorkerStatus{Address: addr, Instance: "dynamic-instance"}))
	w := p.workers["dynamic"]
	w.reserved++
	when := w.observation.lastHeartbeat.Add(p.config.DeadAfter)
	require.True(t, w.observation.detect(when, p.config.DeadAfter).newDeath)
	require.False(t, p.recoverWorker(ctx, w, when))
	w.observation.recoveryFinished(false)
	record, err := p.linkRecord(ctx, w.name)
	require.NoError(t, err)
	require.True(t, record.Dynamic)
	require.False(t, w.observation.knowledge().eligible)
	w.reserved--
	require.True(t, w.observation.detect(when, p.config.DeadAfter).recover)
	require.True(t, p.recoverWorker(ctx, w, when))
	require.EqualValues(t, 1, w.observation.deathCycle)
}
