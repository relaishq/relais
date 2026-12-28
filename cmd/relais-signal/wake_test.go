package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/activation"
	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

type signalTransportFunc func(*http.Request) (*http.Response, error)

func (f signalTransportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A transport failure after sending an unkeyed create must never replay it.
func TestUnkeyedCreateLostReplyIsUncertain(t *testing.T) {
	target, err := url.Parse("http://127.0.0.1:1")
	require.NoError(t, err)
	attempts := 0
	handler, err := newHandler(target, testToken, signalTransportFunc(func(*http.Request) (*http.Response, error) {
		attempts++
		return nil, errors.New("lost response")
	}))
	require.NoError(t, err)
	req := httptest.NewRequest("POST", "/calls", strings.NewReader("offer"))
	req.Header.Set("Authorization", "Bearer "+testToken)
	req.Header.Set("Content-Type", "application/sdp")
	out := httptest.NewRecorder()
	handler.ServeHTTP(out, req)
	require.Equal(t, 1, attempts)
	require.Equal(t, http.StatusBadGateway, out.Code)
	require.Contains(t, out.Body.String(), "uncertain")
}

type startFunc func(context.Context, string) error

func (f startFunc) EnsureRunning(ctx context.Context, generation string) error {
	return f(ctx, generation)
}

type countedWake struct {
	*sessionstore.Memory
	count atomic.Int32
}

func (s *countedWake) ReserveWake(ctx context.Context, r sessionstore.WakeRequest, ttl time.Duration) (sessionstore.WakeReservation, error) {
	s.count.Add(1)
	return s.Memory.ReserveWake(ctx, r, ttl)
}

func wakeFixture(t *testing.T, store activation.Reserver, driver activation.Driver, control http.RoundTripper) (http.Handler, *wakeFrontend) {
	t.Helper()
	service := activation.Handler(store, driver)
	launch := signalTransportFunc(func(r *http.Request) (*http.Response, error) {
		out := httptest.NewRecorder()
		service.ServeHTTP(out, r)
		resp := out.Result()
		resp.Request = r
		return resp, nil
	})
	target, err := url.Parse("http://127.0.0.1:1")
	require.NoError(t, err)
	f := newWakeFrontend("", target.String(), control)
	f.launcher = &http.Client{Transport: launch}
	f.slots = make(chan struct{}, 1)
	h, err := signalingHandler(target, testToken, control, time.Now, f)
	require.NoError(t, err)
	return h, f
}

func validOffer(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../../pkg/callharness/testdata/chrome-offer.sdp")
	require.NoError(t, err)
	return string(b)
}
func publicOffer(ctx context.Context, h http.Handler, offer, key string) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(ctx, "POST", "/calls", strings.NewReader(offer))
	req.Header.Set("Authorization", "Bearer "+testToken)
	req.Header.Set("Content-Type", "application/sdp")
	if key != "" {
		req.Header.Set(requestIDHeader, key)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}
func refusedControl(*http.Request) (*http.Response, error) {
	return nil, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
}

func TestColdValidationNeverReservesOrStarts(t *testing.T) {
	store := &countedWake{Memory: sessionstore.NewMemory()}
	h, f := wakeFixture(t, store, startFunc(func(context.Context, string) error { t.Fatal("unexpected launch"); return nil }), signalTransportFunc(refusedControl))
	offer := validOffer(t)
	// A duplicate media ID can leave a BUNDLE group without accepted media.
	emptyBundle := strings.NewReplacer("a=group:BUNDLE 0 1 2", "a=group:BUNDLE 0", "m=audio 9", "m=audio 0", "a=mid:1", "a=mid:0").Replace(offer)

	for _, tc := range []struct {
		name, method, path, body, token, ct string
		status                              int
	}{
		{"auth", "POST", "/calls", offer, "wrong", "application/sdp", 401},
		{"route", "POST", "/private/reserved-calls", offer, testToken, "application/sdp", 404},
		{"method", "PUT", "/calls", offer, testToken, "application/sdp", 405},
		{"query", "POST", "/calls?worker=a&worker=b", offer, testToken, "application/sdp", 400},
		{"type", "POST", "/calls", offer, testToken, "text/plain", 415},
		{"empty", "POST", "/calls", "", testToken, "application/sdp", 400},
		{"invalid", "POST", "/calls", "invalid SDP", testToken, "application/sdp", 400},
		{"empty bundle", "POST", "/calls", emptyBundle, testToken, "application/sdp", 400},
		{"large", "POST", "/calls", strings.Repeat("a", maxRequestBytes+1), testToken, "application/sdp", 413},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			r.Header.Set("Authorization", "Bearer "+tc.token)
			r.Header.Set("Content-Type", tc.ct)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			require.Equal(t, tc.status, w.Code)
		})
	}
	f.slots <- struct{}{}
	out := publicOffer(t.Context(), h, offer, "")
	require.Equal(t, http.StatusServiceUnavailable, out.Code)
	require.Contains(t, out.Body.String(), `"code":"at_capacity"`)
	require.Equal(t, "1", out.Header().Get("Retry-After"))
	require.Zero(t, store.count.Load())
}

