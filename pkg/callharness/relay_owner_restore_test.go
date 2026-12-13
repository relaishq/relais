package callharness

import (
	"testing"
	"time"

	"github.com/relaishq/relais/pkg/relay"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

func TestExistingCallResumesAfterOwnerEnrollment(t *testing.T) {
	forAgentStores(t, func(t *testing.T, store sessionstore.Store) {
		ctx := t.Context()
		sys := startBufferFailureSystem(t, store, bufferFailureConfig{workers: 1, persist: true})
		call, err := sys.h.Dial(ctx, CallOptions{Worker: 0})
		require.NoError(t, err)
		lease, err := store.Get(ctx, call.SessionID())
		require.NoError(t, err)
		require.NoError(t, call.SendMedia(ctx, 350*time.Millisecond))
		require.Eventually(t, func() bool { return sys.r.Stats().RouteWrites > 0 }, time.Second, time.Millisecond)
		public, leg := sys.r.PublicAddr(), sys.r.WorkerAddr()
		require.NoError(t, sys.r.Close())
		r, err := relay.New(relay.Config{PublicAddr: public.String(), WorkerAddr: leg.String(), Owners: store, Routes: store.(sessionstore.Routes)})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, r.Close()) })
		sys.switcher.set(r.PrivateHandler())
		require.Zero(t, r.Stats().RoutesRestored)
		require.Zero(t, r.Stats().Workers)

		enrolled := time.Now()
		w := sys.workers[0]
		require.NoError(t, r.RegisterOwner(w.OwnerID(), w.LocalAddr()))
		require.Eventually(t, func() bool { return r.Stats().RoutesRestored == 1 }, time.Second, time.Millisecond)
		require.NoError(t, call.SendMedia(ctx, 350*time.Millisecond))
		now, err := store.Get(ctx, call.SessionID())
		require.NoError(t, err)
		require.Equal(t, lease.Worker, now.Worker)
		require.Equal(t, lease.Epoch, now.Epoch)
		workerFailures, err := w.SessionDecryptFailures(call.SessionID())
		require.NoError(t, err)
		require.Zero(t, workerFailures)
		report, err := call.Hangup(ctx)
		require.NoError(t, err)
		audio := report.Track("audio")
		require.NotNil(t, audio)
		require.True(t, report.StartedAt.Add(audio.FirstArrival).Before(enrolled))
		require.Greater(t, audio.LastArrival, enrolled.Sub(report.StartedAt)+150*time.Millisecond, "sustained echo after enrollment")
		require.True(t, report.ConnectedThroughout())
		require.Zero(t, report.DecryptionFailures.Total())
		require.Zero(t, report.ICERestarts)
		require.Zero(t, report.Renegotiations)
	})
}
