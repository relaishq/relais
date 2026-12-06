package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// Prepare returns an identity before the first effect. Losing the entire
// create response (including its headers) then leaves a usable retry key.
func TestPreparedCreateRefusesOtherRequestsBeforeAdmission(t *testing.T) {
	target, err := url.Parse("http://127.0.0.1:1")
	require.NoError(t, err)
	transport := signalTransportFunc(func(*http.Request) (*http.Response, error) { t.Fatal("refusal reached control"); return nil, nil })
	handler := func(token string) http.Handler {
		h, err := signalingHandler(target, token, transport, time.Now, newWakeFrontend("", target.String(), transport))
		require.NoError(t, err)
		return h
	}
	offer := validOffer(t)
	request := func(token, worker, body, key string, change, progress, prepare bool) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/calls?worker="+worker, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Content-Type", "application/sdp")
		if key != "" {
			r.Header.Set(requestIDHeader, key)
		}
		if change {
			r.Header.Set("Relais-Relay-Change", "true")
		}
		if progress {
			r.Header.Set("Relais-Media-Progress", "true")
		}
		if prepare {
			r.URL.RawQuery += "&prepare=true"
		}
		w := httptest.NewRecorder()
		handler(token).ServeHTTP(w, r)
		return w
	}
	first := request(testToken, "a", offer, "", true, true, true)
	require.Equal(t, 204, first.Code)
	key := first.Header().Get(requestIDHeader)
	raw, tag, _ := strings.Cut(key, "~")
	derive := hmac.New(sha256.New, []byte(testToken))
	_, _ = derive.Write([]byte("relais create-id v1"))
	input := controlplane.CreateInput{Caller: fmt.Sprintf("%x", sha256.Sum256([]byte(testToken))), Offer: offer, Worker: "a", RelayChange: true, MediaProgress: true}
	digest := input.WakeRequest(raw).Digest
	binding := hmac.New(sha256.New, derive.Sum(nil))
	_, _ = binding.Write([]byte(raw))
	_, _ = binding.Write(digest[:])
	require.Equal(t, hex.EncodeToString(binding.Sum(nil)), tag)
	expiry, err := mediaworker.CreateKeyExpiry(raw)
	require.NoError(t, err)
	require.Equal(t, expiry.UTC().Format(time.RFC3339Nano), first.Header().Get("Relais-Retry-Deadline"))
	for _, r := range []*httptest.ResponseRecorder{
		request(testToken+"other", "a", offer, key, true, true, false),
		request(testToken, "b", offer, key, true, true, false),
		request(testToken, "a", offer+" ", key, true, true, false),
		request(testToken, "a", offer, key, false, true, false),
		request(testToken, "a", offer, key, true, false, false),
		request(testToken, "a", offer, raw, true, true, false),
	} {
		require.Equal(t, 409, r.Code)
		require.Contains(t, r.Body.String(), `"code":"create_conflict"`)
		require.Empty(t, r.Header().Get("Location"))
	}
	expired := fmt.Sprintf("create:k1.%x-%032x", time.Now().Add(-2*mediaworker.CreateRetryWindow).UnixMilli(), 1)
	refused := request(testToken, "a", offer, expired, true, true, false)
	require.Equal(t, 409, refused.Code)
	require.Contains(t, refused.Body.String(), `"code":"create_expired"`)
}

func TestPreparedCreateFirstUseAtWakeQuotaIsDefinite(t *testing.T) {
	store := &countedWake{Memory: sessionstore.NewMemory()}
	h, f := wakeFixture(t, store, startFunc(func(context.Context, string) error { t.Fatal("launched while full"); return nil }), signalTransportFunc(refusedControl))
	offer := validOffer(t)
	prepare := httptest.NewRequest("POST", "/calls?prepare=true", strings.NewReader(offer))
	prepare.Header.Set("Authorization", "Bearer "+testToken)
	prepare.Header.Set("Content-Type", "application/sdp")
	out := httptest.NewRecorder()
	h.ServeHTTP(out, prepare)
	require.Equal(t, http.StatusNoContent, out.Code)
	f.slots <- struct{}{}
	retry := publicOffer(t.Context(), h, offer, out.Header().Get(requestIDHeader))
	require.Equal(t, http.StatusServiceUnavailable, retry.Code)
	require.Contains(t, retry.Body.String(), `"code":"at_capacity"`)
	require.Equal(t, "1", retry.Header().Get("Retry-After"))
	require.Zero(t, store.count.Load())
}

