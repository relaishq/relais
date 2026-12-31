package workerapp

import (
	"context"
	"slices"
	"strings"
	"testing"

	agent "github.com/relaishq/relais/pkg/agent/v2"
	"github.com/stretchr/testify/require"
)

func TestWorkerConnectionModeDefaultsToInbound(t *testing.T) {
	flags, f := newWorkerFlags(Options{})
	if err := flags.Parse(nil); err != nil {
		t.Fatal(err)
	}
	if *f.connect != "inbound" {
		t.Fatal("default connection mode changed")
	}
	if err := flags.Parse([]string{"-connect=dial-out"}); err != nil {
		t.Fatal(err)
	}
	if *f.connect != "dial-out" {
		t.Fatal("dial-out mode not selected")
	}
}
func TestWorkerConnectionModeRejectsInvalidConfiguration(t *testing.T) {

	for _, test := range []struct {
		args []string
		want string
	}{
		{[]string{"-connect=poll"}, "-connect"},
		{[]string{"-connect=dial-out", "-name=a", "-control=http://127.0.0.1:1", "-relay-leg=127.0.0.1:2", "-relay-media=127.0.0.1:3", "-http=0.0.0.0:4"}, "loopback"},
	} {
		err := Run(context.Background(), test.args, Options{})
		if err == nil || !strings.Contains(err.Error(), test.want) {
			t.Fatalf("invalid configuration not rejected: %v", err)
		}
	}

}

func TestFunctionWorkerRejectsExpiredOrUnsupportedProfile(t *testing.T) {
	args := []string{"-connect=dial-out", "-function-lifetime=1s", "-function-started-at=2000-01-01T00:00:00Z"}
	require.ErrorIs(t, Run(t.Context(), args, Options{}), context.DeadlineExceeded)
	// The deadline check comes after the profile check, so these agents pass it.
	custom := Options{DefaultAgent: "custom/v1", Agents: []Registration{{Name: "custom/v1", Factory: func(agent.FactoryArgs) agent.Agent { return nil }}}}
	require.ErrorIs(t, Run(t.Context(), args, custom), context.DeadlineExceeded)
	require.ErrorIs(t, Run(t.Context(), append(slices.Clone(args), "-agent-split-checkpoints"), custom), context.DeadlineExceeded)
	require.ErrorIs(t, Run(t.Context(), append(slices.Clone(args), "-agent=demo"), Options{}), context.DeadlineExceeded)
	for _, flag := range []string{"-connect=inbound", "-bridge-url=ws://127.0.0.1:1"} {
		require.ErrorContains(t, Run(t.Context(), append(slices.Clone(args), flag), Options{}), "function profile")
	}
	model := Options{DefaultAgent: "model/v1", Agents: []Registration{{Name: "model/v1", Model: &ModelBridge{Adapter: declaredAdapter{opusCaps()}}}}}
	require.ErrorContains(t, Run(t.Context(), args, model), "function profile")
	custom.Agents[0].Limits.MaxPendingBytes = 1023
	require.ErrorContains(t, Run(t.Context(), args, custom), "MaxPendingBytes")
	custom.Agents[0].Limits.MaxPendingBytes = 1024
	require.ErrorIs(t, Run(t.Context(), args, custom), context.DeadlineExceeded)
}
