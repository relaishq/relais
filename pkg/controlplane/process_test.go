package controlplane

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

func TestExplicitRemoteRejoin(t *testing.T) {
	p, a, _, _ := setup(t)
	expireObservedWorker(t, p.workers["a"])
	p.workers["a"].observation.recoveryFinished(true)
	p.ConfigureWorkerRegistration(fixtureCredential, false)
	server := httptest.NewServer(p.ProcessHandler())
	defer server.Close()
	beat := func(token string) (HeartbeatReply, error) {
		var reply HeartbeatReply
		err := privateapi.Do(context.Background(), p.credential.WorkerClient(server.Client(), "a"), server.URL, http.MethodPost, "/private/workers/a/heartbeat", HeartbeatRequest{Address: a.addr, Token: token}, &reply, nil)
		return reply, err
	}
	challenge, err := beat("")
	require.NoError(t, err)
	require.NotEmpty(t, challenge.Token)
	again, err := beat("")
	require.NoError(t, err)
	require.Equal(t, challenge, again, "ordinary heartbeat must not rejoin")
	wrong, err := beat("wrong")
	require.NoError(t, err)
	require.Equal(t, challenge, wrong)
	p.mu.Lock()
	dead := p.workers["a"].observation.knowledge().dead
	p.mu.Unlock()
	require.True(t, dead)
	ack, err := beat(challenge.Token)
	require.NoError(t, err)
	require.Empty(t, ack.Token)
	// Lost ACK responses are safe: the exact token is accepted idempotently.
	ack, err = beat(challenge.Token)
	require.NoError(t, err)
	require.Empty(t, ack.Token)
	_, err = beat("wrong")
	require.Error(t, err)
	p.mu.Lock()
	w := p.workers["a"]
	require.False(t, w.observation.knowledge().dead)
	expireObservedWorker(t, w)
	w.observation.recoveryFinished(true)
	p.mu.Unlock()
	next, err := beat(challenge.Token)
	require.NoError(t, err)
	require.NotEqual(t, challenge.Token, next.Token)
	remote := &RemoteHeartbeats{Credential: p.credential, URL: server.URL, Name: "a"}
	require.ErrorIs(t, remote.Heartbeat(a.addr), mediaworker.ErrRejoinRequired)
	// Worker.StartHeartbeats calls this second round only after fencing/dropping.
	require.NoError(t, remote.Heartbeat(a.addr))
	require.NoError(t, remote.Heartbeat(a.addr))
	require.Error(t, remote.Heartbeat(netip.MustParseAddrPort("127.0.0.1:99")))
	p.mu.Lock()
	w.observation.detect(time.Now().Add(time.Hour), time.Minute)
	p.mu.Unlock()
	_, err = beat("")
	require.Error(t, err, "incomplete recovery cannot issue a challenge")
}

type gatedListStore struct {
	sessionstore.Store
	started chan struct{}
	release chan struct{}
	worker  sessionstore.OwnerID
}

func (s *gatedListStore) ListByWorker(ctx context.Context, addr sessionstore.OwnerID) ([]sessionstore.Lease, error) {
	if addr == s.worker {
		s.started <- struct{}{}
		select {
		case <-s.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return s.Store.ListByWorker(ctx, addr)
}
func TestSlowListingDoesNotBlockHeartbeatAndRechecksPlacement(t *testing.T) {
	for _, operation := range []string{"pick", "drain", "replace"} {
		t.Run(operation, func(t *testing.T) {
			p, a, b, _ := setup(t)
			store := &gatedListStore{Store: p.store, started: make(chan struct{}, 1), release: make(chan struct{}), worker: b.OwnerID()}
			p.store = store
			done := make(chan error, 1)
			switch operation {
			case "pick":
				go func() { _, err := p.pick(context.Background(), "b", netip.AddrPort{}); done <- err }()
			case "drain":
				go func() { _, err := p.Drain(context.Background(), "b"); done <- err }()
			case "replace":
				expireObservedWorker(t, p.workers["b"])
				p.workers["b"].observation.recoveryFinished(true)
				go func() { done <- p.Replace("b", netip.MustParseAddrPort("127.0.0.1:99"), b) }()
			}
			select {
			case <-store.started:
			case <-time.After(time.Second):
				t.Fatal("listing never started")
			}
			// If mu spans Redis I/O, this heartbeat blocks until the release below.
			heartbeat := make(chan error, 1)
			go func() { heartbeat <- p.Heartbeat(a.addr) }()
			select {
			case err := <-heartbeat:
				require.NoError(t, err)
			case <-time.After(200 * time.Millisecond):
				close(store.release)
				t.Fatal("store listing blocked heartbeat")
			}
			p.mu.Lock()
			if operation == "pick" {
				p.workers["b"].observation.markDraining()
			}
			if operation == "replace" {
				rejoinObservedWorker(t, p.workers["b"])
			}
			p.mu.Unlock()
			close(store.release)
			err := <-done
			switch operation {
			case "pick":
				require.ErrorIs(t, err, ErrNoTarget)
				require.Zero(t, b.next)
			case "drain":
				require.NoError(t, err)
			case "replace":
				require.ErrorContains(t, err, "raced")
			}
		})
	}
}

// Process recycling must retain Replace's death, recovery and lease guards.
func TestProcessReplacementAfterDrainRequiresSettledDeadWorker(t *testing.T) {
	p, a, _, _ := setup(t)
	p.ConfigureWorkerRegistration(fixtureCredential, false)
	server := httptest.NewServer(p.ProcessHandler())
	defer server.Close()
	replace := func() error {
		return privateapi.Do(context.Background(), server.Client(), server.URL, http.MethodPost, "/private/workers/a/replace", nil, nil, nil)
	}
	require.Error(t, replace(), "a live registration cannot be reset")
	p.mu.Lock()
	p.workers["a"].observation.markDraining()
	expireObservedWorker(t, p.workers["a"])
	p.workers["a"].observation.detect(time.Now().Add(time.Hour), time.Minute)
	p.mu.Unlock()
	require.Error(t, replace(), "recovery must settle before clearing drain")
	p.mu.Lock()
	p.workers["a"].observation.recoveryFinished(true)
	p.mu.Unlock()
	lease, err := p.store.Claim(context.Background(), "replacement-guard", a.OwnerID(), time.Second)
	require.NoError(t, err)
	require.Error(t, replace(), "old leases prevent replacement")
	require.NoError(t, p.store.Release(context.Background(), lease))
	require.NoError(t, replace())
	p.mu.Lock()
	require.False(t, p.workers["a"].observation.knowledge().draining)
	require.True(t, p.workers["a"].observation.knowledge().dead, "reset must not bypass the rejoin fence")
	require.Equal(t, a.addr, p.workers["a"].addr)
	p.mu.Unlock()
	var challenge HeartbeatReply
	require.NoError(t, privateapi.Do(context.Background(), p.credential.WorkerClient(server.Client(), "a"), server.URL, http.MethodPost, "/private/workers/a/heartbeat", HeartbeatRequest{Address: a.addr}, &challenge, nil))
	require.NotEmpty(t, challenge.Token, "a paused old process needs the rejoin token")
	p.mu.Lock()
	require.True(t, p.workers["a"].observation.knowledge().dead)
	p.mu.Unlock()
	require.NoError(t, privateapi.Do(context.Background(), p.credential.WorkerClient(server.Client(), "a"), server.URL, http.MethodPost, "/private/workers/a/heartbeat", HeartbeatRequest{Address: a.addr, Token: challenge.Token}, nil, nil))
	require.Error(t, replace(), "rejoined live registration cannot be reset")
}