// Control has authority throughout. Relay readiness first prevents placement,
// then makes the same worker eligible while this HTTP attempt is still live.
func TestColdFirstCallWaitsForEligibleWorker(t *testing.T) {
	for _, phase := range []string{"before-probe", "after-probe"} {
		t.Run(phase, func(t *testing.T) {
			store := &countedWake{Memory: sessionstore.NewMemory()}
			plane, worker := productionPlane(t, store)
			worker.StartHeartbeats(plane)
			plane.BeginBootstrap([]string{"0"})
			plane.SetRelayReady(phase == "after-probe")
			control := plane.Handler()
			var receipts []sessionstore.WakeReservation
			var deadlines []time.Time
			h, _ := wakeFixture(t, store, startFunc(func(context.Context, string) error { return nil }), signalTransportFunc(func(r *http.Request) (*http.Response, error) {
				out := httptest.NewRecorder()
				if r.Method == http.MethodHead {
					control.ServeHTTP(out, r)
					require.Equal(t, phase == "after-probe", out.Code == http.StatusNoContent)
					plane.SetRelayReady(false)
				} else {
					body, err := io.ReadAll(r.Body)
					require.NoError(t, err)
					var call controlplane.ReservedCall
					require.NoError(t, json.Unmarshal(body, &call))
					r.Body = io.NopCloser(bytes.NewReader(body))
					control.ServeHTTP(out, r)
					deadlines = append(deadlines, call.Deadline)
					if call.Input.Wake != nil {
						receipts = append(receipts, *call.Input.Wake)
						if len(receipts) == 1 {
							require.Equal(t, "ready", plane.RebuildStatus().Phase)
							require.NotEqual(t, http.StatusOK, out.Code, "no worker can be placed yet")
							plane.SetRelayReady(true)
						}
					}
				}
				return out.Result(), nil
			}))
			out := publicOffer(t.Context(), h, validOffer(t), "")
			require.Equal(t, http.StatusCreated, out.Code, out.Body.String())
			require.Len(t, receipts, 2)
			require.Equal(t, receipts[0], receipts[1])
			for _, deadline := range deadlines {
				require.Equal(t, deadlines[0], deadline)
			}
			require.EqualValues(t, 1, store.count.Load())
			require.Equal(t, 1, worker.SessionCount())
			// The refused first attempt was retried within the request: one
			// answered setup, no failure.
			metrics := httptest.NewRecorder()
			plane.ProcessHandler().ServeHTTP(metrics, httptest.NewRequest(http.MethodGet, "/metrics", nil))
			require.Contains(t, metrics.Body.String(), "relais_control_call_setups_total{outcome=\"answered\"} 1\n")
			require.Contains(t, metrics.Body.String(), "relais_control_call_setups_total{outcome=\"failed\"} 0\n")
		})
	}
}

