package workerapp

import (
	"flag"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSplitCheckpointsFollowsAllWorkerBooleanFlags(t *testing.T) {
	flags, _ := newWorkerFlags(Options{})
	flags.VisitAll(func(f *flag.Flag) {
		if value, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && value.IsBoolFlag() {
			t.Run(f.Name, func(t *testing.T) {
				require.True(t, SplitCheckpoints([]string{"-" + f.Name, "-agent-split-checkpoints"}))
				require.False(t, SplitCheckpoints([]string{"-" + f.Name, "-agent-split-checkpoints=false"}))
			})
		}
	})
}

func TestIdleManagedWorkerRequiresRetainedAddresses(t *testing.T) {
	base := []string{"-idle-managed", "-name=a", "-control=http://127.0.0.1:1", "-relay-media=127.0.0.1:24010", "-relay-leg=127.0.0.1:24011"}
	for _, tc := range []struct {
		flags []string
		want  string
	}{
		{nil, "-scale-to-zero-store"},
		{[]string{"-scale-to-zero-store"}, "retained -media"},
		{[]string{"-scale-to-zero-store", "-media=127.0.0.1:24012"}, "retained -http"},
		{[]string{"-scale-to-zero-store", "-media=127.0.0.1:24012", "-connect=dial-out", "-http=127.0.0.1:0"}, "retained -http"},
	} {
		require.ErrorContains(t, Run(t.Context(), append(slices.Clone(base), tc.flags...), Options{}), tc.want)
	}
}
