package controlplane

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/redistestenv"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/relaishq/relais/pkg/storage"
	"github.com/stretchr/testify/require"
)

func admitReplacementBeforeCleanup(t *testing.T, store sessionstore.Store) sessionstore.Lease {
	t.Helper()
	ctx := t.Context()
	require.NoError(t, store.(sessionstore.UsageJournal).ConfigureUsage(time.Hour))
	first, a, b, r := setup(t)
	first.store, a.store, b.store = store, store, store
	relay := &unavailableCleanupRelay{terminalTenureRelay: &terminalTenureRelay{fakeRelay: r}, blocked: true}
	first.SetRelay(relay)
	authorizeLongControl(t, first)
	id, _, err := first.Create(ctx, "old", "a")
	require.NoError(t, err)
	old, err := store.Get(ctx, id)
	require.NoError(t, err)
	_, err = store.Renew(ctx, old, time.Millisecond)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		first.reconcileOwnership(ctx)
		return first.lostCount == 1
	}, 3*time.Second, 10*time.Millisecond)
	a.next = 0
	reused, _, err := first.Create(ctx, "replacement", "a")
	require.NoError(t, err)
	require.Equal(t, id, reused)
	// Shorten the test's wait for the abandoned lease without releasing it.
	_, err = store.(sessionstore.ControlStore).RenewControl(ctx, first.restart.guard.Load().lease, 250*time.Millisecond)
	require.NoError(t, err)
	return old
}

func checkUsageAfterControlExit(t *testing.T, store sessionstore.Store, old sessionstore.Lease) {
	t.Helper()
	ctx := t.Context()
	j := store.(sessionstore.CleanupJournal)
	report, err := store.(sessionstore.UsageJournal).UsagePeak(ctx, true)
	require.NoError(t, err)
	require.True(t, report.Current.Complete)
	require.Equal(t, 1, *report.Current.Peak)
	require.EqualValues(t, 3, report.Current.Watermark)
	var successor sessionstore.ControlLease
	require.Eventually(t, func() bool {
		successor, err = j.ClaimControl(ctx, "successor", 10*time.Second)
		return !errors.Is(err, sessionstore.ErrLeaseHeld)
	}, 3*time.Second, 10*time.Millisecond)
	require.NoError(t, err)
	debts, err := j.CleanupRecords(ctx, successor)
	require.NoError(t, err)
	require.Contains(t, debts, (observedCleanup{Lease: old}).key())
	live, err := store.(sessionstore.MembershipJournal).LiveTenures(ctx, successor)
	require.NoError(t, err)
	require.Len(t, live, 1)
	require.Equal(t, old.SessionID, live[0].SessionID)
	require.NotEqual(t, old.Epoch, live[0].Epoch)
}

func TestUsageControlLossKeepsReplacementAndCleanupIndependent(t *testing.T) {
	t.Run("memory", func(t *testing.T) {
		s := sessionstore.NewMemory()
		old := admitReplacementBeforeCleanup(t, s)
		checkUsageAfterControlExit(t, s, old)
	})
	t.Run("redis", func(t *testing.T) {
		addr := redistestenv.Address(t)
		if addr == "" {
			t.Skip("requires dedicated Redis")
		}
		prefix := "usage-crash:" + rand.Text() + ":"
		receipt := filepath.Join(t.TempDir(), "old-tenure.json")
		cmd := exec.Command(os.Args[0], "-test.run=^TestUsageControllerCrashChild$", "-test.timeout=30s")
		cmd.Env = append(os.Environ(), "RELAIS_USAGE_TEST_PREFIX="+prefix, "RELAIS_USAGE_TEST_RECEIPT="+receipt)
		output, err := cmd.CombinedOutput()
		var exit *exec.ExitError
		require.ErrorAs(t, err, &exit, string(output))
		require.Equal(t, 75, exit.ExitCode(), string(output))
		data, err := os.ReadFile(receipt)
		require.NoError(t, err)
		var old sessionstore.Lease
		require.NoError(t, json.Unmarshal(data, &old))
		s, err := sessionstore.NewRedis(t.Context(), storage.RedisConfig{Addr: addr, Prefix: prefix}, make([]byte, 32))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, s.Close()) })
		require.NoError(t, s.ConfigureUsage(time.Hour))
		checkUsageAfterControlExit(t, s, old)
	})
}

func TestUsageControllerCrashChild(t *testing.T) {
	prefix := os.Getenv("RELAIS_USAGE_TEST_PREFIX")
	if prefix == "" {
		t.Skip("subprocess fixture")
	}
	s, err := sessionstore.NewRedis(t.Context(), storage.RedisConfig{Addr: redistestenv.Address(t), Prefix: prefix}, make([]byte, 32))
	require.NoError(t, err)
	old := admitReplacementBeforeCleanup(t, s)
	data, err := json.Marshal(old)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(os.Getenv("RELAIS_USAGE_TEST_RECEIPT"), data, 0600))
	os.Exit(75) // Exit with pending cleanup and without running control shutdown.
}