func TestNoTargetEndsAtColdDeadlineOrImmediatelyWithoutLauncher(t *testing.T) {
	for _, path := range []string{"cold", "without-launcher"} {
		t.Run(path, func(t *testing.T) {
			store := &countedWake{Memory: sessionstore.NewMemory()}
			ctx, cancel := context.WithTimeout(t.Context(), 600*time.Millisecond)
			defer cancel()
			var attempts int
			h, f := wakeFixture(t, store, startFunc(func(context.Context, string) error { return nil }), signalTransportFunc(func(r *http.Request) (*http.Response, error) {
				out := httptest.NewRecorder()
				if r.Method == http.MethodHead {
					out.WriteHeader(http.StatusServiceUnavailable)
				} else {
					attempts++
					privateapi.Error(out, controlplane.ErrNoTarget, controlplane.RemoteErrors)
				}
				return out.Result(), nil
			}))
			if path == "without-launcher" {
				f.launcher = nil
			}
			out := publicOffer(ctx, h, validOffer(t), "")
			require.Equal(t, http.StatusServiceUnavailable, out.Code)
			require.Contains(t, out.Body.String(), `"code":"startup_unavailable"`)
			require.Equal(t, "1", out.Header().Get("Retry-After"))
			require.NotEmpty(t, out.Header().Get(requestIDHeader))
			if path == "cold" {
				require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
				require.Greater(t, attempts, 1)
				require.EqualValues(t, 1, store.count.Load())
			} else {
				require.Equal(t, 1, attempts)
				require.Zero(t, store.count.Load())
			}
		})
	}
}

func TestPublicWakeWaitUsesRemainingDeadline(t *testing.T) {
	store := &countedWake{Memory: sessionstore.NewMemory()}
	h, _ := wakeFixture(t, store, startFunc(func(context.Context, string) error { return nil }), signalTransportFunc(refusedControl))
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	w := publicOffer(ctx, h, validOffer(t), "")
	require.Less(t, time.Since(start), 2*time.Second)
	require.Equal(t, 503, w.Code)
	require.Equal(t, "1", w.Header().Get("Retry-After"))
	require.JSONEq(t, `{"code":"startup_unavailable","message":"`+controlErrors["startup_unavailable"].message+`"}`, w.Body.String())
	require.NotEmpty(t, w.Header().Get(requestIDHeader))
	require.EqualValues(t, 1, store.count.Load())
}

func TestColdRetryAfterLostRepliesUsesSameGenerationAndCreate(t *testing.T) {
	store := &countedWake{Memory: sessionstore.NewMemory()}
	var generations []string
	var calls []controlplane.CreateInput
	driver := startFunc(func(_ context.Context, g string) error {
		generations = append(generations, g)
		if len(generations) == 1 {
			return errors.New("lost runtime reply")
		}
		return nil
	})
	transport := signalTransportFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/private/admission" {
			return refusedControl(r)
		}
		require.Equal(t, "/private/reserved-calls", r.URL.Path)
		var reserved controlplane.ReservedCall
		require.NoError(t, json.NewDecoder(r.Body).Decode(&reserved))
		deadline, ok := r.Context().Deadline()
		require.True(t, ok)
		require.True(t, deadline.Equal(reserved.Deadline))
		calls = append(calls, reserved.Input)
		out := httptest.NewRecorder()
		if len(calls) == 1 {
			privateapi.Error(out, mediaworker.ErrCreatePending, mediaworker.RemoteErrors)
		} else {
			privateapi.Write(out, controlplane.ReservedAnswer{ID: "original", Answer: "original SDP"})
		}
		return out.Result(), nil
	})
	h, _ := wakeFixture(t, store, driver, transport)
	offer := validOffer(t)
	first := publicOffer(t.Context(), h, offer, "")
	key := first.Header().Get(requestIDHeader)
	require.NotEmpty(t, key)
	require.Contains(t, first.Body.String(), `"code":"startup_unavailable"`)
	require.Empty(t, calls)
	second := publicOffer(t.Context(), h, offer, key)
	require.Equal(t, key, second.Header().Get(requestIDHeader))
	require.Contains(t, second.Body.String(), `"code":"pending"`)
	changed := strings.Replace(offer, "a=ice-ufrag:", "a=ice-ufrag:other", 1)
	conflict := publicOffer(t.Context(), h, changed, key)
	require.Equal(t, http.StatusConflict, conflict.Code)
	require.Contains(t, conflict.Body.String(), `"code":"create_conflict"`)
	third := publicOffer(t.Context(), h, offer, key)
	require.Equal(t, 201, third.Code)
	require.Equal(t, "original SDP", third.Body.String())
	require.Equal(t, "/calls/original", third.Header().Get("Location"))
	require.Len(t, calls, 2)
	require.Equal(t, calls[0], calls[1])
	require.True(t, strings.HasPrefix(key, calls[0].Wake.RequestID+"~"))
	require.Equal(t, []string{generations[0], generations[0], generations[0]}, generations)
}

