package mediaworker

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

func TestWorkerRetiresOnlyForCurrentProposalAndInstance(t *testing.T) {
	ctx := t.Context()
	store := sessionstore.NewMemory()
	guard, err := store.ClaimControl(ctx, "control", 20*time.Second)
	require.NoError(t, err)
	var resourcesClosed atomic.Bool
	w, err := New(Config{Name: "worker", CloseIdleResources: func() error { resourcesClosed.Store(true); return nil }, HeartbeatInterval: 5 * time.Millisecond, StoreProfile: true, Relay: &RelayConfig{Addr: netip.MustParseAddrPort("127.0.0.1:24503"), PublicAddr: netip.MustParseAddrPort("127.0.0.1:24503"), Owners: store}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, w.Close()) })
	var beats idleHeartbeats
	w.StartHeartbeats(&beats)
	handler := w.PrivateHandler()
	s := httptest.NewServer(handler)
	t.Cleanup(s.Close)
	obs, err := store.ObserveIdle(ctx, guard)
	require.NoError(t, err)
	stop := IdleWorkerTarget{Name: "w", Generation: obs.Generation, Sequence: obs.Sequence, Instance: w.instance, Address: w.LocalAddr()}
	send := func(target IdleWorkerTarget, finish bool) error {
		var got IdleWorkerTarget
		err := privateapi.Do(context.Background(), s.Client(), s.URL, http.MethodPost, "/idle-retirement", IdleWorkerCommand{Target: target, Authority: guard, Close: finish}, &got, nil)
		if err == nil {
			require.Equal(t, target, got)
		}
		return err
	}
	require.Error(t, send(stop, false))
	ok, err := store.ProposeIdle(ctx, guard, obs, obs.StoreTime.Add(20*time.Second))
	require.NoError(t, err)
	require.True(t, ok)
	wrong := stop
	wrong.Instance = "successor"
	require.Error(t, send(wrong, false))
	wrong = stop
	wrong.Sequence++
	require.Error(t, send(wrong, false))
	obs.Proposed = true
	require.NoError(t, store.SwapWorkerIdle(ctx, guard, obs, "w", nil, IdleWorkerRecord{Target: stop}.Bytes()))
	require.Error(t, send(stop, true))
	// Even a current proposal cannot retire a process with an installed session.
	id, _, err := w.admitSession(ctx, testOffer(testOfferAttrs{}), "", nil)
	require.NoError(t, err)
	require.Error(t, send(stop, false))
	require.Equal(t, 1, w.SessionCount())
	require.NoError(t, w.EndSession(id))

	// The server has entered a mutating command but has not finished reading it.
	delayed := &idleDelayedBody{entered: make(chan struct{}), release: make(chan struct{})}
	unblock := sync.OnceFunc(func() { close(delayed.release) })
	defer unblock()
	command := make(chan int, 1)
	go func() {
		rw := httptest.NewRecorder()
		handler.ServeHTTP(rw, httptest.NewRequest(http.MethodPost, "/resume", delayed))
		command <- rw.Code
	}()
	<-delayed.entered
	stopped := make(chan error, 1)
	go func() { stopped <- send(stop, false) }()
	select {
	case <-stopped:
		t.Fatal("receipt preceded command settlement")
	case <-time.After(30 * time.Millisecond):
	}
	unblock()
	require.Equal(t, http.StatusBadRequest, <-command)
	require.NoError(t, <-stopped)
	require.True(t, resourcesClosed.Load())
	last := beats.Load()
	require.Positive(t, last)
	require.Never(t, func() bool { return beats.Load() != last }, 30*time.Millisecond, time.Millisecond)
	require.NoError(t, send(stop, false), "retry can collect the original receipt")
	select {
	case <-w.IdleExit():
		t.Fatal("link closed before control collected receipt")
	default:
	}
	require.Error(t, send(wrong, true))
	require.NoError(t, send(stop, true))
	select {
	case <-w.IdleExit():
	default:
		t.Fatal("matching acknowledgement did not close the worker")
	}
}

type idleHeartbeats struct{ atomic.Int32 }

func (b *idleHeartbeats) Heartbeat(netip.AddrPort) error { b.Add(1); return nil }

type idleDelayedBody struct{ entered, release chan struct{} }

func (b *idleDelayedBody) Read([]byte) (int, error) { close(b.entered); <-b.release; return 0, io.EOF }
