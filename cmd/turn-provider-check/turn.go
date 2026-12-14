//go:build turnspike

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/pion/logging"
	"github.com/pion/stun/v4"
	"github.com/pion/turn/v5"
)

// A connected UDP socket pins the family, route and remote endpoint. Adapt
// its Write method to the PacketConn interface used by the TURN client.
type controlSocket struct {
	*net.UDPConn
	mapped atomic.Pointer[netip.AddrPort]
	// Track only the current Allocate or CreatePermission transaction. Ignore
	// media, retransmits and responses to other transaction IDs.
	mu                       sync.Mutex
	tx                       [stun.TransactionIDSize]byte
	sent                     time.Time
	stage                    string
	code, challengeCode      int
	socketErr                bool
	challenge, authenticated time.Duration
}

func (s *controlSocket) WriteTo(b []byte, _ net.Addr) (int, error) {
	if stun.IsMessage(b) {
		m := &stun.Message{Raw: b}
		if m.Decode() == nil && m.Type.Class == stun.ClassRequest &&
			(m.Type.Method == stun.MethodAllocate || m.Type.Method == stun.MethodCreatePermission) {
			s.mu.Lock()
			if s.tx != m.TransactionID || s.sent.IsZero() {
				s.tx, s.sent, s.code, s.socketErr = m.TransactionID, time.Now(), 0, false
				switch {
				case m.Type.Method == stun.MethodCreatePermission:
					s.stage = "create_permission"
				case m.Contains(stun.AttrUsername):
					s.stage = "authenticated_allocate"
				default:
					s.stage = "challenge"
				}
			}
			s.mu.Unlock()
		}
	}
	n, err := s.Write(b)
	if err != nil && !errors.Is(err, net.ErrClosed) {
		s.mu.Lock()
		s.socketErr = true
		s.mu.Unlock()
	}
	return n, err
}

func (s *controlSocket) ReadFrom(b []byte) (int, net.Addr, error) {
	n, peer, err := s.UDPConn.ReadFrom(b)
	if err != nil {
		if !errors.Is(err, net.ErrClosed) {
			s.mu.Lock()
			s.socketErr = true
			s.mu.Unlock()
		}
		return n, peer, err
	}
	if !stun.IsMessage(b[:n]) {
		return n, peer, nil
	}
	m := &stun.Message{Raw: b[:n]}
	if m.Decode() != nil || (m.Type.Method != stun.MethodAllocate && m.Type.Method != stun.MethodCreatePermission) {
		return n, peer, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if m.TransactionID != s.tx || s.sent.IsZero() {
		return n, peer, nil
	}
	if m.Type.Class == stun.ClassErrorResponse {
		var code stun.ErrorCodeAttribute
		if code.GetFrom(m) == nil {
			s.code = int(code.Code)
			if s.stage == "challenge" {
				s.challengeCode = s.code
				s.challenge = time.Since(s.sent)
			}
		}
	}
	if m.Type.Method == stun.MethodAllocate && m.Type.Class == stun.ClassSuccessResponse {
		var mapped stun.XORMappedAddress
		if mapped.GetFrom(m) == nil {
			s.authenticated = time.Since(s.sent)
			addr := (&net.UDPAddr{IP: mapped.IP, Port: mapped.Port}).AddrPort()
			s.mapped.Store(&addr)
		}
	}
	return n, peer, nil
}

type allocation struct {
	net.PacketConn
	client  *turn.Client
	control *controlSocket
	record  *allocationRecord
	stop    func() bool
}

type turnFailure struct {
	stage, kind string
	code        int
}

func (e *turnFailure) Error() string {
	if e.code != 0 {
		return fmt.Sprintf("%s TURN %d", e.stage, e.code)
	}
	return e.stage + " " + e.kind
}

func classifyTURN(ctx context.Context, stage string, err error, code int, socketErr bool) *turnFailure {
	f := &turnFailure{stage: stage, kind: "protocol", code: code}
	var response *stun.TurnError
	var netErr net.Error
	var socket *net.OpError
	if errors.As(err, &response) {
		f.code = int(response.ErrorCodeAttr.Code)
	}
	switch {
	case f.code != 0:
		f.kind = "stun"
	case socketErr:
		f.kind = "socket"
	case errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.As(err, &netErr) && netErr.Timeout() || strings.Contains(err.Error(), "all retransmissions failed for"):
		f.kind = "timeout"
	case ctx.Err() != nil:
		f.kind = "cancelled"
	case errors.As(err, &socket):
		f.kind = "socket"
	}
	return f
}

func (a *allocation) permission(ctx context.Context, peers ...net.Addr) error {
	err := a.client.CreatePermission(peers...)
	r := permissionRecord{Kind: "accepted"}
	if err != nil {
		a.control.mu.Lock()
		code := 0
		if a.control.stage == "create_permission" {
			code = a.control.code
		}
		f := classifyTURN(ctx, "create_permission", err, code, a.control.socketErr)
		a.control.mu.Unlock()
		r = permissionRecord{Kind: f.kind, Code: f.code}
		err = f
	}
	a.record.Permission = append(a.record.Permission, r)
	return err
}

func dialFailure(ctx context.Context, family string, err error) *turnFailure {
	stage := "socket"
	var dns *net.DNSError
	var addr *net.AddrError
	if errors.As(err, &dns) || errors.As(err, &addr) && addr.Err == "no suitable address found" {
		stage = "dns"
	}
	f := classifyTURN(ctx, stage, err, 0, false)
	if family == "udp6" && errors.Is(err, syscall.ENETUNREACH) {
		f.kind = "no_route"
	}
	if stage == "dns" && f.kind != "timeout" {
		f.kind = "resolution"
	}
	return f
}

func allocate(ctx context.Context, c credentials, family string) (*allocation, time.Duration, error) {
	r := &allocationRecord{Probe: c.label, Stage: "socket"}
	if c.diag != nil {
		c.diag.Allocations = append(c.diag.Allocations, r)
	}
	d := net.Dialer{ControlContext: func(_ context.Context, network, _ string, _ syscall.RawConn) error {
		switch network {
		case "udp4":
			r.ServerFamily = "IPv4"
		case "udp6":
			r.ServerFamily = "IPv6"
		}
		return nil
	}}
	conn, err := d.DialContext(ctx, family, c.turn)
	fail := func(f *turnFailure) (*allocation, time.Duration, error) {
		r.Stage, r.Kind, r.Code = f.stage, f.kind, f.code
		return nil, 0, f
	}
	if err != nil {
		return fail(dialFailure(ctx, family, err))
	}
	if c.diag != nil {
		c.diag.socket(r, tuple(conn.LocalAddr()), tuple(conn.RemoteAddr()))
	}
	sock := &controlSocket{UDPConn: conn.(*net.UDPConn), stage: "challenge"}
	client, err := turn.NewClient(&turn.ClientConfig{Conn: sock, TURNServerAddr: conn.RemoteAddr().String(), Username: c.user, Password: c.password, RequestedAddressFamily: turn.RequestedAddressFamilyIPv4, LoggerFactory: &logging.DefaultLoggerFactory{Writer: io.Discard}})
	if err != nil {
		_ = conn.Close()
		return fail(classifyTURN(ctx, "socket", err, 0, false))
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close(); client.Close() })
	a := &allocation{client: client, control: sock, record: r, stop: stop}
	if err = client.Listen(); err != nil {
		a.close()
		return fail(classifyTURN(ctx, "socket", err, 0, true))
	}
	start := time.Now()
	a.PacketConn, err = client.Allocate()
	elapsed := time.Since(start)
	sock.mu.Lock()
	r.Challenge = sock.challengeCode
	if err == nil && sock.mapped.Load() == nil {
		err = errors.New("missing mapped address")
	}
	if err != nil {
		f := classifyTURN(ctx, sock.stage, err, sock.code, sock.socketErr)
		sock.mu.Unlock()
		a.close()
		return fail(f)
	}
	sock.mu.Unlock()
	r.Stage = "allocated"
	return a, elapsed, nil
}

