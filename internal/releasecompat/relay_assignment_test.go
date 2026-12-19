package releasecompat

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRelayAssignmentContractKeepsLegacyStoreWriters(t *testing.T) {
	m, err := generateFromTree("0.3.2", strings.Repeat("f", 40), "darwin", "arm64")
	require.NoError(t, err)
	// Contract 3 adds the ADR 0016 confirmation record (relay_confirmation and
	// relay_confirmation_state). Contract 4 adds atomic worker retirement for
	// control. Contract 5 retains the terminal slot for named calls.
	// Contract 6 records a create reservation on a worker's new lease.
	// Contract 7 adds pre-lease wake records under key layout 2.
	// Every store participant can read and continue the deployment format.
	// Contract 8 journals a wake and a keyed create atomically.
	// Contract 9 retains the final public decision and encrypted answer under key layout 3.
	// Contract 10 journals exact-tenure terminal cleanup under key layout 4.
	// Contract 11 reserves and publishes managed membership under key layout 5.
	// Contract 12 records usage with managed membership under key layout 6.
	// Contract 13 couples idle proposals to admission under key layout 7.
	// Contract 14 acknowledges usage delivery under key layout 8.
	// Contract 15 fences exact worker retirement receipts under key layout 9.
	// Contract 16 records relay retirement under key layout 10.
	// Contract 17 fences dispatch on retirement stop targets under key layout 11.
	// Contract 18 keys leases and worker indexes by process identity under key layout 12.
	// Contract 19 fences relay routes by control authority; key layout 12 is unchanged.
	// Contract 20 fences TURN carrier admission, recovery and release under key layout 13.
	// Contract 21 clears a relay retirement fence on relaunch evidence; key layout 13 is unchanged.
	// Contract 22 records the idle proposer and commits idle; key layout 13 is unchanged.
	require.Equal(t, 22, m.StoreContract)
	require.Equal(t, 13, m.KeyContract)
	require.Equal(t, 33, m.HTTPContract)
	for role, profiles := range m.Roles {
		for name, profile := range profiles {
			if f, exists := profile.Formats["store_contract"]; exists {
				require.Equal(t, Format{Reads: []int{m.KeyContract}, Writes: []int{m.KeyContract}, Continues: []int{m.KeyContract}}, profile.Formats["redis_keys"], role+"/"+name)
				writes := []int{1}
				continues := []int{1, 4, 6, 7, m.StoreContract}
				if name == "relay-change" {
					writes = []int{3}
					continues = []int{1, 3, 4, 5, 6, 7, m.StoreContract}
				}
				if role == "control" {
					writes = append(writes, 4)
				}
				if name == "relay-change" && (role == "control" || role == "worker") {
					writes = append(writes, 5)
				}
				if role == "worker" {
					writes = append(writes, 6)
				}
				writes = append(writes, m.StoreContract)
				require.Equal(t, writes, f.Writes, role+"/"+name)
				require.Equal(t, continues, f.Continues, role+"/"+name)
				require.Equal(t, []int{1, 3, 4, 5, 6, 7, m.StoreContract}, f.Reads, role+"/"+name)
			}
		}
	}
}

func TestDefaultSignalRequiresReservedCreateContract(t *testing.T) {
	m, err := generateFromTree("0.3.2", strings.Repeat("f", 40), "darwin", "arm64")
	require.NoError(t, err)
	for _, profile := range []string{"default", "wake"} {
		require.Contains(t, m.Roles["signal"][profile].Formats["private_http"].Writes, defaultHTTPContract)
	}
}