func TestPublicColdFallbackRequiresProofOfNonDispatch(t *testing.T) {
	store := &countedWake{Memory: sessionstore.NewMemory()}
	h, _ := wakeFixture(t, store, startFunc(func(context.Context, string) error { return nil }), signalTransportFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == "HEAD" {
			return &http.Response{StatusCode: 204, Body: http.NoBody, Header: http.Header{}, Request: r}, nil
		}
		return nil, io.ErrUnexpectedEOF
	}))
	out := publicOffer(t.Context(), h, validOffer(t), "")
	require.Equal(t, 503, out.Code)
	require.Contains(t, out.Body.String(), `"code":"pending"`)
	require.Zero(t, store.count.Load())
}

// Two independent offers arrive before the runtime acknowledges either one.
// The supervisor starts a unit once; the first command loses its reply after
// the unit starts. Both public retries must address that same unit.
func TestConcurrentColdOffersShareOneRuntimeStart(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "systemctl"), []byte(`#!/bin/sh
set -eu
[ "$1" = start ] && [ "$2" = --no-block ] && [ "$3" = --no-ask-password ] && [ "$4" = -- ]
printf '%s\n' "$5" >> "${0%/*}/requests"
if mkdir "${0%/*}/$5" 2>/dev/null; then
  exit 1
fi
`), 0700))
	store := &countedWake{Memory: sessionstore.NewMemory()}
	waiting := make(chan struct{}, 2)
	release := make(chan struct{})
	transport := signalTransportFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == "HEAD" {
			waiting <- struct{}{}
			<-release
			return refusedControl(r)
		}
		w := httptest.NewRecorder()
		privateapi.Write(w, controlplane.ReservedAnswer{ID: "call", Answer: "answer"})
		return w.Result(), nil
	})
	h, f := wakeFixture(t, store, activation.LocalDriver{}, transport)
	f.slots = make(chan struct{}, 2)
	offer := validOffer(t)
	replies := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() { replies <- publicOffer(t.Context(), h, offer, "") }()
	}
	for range 2 {
		select {
		case <-waiting:
		case <-time.After(5 * time.Second):
			t.Fatal("first offers did not overlap")
		}
	}
	close(release)
	first, second := <-replies, <-replies
	if first.Code == 201 {
		first, second = second, first
	}
	require.Equal(t, 503, first.Code)
	require.Contains(t, first.Body.String(), "startup_unavailable")
	require.Equal(t, 201, second.Code)
	require.NotEqual(t, first.Header().Get(requestIDHeader), second.Header().Get(requestIDHeader))
	retry := publicOffer(t.Context(), h, offer, first.Header().Get(requestIDHeader))
	require.Equal(t, 201, retry.Code)
	require.Equal(t, first.Header().Get(requestIDHeader), retry.Header().Get(requestIDHeader))
	units, err := filepath.Glob(filepath.Join(dir, "relais-control@*.service"))
	require.NoError(t, err)
	require.Len(t, units, 1)
	requested, err := os.ReadFile(filepath.Join(dir, "requests"))
	require.NoError(t, err)
	require.Equal(t, strings.Repeat(filepath.Base(units[0])+"\n", 3), string(requested))
}

