//go:build turnspike

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/stun/v4"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/relay"
	"github.com/relaishq/relais/pkg/sessionstore"
)

const coldID = "turn:cold"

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

type carrier struct {
	a                         *allocation
	worker                    *mediaworker.Worker
	plane                     *controlplane.Plane
	store                     *sessionstore.Memory
	r1                        *relay.Relay
	r1HTTP                    *httptest.Server
	r1API                     *controlplane.RemoteRelay
	leg                       *net.UDPConn
	readers                   sync.WaitGroup
	mu                        sync.Mutex
	id, pwd, failure          string
	answer, check, nomination time.Time
	permission                time.Duration
	nominated                 chan struct{}
}

func relayEpoch(ctx context.Context, store *sessionstore.Memory, id string) (uint64, error) {
	lease, err := store.ClaimRelay(ctx, id, sessionstore.RelayProcess{Owner: id, PID: 1, Start: "probe", Host: "local", Namespace: "probe", Executable: "probe"}, time.Minute)
	if err != nil {
		return 0, err
	}
	_, err = store.ActivateRelay(ctx, lease)
	return lease.Epoch, err
}

// Only the carrier is enrolled at placement. In the change trial R1 becomes
// eligible after the caller has received audio through the provider.
func startCarrier(ctx context.Context, a *allocation, eligible func(netip.Addr) bool, r1Bind netip.Addr) (*carrier, error) {
	f := &carrier{a: a, store: sessionstore.NewMemory(), nominated: make(chan struct{})}
	leg, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return nil, errors.New("carrier socket unavailable")
	}
	f.leg = leg
	ok := false
	defer func() {
		if !ok {
			f.close()
		}
	}()
	public, legAddr := tuple(a.LocalAddr()), tuple(leg.LocalAddr())
	cfg := mediaworker.Config{Name: "worker", Relay: &mediaworker.RelayConfig{Addr: legAddr, PublicAddr: public, Owners: f.store}}
	f.worker, err = mediaworker.New(mediaworker.SpikeD1Config(cfg, *a.control.mapped.Load(), eligible))
	if err != nil {
		return nil, errors.New("carrier worker setup failed")
	}
	epoch, err := relayEpoch(ctx, f.store, coldID)
	if err != nil {
		return nil, errors.New("carrier registration failed")
	}
	cold := coldSlot{relay.RelayStatus{Slot: coldID, Instance: coldID, Private: legAddr, Public: public, Continuity: &relay.ContinuityStatus{Epoch: epoch}}}
	f.plane = controlplane.New(cold, f.store)
	bindings := []controlplane.RelayBinding{{Slot: mediaworker.RelaySlot{ID: coldID}, Relay: cold}}
	if r1Bind.IsValid() {
		epoch, err := relayEpoch(ctx, f.store, "r1")
		if err != nil {
			return nil, errors.New("R1 registration failed")
		}
		f.r1, err = relay.New(relay.Config{Owners: f.store, SlotID: "r1", InstanceID: "r1", PublicAddr: netip.AddrPortFrom(r1Bind, 0).String(), Continuity: &relay.ContinuityStatus{Epoch: epoch}})
		if err != nil {
			return nil, errors.New("R1 setup failed")
		}
		f.r1HTTP = httptest.NewServer(f.r1.PrivateHandler())
		f.r1API = &controlplane.RemoteRelay{URL: f.r1HTTP.URL, Client: f.r1HTTP.Client()}
		bindings = append(bindings, controlplane.RelayBinding{Slot: mediaworker.RelaySlot{ID: "r1"}, Relay: f.r1API})
	}
	reg := controlplane.RelayWorkerRegistry{Slot: coldID}
	if f.plane.Register("worker", f.worker.LocalAddr(), f.worker) != nil {
		return nil, errors.New("worker registration failed")
	}
	if f.plane.ConfigureRelaySet(ctx, bindings) != nil {
		return nil, errors.New("relay set configuration failed")
	}
	if f.plane.SpikeTurnBounds(3*time.Second, 5*time.Second, f.worker.SpikePendingCheck) != nil {
		return nil, errors.New("change timeout configuration failed")
	}
	if reg.Sync(ctx, f.plane, cold) != nil {
		return nil, errors.New("carrier enrollment failed")
	}
	f.readers.Go(f.receive)
	f.readers.Go(f.send)
	ok = true
	return f, nil
}

func (f *carrier) receive() {
	b := make([]byte, 65536)
	for {
		n, addr, err := f.a.ReadFrom(b)
		if err != nil {
			return
		}
		if stun.IsMessage(b[:n]) {
			m := &stun.Message{Raw: b[:n]}
			if m.Decode() == nil && m.Type == stun.BindingRequest && m.Contains(stun.AttrPriority) {
				f.mu.Lock()
				if !f.answer.IsZero() && f.check.IsZero() && stun.NewShortTermIntegrity(f.pwd).Check(m) == nil {
					f.check = time.Now()
				}
				f.mu.Unlock()
			}
		}
		_, _ = f.leg.WriteToUDPAddrPort(append(relay.AppendHeader(nil, tuple(addr)), b[:n]...), f.worker.LocalAddr())
	}
}

