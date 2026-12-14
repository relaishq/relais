package mediaworker

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

func TestOrdinaryWorkerDirectAdmission(t *testing.T) {
	w := newTestWorker(t)
	offer := testOffer(testOfferAttrs{})
	r := httptest.NewRequest(http.MethodPost, CallsPath, strings.NewReader(offer))
	r.Header.Set("Content-Type", "application/sdp")
	out := httptest.NewRecorder()
	w.SignalingHandler().ServeHTTP(out, r)
	require.Equal(t, http.StatusCreated, out.Code)
	body, err := json.Marshal(CreateRequest{Offer: offer, Reservation: "legacy"})
	require.NoError(t, err)
	out = httptest.NewRecorder()
	w.PrivateHandler().ServeHTTP(out, httptest.NewRequest(http.MethodPost, "/sessions", bytes.NewReader(body)))
	require.Equal(t, http.StatusOK, out.Code)
	require.Equal(t, 2, w.SessionCount())
}

func TestStoreProfileExcludesDirectAdmission(t *testing.T) {
	ctx := t.Context()
	_, err := New(Config{Name: "worker", StoreProfile: true})
	require.ErrorContains(t, err, "requires a relay")
	store := sessionstore.NewMemory()
	leg := netip.MustParseAddrPort("127.0.0.1:1")
	w, err := New(Config{Name: "worker", StoreProfile: true, Relay: &RelayConfig{Addr: leg, PublicAddr: leg, Owners: store}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, w.Close()) })
	offer := testOffer(testOfferAttrs{})
	for _, handler := range []http.Handler{w.SignalingHandler(), (&Socket{}).SignalingHandler(w)} {
		for _, path := range []struct{ method, url string }{{"POST", "/calls"}, {"DELETE", "/calls/id"}} {
			out := httptest.NewRecorder()
			handler.ServeHTTP(out, httptest.NewRequest(path.method, path.url, strings.NewReader(offer)))
			require.Equal(t, http.StatusForbidden, out.Code)
		}
	}
	_, _, err = w.CreateSession(ctx, offer)
	require.ErrorIs(t, err, ErrControlAdmission)
	_, _, _, err = w.CreateSessionWithLease(ctx, offer)
	require.ErrorIs(t, err, ErrControlAdmission)
	guard, err := store.ClaimControl(ctx, "control", 30*time.Second)
	require.NoError(t, err)
	req := CreateRequest{Offer: offer, Target: w.LocalAddr(), Instance: w.instance, Binding: strings.Repeat("a", 64), Reservation: NewCreateKey(), Authority: guard}
	private := httptest.NewServer(w.PrivateHandler())
	defer private.Close()
	create := func(req CreateRequest) (CreateReply, error) {
		var reply CreateReply
		err := privateapi.Do(ctx, private.Client(), private.URL, http.MethodPost, "/sessions", req, &reply, RemoteErrors)
		return reply, err
	}
	for _, refused := range []CreateRequest{{Offer: offer}, {Offer: offer, Reservation: "legacy"}, req} {
		reply, err := create(refused)
		require.ErrorIs(t, err, ErrControlAdmission)
		require.Empty(t, reply)
	}
	row, err := json.Marshal(map[string]any{"offer_digest": fmt.Sprintf("%x", sha256.Sum256([]byte(req.Offer))), "worker": "w", "instance": req.Instance, "address": req.Target, "binding": req.Binding})
	require.NoError(t, err)
	require.NoError(t, store.PutControlRecord(sessionstore.WithMembershipReservation(ctx), guard, req.Reservation, row))
	wrong := req
	wrong.Binding = strings.Repeat("b", 64)
	_, err = create(wrong)
	require.ErrorIs(t, err, ErrControlAdmission)
	wrong = req
	wrong.Offer += " "
	_, err = create(wrong)
	require.ErrorIs(t, err, ErrControlAdmission)
	require.Zero(t, w.SessionCount())
	reply, err := create(req)
	require.NoError(t, err)
	require.Equal(t, 1, w.SessionCount())
	require.NoError(t, store.PutControlRecord(sessionstore.WithMembershipAdmission(ctx, reply.Lease), guard, req.Reservation, nil))
	replay, err := create(req)
	require.NoError(t, err)
	require.Equal(t, reply, replay)
	require.Equal(t, 1, w.SessionCount())
}
