package operatorgates

import (
	"testing"
	"time"

	"github.com/relaishq/relais/pkg/operator"
)

// The existing campaigns have a fixed caller duration and five minutes for
// collection, stop and startup. Exercise both sides of their admission boundary.
func TestCampaignWindowsBeforeWorkerReplacement(t *testing.T) {
	for _, tc := range []struct {
		gate  operator.Gate
		media time.Duration
	}{
		{operator.Rollout, 25 * time.Minute},
		{operator.ControlRestart, 25 * time.Minute},
		{operator.UpgradeRollback, 25 * time.Minute},
		{operator.RelayDeploy, 10 * time.Minute},
		{operator.RelayHostLoss, 10 * time.Minute},
	} {
		t.Run(string(tc.gate), func(t *testing.T) {
			now := 3 * time.Minute
			end := now + tc.media + 5*time.Minute
			if got := CampaignDuration(tc.gate); got != tc.media {
				t.Fatalf("media = %v", got)
			}
			for _, d := range []time.Duration{0, -time.Nanosecond} {
				got, fits := CallerWindow(tc.gate, now, end+d)
				if got != end+d || fits != (d == 0) {
					t.Fatalf("end %v, fits %v", got, fits)
				}
			}
		})
	}
}
