//go:build turnspike

package controlplane

import (
	"testing"
	"time"

	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

func TestTurnSpikeOriginBounds(t *testing.T) {
	var plane Plane
	var observed bool
	check := func(id string, generation uint64) bool { return observed && id == "call" && generation == 1 }
	require.Error(t, plane.SpikeTurnBounds(0, 5*time.Second, check))
	require.Error(t, plane.SpikeTurnBounds(5*time.Second, 3*time.Second, check))
	require.NoError(t, plane.SpikeTurnBounds(time.Second, 4*time.Second, check))
	normal := time.Now().Add(relayPlannedLimit)
	for _, path := range []struct{ from, mode string }{
		{"r1", sessionstore.RelayConfirmDecode}, {"turn:cold", sessionstore.RelayConfirmDelivery},
	} {
		opt := relayAttemptOptions{from: path.from, outer: normal}
		plane.planTurnTrial(&opt, path.mode)
		require.Equal(t, normal, opt.outer)
		require.Equal(t, normal, opt.firstCheckDeadline(normal))
	}
	opt := relayAttemptOptions{from: "turn:cold", outer: normal}
	plane.planTurnTrial(&opt, sessionstore.RelayConfirmDecode)
	first := opt.firstCheckDeadline(normal)
	require.Equal(t, 3*time.Second, opt.outer.Sub(first))
	require.False(t, opt.waitForNomination(first, opt.outer, "call", 1))
	observed = true
	require.True(t, opt.waitForNomination(first, opt.outer, "call", 1))
	require.False(t, opt.waitForNomination(first, opt.outer, "call", 2))
	require.False(t, opt.waitForNomination(opt.outer, opt.outer, "call", 1))
}
