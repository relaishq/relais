package main

import (
	"bytes"
	"crypto/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/relaishq/relais/internal/redistestenv"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

func TestStopRelaySlotCommandRequiresRuntimeInventory(t *testing.T) {
	var out bytes.Buffer
	require.ErrorContains(t, runRelayStop(nil, strings.NewReader("{}"), &out), "-inventory")
	for _, tc := range []struct{ body, want string }{
		{`{"slot":"one","members":[]}`, "unknown field"},
		{`{"slot":"one"}{}`, "single relay runtime document"},
	} {
		err := runRelayStop([]string{"-inventory", "unused"}, strings.NewReader(tc.body), &out)
		require.ErrorContains(t, err, tc.want)
		require.Empty(t, out.String())
	}
}

func TestStopRelaySlotChecksAuthorityWithoutSnapshotKey(t *testing.T) {
	addr := redistestenv.Address(t)
	if addr == "" {
		t.Skip("dedicated Redis not configured")
	}
	t.Setenv("RELAIS_SESSIONSTORE_KEY", "")
	inventory := filepath.Join(t.TempDir(), "members.json")
	require.NoError(t, os.WriteFile(inventory, []byte(`[{"instance":"r","socket":"/relay"}]`), 0600))
	plan := `{"slot":"one","generation":"gen","sequence":1,"control":{"holder":"old","epoch":2},"forwarder":"r","epoch":1}`
	var out bytes.Buffer
	err := runRelayStop([]string{"-redis", addr, "-redis-prefix", "stop-cli:" + rand.Text() + ":", "-inventory", inventory}, strings.NewReader(plan), &out)
	require.ErrorIs(t, err, sessionstore.ErrLeaseLost)
	require.Empty(t, out.String())
}
