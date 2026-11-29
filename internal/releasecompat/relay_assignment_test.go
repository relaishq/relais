package releasecompat

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRelayAssignmentContractKeepsLegacyStoreWriters(t *testing.T) {
	m, err := Generate("../..", "0.3.2", strings.Repeat("f", 40), "darwin", "arm64")
	require.NoError(t, err)
	// Contract 3 adds the ADR 0016 confirmation record (relay_confirmation and
	// relay_confirmation_state). Contract 4 adds atomic worker retirement for
	// control. Other roles retain their insert and update formats.
	require.Equal(t, 4, m.StoreContract)
	for role, profiles := range m.Roles {
		for name, profile := range profiles {
			if f, exists := profile.Formats["store_contract"]; exists {
				writes := []int{1}
				continues := []int{1, 4}
				if name == "relay-change" {
					writes = []int{3}
					continues = []int{1, 3, 4}
				}
				if role == "control" {
					writes = append(writes, 4)
				}
				require.Equal(t, writes, f.Writes, role+"/"+name)
				require.Equal(t, continues, f.Continues, role+"/"+name)
				require.Contains(t, f.Reads, 3)
			}
		}
	}
}
