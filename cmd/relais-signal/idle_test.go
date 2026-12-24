package main

import (
	"crypto/tls"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/relaishq/relais/internal/httpidle"
)

// The frontend is a client of control and the activation socket, and a server
// for callers such as relais-load that use Go's default transport.
func TestIdleConnectionsCloseClientFirst(t *testing.T) {
	transport := upstreamTransport()
	launcher := newWakeFrontend("/unused.sock", "http://127.0.0.1:1", transport).launcher.Transport.(*http.Transport)
	for name, client := range map[string]*http.Transport{"control": transport, "activation": launcher} {
		require.Positive(t, client.IdleConnTimeout, name)
		require.GreaterOrEqual(t, httpidle.ServerTimeout, 2*client.IdleConnTimeout, name)
	}
	caller := http.DefaultTransport.(*http.Transport).IdleConnTimeout
	require.GreaterOrEqual(t, newServer(nil, tls.Certificate{}).IdleTimeout, 2*caller)
}
