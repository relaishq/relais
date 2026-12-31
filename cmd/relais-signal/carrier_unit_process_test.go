package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/httpidle"
	"github.com/relaishq/relais/pkg/callharness"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// Control starts the function worker of a cold call as a systemd unit. A SIGKILL
// of control does not end that unit. The call goes on through it, changes to the
// relay when the media host is up, and the unit ends.
// scripts/ci/idle_stop_systemd.sh runs this against its own deployment, whose
// media host boots when this test creates RELAIS_TEST_UNIT_BOOT. The rehearsal of
// the small AWS template also gives RELAIS_TEST_UNIT_LIMIT, control's limit of
// cold calls. The test then makes that many, and one more that waits for the host.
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
	transport := &http.Transport{IdleConnTimeout: httpidle.ClientTimeout, TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}}
	defer transport.CloseIdleConnections()
	limit, limited := 1, os.Getenv("RELAIS_TEST_UNIT_LIMIT")
	if limited != "" {
		limit, err = strconv.Atoi(limited)
		require.NoError(t, err)
	}
	var attempts attemptLog
	harness, err := callharness.Start(callharness.Options{External: &callharness.ExternalTopology{
		SignalingURL: signaling, RelayAddr: netip.MustParseAddrPort(os.Getenv("RELAIS_TEST_UNIT_RELAY")),
		HTTPClient: &http.Client{Transport: attempts.retryCreate(publicCandidate{signalTransportFunc(func(r *http.Request) (*http.Response, error) {
			r = r.Clone(r.Context())
			r.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
			return transport.RoundTrip(r)
		})})}}})
	require.NoError(t, err)
	defer func() { require.NoError(t, harness.Close()) }()

	options := callharness.CallOptions{Worker: -1, RelayChange: true, MediaProgress: true}
	var calls []*callharness.Call
	for range limit {
		call, err := harness.Dial(ctx, options)
		require.NoError(t, err, "%+v", attempts.take())
		require.True(t, sessionstore.IsCarrierCall(call.SessionID()), "the call did not start on the carrier")
		calls = append(calls, call)
	}
	call := calls[0]
	// hears sends 2 s of audio, 100 packets, and requires most of them back.
	hears := func(when string) {
		t.Helper()
		before := audioPackets(call)
		require.NoError(t, call.SendMedia(ctx, 2*time.Second))
		got := audioPackets(call) - before
		require.Greater(t, got, 80, "audio %s", when)
		t.Logf("%d of 100 audio packets came back %s", got, when)
	}
	require.NoError(t, call.SendMedia(ctx, 500*time.Millisecond)) // the start of the call
	hears("on the carrier")
	over := make(chan error, 1)
	var waiting *callharness.Call
	if limited != "" {
		attempts.take()
		go func() {
			var err error
			waiting, err = harness.Dial(ctx, options)
			over <- err
		}()
		time.Sleep(3 * time.Second) // as long as a function worker needs
	}

	control, function := activeUnits(t, "relais-control@*"), activeUnits(t, "relais-function@*")
	require.Len(t, control, 1)
	require.Len(t, function, limit)
	controlPID, functionPID := mainPID(t, control[0]), mainPID(t, function[0])
	cgroup, err := os.ReadFile("/proc/" + functionPID + "/cgroup")
	require.NoError(t, err)
	require.Contains(t, string(cgroup), ":/system.slice/system-relaisfunction.slice/"+function[0], "the slice's weight does not count against control")
	require.NoError(t, exec.CommandContext(ctx, "systemctl", "kill", "--kill-whom=main", "--signal=SIGKILL", control[0]).Run())
	hears("in the 2 s after the kill of control")
	require.Eventually(t, func() bool { pid := mainPID(t, control[0]); return pid != "0" && pid != controlPID }, 10*time.Second, 50*time.Millisecond, "systemd did not start control again")
	hears("with the new control")
	require.Equal(t, functionPID, mainPID(t, function[0]), "the function worker did not survive control")
	require.Equal(t, function, activeUnits(t, "relais-function@*"))
	require.Equal(t, limit, turn.server.AllocationCount(), "a call left the carrier too early, or one over the limit is on it")
	if limited != "" {
		var waits []createAttempt
		require.Eventually(t, func() bool { waits = append(waits, attempts.take()...); return len(waits) > 0 },
			15*time.Second, 50*time.Millisecond, "the call over the limit got no answer that asks for a retry")
		for _, wait := range waits {
			require.Equal(t, http.StatusServiceUnavailable, wait.status, "%+v", waits)
		}
		require.Empty(t, over, "the call over the limit does not wait for the media host")
	}

	require.NoError(t, os.WriteFile(os.Getenv("RELAIS_TEST_UNIT_BOOT"), nil, 0644))
	mediaCtx, stopMedia := context.WithCancel(ctx)
	defer stopMedia()
	media := make(chan error, limit)
	for _, call := range calls {
		go func() { media <- call.SendMedia(mediaCtx, 3*time.Minute) }()
	}
	require.Eventually(t, func() bool {
		return turn.server.AllocationCount() == 0 && len(activeUnits(t, "relais-function@*")) == 0
	},
		90*time.Second, 100*time.Millisecond, "the calls did not leave the carrier")
	stopMedia()
	for range calls {
		require.ErrorIs(t, receive(t, media), context.Canceled)
	}
	hears("on the media host")
	if limited != "" {
		require.NoError(t, receive(t, over), "%+v", attempts.take())
		require.False(t, sessionstore.IsCarrierCall(waiting.SessionID()), "a call over the limit is on the carrier")
		calls = append(calls, waiting)
	}
	require.EqualValues(t, limit, turn.created.Load())
	for _, call := range calls {
		requireOwnMedia(t, ctx, call)
	}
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
