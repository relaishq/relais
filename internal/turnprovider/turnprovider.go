// Package turnprovider has what an operator-run check of a real TURN provider
// needs on the caller's side. No released program uses it.
package turnprovider

import (
	"bufio"
	"context"
	"errors"
	"net"
	"net/netip"
	"os"
	"strings"
	"time"

	"github.com/pion/stun/v4"
)

// KeyFile reads the assignments of CF_TURN_KEY_ID and CF_TURN_API_TOKEN. Its
// errors never have the path or a value.
func KeyFile(path string) (keyID, token string, err error) {
	f, err := os.Open(path)
	if err != nil {
		return "", "", errors.New("cannot open provider key file")
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		key, v, ok := strings.Cut(strings.TrimPrefix(line, "export "), "=")
		if !ok {
			continue
		}
		var dst *string
		switch strings.TrimSpace(key) {
		case "CF_TURN_KEY_ID":
			dst = &keyID
		case "CF_TURN_API_TOKEN":
			dst = &token
		default:
			continue
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[0] == v[len(v)-1] {
			v = v[1 : len(v)-1]
		}
		if *dst != "" || v == "" || strings.ContainsAny(v, " \t\r\n") {
			return "", "", errors.New("invalid provider key file")
		}
		*dst = v
	}
	if sc.Err() != nil || keyID == "" || token == "" {
		return "", "", errors.New("provider key file incomplete")
	}
	return keyID, token, nil
}

// MappedAddress asks a STUN server for the public address of a socket that
// nothing else reads yet.
func MappedAddress(ctx context.Context, sock *net.UDPConn, server *net.UDPAddr) (netip.AddrPort, error) {
	request := stun.MustBuild(stun.TransactionID, stun.BindingRequest)
	var buf [2048]byte
	for _, delay := range []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second} {
		deadline := time.Now().Add(delay)
		if end, ok := ctx.Deadline(); ok && end.Before(deadline) {
			deadline = end
		}
		_ = sock.SetDeadline(deadline)
		if _, err := sock.WriteToUDP(request.Raw, server); err != nil {
			break
		}
		n, src, err := sock.ReadFromUDPAddrPort(buf[:])
		if err != nil || unmap(src) != unmap(server.AddrPort()) {
			continue
		}
		m := &stun.Message{Raw: buf[:n]}
		var mapped stun.XORMappedAddress
		if m.Decode() == nil && m.TransactionID == request.TransactionID && m.Type == stun.BindingSuccess && mapped.GetFrom(m) == nil {
			_ = sock.SetDeadline(time.Time{})
			return unmap((&net.UDPAddr{IP: mapped.IP, Port: mapped.Port}).AddrPort()), nil
		}
	}
	return netip.AddrPort{}, errors.New("caller STUN binding failed")
}

func unmap(a netip.AddrPort) netip.AddrPort { return netip.AddrPortFrom(a.Addr().Unmap(), a.Port()) }