func TestWakeStoreQuotaRefusesBeforeLaunch(t *testing.T) {
	store := sessionstore.NewMemory()
	for range sessionstore.MaxWakeReservations {
		_, err := store.ReserveWake(t.Context(), sessionstore.WakeRequest{ID: mediaworker.NewCreateKey()}, 10*time.Second)
		require.NoError(t, err)
	}
	h, _ := wakeFixture(t, store, startFunc(func(context.Context, string) error { t.Fatal("quota exceeded before launch"); return nil }), signalTransportFunc(refusedControl))
	w := publicOffer(t.Context(), h, validOffer(t), "")
	require.Contains(t, w.Body.String(), `"code":"at_capacity"`)
}

func TestListeningControlStalledBeforeAdmissionCannotReceiveOffer(t *testing.T) {
	store := &countedWake{Memory: sessionstore.NewMemory()}
	h, _ := wakeFixture(t, store, startFunc(func(context.Context, string) error { t.Fatal("deadline elapsed before reservation"); return nil }), signalTransportFunc(func(r *http.Request) (*http.Response, error) {
		require.Equal(t, "HEAD", r.Method)
		require.Equal(t, "/private/admission", r.URL.Path)
		<-r.Context().Done()
		return nil, r.Context().Err()
	}))
	offer := validOffer(t)
	ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer cancel()
	out := publicOffer(ctx, h, offer, "")
	require.Equal(t, http.StatusServiceUnavailable, out.Code)
	require.Contains(t, out.Body.String(), `"code":"startup_unavailable"`)
	require.NotEmpty(t, out.Header().Get(requestIDHeader))
	require.Zero(t, store.count.Load())
}

func TestWarmCreateUsesReservedControlWithoutColdQuota(t *testing.T) {
	var requests []string
	control := signalTransportFunc(func(r *http.Request) (*http.Response, error) {
		requests = append(requests, r.Method+" "+r.URL.Path)
		out := httptest.NewRecorder()
		if r.Method == http.MethodHead {
			out.WriteHeader(http.StatusNoContent)
		} else {
			privateapi.Write(out, controlplane.ReservedAnswer{ID: "original", Answer: "original SDP", RelayChange: true})
		}
		resp := out.Result()
		resp.Request = r
		return resp, nil
	})
	target, err := url.Parse("http://127.0.0.1:1")
	require.NoError(t, err)
	warm, err := signalingHandler(target, testToken, control, time.Now, newWakeFrontend("", target.String(), control))
	require.NoError(t, err)
	offer := validOffer(t)
	want := publicOffer(t.Context(), warm, offer, "")
	require.Equal(t, http.StatusCreated, want.Code)
	require.Equal(t, []string{"POST /private/reserved-calls"}, requests)
	for _, name := range []string{"available", "full"} {
		t.Run(name, func(t *testing.T) {
			requests = nil
			store := &countedWake{Memory: sessionstore.NewMemory()}
			starts := 0
			h, f := wakeFixture(t, store, startFunc(func(context.Context, string) error { starts++; return nil }), control)
			if name == "full" {
				f.slots <- struct{}{}
			}
			got := publicOffer(t.Context(), h, offer, "")
			require.Equal(t, want.Code, got.Code)
			for _, header := range []string{"Location", "Content-Type", "Relais-Relay-Change", "Relais-Media-Progress", "Cache-Control"} {
				require.Equal(t, want.Header().Values(header), got.Header().Values(header))
			}
			require.NotEmpty(t, got.Header().Get(requestIDHeader))
			require.NotEmpty(t, got.Header().Get("Relais-Retry-Deadline"))
			require.Equal(t, want.Body.String(), got.Body.String())
			require.Equal(t, []string{"HEAD /private/admission", "POST /private/reserved-calls"}, requests)
			require.Zero(t, starts)
			require.Zero(t, store.count.Load())
		})
	}
}

