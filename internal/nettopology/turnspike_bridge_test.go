//go:build turnspike

package nettopology

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"

	"github.com/pion/turn/v5"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/relay"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

type carrierBackend interface {
	sessionstore.Store
	sessionstore.CarrierStore
	sessionstore.RelayConfirmations
	sessionstore.RelayOwners
	sessionstore.RelayLeases
}

type carrierFixture struct {
	store  carrierBackend
	worker *mediaworker.Worker
	server *turn.Server
	public netip.AddrPort
	wire   *carrierWire
	cut    *consentCut
	plane  *controlplane.Plane

	signaling http.Handler
}

func carrierUDP(ns string, addr netip.AddrPort) (net.PacketConn, error) {
	if ns == "" {
		return listenCallerSocket(addr)
	}
	return CallerSocketInNamespace(ns, addr)
}

// Run in the worker namespace. Only the server sockets are opened in internet.
// All worker->TURN traffic must therefore traverse the worker's NAT.
func startCarrier(t *testing.T, internet string, control, allocation, workerIP, actualPeer netip.AddrPort, eligible func(netip.Addr) bool, late ...controlplane.RelayBinding) *carrierFixture {
	t.Helper()
	return startCarrierWorker(t, &carrierStore{Memory: sessionstore.NewMemory()}, mediaworker.Config{}, internet, control, allocation, workerIP, actualPeer, eligible, late...)
}

