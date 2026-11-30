package callharness

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync"
	"testing"

	"github.com/pion/logging"
	"github.com/stretchr/testify/require"
)

type observedCallerLoggers struct{ scopes sync.Map }

func (f *observedCallerLoggers) NewLogger(scope string) logging.LeveledLogger {
	f.scopes.Store(scope, true)
	return logging.NewDefaultLeveledLoggerForScope(scope, logging.LogLevelDisabled, io.Discard)
}

func TestExternalCallerRoutesPionLogsAndKeepsSRTPFailures(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	var sink observedCallerLoggers
	h, err := Start(Options{External: &ExternalTopology{SignalingURL: server.URL,
		RelayAddr: netip.MustParseAddrPort("127.0.0.1:9"), CallerLoggerFactory: &sink}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, h.Close()) })

	rec := newRecorder()
	socket, err := h.newCallerSocket(rec)
	require.NoError(t, err)
	_, ok := sink.scopes.Load("ice") // UDP mux, before a peer exists
	require.True(t, ok)
	socket.loggers.NewLogger("srtp").Infof("failed to verify %s", "auth tag")
	require.Equal(t, 1, rec.decryptionFailures.AuthTag)
	require.NoError(t, socket.close())

	_, err = h.Dial(t.Context(), CallOptions{})
	require.Error(t, err, "signaling deliberately refuses the offer")
	for _, scope := range []string{"pc", "nack_generator", "sender_interceptor"} {
		_, ok := sink.scopes.Load(scope)
		require.True(t, ok, "%s logging bypassed the external caller factory", scope)
	}
}