func TestLauncherRefusalReleasesUndispatchedReservation(t *testing.T) {
	store := sessionstore.NewMemory()
	h, _ := wakeFixture(t, store, startFunc(func(context.Context, string) error { return errors.New("start unavailable") }), signalTransportFunc(refusedControl))
	out := publicOffer(t.Context(), h, validOffer(t), "")
	require.Contains(t, out.Body.String(), `"code":"startup_unavailable"`)
	lease, err := store.ClaimControl(t.Context(), "audit", time.Second)
	require.NoError(t, err)
	rows, err := store.PendingWakes(t.Context(), lease)
	require.NoError(t, err)
	require.Empty(t, rows)
}

func TestPreparedFirstAttemptAndRetryKeepTheirOutcome(t *testing.T) {
	target, err := url.Parse("http://127.0.0.1:1")
	require.NoError(t, err)
	now := time.Now()
	accepted := false
	reached := 0
	transport := signalTransportFunc(func(r *http.Request) (*http.Response, error) {
		reached++
		if !accepted {
			return refusedControl(r)
		}
		out := httptest.NewRecorder()
		privateapi.Error(out, mediaworker.ErrCreatePending, mediaworker.RemoteErrors)
		return out.Result(), nil
	})
	f := newWakeFrontend("", target.String(), transport)
	h, err := signalingHandler(target, testToken, transport, func() time.Time { return now }, f)
	require.NoError(t, err)
	offer := validOffer(t)
	prepare := httptest.NewRequest("POST", "/calls?prepare=true", strings.NewReader(offer))
	prepare.Header.Set("Authorization", "Bearer "+testToken)
	prepare.Header.Set("Content-Type", "application/sdp")
	out := httptest.NewRecorder()
	h.ServeHTTP(out, prepare)
	require.Equal(t, 204, out.Code)
	key, deadline := out.Header().Get(requestIDHeader), out.Header().Get("Relais-Retry-Deadline")
	require.Zero(t, reached)
	check := func(code string, status int) {
		t.Helper()
		out := publicOffer(t.Context(), h, offer, key)
		require.Equal(t, status, out.Code)
		require.Contains(t, out.Body.String(), `"code":"`+code+`"`)
		require.Equal(t, deadline, out.Header().Get("Relais-Retry-Deadline"))
	}
	check("startup_unavailable", 503)
	check("startup_unavailable", 503)
	accepted = true
	check("pending", 503)
	accepted = false
	check("pending", 503)
	now, err = time.Parse(time.RFC3339Nano, deadline)
	require.NoError(t, err)
	check("create_expired", 409)
	require.Equal(t, 4, reached)
}

func TestColdPreparedFirstUseAfterSignalReplacement(t *testing.T) {
	store := sessionstore.NewMemory()
	launcher := startFunc(func(context.Context, string) error { t.Fatal("must not launch at quota"); return nil })
	first, origin := wakeFixture(t, store, launcher, signalTransportFunc(refusedControl))
	offer := validOffer(t)
	req := httptest.NewRequest("POST", "/calls?prepare=true", strings.NewReader(offer))
	req.Header.Set("Content-Type", "application/sdp")
	req.Header.Set("Authorization", "Bearer "+testToken)
	out := httptest.NewRecorder()
	first.ServeHTTP(out, req)
	require.Equal(t, 204, out.Code)
	id := out.Header().Get(requestIDHeader)
	replacement, f := wakeFixture(t, store, launcher, signalTransportFunc(refusedControl))
	f.slots <- struct{}{}
	got := publicOffer(t.Context(), replacement, offer, id)
	require.Contains(t, got.Body.String(), `"code":"at_capacity"`)
	require.Equal(t, "1", got.Header().Get("Retry-After"))
	key, _, _ := strings.Cut(id, "~")
	lease, err := store.ClaimControl(t.Context(), "controller", time.Second)
	require.NoError(t, err)
	require.NoError(t, store.PutControlRecord(t.Context(), lease, key, json.RawMessage(`{"worker":"a"}`)))
	origin.slots <- struct{}{}
	for _, handler := range []http.Handler{replacement, first} {
		got = publicOffer(t.Context(), handler, offer, id)
		require.Contains(t, got.Body.String(), `"code":"pending"`)
	}
}
