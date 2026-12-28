package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestCreateErrorsKeepMainPublicResponse(t *testing.T) {
	for _, status := range []int{400, 409, 500, 503} {
		for _, code := range []string{"worker_draining", "no_target", "unknown", "create_pending", "create_capacity", "create_absent", "create_conflict", "create_expired", "create_failed"} {
			server, client := frontend(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(status)
				_ = json.NewEncoder(w).Encode(map[string]any{"code": code, "retryable": true, "message": "private detail"})
			}))
			resp, body := request(t, client, http.MethodPost, server.URL+"/calls", "offer", testToken)
			require.Equal(t, status, resp.StatusCode)
			require.Equal(t, "text/plain; charset=utf-8", resp.Header.Get("Content-Type"))
			require.Equal(t, "signaling request failed; operation outcome may be uncertain\n", body)
			require.Empty(t, resp.Header.Get("Retry-After"))
		}
	}
}

func TestCreateCapacityRefusalIsRetryable(t *testing.T) {
	server, client := frontend(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "999")
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]string{"code": "at_capacity", "message": "private detail"})
	}))
	resp, body := request(t, client, http.MethodPost, server.URL+"/calls", "offer", testToken)
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	require.Equal(t, "1", resp.Header.Get("Retry-After"))
	require.Equal(t, "application/json", resp.Header.Get("Content-Type"))
	var failure map[string]string
	require.NoError(t, json.Unmarshal([]byte(body), &failure))
	require.Equal(t, "at_capacity", failure["code"])
	require.NotContains(t, body, "private detail")
	require.Equal(t, "retryable", controlErrors["at_capacity"].class)
}

// A starting control does not listen yet, or it refuses the hangup as not ready.
// Both ask for a repeat. Every other failure keeps an uncertain outcome.
func TestHangupWhileControlStarts(t *testing.T) {
	target, err := url.Parse("http://control")
	require.NoError(t, err)
	hangup := func(transport signalTransportFunc) *httptest.ResponseRecorder {
		handler, err := signalingHandler(target, testToken, transport, time.Now, newWakeFrontend("", target.String(), transport))
		require.NoError(t, err)
		r := httptest.NewRequest(http.MethodDelete, "/calls/abc", nil)
		r.Header.Set("Authorization", "Bearer "+testToken)
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, r)
		return out
	}
	answer := func(status int, body string) signalTransportFunc {
		return func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
		}
	}
	const notReady = `{"code":"control_not_ready","message":"private detail"}`
	for name, transport := range map[string]signalTransportFunc{"not ready": answer(503, notReady), "refused": refusedControl} {
		t.Run(name, func(t *testing.T) {
			out := hangup(transport)
			require.Equal(t, http.StatusServiceUnavailable, out.Code)
			require.Equal(t, "1", out.Header().Get("Retry-After"))
			require.Equal(t, "application/json", out.Header().Get("Content-Type"))
			require.JSONEq(t, `{"code":"control_not_ready","message":"control starting; repeat the hangup"}`, out.Body.String())
			require.Equal(t, "retryable", controlErrors["control_not_ready"].class)
		})
	}
	for name, transport := range map[string]signalTransportFunc{
		"other status":   answer(500, notReady),
		"other code":     answer(503, `{"code":"transient"}`),
		"malformed code": answer(503, `{"code":"control_not_ready","code":7}`),
		"lost response":  func(*http.Request) (*http.Response, error) { return nil, errors.New("connection reset") },
	} {
		t.Run(name, func(t *testing.T) {
			out := hangup(transport)
			require.Contains(t, out.Body.String(), "operation outcome may be uncertain")
			require.Empty(t, out.Header().Get("Retry-After"))
		})
	}
}