func TestColdUnsupportedStatus(t *testing.T) {
	for code, message := range map[string]string{
		"unsupported_offer": "call offer unsupported",
		"relay_unsupported": "unsupported relay configuration for this call",
	} {
		t.Run(code, func(t *testing.T) {
			control := signalTransportFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodHead {
					return refusedControl(r)
				}
				require.Equal(t, "/private/reserved-calls", r.URL.Path)
				out := httptest.NewRecorder()
				privateapi.Error(out, mediaworker.RemoteErrors[code], mediaworker.RemoteErrors)
				return out.Result(), nil
			})
			h, _ := wakeFixture(t, sessionstore.NewMemory(), startFunc(func(context.Context, string) error { return nil }), control)
			out := publicOffer(t.Context(), h, validOffer(t), "")
			require.Equal(t, http.StatusBadRequest, out.Code)
			require.Contains(t, out.Body.String(), `"code":"`+code+`"`)
			require.Contains(t, out.Body.String(), `"message":"`+message+`"`)
		})
	}
}

func TestColdFallbackHonorsWakeQuota(t *testing.T) {
	store := &countedWake{Memory: sessionstore.NewMemory()}
	var attempts []string
	h, f := wakeFixture(t, store, startFunc(func(context.Context, string) error { t.Fatal("unexpected start"); return nil }), signalTransportFunc(func(r *http.Request) (*http.Response, error) {
		attempts = append(attempts, r.Method+" "+r.URL.Path)
		if r.Method == "HEAD" {
			return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody, Request: r}, nil
		}
		return refusedControl(r)
	}))
	f.slots <- struct{}{}
	out := publicOffer(t.Context(), h, validOffer(t), "")
	require.Equal(t, []string{"HEAD /private/admission", "POST /private/reserved-calls"}, attempts)
	require.Equal(t, http.StatusServiceUnavailable, out.Code)
	require.Equal(t, "1", out.Header().Get("Retry-After"))
	require.Contains(t, out.Body.String(), `"code":"at_capacity"`)
	require.Zero(t, store.count.Load())
}

func TestColdCarrierHeaderBindsPublicRequestID(t *testing.T) {
	offer := []byte(validOffer(t))
	req := httptest.NewRequest(http.MethodPost, "/calls", nil)
	req.Header.Set("Content-Type", "application/sdp")
	key := []byte("binding-key")
	initial, ok := validateColdCreate(httptest.NewRecorder(), req, offer, "caller", "", key)
	require.True(t, ok)
	req.Header.Set("Relais-Cold-Carrier", "off")
	call, ok := validateColdCreate(httptest.NewRecorder(), req, offer, "caller", "", key)
	require.True(t, ok)
	require.True(t, call.input.ColdCarrierOff)
	require.NotEqual(t, initial.key, call.key, "a fresh unkeyed host-wait create gets a new signaling identity")
	conflict := httptest.NewRecorder()
	_, ok = validateColdCreate(conflict, req, offer, "caller", initial.id, key)
	require.False(t, ok)
	require.Equal(t, http.StatusConflict, conflict.Code)
	_, ok = validateColdCreate(httptest.NewRecorder(), req, offer, "caller", call.id, key)
	require.True(t, ok)
	req.Header.Del("Relais-Cold-Carrier")
	out := httptest.NewRecorder()
	_, ok = validateColdCreate(out, req, offer, "caller", call.id, key)
	require.False(t, ok)
	require.Equal(t, http.StatusConflict, out.Code)
}