func (a *allocation) close() {
	a.stop()
	if a.PacketConn != nil {
		_ = a.Close()
	}
	_ = a.control.Close()
	a.client.Close()
}

func tuple(a net.Addr) netip.AddrPort {
	v := a.(*net.UDPAddr).AddrPort()
	return netip.AddrPortFrom(v.Addr().Unmap(), v.Port())
}

// Gather on the very UDP socket the Pion caller will subsequently use.
func callerSocket(ctx context.Context, server string) (*net.UDPConn, netip.AddrPort, error) {
	var d net.Dialer
	route, err := d.DialContext(ctx, "udp4", server)
	if err != nil {
		return nil, netip.AddrPort{}, errors.New("STUN route unavailable")
	}
	local, remote := route.LocalAddr().(*net.UDPAddr), route.RemoteAddr().(*net.UDPAddr)
	_ = route.Close()
	sock, err := net.ListenUDP("udp4", &net.UDPAddr{IP: local.IP})
	if err != nil {
		return nil, netip.AddrPort{}, errors.New("caller socket unavailable")
	}
	request := stun.MustBuild(stun.TransactionID, stun.BindingRequest)
	var buf [2048]byte
	for _, delay := range []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second} {
		deadline := time.Now().Add(delay)
		if end, ok := ctx.Deadline(); ok && end.Before(deadline) {
			deadline = end
		}
		_ = sock.SetDeadline(deadline)
		if _, err = sock.WriteToUDP(request.Raw, remote); err != nil {
			break
		}
		n, src, err := sock.ReadFromUDP(buf[:])
		if err != nil || tuple(src) != tuple(remote) {
			continue
		}
		m := &stun.Message{Raw: buf[:n]}
		var mapped stun.XORMappedAddress
		if m.Decode() == nil && m.TransactionID == request.TransactionID && m.Type == stun.BindingSuccess && mapped.GetFrom(m) == nil {
			_ = sock.SetDeadline(time.Time{})
			return sock, tuple(&net.UDPAddr{IP: mapped.IP, Port: mapped.Port}), nil
		}
	}
	_ = sock.Close()
	return nil, netip.AddrPort{}, errors.New("caller STUN binding failed")
}
