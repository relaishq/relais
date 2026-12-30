package main

import (
	"context"
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/processrun"
	"github.com/relaishq/relais/internal/workerlink"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/workerapp"
	"github.com/stretchr/testify/require"
)

// Test binary entry point for the real worker CLI in a child process.
func TestLocalFunctionChild(t *testing.T) {
	if os.Getenv("RELAIS_TEST_FUNCTION_CHILD") != "1" {
		t.Skip("worker subprocess only")
	}
	i := slices.Index(os.Args, "--")
	require.NotEqual(t, -1, i)
	require.NoError(t, workerapp.Run(t.Context(), os.Args[i+1:], workerapp.Options{}))
}

func TestLocalFunctionProcessProfile(t *testing.T) {
	addr := standaloneRestartRedis(t)
	t.Setenv("RELAIS_WORKER_CREDENTIAL", rand.Text())
	t.Setenv("RELAIS_SESSIONSTORE_KEY", strings.Repeat("01", 32))
	t.Setenv("RELAIS_WORKER_MEDIA", "127.0.0.1:0")
	t.Setenv("RELAIS_RELAY_LEG", "127.0.0.1:1")
	t.Setenv("RELAIS_RELAY_MEDIA", "127.0.0.1:2")
	t.Setenv("RELAIS_TURN_SHARED_SECRET", "test-control-only")
	t.Setenv("CF_TURN_API_TOKEN", "test-control-only")
	t.Setenv("TEST_MODEL_KEY", "test-model-canary")
	t.Setenv("TEST_OTHER_KEY", "test-not-named")

	hello := make(chan controlplane.LinkHello, 1)
	control := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var msg controlplane.LinkHello
		if err := workerlink.ReadValue(r.Body, "hello", &msg); err != nil {
			t.Error(err)
			return
		}
		if err := workerlink.WriteValue(w, "welcome", controlplane.LinkWelcome{FunctionGone: true}); err != nil {
			t.Error(err)
			return
		}
		hello <- msg
	}))
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	control.Config.Protocols = protocols
	control.Start()
	t.Cleanup(control.Close)
	binary, err := os.Executable()
	require.NoError(t, err)
	p, err := newProcessInvoker(binary, control.Listener.Addr().String(), processrun.StoreConfig{Address: addr, Prefix: "function-process-" + rand.Text(), OutageBudget: 30 * time.Second}, true, []string{"-agent=demo", "-connect=inbound"}, []string{"TEST_MODEL_KEY"})
	require.NoError(t, err)
	for _, env := range p.env {
		key, _, _ := strings.Cut(env, "=")
		require.False(t, slices.Contains([]string{"RELAIS_TURN_SHARED_SECRET", "CF_TURN_API_TOKEN", "TEST_OTHER_KEY"}, key), "the function got a variable that is not for it")
	}
	// Fixed messages: a failure must not print the environment or arguments.
	require.True(t, slices.Contains(p.env, "TEST_MODEL_KEY=test-model-canary"), "the function did not get the named variable")
	require.False(t, strings.Contains(strings.Join(p.args, " "), "test-model-canary"), "a secret is on the command line")
	p.env = append(p.env, "RELAIS_TEST_FUNCTION_CHILD=1")
	p.args = append([]string{"-test.run=^TestLocalFunctionChild$", "--"}, p.args...)
	in := controlplane.FunctionInvocation{Name: "function-test", StartedAt: time.Now().Add(-30 * time.Second), Lifetime: time.Minute}
	ctx, cancel := context.WithCancel(t.Context())
	require.NoError(t, p.Invoke(ctx, in))
	cancel() // the accepted invocation outlives the request
	select {
	case got := <-hello:
		require.True(t, strings.HasPrefix(got.Status.Agent, "legacy#"), "the function did not get the agent settings")
		require.True(t, got.Status.CarrierCapable && got.Status.StoreProfile)
		require.GreaterOrEqual(t, got.Status.CarrierWorkerAge, 30*time.Second)
		require.Equal(t, workerlink.ContractVersion, got.Contract)
	case <-time.After(8 * time.Second):
		t.Fatal("local worker did not register")
	}
	require.Eventually(t, func() bool { return len(p.slots) == 0 }, 5*time.Second, 10*time.Millisecond, "reap the unneeded function before its deadline")
}

// A rejected entry can be a secret in the wrong place, so no error repeats it.
func TestLocalFunctionSettingsRefused(t *testing.T) {
	t.Setenv("RELAIS_RELAY_LEG", "127.0.0.1:1")
	t.Setenv("RELAIS_RELAY_MEDIA", "127.0.0.1:2")
	t.Setenv("RELAIS_TURN_SHARED_SECRET", "test-control-only")
	t.Setenv("CF_TURN_KEY_ID", "test-control-only")
	t.Setenv("CF_TURN_API_TOKEN", "test-control-only")
	for i, c := range []struct{ args, env []string }{
		{env: []string{"TEST_MODEL_KEY=test-canary"}},
		{env: []string{"test-canary"}},
		{env: []string{""}},
		{env: []string{"RELAIS_TURN_SHARED_SECRET"}},
		{env: []string{"CF_TURN_KEY_ID"}},
		{env: []string{"CF_TURN_API_TOKEN"}},
		{args: []string{"test-canary"}},
		{args: []string{"--"}},
	} {
		_, err := newProcessInvoker("/worker", "127.0.0.1:1", processrun.StoreConfig{}, true, c.args, c.env)
		require.Error(t, err, "case %d", i)
		require.False(t, strings.Contains(err.Error(), "test-canary"), "the error of case %d repeats the entry", i)
	}
}
