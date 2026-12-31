package controlplane

import (
	"bytes"
	"context"
	"log/slog"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"

	"github.com/stretchr/testify/require"
)

func TestExistingWakeBindingBeforeColdCarrier(t *testing.T) {
	in := CreateInput{Caller: "caller", Offer: "offer", Worker: "worker", RelayChange: true, MediaProgress: true}
	require.Equal(t, "42ba7dfc93b91c3df8700225837ce5e49d06efa2322c93775646ecd0444ec093", in.binding())
}

func TestColdCarrierAdmissionEligibility(t *testing.T) {
	p := New(&fakeRelay{}, sessionstore.NewMemory())
	authorizeLongControl(t, p)
	in := eligibleColdInput(t)
	in.Wake = &sessionstore.WakeReservation{Generation: "generation"}
	require.False(t, p.carrierEligible(in))
	p.config.CarrierCredentials = StaticCarrierCredentials{}
	require.True(t, p.carrierEligible(in))
	for name, change := range map[string]func(*CreateInput){
		"off":                 func(in *CreateInput) { in.ColdCarrierOff = true },
		"delivery_only":       func(in *CreateInput) { in.MediaProgress = false },
		"no_restart":          func(in *CreateInput) { in.RelayChange = false },
		"no_wake":             func(in *CreateInput) { in.Wake = nil },
		"no_public_candidate": func(in *CreateInput) { in.Offer = strings.ReplaceAll(in.Offer, "8.8.8.8", "127.0.0.1") },
	} {
		t.Run(name, func(t *testing.T) { copy := in; change(&copy); require.False(t, p.carrierEligible(copy)) })
	}
}

type unexpectedCarrierMint struct{ t *testing.T }

func (f unexpectedCarrierMint) Mint(context.Context, sessionstore.WakeReservation) (mediaworker.CarrierConfig, error) {
	f.t.Error("minted TURN credentials for a call that no carrier can take")
	return mediaworker.CarrierConfig{}, context.Canceled
}

func TestColdCarrierPrefersReadyWorker(t *testing.T) {
	store := sessionstore.NewMemory()
	w, _ := newWakeCreateWorker(t, store)
	p := controlForWakeTest(t, store, w)
	p.config.CarrierCredentials = unexpectedCarrierMint{t}
	in := eligibleColdInput(t)
	key := mediaworker.NewCreateKey()
	res, err := store.ReserveWake(t.Context(), in.WakeRequest(key), 10*time.Second)
	require.NoError(t, err)
	in.Wake = &res
	_, err = p.publicCreate(t.Context(), key, in)
	require.ErrorIs(t, err, mediaworker.ErrCreatePending) // fixture drops a successful warm reply
	answer, err := p.publicCreate(t.Context(), key, in)
	require.NoError(t, err)
	require.Equal(t, 1, w.calls)
	require.False(t, sessionstore.IsCarrierCall(answer.ID))
}

func TestColdCarrierAdmissionReservesFirstCallBudget(t *testing.T) {
	p, _, server := fixedCarrierAdmission(t, sessionstore.NewMemory(), 14*time.Minute-5*time.Second, nil)
	p.config.CarrierCredentials = unexpectedCarrierMint{t}
	var log bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(old)
	in := eligibleColdInput(t)
	in.Wake = &sessionstore.WakeReservation{Generation: "wake"}
	w, _, err := p.coldPlacement(t.Context(), in)
	require.ErrorIs(t, err, ErrNoTarget, "leave the call waiting for the media host")
	require.Nil(t, w)
	require.Zero(t, server.AllocationCount())
	require.Contains(t, log.String(), "too little function time left")
}

func TestOrdinaryPlacementExcludesJoinedCarrierWorker(t *testing.T) {
	p, _, _, _ := relayFailurePlane(t, sessionstore.NewMemory())
	p.config.CarrierCredentials = StaticCarrierCredentials{}
	p.config.CarrierWorker = "a"
	require.True(t, p.relayPairLocked(p.workers["a"], "r1"))
	_, _, err := p.Create(t.Context(), "offer", "a")
	require.ErrorIs(t, err, ErrNoTarget)
	id, _, err := p.Create(t.Context(), "offer", "")
	require.NoError(t, err)
	lease, err := p.store.Get(t.Context(), id)
	require.NoError(t, err)
	require.Equal(t, "b", lease.Worker.Name)
	p.mu.Lock()
	p.workers["b"].observation.draining = true
	p.mu.Unlock()
	require.False(t, p.AdmissionReady(), "the function alone cannot serve ordinary placement")
}

func TestOrdinaryPlacementWithFunctionLauncher(t *testing.T) {
	p := New(&fakeRelay{}, sessionstore.NewMemory())
	p.ConfigureWorkerRegistration(fixtureCredential, false)
	p.config.CarrierCredentials, p.config.CarrierWorker = StaticCarrierCredentials{}, "function"
	require.NoError(t, p.ConfigureFunctionLauncher(fakeFunctionInvoker(func(context.Context, FunctionInvocation) error {
		t.Fatal("ordinary placement invoked a function")
		return nil
	})))
	names := []string{"function-0123456789abcdef0123456789abcdef", "function-host"}
	for i, name := range names {
		addr := netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(17001+i))
		worker := &fakeWorker{name: name, instance: sessionstore.DialOutInstancePrefix + name, addr: addr, store: p.store, running: map[string]bool{}}
		require.NoError(t, p.register(name, addr, worker, worker.instance, "", true))
		p.workers[name].carrierCapable = true
	}
	_, _, err := p.Create(t.Context(), "offer", names[0])
	require.ErrorIs(t, err, ErrNoTarget)
	id, _, err := p.Create(t.Context(), "offer", "")
	require.NoError(t, err)
	lease, err := p.store.Get(t.Context(), id)
	require.NoError(t, err)
	require.True(t, lease.Worker.DialOut())
	require.Equal(t, names[1], lease.Worker.Name)
}
