package controlplane

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/relaishq/relais/pkg/sessionstore"
)

func storeLeaseGauge(p *Plane) (float64, bool) {
	for _, sample := range p.metricSamples() {
		if sample.Name == "relais_control_store_lease_healthy" {
			return sample.Value, true
		}
	}
	return 0, false
}

// TestStoreLeaseGaugeFollowsOutage: the default alert reads this gauge. It
// follows the control_store_unavailable outage window, needs no failure
// reporter, and is absent rather than healthy when nothing is known.
func TestStoreLeaseGaugeFollowsOutage(t *testing.T) {
	plain, _, _, _ := setup(t)
	_, present := storeLeaseGauge(plain)
	require.False(t, present, "a plane without a lease store has no store lease to report")

	unknown := NewWithConfig(&fakeRelay{}, sessionstore.NewMemory(), Config{})
	require.NoError(t, unknown.EnableRestart())
	_, present = storeLeaseGauge(unknown)
	require.False(t, present, "before the first lease reply the state is unknown, not healthy")

	store := &interruptedControlRenewal{Memory: sessionstore.NewMemory(), failures: make(chan struct{}, 1)}
	p, _, _ := managedLeasePlaneConfig(t, store, Config{}) // reporting off
	value, present := storeLeaseGauge(p)
	require.True(t, present)
	require.Equal(t, 1.0, value)

	store.fail.Store(true)
	require.Eventually(t, func() bool {
		value, present := storeLeaseGauge(p)
		return present && value == 0
	}, 2*time.Second, 10*time.Millisecond, "a failed lease request opens the outage")

	store.fail.Store(false)
	require.Eventually(t, func() bool {
		value, present := storeLeaseGauge(p)
		return present && value == 1
	}, 2*time.Second, 10*time.Millisecond, "an acknowledged lease request closes the outage")
}
