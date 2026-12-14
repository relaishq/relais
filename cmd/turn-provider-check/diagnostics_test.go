//go:build turnspike

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/pion/stun/v4"
	"github.com/stretchr/testify/require"
)

func TestMintDiagnosticsRedactProviderFields(t *testing.T) {
	for _, shape := range []string{"errors", "error", "flat"} {
		t.Run(shape, func(t *testing.T) {
			line := "TTL too short " + fakeID + " " + fakeToken + " " + url.PathEscape(fakeUser) + " " + fakePassword + " echoed-name"
			detail := map[string]any{"code": 1005, "message": line}
			body := map[string]any{"username": "echoed-name"}
			switch shape {
			case "errors":
				body["errors"] = []any{detail}
			case "error":
				body["error"] = detail
			case "flat":
				body["errorDescription"] = line
				body["errorCode"] = 1005
			}
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(400); _ = json.NewEncoder(w).Encode(body) }))
			defer api.Close()
			p := newFixture(t, "udp4", "127.0.0.1:0").provider
			p.diag = &diagnostics{}
			_, err := p.mint(t.Context(), 120)
			require.NoError(t, err)
			p.base, p.label = api.URL, "expiry"
			_, err = p.mint(t.Context(), 15)
			require.EqualError(t, err, "mint HTTP 400 (requested TTL 15s)")
			require.Len(t, p.diag.Mints, 2)
			require.Equal(t, mintRecord{Probe: "expiry", TTL: 15, HTTP: 400, ProviderCode: "1005", ProviderMessage: "TTL too short [redacted] [redacted] [redacted] [redacted] [redacted]"}, p.diag.Mints[1])
		})
	}
}

// Respond on the wire. An anonymous error without NONCE is normally reduced
// to an attribute lookup failure by the client. A routine 401 must also not
// be blamed for a subsequent authenticated transaction's silence.
func TestAllocateDiagnosesWirePhase(t *testing.T) {
	for _, tc := range []struct {
		auth bool
		code int
	}{{false, 508}, {true, 401}, {true, 437}, {true, 438}, {true, 441}, {true, 486}, {true, 0}} {
		t.Run(fmt.Sprintf("auth=%v/code=%d", tc.auth, tc.code), func(t *testing.T) {
			s, err := net.ListenPacket("udp4", "127.0.0.1:0")
			require.NoError(t, err)
			done := make(chan struct{})
			go func() {
				defer close(done)
				var b [2048]byte
				for {
					n, peer, err := s.ReadFrom(b[:])
					if err != nil {
						return
					}
					m := &stun.Message{Raw: b[:n]}
					if m.Decode() != nil || m.Type.Method != stun.MethodAllocate {
						continue
					}
					setters := []stun.Setter{stun.NewTransactionIDSetter(m.TransactionID), stun.NewType(stun.MethodAllocate, stun.ClassErrorResponse)}
					code := tc.code
					if tc.auth && !m.Contains(stun.AttrUsername) {
						code = 401
						setters = append(setters, stun.NewNonce("hidden-test-nonce"), stun.NewRealm("hidden-test-realm"))
					}
					if code == 0 {
						continue
					}
					setters = append(setters, &stun.ErrorCodeAttribute{Code: stun.ErrorCode(code), Reason: []byte(fakePassword)})
					msg := stun.MustBuild(setters...)
					_, _ = s.WriteTo(msg.Raw, peer)
				}
			}()
			defer func() { _ = s.Close(); <-done }()
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			d := &diagnostics{}
			_, _, err = allocate(ctx, credentials{turn: s.LocalAddr().String(), user: fakeUser, password: fakePassword, diag: d, label: "test"}, "udp4")
			require.Error(t, err)
			require.Len(t, d.Allocations, 1)
			r := d.Allocations[0]
			wantStage := "challenge"
			if tc.auth {
				wantStage = "authenticated_allocate"
				require.Equal(t, 401, r.Challenge)
			}
			require.Equal(t, wantStage, r.Stage)
			require.Equal(t, tc.code, r.Code)
			require.Equal(t, "IPv4", r.ServerFamily)
			require.NotNil(t, r.LocalReused)
			require.False(t, *r.LocalReused)
			if tc.code == 0 {
				require.Equal(t, "timeout", r.Kind)
			} else {
				require.Equal(t, "stun", r.Kind)
			}
			require.NotContains(t, err.Error(), fakePassword)
		})
	}
}