func (f *carrier) send() {
	b := make([]byte, 65536)
	for {
		n, src, err := f.leg.ReadFromUDPAddrPort(b)
		if err != nil {
			return
		}
		if src != f.worker.LocalAddr() {
			continue
		}
		peer, raw, err := relay.ParseHeader(b[:n])
		if err != nil {
			continue
		}
		send := func(payload []byte) error { _, err := f.a.WriteTo(payload, net.UDPAddrFromAddrPort(peer)); return err }
		if stun.IsMessage(raw) && raw[0] <= 1 {
			_ = send(raw)
		} else {
			_ = f.worker.SpikeBridgeSend(peer, raw, send)
		}
	}
}

func (f *carrier) close() {
	_ = f.leg.Close()
	_ = f.a.SetReadDeadline(time.Now())
	f.readers.Wait()
	if f.worker != nil {
		_ = f.worker.Close()
	}
	if f.r1HTTP != nil {
		f.r1HTTP.Close()
	}
	if f.r1 != nil {
		_ = f.r1.Close()
	}
}

// The Pion harness owns the caller socket and gathers host candidates. Add
// the actual mapped candidate discovered on that socket to the same transport.
func addMapped(offer string, mapped netip.AddrPort) string {
	lines := strings.Split(offer, "\r\n")
	for i, line := range lines {
		if strings.HasPrefix(line, "a=candidate:") {
			fields := strings.Fields(line)
			if len(fields) < 8 {
				continue
			}
			lines[i] = fmt.Sprintf("%s\r\na=candidate:687 1 udp 1694498815 %s %d typ srflx raddr %s rport %s", line, mapped.Addr(), mapped.Port(), fields[4], fields[5])
			break
		}
	}
	return strings.Join(lines, "\r\n")
}

func (f *carrier) handler(ctx context.Context, eligible func(netip.Addr) bool, mapped netip.AddrPort) http.Handler {
	next := f.plane.Handler()
	var offered atomic.Bool
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/calls" {
			next.ServeHTTP(w, r)
			return
		}
		if !offered.CompareAndSwap(false, true) {
			http.Error(w, "allocation already used for an offer", http.StatusConflict)
			return
		}
		fail := func(s string) {
			f.mu.Lock()
			f.failure = s
			f.mu.Unlock()
			http.Error(w, s, http.StatusUnprocessableEntity)
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
		if err != nil {
			fail("invalid offer")
			return
		}
		offer := string(body)
		if mapped.IsValid() {
			offer = addMapped(offer, mapped)
		}
		peers, err := mediaworker.SpikeOfferPeers(offer, eligible)
		if err != nil {
			fail("no eligible offered IPv4 peer")
			return
		}
		start := time.Now()
		if err = f.a.permission(ctx, peers...); err != nil {
			fail(err.Error())
			return
		}
		f.mu.Lock()
		f.permission = time.Since(start)
		f.mu.Unlock()
		r.Body = io.NopCloser(strings.NewReader(offer))
		r.ContentLength = int64(len(offer))
		reply := httptest.NewRecorder()
		next.ServeHTTP(reply, r)
		if reply.Code != 201 {
			fail("cold placement refused")
			return
		}
		if r.Header.Get("Relais-Relay-Change") == "true" && (reply.Header().Get("Relais-Relay-Change") != "true" || reply.Header().Get("Relais-Media-Progress") != "true") {
			fail("cold capabilities missing")
			return
		}
		var pwd string
		for line := range strings.SplitSeq(reply.Body.String(), "\r\n") {
			if strings.HasPrefix(line, "a=ice-pwd:") {
				pwd = strings.TrimPrefix(line, "a=ice-pwd:")
				break
			}
		}
		if pwd == "" || !bytes.Contains(reply.Body.Bytes(), []byte(" typ relay")) {
			fail("invalid carrier answer")
			return
		}
		for k, v := range reply.Header() {
			w.Header()[k] = v
		}
		id := strings.TrimPrefix(reply.Header().Get("Location"), "/calls/")
		start = time.Now()
		f.mu.Lock()
		f.answer, f.pwd, f.id = start, pwd, id
		f.mu.Unlock()
		f.readers.Go(func() {
			defer close(f.nominated)
			// The worker's nomination budget starts at this commit and ends
			// the session when it expires; the allocation is this check's own.
			result, err := f.worker.CommitCarrierAnswer(id)
			if err == nil {
				err = result.Wait(ctx)
			}
			if err != nil {
				_ = f.a.Close()
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if err == nil {
				f.nomination = time.Now()
			} else {
				f.failure = "cold nomination failed"
			}
		})
		w.WriteHeader(201)
		_, _ = w.Write(reply.Body.Bytes())
	})
}

func (f *carrier) change(ctx context.Context, id string) error {
	same, err := f.worker.SpikeSameAssociation(id)
	if err != nil || !same(true) {
		return errors.New("missing controlled carrier association")
	}
	reg := controlplane.RelayWorkerRegistry{Slot: "r1"}
	if reg.Sync(ctx, f.plane, f.r1API) != nil {
		return errors.New("R1 enrollment failed")
	}
	if f.plane.ChangeRelay(ctx, id, "r1") != nil {
		return errors.New("carrier to R1 change failed")
	}
	at, rec, err := f.store.RelayConfirmation(ctx, id)
	if err != nil || at.Slot != "r1" || at.Generation != 1 || !rec.Confirmed(at) || rec.Mode != sessionstore.RelayConfirmDecode || len(rec.Attempt.Required) != 2 || !slices.Equal(rec.Attempt.Decoded, rec.Attempt.Required) || !same(false) {
		return errors.New("R1 decode confirmation or DTLS continuity missing")
	}
	return nil
}
