package controlplane

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/clusterprocess"
	"github.com/relaishq/relais/internal/redistestenv"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/relaishq/relais/pkg/storage"
	"github.com/stretchr/testify/require"
)

const publicCrashExit = 23

// Terminate only the test process, after two different worker commands have
// succeeded and before either receipt reaches capability persistence.
type crashAfterWorkerReplies struct {
	*RemoteWorker
	completed atomic.Int32
}

func (w *crashAfterWorkerReplies) CreateKeyed(ctx context.Context, req mediaworker.CreateRequest) (mediaworker.CreateReply, error) {
	reply, err := w.RemoteWorker.CreateKeyed(ctx, req)
	if err != nil {
		return reply, err
	}
	if w.completed.Add(1) == 2 {
		os.Exit(publicCrashExit)
	}
	<-ctx.Done()
	return mediaworker.CreateReply{}, ctx.Err()
}

func TestPublicCreateCrashChild(t *testing.T) {
	workerURL := os.Getenv("RELAIS_TEST_CREATE_CRASH_WORKER")
	if workerURL == "" {
		t.Skip("invoked by TestPublicCreateCrashThroughSignal")
	}
	store, err := sessionstore.NewRedis(t.Context(), storage.RedisConfig{Addr: redistestenv.Address(t), Prefix: os.Getenv("RELAIS_TEST_CREATE_PREFIX")}, make([]byte, 32))
	require.NoError(t, err)
	w := &crashAfterWorkerReplies{RemoteWorker: &RemoteWorker{URL: workerURL}}
	status, err := w.Status(t.Context())
	require.NoError(t, err)
	p := New(&fakeRelay{}, store)
	require.NoError(t, p.register("a", status.Address, w, status.Instance, "", true))
	require.NoError(t, p.EnableRestart())
	go p.maintainControl(t.Context(), make(chan error, 1))
	require.Eventually(t, func() bool { return p.controlMutationAuthority() && p.controlAuthority() }, 5*time.Second, 10*time.Millisecond)
	p.restart.ready.Store(true)
	configureRelayFixture(t, p, relayTestSlots())
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	require.NoError(t, json.NewEncoder(os.Stdout).Encode(clusterprocess.Ready{HTTP: listener.Addr().String(), PID: os.Getpid()}))
	server := http.Server{Handler: p.Handler(), ReadHeaderTimeout: time.Second}
	require.NoError(t, server.Serve(listener))
}

