package processrun

import (
	"context"
	"net"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/internal/workerlink"
	"github.com/relaishq/relais/pkg/metrics"
)

// A request that crosses the server's idle close on the wire fails with EOF
// and an uncertain result. Each real client must drop the connection first.
func TestPrivateClientsDropIdleConnectionsBeforeServer(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	servers := make(chan *http.Server, 1)
	go func() {
		done <- Serve(ctx, listener, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			servers <- r.Context().Value(http.ServerContextKey).(*http.Server)
			w.WriteHeader(http.StatusNoContent)
		}))
	}()
	t.Cleanup(func() { cancel(); require.NoError(t, <-done) })
	require.NoError(t, privateapi.Do(ctx, &http.Client{Timeout: privateapi.Timeout}, "http://"+listener.Addr().String(), http.MethodPost, "/", nil, nil, nil))
	server := <-servers

	for name, client := range map[string]http.RoundTripper{
		"private API": metrics.HTTPTransport(),
		"worker link": workerlink.Transport(),
		"default":     http.DefaultTransport,
	} {
		idle := client.(*http.Transport).IdleConnTimeout
		require.Positive(t, idle, "%s client never drops an idle connection", name)
		require.GreaterOrEqual(t, server.IdleTimeout, 2*idle, "%s client", name)
	}
}
