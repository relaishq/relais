package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/relaishq/relais/pkg/callharness"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// Control starts the function worker of a cold call as a systemd unit. A SIGKILL
// of control does not end that unit. The call goes on through it, changes to the
// relay when the media host is up, and the unit ends.
// scripts/ci/idle_stop_systemd.sh runs this against its own deployment, which
// boots its media host 14 s after the call wakes it.
func TestCarrierFunctionUnit(t *testing.T) {
	signaling := os.Getenv("RELAIS_TEST_UNIT_SIGNALING")
	if signaling == "" {
		t.Skip("run scripts/ci/idle_stop_systemd.sh on a disposable Linux host")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	turn := startCarrierTURNAt(t, os.Getenv("RELAIS_TEST_UNIT_TURN"), carrierSecret)
	pem, err := os.ReadFile(os.Getenv("RELAIS_TEST_UNIT_CERT"))
	require.NoError(t, err)
	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM(pem))
	token, err := os.ReadFile(os.Getenv("RELAIS_TEST_UNIT_TOKEN"))
	require.NoError(t, err)
	transport := &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}}
	defer transport.CloseIdleConnections()
	var calls attemptLog
	harness, err := callharness.Start(callharness.Options{External: &callharness.ExternalTopology{
		SignalingURL: signaling, RelayAddr: netip.MustParseAddrPort(os.Getenv("RELAIS_TEST_UNIT_RELAY")),
		HTTPClient: &http.Client{Transport: calls.retryCreate(publicCandidate{signalTransportFunc(func(r *http.Request) (*http.Response, error) {
			r = r.Clone(r.Context())
			r.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
			return transport.RoundTrip(r)
		})})}}})
	require.NoError(t, err)
	defer func() { require.NoError(t, harness.Close()) }()

	started := time.Now()
	call, err := harness.Dial(ctx, callharness.CallOptions{Worker: -1, RelayChange: true, MediaProgress: true})
	require.NoError(t, err, "%+v", calls.take())
	require.True(t, sessionstore.IsCarrierCall(call.SessionID()), "the call did not start on the carrier")
	mediaCtx, stopMedia := context.WithCancel(ctx)
	media := make(chan error, 1)
	go func() { media <- call.SendMedia(mediaCtx, 3*time.Minute) }()
	hears := func(when string) {
		t.Helper()
		before := audioPackets(call)
		require.Eventually(t, func() bool { return audioPackets(call) > before+25 }, 5*time.Second, 20*time.Millisecond, "no audio %s", when)
		t.Logf("%v after the dial: audio %s", time.Since(started).Round(time.Millisecond), when)
	}
	hears("on the carrier")

	control, function := activeUnits(t, "relais-control@*"), activeUnits(t, "relais-function@*")
	require.Len(t, control, 1)
	require.Len(t, function, 1)
	controlPID, functionPID := mainPID(t, control[0]), mainPID(t, function[0])
	require.NoError(t, exec.CommandContext(ctx, "systemctl", "kill", "--kill-whom=main", "--signal=SIGKILL", control[0]).Run())
	require.Eventually(t, func() bool { pid := mainPID(t, control[0]); return pid != "0" && pid != controlPID }, 10*time.Second, 50*time.Millisecond, "systemd did not start control again")
	hears("after the crash of control")
	require.Equal(t, functionPID, mainPID(t, function[0]), "the function worker did not survive control")

	require.Eventually(t, func() bool {
		return turn.server.AllocationCount() == 0 && len(activeUnits(t, "relais-function@*")) == 0
	},
		90*time.Second, 100*time.Millisecond, "the call did not leave the carrier")
	hears("on the media host")
	require.EqualValues(t, 1, turn.created.Load())
	stopMedia()
	require.ErrorIs(t, receive(t, media), context.Canceled)
	requireOwnMedia(t, ctx, call)
}

// activeUnits lists the running instances that match pattern.
func activeUnits(t *testing.T, pattern string) (names []string) {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "systemctl", "list-units", "--plain", "--no-legend", "--state=active", pattern).Output()
	require.NoError(t, err)
	for line := range strings.Lines(string(out)) {
		names = append(names, strings.Fields(line)[0])
	}
	return names
}

func mainPID(t *testing.T, unit string) string {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "systemctl", "show", "--property=MainPID", "--value", unit).Output()
	require.NoError(t, err)
	return strings.TrimSpace(string(out))
}