func TestPublicCreateCrashThroughSignal(t *testing.T) {
	if testing.Short() {
		t.Skip("separate signal and control processes")
	}
	addr := redistestenv.Address(t)
	if addr == "" {
		t.Skip("requires dedicated Redis")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	dir := t.TempDir()
	signalBin := filepath.Join(dir, "relais-signal")
	build := exec.CommandContext(ctx, "go", "build", "-o", signalBin, "../../cmd/relais-signal")
	out, err := build.CombinedOutput()
	require.NoError(t, err, "%s", out)
	prefix := "public-create-crash:" + rand.Text() + ":"
	store, err := sessionstore.NewRedis(ctx, storage.RedisConfig{Addr: addr, Prefix: prefix}, make([]byte, 32))
	require.NoError(t, err)
	defer func() { require.NoError(t, store.Close()) }()
	worker, in := newWakeCreateWorker(t, store)
	private := httptest.NewServer(worker.PrivateHandler())
	defer private.Close()
	manager := clusterprocess.Manager{}
	defer manager.Stop(false)
	env := append(os.Environ(), "RELAIS_TEST_CREATE_PREFIX="+prefix, "RELAIS_TEST_CREATE_CRASH_WORKER="+private.URL)
	child, err := manager.Start(dir, "control", env, os.Args[0], "-test.run=^TestPublicCreateCrashChild$")
	require.NoError(t, err)
	control, err := child.Ready(ctx)
	require.NoError(t, err)
	listen, err := clusterprocess.FreeTCP()
	require.NoError(t, err)
	certFile := filepath.Join(dir, "signal.pem")
	token := rand.Text() + rand.Text()
	signal, err := manager.Start(dir, "signal", append(os.Environ(), "RELAIS_SIGNAL_TOKEN="+token), signalBin, "-listen", listen, "-control", "http://"+control.HTTP, "-advertise-ips", "127.0.0.1", "-cert-out", certFile)
	require.NoError(t, err)
	require.NoError(t, signal.WaitLog(ctx, "certificate_sha256="))
	cert, err := os.ReadFile(certFile)
	require.NoError(t, err)
	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM(cert))
	tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}
	defer tr.CloseIdleConnections()
	client := http.Client{Transport: tr}
	offers := []string{in.Offer, strings.Replace(in.Offer, "a=ice-ufrag:", "a=ice-ufrag:b", 1)}
	type response struct {
		status int
		header http.Header
		body   string
		err    error
	}
	send := func(index int, key string, prepare bool) response {
		req, err := http.NewRequestWithContext(ctx, "POST", "https://"+listen+"/calls?worker=a", strings.NewReader(offers[index]))
		if err != nil {
			return response{err: err}
		}
		req.Header.Set("Content-Type", "application/sdp")
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Relais-Relay-Change", "true")
		if index == 0 {
			req.Header.Set("Relais-Media-Progress", "true")
		}
		if key != "" {
			req.Header.Set("Relais-Request-ID", key)
		}
		if prepare {
			req.URL.RawQuery += "&prepare=true"
		}
		reply, err := client.Do(req)
		if err != nil {
			return response{err: err}
		}
		defer func() { _ = reply.Body.Close() }()
		body, err := io.ReadAll(reply.Body)
		return response{reply.StatusCode, reply.Header, string(body), err}
	}
	var keys []string
	for i := range offers {
		prepared := send(i, "", true)
		require.NoError(t, prepared.err)
		require.Equal(t, 204, prepared.status)
		keys = append(keys, prepared.header.Get("Relais-Request-ID"))
	}
	got := make(chan response, 2)
	start := time.Now()
	for i, key := range keys {
		go func() { got <- send(i, key, false) }()
	}
	for range offers {
		resp := <-got
		require.NoError(t, resp.err)
		require.Equal(t, 503, resp.status)
		require.Contains(t, resp.body, `"code":"pending"`)
	}
	require.Less(t, time.Since(start), 10*time.Second)
	select {
	case <-child.Done():
	case <-ctx.Done():
		t.Fatal("control did not exit after both worker effects")
	}
	require.EqualError(t, child.Err(), fmt.Sprintf("process exited with status %d", publicCrashExit))
	require.Equal(t, 2, worker.SessionCount())

	successorStore := &publicFailureRedis{Redis: store}
	next := New(&fakeRelay{}, successorStore)
	require.NoError(t, next.register("a", worker.LocalAddr(), worker, worker.StatusSnapshot().Instance, "", true))
	require.NoError(t, next.EnableRestart())
	var lease sessionstore.ControlLease
	require.Eventually(t, func() bool { lease, err = store.ClaimControl(ctx, "successor", 30*time.Second); return err == nil }, 10*time.Second, 50*time.Millisecond)
	next.restart.guard.Store(&controlGuard{lease: lease, deadline: time.Now().Add(25 * time.Second)})
	next.restart.healthy.Store(true)
	next.restart.ready.Store(true)
	configureRelayFixture(t, next, relayTestSlots())
	pending, err := store.PendingWakes(ctx, lease)
	require.NoError(t, err)
	require.Empty(t, pending)
	for _, id := range keys {
		key, _, _ := strings.Cut(id, "~")
		record, wake, err := store.CreateRecord(ctx, lease, key, "", false)
		require.NoError(t, err)
		require.Nil(t, wake)
		var intent createIntent
		require.NoError(t, json.Unmarshal(record, &intent))
		require.Empty(t, intent.Disposition)
		require.NotNil(t, intent.Public)
	}
	require.NoError(t, next.reconcileCreates(ctx))
	pending, err = store.PendingWakes(ctx, lease)
	require.NoError(t, err)
	require.Empty(t, pending)
	listener, err := net.Listen("tcp", control.HTTP)
	require.NoError(t, err)
	successor := httptest.NewUnstartedServer(next.Handler())
	require.NoError(t, successor.Listener.Close())
	successor.Listener = listener
	successor.Start()
	defer successor.Close()
	var answers []response
	for i, key := range keys {
		first := send(i, key, false)
		require.NoError(t, first.err)
		require.Equal(t, 201, first.status, first.body)
		require.Equal(t, "application/sdp", first.header.Get("Content-Type"))
		require.Equal(t, "true", first.header.Get("Relais-Relay-Change"))
		require.Equal(t, i == 0, first.header.Get("Relais-Media-Progress") == "true")
		require.NotEmpty(t, first.header.Get("Relais-Retry-Deadline"))
		// Remove the live session. Only the final public record can supply
		// the exact completed response to a caller that lost all of it.
		require.NoError(t, next.End(ctx, strings.TrimPrefix(first.header.Get("Location"), "/calls/")))
		replay := send(i, key, false)
		require.NoError(t, replay.err)
		require.Equal(t, first.status, replay.status)
		require.Equal(t, first.body, replay.body)
		for _, h := range []string{"Location", "Content-Type", "Relais-Relay-Change", "Relais-Media-Progress", "Relais-Request-ID", "Relais-Retry-Deadline"} {
			require.Equal(t, first.header.Values(h), replay.header.Values(h))
		}
		answers = append(answers, first)
	}
	require.NotEqual(t, answers[0].body, answers[1].body)
	require.NotEqual(t, answers[0].header.Get("Location"), answers[1].header.Get("Location"))
	require.Zero(t, worker.calls, "a successor never dispatches another worker command")
	successorStore.fail.Store(true)
	prepared := send(0, "", true)
	require.NoError(t, prepared.err)
	failKey := prepared.header.Get("Relais-Request-ID")
	pendingReply := send(0, failKey, false) // this worker wrapper drops the first receipt
	require.Contains(t, pendingReply.body, `"code":"pending"`)
	failed := send(0, failKey, false)
	require.NoError(t, failed.err)
	require.Equal(t, http.StatusConflict, failed.status)
	require.Contains(t, failed.body, `"code":"create_failed"`)
	require.Zero(t, worker.SessionCount())
	replay := send(0, failKey, false)
	require.NoError(t, replay.err)
	require.Equal(t, failed.status, replay.status)
	require.Equal(t, failed.body, replay.body)
	require.Equal(t, failed.header.Get("Content-Type"), replay.header.Get("Content-Type"))
	require.Empty(t, replay.header.Get("Location"))
	require.Equal(t, 1, worker.calls)

}

type publicFailureRedis struct {
	*sessionstore.Redis
	fail atomic.Bool
}

func (s *publicFailureRedis) CASRelayConfirmation(ctx context.Context, id string, a sessionstore.RelayAssignment, from, to sessionstore.RelayConfirmation, before, after time.Time) error {
	if s.fail.Load() && from.Mode == "" && to.Mode != "" {
		return sessionstore.ErrTransient
	}
	return s.Redis.CASRelayConfirmation(ctx, id, a, from, to, before, after)
}
