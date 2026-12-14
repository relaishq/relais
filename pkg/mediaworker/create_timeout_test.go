package mediaworker

import (
	"context"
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

type pausedCreateClaim struct {
	*sessionstore.Memory
	entered chan struct{}
	resume  chan struct{}
}

func (s *pausedCreateClaim) Claim(ctx context.Context, id string, owner sessionstore.OwnerID, ttl time.Duration) (sessionstore.Lease, error) {
	close(s.entered)
	<-s.resume
	if err := ctx.Err(); err != nil {
		return sessionstore.Lease{}, err
	}
	return s.Memory.Claim(ctx, id, owner, ttl)
}

func TestLookupAfterCreateRequestTimesOut(t *testing.T) {
	store := &pausedCreateClaim{Memory: sessionstore.NewMemory(), entered: make(chan struct{}), resume: make(chan struct{})}
	addr := netip.MustParseAddrPort("127.0.0.1:1")
	w, err := New(Config{Name: "worker", ListenAddr: "127.0.0.1:0", Relay: &RelayConfig{Addr: addr, PublicAddr: addr, Owners: store}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, w.Close()) })
	handler := w.PrivateHandler()
	request := make(chan context.Context, 1)
	finished := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/sessions" {
			request <- r.Context()
			defer close(finished)
		}
		handler.ServeHTTP(rw, r)
	}))
	t.Cleanup(server.Close)
	req := CreateRequest{Instance: w.instance, Offer: testOffer(testOfferAttrs{}), Target: w.LocalAddr(), Reservation: NewCreateKey(), Binding: strings.Repeat("a", 64)}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	clientErr := make(chan error, 1)
	go func() {
		clientErr <- privateapi.Do(ctx, server.Client(), server.URL, http.MethodPost, "/sessions", req, &CreateReply{}, RemoteErrors)
	}()
	select {
	case <-store.entered:
	case err := <-clientErr:
		t.Fatalf("request finished before the claim: %v", err)
	}
	err = <-clientErr
	<-(<-request).Done()
	close(store.resume)
	<-finished
	require.ErrorIs(t, err, context.DeadlineExceeded)
	var reply CreateReply
	err = privateapi.Do(t.Context(), server.Client(), server.URL, http.MethodPost, "/create-result", CreateLookup{Instance: req.Instance, Reservation: req.Reservation, Binding: req.Binding}, &reply, RemoteErrors)
	require.NoError(t, err)
	require.NotEmpty(t, reply.Answer)
	require.Equal(t, reply.ID, reply.Lease.SessionID)
	require.Equal(t, 1, w.SessionCount())
}
