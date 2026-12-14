package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"

	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/internal/testowner"
	"github.com/relaishq/relais/internal/workerauth"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

var fixtureCredential = workerauth.New()

func fixtureServer(name string, h http.Handler) *httptest.Server {
	return httptest.NewServer(fixtureCredential.StatusHandler(name, h))
}

func TestDemoRegistrationIsOptInAndRegistersFreshWorker(t *testing.T) {
	store := sessionstore.NewMemory()
	relayAdds := 0
	relayServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/status" {
			privateapi.Write(w, map[string]string{"instance": "relay"})
			return
		}
		require.Equal(t, "/workers/inbound", r.URL.Path)
		relayAdds++
		privateapi.Write(w, map[string]bool{"ok": true})
	}))
	defer relayServer.Close()
	relay := &controlplane.RemoteRelay{URL: relayServer.URL}
	plane := controlplane.New(relay, store)
	plane.ConfigureWorkerRegistration(fixtureCredential, false)
	normal := httptest.NewServer(plane.ProcessHandler())
	defer normal.Close()
	req, err := http.NewRequest(http.MethodPost, normal.URL+"/demo/register", nil)
	require.NoError(t, err)
	resp, err := normal.Client().Do(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusNotFound, resp.StatusCode)
	_ = resp.Body.Close()
	workerServer := fixtureServer("fresh", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/status", r.URL.Path)
		privateapi.Write(w, mediaworker.WorkerStatus{Address: netip.MustParseAddrPort("127.0.0.1:23456"), Instance: testowner.ID("fresh").Instance})
	}))
	defer workerServer.Close()
	demo := httptest.NewServer(demoHandler(plane, relay))
	defer demo.Close()
	require.NoError(t, privateapi.Do(context.Background(), demo.Client(), demo.URL, http.MethodPost, "/demo/register", map[string]string{"name": "fresh", "url": workerServer.URL}, nil, nil))
	status, err := plane.Status(context.Background())
	require.NoError(t, err)
	require.Len(t, status.Workers, 1)
	require.Equal(t, "fresh", status.Workers[0].Name)
	require.False(t, status.Workers[0].Draining)
	require.Equal(t, 1, relayAdds)
	for _, address := range []string{"http://example.com:80", "http://127.0.0.1:12345/private", "https://127.0.0.1:12345", "http://user:password@127.0.0.1:12345"} {
		err := privateapi.Do(context.Background(), demo.Client(), demo.URL, http.MethodPost, "/demo/register", map[string]string{"name": "bad", "url": address}, nil, nil)
		require.Error(t, err)
	}
}
