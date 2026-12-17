//go:build turnspike

package callharness

import (
	"context"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/workerauth"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/relay"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

type spikeEndpoint struct {
	h    http.Handler
	life context.Context
}

func TestTURNSpikeS0dControlCrash(t *testing.T) {
	for _, cut := range []string{"pending", "switched", "release-ack", "after-A", "stock-pending", "stock-switched", "stock-after-A"} {
		t.Run(cut, func(t *testing.T) { spikeControlCrash(t, cut) })
	}
}
func spikeControlCrash(t *testing.T, cut string) {
	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	defer cancel()
	stock := strings.HasPrefix(cut, "stock-")
	phase := strings.TrimPrefix(cut, "stock-")
	switched := phase == "switched"
	store, s, w, first, target, r1api, slot := spikeChangeFixture(t, ctx, true)
	var endpoint atomic.Pointer[spikeEndpoint]
	old, detach := context.WithCancel(ctx)
	defer detach()
	endpoint.Store(&spikeEndpoint{first.Handler(), old})
	var answered atomic.Bool
	// Stop this in-process operator goroutine at the durable read without
	// running its ordinary error/abort/rollback branch. The media worker lives.
	require.NoError(t, first.SpikeStartControl(old, func(a sessionstore.RelayAssignment, r sessionstore.RelayConfirmation) {
		if !answered.Load() || r.Attempt == nil || r.Attempt.Generation != 1 {
			return
		}
		if phase == "pending" && a.Pending == "r1" || switched && a.Slot == "r1" && r.Attempt.Phase == sessionstore.RelayPhaseSwitched {
			runtime.Goexit()
		}
	}))

	if stock {
		first.SpikeDisableCarrierJournal()
	}
	require.NoError(t, first.SpikeRebuild(ctx))
	h := spikeCaller(t, s, http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		dest := endpoint.Load()
		if dest == nil {
			http.Error(rw, "rebuilding", 503)
			return
		}
		child, stop := context.WithCancel(r.Context())
		defer stop()
		unlink := context.AfterFunc(dest.life, stop)
		defer unlink()
		if switched && strings.HasSuffix(r.URL.Path, "/media-progress") {
			// Omit generation-one A, including after the process cut.
			_, a, e := store.RelayOwner(ctx, strings.Split(r.URL.Path, "/")[2])
			if e == nil && a.Generation == 1 {
				rw.WriteHeader(409)
				return
			}
		}
		dest.h.ServeHTTP(rw, r.WithContext(child))
		if strings.HasSuffix(r.URL.Path, "/ice-restart") && r.URL.Query().Get("generation") == "1" {
			answered.Store(true)
		}
	}))
	call, e := h.Dial(ctx, CallOptions{Video: true, RelayChange: true, MediaProgress: true})
	require.NoError(t, e)
	media, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- call.SendMedia(media, 32*time.Second) }()
	defer func() { stop(); <-done }()
	require.Eventually(t, func() bool { r := call.rec.report(); return r.Track("audio") != nil && r.Track("video") != nil }, 2*time.Second, 15*time.Millisecond)
	id := call.SessionID()
	r1 := newHarnessRelay(t, store, "r1")
	target.Store(r1)
	public := r1.PublicAddr()
	var dropped atomic.Uint64
	if phase == "pending" {
		public = spikeFaultAddr(t, r1, "drop-checks", &dropped)
	}
	l, e := store.GetRelay(ctx, "r1")
	require.NoError(t, e)
	enroll := &spikeR1Registry{RemoteRelay: r1api, public: public, donor: w, r: r1, epoch: l.Epoch}
	r1reg := controlplane.RelayWorkerRegistry{Slot: "r1"}
	require.NoError(t, r1reg.Sync(ctx, first, enroll))
	key, e := w.SpikeCarrierID(id)
	require.NoError(t, e)
	if !stock {
		require.NoError(t, first.SpikeSaveCarrier(ctx, controlplane.SpikeCarrierRecord{Key: key, Release: "held"}))
	}
	quit := make(chan struct{})
	var opErr error
	go func() { defer close(quit); opErr = first.ChangeRelay(ctx, id, "r1") }()
	select {
	case <-quit:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	require.NoError(t, opErr)
	before, rec, e := store.RelayConfirmation(ctx, id)
	require.NoError(t, e)
	require.Equal(t, slot, rec.Attempt.From)
	row, e := first.SpikeReadCarrier(ctx, id)
	if stock {
		require.ErrorIs(t, e, sessionstore.ErrNotFound)
	} else {
		require.NoError(t, e)
		require.EqualValues(t, 1, row.Generation)
		require.True(t, row.Outer.Equal(rec.Attempt.PlannedDeadline))
		require.InDelta(t, 2., row.Outer.Sub(row.PreSwitch).Seconds(), 0.15)
	}
	switch phase {
	case "pending":
		require.Equal(t, slot, before.Slot)
		require.Equal(t, "r1", before.Pending)
	case "switched":
		require.Equal(t, "r1", before.Slot)
		require.False(t, rec.Confirmed(before))
		require.False(t, rec.Attempt.StoreBound.IsZero())
	case "after-A":
		require.True(t, rec.Confirmed(before))
	case "release-ack":
		require.True(t, rec.Confirmed(before))
		row, e = first.SpikeRecoverCarrier(ctx, id, w)
		require.NoError(t, e)
		require.Equal(t, "release-pending", row.Release)
		time.Sleep(time.Until(row.ReleaseAfter))
		require.NoError(t, w.SpikeReleaseCarrier(ctx, key, 1, s.release))
		require.Eventually(t, func() bool { return s.server.AllocationCount() == 0 }, time.Second, 5*time.Millisecond)
	}
	first.BeginShutdown()
	endpoint.Store(nil)
	detach()
	crashed := time.Now() // no ReleaseControl on the lost predecessor
	fresh := controlplane.New(r1api, store)
	require.NoError(t, fresh.SpikeStartControl(ctx, nil))
	t.Logf("new control acquired after %s", time.Since(crashed))
	if stock {
		fresh.SpikeDisableCarrierJournal()
	}
	got, e := fresh.SpikeReadCarrier(ctx, id)
	if stock {
		require.ErrorIs(t, e, sessionstore.ErrNotFound)
	} else {
		require.NoError(t, e)
		require.Equal(t, row, got)
		got, e = fresh.SpikeRecoverCarrier(ctx, id, w)
		require.NoError(t, e)
		require.Error(t, first.SpikeSaveCarrier(ctx, row))
		owner, e := store.Get(ctx, id)
		require.NoError(t, e)
		observed, e := w.SpikeCarrierID(id)
		require.NoError(t, e)
		require.Equal(t, got.Key, observed)
		require.Equal(t, got.Key.OwnerEpoch, owner.Epoch)
		require.Equal(t, got.Key.Worker, owner.Worker)
	}
	credential := workerauth.New()
	fresh.ConfigureWorkerRegistration(credential, false)
	workerAPI := httptest.NewServer(credential.StatusHandler("0", w.PrivateHandler()))
	defer workerAPI.Close()
	remote := fresh.HTTPWorker("0", workerAPI.URL, workerAPI.Client())
	status, e := remote.Status(ctx)
	require.NoError(t, e)
	if !stock {
		require.Equal(t, got.Key.Instance, status.Instance)
	}
	require.NoError(t, fresh.Register("0", status.Address, remote))
	// Recover the per-call bridge from its journal + worker inventory. The
	// pre-existing fixture still needs a synthetic process lease for this slot.
	k := got.Key
	cold := spikeColdSlot{relay.RelayStatus{Instance: k.Slot.ID, Private: k.Slot.Leg, Public: k.Slot.Public, Continuity: &relay.ContinuityStatus{Epoch: k.SlotEpoch}}}
	bindings := []controlplane.RelayBinding{{Slot: mediaworker.RelaySlot{ID: "r1"}, Relay: r1api}}
	if got.Release == "held" {
		bindings = append(bindings, controlplane.RelayBinding{Slot: mediaworker.RelaySlot{ID: k.Slot.ID}, Relay: cold})
	}
	require.NoError(t, fresh.ConfigureRelaySet(ctx, bindings))
	endpoint.Store(&spikeEndpoint{fresh.Handler(), ctx})
	require.NoError(t, fresh.SpikeRebuild(ctx, controlplane.FixedWorker{Name: "0", URL: workerAPI.URL}))

	if got.Release == "held" {
		reg := controlplane.RelayWorkerRegistry{Slot: k.Slot.ID}
		require.NoError(t, reg.Sync(ctx, fresh, cold))
	}
	freshR1 := controlplane.RelayWorkerRegistry{Slot: "r1"}
	require.NoError(t, freshR1.Sync(ctx, fresh, enroll))
	if stock && phase == "after-A" {
		spikeTrackProgress(t, call)
		a, r, err := store.RelayConfirmation(ctx, id)
		require.NoError(t, err)
		require.Equal(t, "r1", a.Slot)
		require.True(t, r.Confirmed(a))
		require.Equal(t, 1, s.server.AllocationCount())
		t.Logf("stock recovered R1 g%d A=%v; missing carrier record and release status; TURN allocation still 1 after rebuild", a.Generation, r.Attempt.Decoded)
		return
	}
	if stock && phase == "pending" {
		// Let the normal recovery episode run. Report the authoritative row
		// even if the original call ends and the store retires its lease.
		require.Eventually(t, func() bool { return w.SessionCount() == 0 }, 21*time.Second, 25*time.Millisecond)
		a, r, err := store.RelayConfirmation(ctx, id)
		t.Logf("stock recovered TURN/g0 pending R1 and durable From; terminal after %s, ending assignment=%+v attempt=%+v readErr=%v, allocation=%d", time.Since(crashed), a, r.Attempt, err, s.server.AllocationCount())
		require.Equal(t, 1, s.server.AllocationCount())
		return
	}
	if stock {
		require.Eventually(t, func() bool {
			a, r, e := store.RelayConfirmation(ctx, id)
			return e == nil && a.Slot == "r1" && a.Generation == 1 && r.Attempt.Phase == sessionstore.RelayPhaseExpired
		}, 5*time.Second, 10*time.Millisecond)
		// Leave recovery running through its terminal decision.
		require.Eventually(t, func() bool { return w.SessionCount() == 0 }, 18*time.Second, 25*time.Millisecond)
		t.Logf("stock successor recovered From, R1 g1 and the saved A deadline; no per-call carrier enrollment, terminal session after %s, fixture allocation still %d", time.Since(crashed), s.server.AllocationCount())
		return
	}
	switch got.Release {
	case "held":
		require.Eventually(t, func() bool {
			a, r, e := store.RelayConfirmation(ctx, id)
			return e == nil && a.Generation == 2 && a.Slot == slot && r.Confirmed(a)
		}, 13*time.Second, 10*time.Millisecond)
		require.Equal(t, 1, s.server.AllocationCount())
		require.EqualValues(t, 1, s.created.Load())
		require.Zero(t, s.deleted.Load())
		stale := w.SpikeReleaseCarrier(ctx, key, 1, s.release)
		require.ErrorIs(t, stale, sessionstore.ErrRelayConflict)
		require.Equal(t, 1, s.server.AllocationCount())
		spikePair(t, call, k.Slot.Public, "relay")
		staleAck := row
		staleAck.Release = "released"
		require.ErrorIs(t, fresh.SpikeSaveCarrier(ctx, staleAck, row), sessionstore.ErrRelayConflict)
		latest, e := fresh.SpikeReadCarrier(ctx, id)
		require.NoError(t, e)
		require.EqualValues(t, 2, latest.Generation)
	case "release-pending":
		time.Sleep(time.Until(got.ReleaseAfter))
		require.NoError(t, w.SpikeReleaseCarrier(ctx, k, got.Generation, s.release))
		previous := got
		got.Release = "released"
		require.NoError(t, fresh.SpikeSaveCarrier(ctx, got, previous))
		ack, e := fresh.SpikeReadCarrier(ctx, id)
		require.NoError(t, e)
		require.Equal(t, "released", ack.Release)
		require.Eventually(t, func() bool { return s.deleted.Load() == 1 && s.server.AllocationCount() == 0 }, time.Second, 5*time.Millisecond)
		spikePair(t, call, public, "host")
	}
	spikeTrackProgress(t, call)
	at, proof, e := store.RelayConfirmation(ctx, id)
	require.NoError(t, e)
	require.ElementsMatch(t, []string{"0", "1"}, proof.Attempt.Decoded)
	t.Logf("crash %s prior=%s/g%d pending=%q A=%t durable From=%s final=%s/g%d A=%v allocation=%d created/deleted=%d/%d", cut, before.Slot, before.Generation, before.Pending, rec.Confirmed(before), rec.Attempt.From, at.Slot, at.Generation, proof.Attempt.Decoded, s.server.AllocationCount(), s.created.Load(), s.deleted.Load())
	stop()
	_, e = call.Hangup(ctx)
	require.NoError(t, e)
}
