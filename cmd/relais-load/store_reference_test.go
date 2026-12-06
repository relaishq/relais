package main

import (
	"flag"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStoreLoadRequiresExplicitLoopbackRedis(t *testing.T) {
	t.Setenv("RELAIS_REDIS_ALLOW_LOCAL_6379", "1")
	for _, addr := range []string{"", "127.0.0.1:6379", "localhost:16379", "192.0.2.1:16379"} {
		require.Error(t, runArgs([]string{"-store-load=" + addr}))
	}
	require.NoError(t, validateStoreLoad(flag.NewFlagSet("reference", flag.ContinueOnError), "127.0.0.1:16461"))
	for _, arg := range []string{"-child", "-lean-plan", "-place-on-worker", "-video=false", "-cpu-limit=99"} {
		require.ErrorContains(t, runArgs([]string{"-store-load=127.0.0.1:16461", arg}), "incompatible")
	}
}
