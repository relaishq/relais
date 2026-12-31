package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/stretchr/testify/require"
)

func TestFunctionUnitStart(t *testing.T) {
	in := controlplane.FunctionInvocation{Name: "function-0123456789abcdef0123456789abcdef", StartedAt: time.Now(), Lifetime: time.Minute}
	for _, tc := range []struct {
		name, script     string
		refused, unknown bool
	}{
		{name: "accepted", script: "exit 0"},
		{name: "refused", script: "exit 4", refused: true},
		{name: "lost reply", script: "exit 1", unknown: true},
		{name: "no answer", script: "exec /bin/sleep 60", unknown: true},
		{name: "no systemctl", refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("PATH", dir)
			t.Setenv("RELAIS_TURN_SHARED_SECRET", "test-control-only")
			if tc.script != "" {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "systemctl"), []byte("#!/bin/sh\nprintf '%s %s\\n' \"$*\" \"${RELAIS_TURN_SHARED_SECRET-}\" >\"$0.call\"\n"+tc.script+"\n"), 0700))
			}
			started := time.Now()
			err := unitInvoker("relais-function@").Invoke(t.Context(), in)
			require.Less(t, time.Since(started), functionUnitStart+5*time.Second)
			require.Equal(t, tc.refused || tc.unknown, err != nil)
			if tc.unknown {
				require.ErrorIs(t, err, controlplane.ErrFunctionInvokeUnknown)
			} else {
				require.NotErrorIs(t, err, controlplane.ErrFunctionInvokeUnknown)
			}
			if tc.script != "" {
				call, err := os.ReadFile(filepath.Join(dir, "systemctl.call"))
				require.NoError(t, err)
				require.Equal(t, "start --no-block --no-ask-password -- relais-function@"+in.Name+".service \n", string(call))
			}
		})
	}
}
