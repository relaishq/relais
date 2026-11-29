package workerauth

import (
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRequestProofBindsWorkerAndExpires(t *testing.T) {
	key := New()
	for _, endpoint := range []string{"heartbeat", "link", "mark-draining"} {
		t.Run(endpoint, func(t *testing.T) {
			path := "/private/workers/worker/" + endpoint
			body := []byte("fixture")
			for _, offset := range []time.Duration{-window - time.Second, window + 2*time.Second} {
				req := httptest.NewRequest("POST", path, nil)
				key.sign(req, "worker", body, time.Now().Add(offset))
				require.False(t, new(Verifier).Accepts(key, req, "worker"))
			}
			req := httptest.NewRequest("POST", path, nil)
			key.Authorize(req, "worker", body)
			var verifier Verifier
			require.False(t, verifier.Accepts(Credential{}, req, "worker"))
			require.False(t, verifier.Accepts(key, req, "other"))
			req.Method = "GET"
			require.False(t, verifier.Accepts(key, req, "worker"))
			req.Method = "POST"
			req.URL.Path += "/different"
			require.False(t, verifier.Accepts(key, req, "worker"))
			req.URL.Path = path
			require.True(t, verifier.Accepts(key, req, "worker"))
			require.False(t, verifier.Accepts(key, req, "worker"), "a valid nonce may be accepted only once")
			key.Authorize(req, "worker", body)
			require.True(t, verifier.Accepts(key, req, "worker"), "a fresh retry remains possible")
		})
	}
}
