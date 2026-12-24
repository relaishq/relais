package controlplane

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/internal/testowner"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// modelStatusWorker answers each read of the model state through read.
type modelStatusWorker struct {
	*relayProtocolWorker
	reads atomic.Int32
	read  func(n int32) (mediaworker.ModelBridgeStatus, error)
}

func (w *modelStatusWorker) ModelBridgeStatus(string) (mediaworker.ModelBridgeStatus, error) {
	return w.read(w.reads.Add(1))
}

func modelEventLines(t *testing.T, read func(n int32) (mediaworker.ModelBridgeStatus, error)) (*Plane, *modelStatusWorker, string, <-chan string) {
	t.Helper()
	p, a, _, id := relayFailurePlane(t, sessionstore.NewMemory())
	w := &modelStatusWorker{relayProtocolWorker: a, read: read}
	p.workers["a"].worker = w
	return p, w, id, eventLines(t, p, id)
}

func eventLines(t *testing.T, p *Plane, id string) <-chan string {
	t.Helper()
	server := httptest.NewServer(p.Handler())
	t.Cleanup(server.Close)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/calls/"+id+"/events", nil)
	require.NoError(t, err)
	resp, err := server.Client().Do(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	lines := make(chan string, 64)
	go func() {
		defer func() { _ = resp.Body.Close() }()
		for scan := bufio.NewScanner(resp.Body); scan.Scan(); {
			if line := scan.Text(); line != "" && line[0] != ':' {
				lines <- line
			}
		}
	}()
	return lines
}

func eventLine(t *testing.T, lines <-chan string) string {
	t.Helper()
	select {
	case line := <-lines:
		return line
	case <-time.After(10 * time.Second):
		t.Fatal("no event")
		return ""
	}
}

// Control reads again while the model works and while a move leaves the owner
// without the session, and stops at the class.
func TestModelGoneReadsUntilTheClass(t *testing.T) {
	_, w, _, lines := modelEventLines(t, func(n int32) (mediaworker.ModelBridgeStatus, error) {
		switch n {
		case 1:
			return mediaworker.ModelBridgeStatus{Live: true}, nil
		case 2:
			return mediaworker.ModelBridgeStatus{}, mediaworker.ErrUnknownSession
		}
		return mediaworker.ModelBridgeStatus{Unavailable: "content"}, nil
	})
	require.Equal(t, "event: model_unavailable", eventLine(t, lines))
	require.Equal(t, `data: {"failure_class":"content"}`, eventLine(t, lines))
	time.Sleep(modelGoneInterval * 3 / 2)
	require.EqualValues(t, 3, w.reads.Load())
	require.Empty(t, lines)
}

// A call without a model bridge costs one read per stream.
func TestModelGoneStopsWithoutModelBridge(t *testing.T) {
	_, w, _, _ := modelEventLines(t, func(int32) (mediaworker.ModelBridgeStatus, error) {
		return mediaworker.ModelBridgeStatus{}, mediaworker.ErrNoModelBridge
	})
	time.Sleep(modelGoneInterval * 3 / 2)
	require.EqualValues(t, 1, w.reads.Load())
}

// A restarted control kept no class: it reads the owner of the call it
// restored, which never asked for relay changes.
func TestModelGoneAfterControlRestart(t *testing.T) {
	store := sessionstore.NewMemory()
	p := New(&fakeRelay{}, store)
	authorizeTestControl(t, p)
	p.SetRelayReady(true)
	p.ConfigureWorkerRegistration(fixtureCredential, false)
	owner := testowner.ID("w")
	lease, err := store.Claim(t.Context(), "restored", owner, time.Minute)
	require.NoError(t, err)
	worker := fixtureServer("w", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/status" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		status := mediaworker.WorkerStatus{Address: netip.MustParseAddrPort("127.0.0.1:23456"), Instance: owner.Instance, InventoryKnown: true,
			Inventory: []mediaworker.InstalledSession{{ID: lease.SessionID, Owner: owner, Epoch: lease.Epoch}}}
		if r.URL.Query().Get("agent-session") == lease.SessionID {
			status.AgentSession = &mediaworker.AgentSessionStatus{Model: &mediaworker.ModelBridgeStatus{Unavailable: "auth"}}
		}
		privateapi.Write(w, status)
	}))
	t.Cleanup(worker.Close)
	require.NoError(t, p.rebuild(t.Context(), []FixedWorker{{Name: "w", URL: worker.URL}}))
	require.Contains(t, p.calls, lease.SessionID)
	lines := eventLines(t, p, lease.SessionID)
	require.Equal(t, "event: model_unavailable", eventLine(t, lines))
	require.Equal(t, `data: {"failure_class":"auth"}`, eventLine(t, lines))
}

func TestRemoteWorkerWithoutModelBridge(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/status?agent-session=call", r.URL.String())
		_, _ = io.WriteString(w, `{"agent_session":{"id":"call","name":"echo"}}`)
	}))
	defer server.Close()
	_, err := (&RemoteWorker{URL: server.URL}).ModelBridgeStatus("call")
	require.ErrorIs(t, err, mediaworker.ErrNoModelBridge)
}

// A worker that does not answer does not delay a relay-change event.
func TestModelGoneReadDoesNotDelayRelayChange(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	reading := make(chan struct{})
	p, _, id, lines := modelEventLines(t, func(int32) (mediaworker.ModelBridgeStatus, error) {
		close(reading)
		<-release
		return mediaworker.ModelBridgeStatus{}, mediaworker.ErrNoModelBridge
	})
	<-reading
	c, err := p.lookup(id)
	require.NoError(t, err)
	c.stateMu.Lock()
	c.relayEvent = &RelayEvent{Generation: 2, Deadline: time.Now().Add(time.Minute)}
	c.stateMu.Unlock()
	require.Equal(t, "event: relay-change", eventLine(t, lines))
}
