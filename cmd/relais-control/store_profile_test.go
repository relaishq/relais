package main

import (
	"crypto/rand"
	"flag"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/stretchr/testify/require"
)

func TestStoreProfileControlStartupRefusal(t *testing.T) {
	t.Setenv("RELAIS_WORKER_CREDENTIAL", rand.Text())
	credential, err := controlplane.LoadWorkerCredential()
	require.NoError(t, err)
	worker := httptest.NewServer(credential.StatusHandler("legacy", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		privateapi.Write(w, mediaworker.WorkerStatus{Instance: "legacy", InventoryKnown: true})
	})))
	defer worker.Close()
	savedArgs, savedFlags := os.Args, flag.CommandLine
	t.Cleanup(func() { os.Args, flag.CommandLine = savedArgs, savedFlags })
	args := []string{"relais-control", "-scale-to-zero-store", "-http=127.0.0.1:0", "-relay=" + worker.URL, "-worker=legacy=" + worker.URL}
	flag.CommandLine = flag.NewFlagSet("control", flag.ContinueOnError)
	os.Args = append(append([]string{}, args...), "-demo-register")
	require.ErrorContains(t, run(), "excludes -demo-register")
	t.Setenv("RELAIS_REDIS_ADDR", standaloneRestartRedis(t))
	t.Setenv("RELAIS_REDIS_PREFIX", "profile-test:"+rand.Text()+":")
	t.Setenv("RELAIS_SESSIONSTORE_KEY", strings.Repeat("00", 32))
	flag.CommandLine = flag.NewFlagSet("control", flag.ContinueOnError)
	os.Args = args
	require.ErrorContains(t, run(), `worker "legacy" must disable direct admission`)
}

func TestIdleIntervalRequiresStoreProfile(t *testing.T) {
	savedArgs, savedFlags := os.Args, flag.CommandLine
	t.Cleanup(func() { os.Args, flag.CommandLine = savedArgs, savedFlags })
	for _, flags := range [][]string{{"-idle-quiet-interval=1m"}, {"-scale-to-zero-store", "-idle-quiet-interval=-1s"}, {"-scale-to-zero-store", "-generation=G"}, {"-scale-to-zero-store", "-idle-quiet-interval=1m"}} {
		flag.CommandLine = flag.NewFlagSet("control", flag.ContinueOnError)
		os.Args = append([]string{"relais-control", "-relay=http://127.0.0.1:1", "-worker-registration"}, flags...)
		require.ErrorContains(t, run(), "-idle-quiet-interval")
	}
}