func startCarrierWorker(t *testing.T, store carrierBackend, cfg mediaworker.Config, internet string, control, allocation, workerIP, actualPeer netip.AddrPort, eligible func(netip.Addr) bool, late ...controlplane.RelayBinding) *carrierFixture {
	t.Helper()
	wire := &carrierWire{peer: actualPeer}
	controlSock, err := carrierUDP(internet, control)
	require.NoError(t, err)
	gen := &carrierGenerator{
		RelayAddressGeneratorStatic: turn.RelayAddressGeneratorStatic{Address: allocation.Addr().String(), RelayAddress: net.IP(allocation.Addr().AsSlice())},
		open:                        func() (net.PacketConn, error) { return carrierUDP(internet, allocation) },
		wire:                        wire,
	}
	var reserved net.PacketConn
	if len(late) > 0 {
		reserved, err = carrierUDP(internet, allocation)
		require.NoError(t, err)
		t.Cleanup(func() { _ = reserved.Close() })
		gen.open = func() (net.PacketConn, error) { return reserved, nil }
	}
	const key = "isolated-turn-fixture"
	srv, err := turn.NewServer(turn.ServerConfig{
		Realm:       "fixture",
		AuthHandler: turn.LongTermTURNRESTAuthHandler(key, nil),
		EventHandler: turn.EventHandler{OnAllocationCreated: func(net.Addr, net.Addr, string, string, string, net.Addr, int) {
			wire.mu.Lock()
			defer wire.mu.Unlock()
			wire.creates++
		}, OnAllocationDeleted: func(net.Addr, net.Addr, string, string, string) {
			wire.mu.Lock()
			defer wire.mu.Unlock()
			wire.deleted = time.Now()
			wire.deletes++
		}},
		PacketConnConfigs: []turn.PacketConnConfig{{
			PacketConn:            &turnTap{controlSock, wire.control},
			RelayAddressGenerator: gen,
			PermissionHandler: func(_ net.Addr, ip net.IP) bool {
				a, ok := netip.AddrFromSlice(ip)
				return ok && eligible(a.Unmap())
			},
		}},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Close() })
	user, pwd, err := turn.GenerateLongTermTURNRESTCredentials(key, "worker", 10*time.Minute)
	require.NoError(t, err)
	cut := &consentCut{peer: actualPeer, worker: map[[12]byte]bool{}, chrome: map[[12]byte]bool{}}
	if len(late) > 0 {
		public := udpTuple(reserved.LocalAddr())
		cfg.Name, cfg.ListenAddr = "cold", workerIP.String()
		cfg.Relay = &mediaworker.RelayConfig{Addr: udpTuple(controlSock.LocalAddr()), PublicAddr: public, Owners: store}
		w, err := mediaworker.New(cfg)
		require.NoError(t, err)
		t.Cleanup(func() { _ = w.Close() })
		api := httptest.NewServer(w.PrivateHandler())
		t.Cleanup(api.Close)
		p := controlplane.New(late[0].Relay, store)
		require.NoError(t, p.Register("cold", w.LocalAddr(), &controlplane.RemoteWorker{URL: api.URL, Client: api.Client()}))
		require.NoError(t, p.ConfigureRelaySet(t.Context(), late))
		guard, err := p.SpikeCarrierControl(t.Context())
		require.NoError(t, err)
		mux := http.NewServeMux()
		mux.Handle("/", p.Handler())
		mux.HandleFunc("POST /calls", func(rw http.ResponseWriter, r *http.Request) {
			raw, err := io.ReadAll(http.MaxBytesReader(rw, r.Body, 64<<10))
			if err != nil {
				http.Error(rw, err.Error(), 400)
				return
			}
			id, answer, lease, err := w.SpikeCreateCarrier(r.Context(), string(raw), mediaworker.CarrierConfig{Server: udpTuple(controlSock.LocalAddr()), Username: user, Password: pwd}, eligible, guard)
			if err == nil {
				err = p.SpikeAdoptCarrier(r.Context(), lease)
			}
			if err != nil {
				http.Error(rw, err.Error(), 500)
				return
			}
			rw.Header().Set("Location", "/calls/"+id)
			rw.Header().Set("Content-Type", "application/sdp")
			rw.Header().Set("Relais-Relay-Change", "true")
			rw.Header().Set("Relais-Media-Progress", "true")
			rw.WriteHeader(201)
			_, _ = io.WriteString(rw, answer)
		})
		return &carrierFixture{worker: w, server: srv, public: public, wire: wire, cut: cut, plane: p, store: store, signaling: mux}
	}
	w, legAddr, mapped, release, err := mediaworker.SpikeCarrierFixture(t.Context(),
		mediaworker.Config{Name: "cold", Relay: &mediaworker.RelayConfig{Owners: store}},
		mediaworker.CarrierConfig{Server: udpTuple(controlSock.LocalAddr()), Username: user, Password: pwd},
		workerIP.Addr(), eligible, cut.observe)
	require.NoError(t, err)
	public := w.MediaAddr()
	t.Cleanup(func() { _ = w.Close(); _ = release() })
	if internet != "" {
		require.Equal(t, "192.0.2.3", mapped.Addr().String(), "worker NAT")
	}
	// Let the real single-slot control handler negotiate and echo capabilities.
	const slot = "turn:cold"
	lease, err := store.ClaimRelay(t.Context(), slot, sessionstore.RelayProcess{Owner: slot, PID: 1, Start: "fixture", Host: "local", Namespace: "fixture", Executable: "fixture"}, time.Hour)
	require.NoError(t, err)
	_, err = store.ActivateRelay(t.Context(), lease)
	require.NoError(t, err)
	cold := coldSlot{relay.RelayStatus{Slot: slot, Instance: slot, Private: legAddr, Public: public, Continuity: &relay.ContinuityStatus{Epoch: lease.Epoch}}}
	p := controlplane.New(cold, store)
	require.NoError(t, p.Register("cold", w.LocalAddr(), w))
	bindings := append([]controlplane.RelayBinding{{Slot: mediaworker.RelaySlot{ID: slot}, Relay: cold}}, late...)
	require.NoError(t, p.ConfigureRelaySet(t.Context(), bindings))
	registry := controlplane.RelayWorkerRegistry{Slot: slot}
	require.NoError(t, registry.Sync(t.Context(), p, cold))
	t.Logf("TURN allocation=%s worker-mapped=%s local-leg=%s expected-caller=%s", public, mapped, legAddr, actualPeer)
	return &carrierFixture{
		worker: w, server: srv, public: public,
		wire: wire, cut: cut, plane: p, store: store,
	}
}

type coldSlot struct{ status relay.RelayStatus }

func (s coldSlot) Status(context.Context) (relay.RelayStatus, error) { return s.status, nil }
func (coldSlot) AddWorker(context.Context, netip.AddrPort) error     { return nil }
func (coldSlot) RegisterOwner(context.Context, sessionstore.OwnerID, netip.AddrPort) error {
	return nil
}
func (coldSlot) HoldSession(context.Context, string, netip.AddrPort) error {
	return mediaworker.ErrRelayUnsupported
}
func (coldSlot) MoveSession(string, netip.AddrPort, netip.AddrPort) error {
	return mediaworker.ErrRelayUnsupported
}
func (coldSlot) ReleaseSession(string, netip.AddrPort) (int, error) {
	return 0, mediaworker.ErrRelayUnsupported
}
func (coldSlot) ForgetSession(string) {}

func (f *carrierFixture) handler() http.Handler {
	if f.signaling != nil {
		return f.signaling
	}
	return f.plane.Handler()
}