func TestDialFailuresDistinguishResolutionRouteAndSocket(t *testing.T) {
	for _, tc := range []struct {
		err         error
		stage, kind string
	}{
		{&net.DNSError{IsNotFound: true}, "dns", "resolution"},
		{&net.DNSError{IsTimeout: true}, "dns", "timeout"},
		{&net.OpError{Op: "dial", Err: syscall.ENETUNREACH}, "socket", "no_route"},
		{&net.OpError{Op: "dial", Err: syscall.EADDRNOTAVAIL}, "socket", "socket"},
	} {
		f := dialFailure(t.Context(), "udp6", tc.err)
		require.Equal(t, tc.stage, f.stage)
		require.Equal(t, tc.kind, f.kind)
		require.Zero(t, f.code)
	}
}

func TestLocalEndpointAndTupleReuseAreDistinct(t *testing.T) {
	d := &diagnostics{}
	local := netip.MustParseAddrPort("127.0.0.1:3333")
	for i, port := range []uint16{4000, 4001, 4000} {
		r := &allocationRecord{}
		d.socket(r, local, netip.AddrPortFrom(local.Addr(), port))
		require.Equal(t, i > 0, *r.LocalReused)
		require.Equal(t, i == 2, *r.TupleReused)
	}
}

func TestOperatorOnlyRunsSelectedProbes(t *testing.T) {
	f := newFixture(t, "udp6", "[::1]:0")
	path := filepath.Join(t.TempDir(), "report")
	var out bytes.Buffer
	require.NoError(t, run([]string{"-only", "ipv6", "-provider-env", f.keyPath, "-provider-base", f.base, "-out", path}, &out))
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	var r report
	require.NoError(t, json.Unmarshal(b, &r))
	require.Empty(t, r.Trials)
	require.Equal(t, []string{"ipv6"}, r.Selected)
	require.Len(t, r.Diagnostics.Mints, 1)
	require.Len(t, r.Diagnostics.Allocations, 1)
	require.Equal(t, "IPv6", r.Diagnostics.Allocations[0].ServerFamily)
	require.Equal(t, "ipv6", r.Diagnostics.Allocations[0].Probe)
	require.Equal(t, "IPv4", r.IPv6.Relayed)

	f = newFixture(t, "udp4", "127.0.0.1:0")
	r = measure(t.Context(), f.provider, t.TempDir(), "", []string{"revoke"}, 120)
	require.Len(t, r.Trials, 1)
	require.Empty(t, r.Trials[0].Error)
	require.Len(t, r.Diagnostics.Mints, 1)
	require.Len(t, r.Diagnostics.Allocations, 2)
	require.Equal(t, "revoke-fresh", r.Diagnostics.Allocations[1].Probe)
	require.Equal(t, 400, r.Diagnostics.Allocations[0].Permission[1].Code)
}

func TestInvalidSelectionAndTTLBeforeReadingFile(t *testing.T) {
	for _, args := range [][]string{{"-only", "change,change"}, {"-only", "unknown"}, {"-only", ""}, {"-expiry-ttl", "0"}, {"-expiry-ttl", "301"}} {
		var w bytes.Buffer
		err := run(args, &w)
		require.Error(t, err)
		require.Contains(t, err.Error(), args[0])
	}
}

func TestMissingIPv6RouteSkipsBeforeMint(t *testing.T) {
	p := provider{diag: &diagnostics{}}
	r := probeFamilies(t.Context(), p, true)
	require.Equal(t, ipv6NoRoute, r.Status)
	require.Empty(t, r.Error)
	require.Empty(t, p.diag.Mints)
	require.Empty(t, p.diag.Allocations)
	result := report{Selected: []string{"ipv6"}, Diagnostics: p.diag, IPv6: r}
	var w bytes.Buffer
	require.NoError(t, result.summary(&w, nil))
	require.Contains(t, w.String(), ipv6NoRoute)
	result.IPv6 = addressProbe{Error: "authenticated_allocate TURN 486"}
	require.EqualError(t, result.summary(&w, nil), "partial measurements recorded")
}

func TestBrowserReportsCurrentPhaseOnTimeout(t *testing.T) {
	binary := os.Getenv("RELAIS_TURN_FIXTURE_CHROME")
	if binary == "" {
		t.Skip("requires a local headless browser")
	}
	for i, name := range []string{"gather", "connect", "audio"} {
		t.Run(name, func(t *testing.T) {
			// Serve a page that reaches this phase and then stalls. All HTTP,
			// CDP and TURN traffic stays on loopback.
			original := chromeJS
			chromeJS = fmt.Sprintf("window.probeStep = %d;", i+1)
			t.Cleanup(func() { chromeJS = original })
			f := newFixture(t, "udp4", "127.0.0.1:0")
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			err := chromeCall(ctx, f.provider, t.TempDir(), binary)
			require.Error(t, err)
			require.Regexp(t, "^chrome "+name+` timeout \(limit [0-9]+ ms\)$`, err.Error())
		})
	}
}
