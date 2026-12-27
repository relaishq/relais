package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestHealthHTTPMapping(t *testing.T) {
	for _, tc := range []struct {
		state string
		code  int
	}{
		{"serving", 200}, {"relay_redundancy_missing", 200},
		{"intentionally_idle", 200}, {"cannot_activate", 503}, {"control_unavailable", 503},
	} {
		t.Run(tc.state, func(t *testing.T) {
			w := httptest.NewRecorder()
			writeHealth(w, tc.state)
			require.Equal(t, tc.code, w.Code)
			require.JSONEq(t, `{"state":"`+tc.state+`"}`, w.Body.String())
		})
	}
}

func TestHealthProbe(t *testing.T) {
	for _, tc := range []struct {
		name       string
		code       int
		body, want string
	}{
		{"ready", 200, `{"state":"serving","call_id":"private"}`, "serving"},
		{"degraded", 200, `{"state":"relay_redundancy_missing"}`, "relay_redundancy_missing"},
		{"not ready", 200, `{"state":"control_unavailable"}`, "control_unavailable"},
		{"unexpected status", 503, `{"state":"serving"}`, "control_unavailable"},
		{"missing state", 200, "{}", "control_unavailable"},
		{"malformed", 200, `{"state":"serving"}x`, "control_unavailable"},
		{"oversize", 200, strings.Repeat(" ", 128) + `{"state":"serving"}`, "control_unavailable"},
		{"unrecognized", 200, `{"state":"private"}`, "control_unavailable"},
		{"idle requires independent evidence", 200, `{"state":"intentionally_idle"}`, "control_unavailable"},
		{"failure requires activation evidence", 200, `{"state":"cannot_activate"}`, "control_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target, err := url.Parse("http://127.0.0.1:1234")
			require.NoError(t, err)
			transport := signalTransportFunc(func(r *http.Request) (*http.Response, error) {
				require.Equal(t, "GET", r.Method)
				require.Equal(t, target.String()+"/private/health", r.URL.String())
				require.Empty(t, r.Header)
				return &http.Response{StatusCode: tc.code, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})
			handler, err := newHandler(target, testToken, transport)
			require.NoError(t, err)
			r := httptest.NewRequest("GET", "/health", nil)
			r.Header.Set("Authorization", "Bearer private")
			r.Header.Set("Cookie", "private")
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			wantCode := http.StatusOK
			if tc.want == "control_unavailable" {
				wantCode = http.StatusServiceUnavailable
			}
			require.Equal(t, wantCode, w.Code)
			require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
			require.JSONEq(t, `{"state":"`+tc.want+`"}`, w.Body.String())
		})
	}
}

func TestHealthTimeout(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	client := &http.Client{Transport: signalTransportFunc(func(r *http.Request) (*http.Response, error) {
		deadline, ok := r.Context().Deadline()
		require.True(t, ok)
		require.LessOrEqual(t, time.Until(deadline), time.Second)
		<-r.Context().Done()
		return nil, r.Context().Err()
	})}
	require.Equal(t, "control_unavailable", probeHealth(ctx, client, "http://127.0.0.1"))
}

// Activation's evidence counts only while control cannot serve, and an absent,
// older or stalled activation service leaves the bounded default.
func TestHealthAsksActivationOnlyWithoutControl(t *testing.T) {
	reply := func(code int, body string) signalTransportFunc {
		return func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
		}
	}
	stalled := signalTransportFunc(func(r *http.Request) (*http.Response, error) {
		deadline, ok := r.Context().Deadline()
		require.True(t, ok)
		require.LessOrEqual(t, time.Until(deadline), time.Second)
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	idle := reply(200, `{"state":"intentionally_idle"}`)
	notReady := reply(200, `{"state":"control_unavailable"}`)
	for _, tc := range []struct {
		name                string
		control, activation signalTransportFunc
		want                string
		asked               bool
	}{
		{"serving", reply(200, `{"state":"serving"}`), idle, "serving", false},
		{"redundancy missing", reply(200, `{"state":"relay_redundancy_missing"}`), idle, "relay_redundancy_missing", false},
		{"stopped after idle", refusedControl, idle, "intentionally_idle", true},
		{"retired but still running", notReady, idle, "intentionally_idle", true},
		{"refused start", refusedControl, reply(200, `{"state":"cannot_activate"}`), "cannot_activate", true},
		{"no evidence", refusedControl, reply(200, `{"state":"unknown"}`), "control_unavailable", true},
		{"not activation's claim", refusedControl, reply(200, `{"state":"serving"}`), "control_unavailable", true},
		{"older activation", refusedControl, reply(404, "404 page not found"), "control_unavailable", true},
		{"store unavailable", refusedControl, reply(503, "wake state unavailable"), "control_unavailable", true},
		{"stalled activation", refusedControl, stalled, "control_unavailable", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWakeFrontend("", "http://127.0.0.1:1", tc.control)
			asked := false
			f.launcher = &http.Client{Transport: signalTransportFunc(func(r *http.Request) (*http.Response, error) {
				asked = true
				require.Equal(t, "GET", r.Method)
				require.Equal(t, "/private/wake-health", r.URL.Path)
				return tc.activation(r)
			})}
			require.Equal(t, tc.want, deploymentHealth(t.Context(), f.control, f.target, f))
			require.Equal(t, tc.asked, asked)
		})
	}
}

func TestHealthDialsActivationOnceAtATime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newWakeFrontend("", "http://127.0.0.1:1", signalTransportFunc(refusedControl))
		var active, peak atomic.Int32
		f.launcher = &http.Client{Transport: signalTransportFunc(func(r *http.Request) (*http.Response, error) {
			peak.Store(max(peak.Load(), active.Add(1)))
			defer active.Add(-1)
			<-r.Context().Done()
			return nil, r.Context().Err()
		})}
		start := time.Now()
		var probes sync.WaitGroup
		for range 32 {
			probes.Go(func() {
				if got := deploymentHealth(t.Context(), f.control, f.target, f); got != "control_unavailable" {
					t.Errorf("state = %q", got)
				}
			})
		}
		probes.Wait()
		require.EqualValues(t, 1, peak.Load())
		require.Equal(t, time.Second, time.Since(start), "waiting counts against the probe deadline")
	})
}

func TestOnlyCanonicalHealthGETBypassesAuthentication(t *testing.T) {
	target, err := url.Parse("http://127.0.0.1:1234")
	require.NoError(t, err)
	handler, err := newHandler(target, testToken, signalTransportFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("unexpected upstream probe")
		return nil, nil
	}))
	require.NoError(t, err)
	for _, tc := range []struct {
		method, path string
		code         int
	}{
		{"GET", "/health?", 400}, {"GET", "/health?worker=x", 400}, {"POST", "/health", 405},
		{"HEAD", "/health", 405}, {"GET", "/%68ealth", 401}, {"GET", "/health/", 401}, {"GET", "/status", 401},
	} {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
		require.Equal(t, tc.code, w.Code, tc.path)
	}
}
