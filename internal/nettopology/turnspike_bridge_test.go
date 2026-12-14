//go:build turnspike

package nettopology

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/pion/stun/v4"
	"github.com/pion/turn/v5"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/relay"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

type carrierFixture struct {
	store   *carrierStore
	worker  *mediaworker.Worker
	client  *turn.Client
	server  *turn.Server
	public  netip.AddrPort
	wire    *carrierWire
	cut     *consentCut
	plane   *controlplane.Plane
	release func() error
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
	wire := &carrierWire{peer: actualPeer}
	controlSock, err := carrierUDP(internet, control)
	require.NoError(t, err)
	gen := &carrierGenerator{
		RelayAddressGeneratorStatic: turn.RelayAddressGeneratorStatic{Address: allocation.Addr().String(), RelayAddress: net.IP(allocation.Addr().AsSlice())},
		open:                        func() (net.PacketConn, error) { return carrierUDP(internet, allocation) },
		wire:                        wire,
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
	sock, err := carrierUDP("", workerIP)
	require.NoError(t, err)
	t.Cleanup(func() { _ = sock.Close() })
	user, pwd, err := turn.GenerateLongTermTURNRESTCredentials(key, "worker", 10*time.Minute)
	require.NoError(t, err)
	client, err := turn.NewClient(&turn.ClientConfig{
		Conn: sock, TURNServerAddr: controlSock.LocalAddr().String(),
		Username: user, Password: pwd, Realm: "fixture",
		RequestedAddressFamily: turn.RequestedAddressFamilyIPv4,
	})
	require.NoError(t, err)
	t.Cleanup(client.Close)
	require.NoError(t, client.Listen())
	a, err := client.Allocate()
	require.NoError(t, err)
	public := udpTuple(a.LocalAddr())
	var mapped netip.AddrPort
	require.Eventually(t, func() bool {
		wire.mu.Lock()
		defer wire.mu.Unlock()
		mapped = wire.mapped
		return mapped.IsValid()
	}, time.Second, time.Millisecond, "Allocate success must contain XOR-MAPPED-ADDRESS")
	if internet != "" {
		require.Equal(t, "192.0.2.3", mapped.Addr().String(), "worker NAT")
	}
	leg, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	legAddr := udpTuple(leg.LocalAddr())
	store := &carrierStore{Memory: sessionstore.NewMemory()}
	w, err := mediaworker.New(mediaworker.SpikeD1Config(mediaworker.Config{Name: "cold", Relay: &mediaworker.RelayConfig{Addr: legAddr, PublicAddr: public, Owners: store}}, mapped, eligible))
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })
	cut := &consentCut{peer: actualPeer, worker: map[[12]byte]bool{}, chrome: map[[12]byte]bool{}}
	var readers sync.WaitGroup
	readers.Go(func() {
		b := make([]byte, 65536)
		for {
			n, addr, e := a.ReadFrom(b)
			if e != nil {
				return
			}
			peer := udpTuple(addr)
			if cut.observe(b[:n], peer, false) {
				continue
			}
			_, _ = leg.WriteToUDPAddrPort(append(relay.AppendHeader(nil, peer), b[:n]...), w.LocalAddr())
		}
	})
	readers.Go(func() {
		b := make([]byte, 65536)
		for {
			n, src, e := leg.ReadFromUDPAddrPort(b)
			if e != nil {
				return
			}
			if src != w.LocalAddr() {
				continue
			}
			peer, raw, e := relay.ParseHeader(b[:n])
			if e != nil {
				continue
			}
			send := func(payload []byte) error {
				cut.observe(payload, peer, true)
				_, err := a.WriteTo(payload, net.UDPAddrFromAddrPort(peer))
				return err
			}
			if len(raw) >= 20 && raw[0] <= 1 && stun.IsMessage(raw) {
				_ = send(raw)
			} else {
				_ = w.SpikeBridgeSend(peer, raw, send)
			}
		}
	})
	release := sync.OnceValue(func() error {
		err := errors.Join(leg.Close(), a.Close())
		readers.Wait()
		return err
	})
	t.Cleanup(func() { _ = release() })
	// Let the real single-slot control handler negotiate and echo capabilities.
	const slot = "turn:cold"
	lease, err := store.ClaimRelay(t.Context(), slot, sessionstore.RelayProcess{Owner: slot, PID: 1, Start: "fixture", Host: "local", Namespace: "fixture", Executable: "fixture"}, time.Hour)
	require.NoError(t, err)
	_, err = store.ActivateRelay(t.Context(), lease)
	require.NoError(t, err)
	cold := coldSlot{relay.RelayStatus{Instance: slot, Private: legAddr, Public: public, Continuity: &relay.ContinuityStatus{Epoch: lease.Epoch}}}
	p := controlplane.New(cold, store)
	require.NoError(t, p.Register("cold", w.LocalAddr(), w))
	bindings := append([]controlplane.RelayBinding{{Slot: mediaworker.RelaySlot{ID: slot}, Relay: cold}}, late...)
	require.NoError(t, p.ConfigureRelaySet(t.Context(), bindings))
	registry := controlplane.RelayWorkerRegistry{Slot: slot}
	require.NoError(t, registry.Sync(t.Context(), p, cold))
	t.Logf("TURN allocation=%s worker-mapped=%s local-leg=%s expected-caller=%s", public, mapped, legAddr, actualPeer)
	return &carrierFixture{
		worker: w, client: client, server: srv, public: public,
		wire: wire, cut: cut, plane: p, release: release, store: store,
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
