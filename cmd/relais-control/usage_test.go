package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"flag"
	"os"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/testowner"

	"github.com/redis/go-redis/v9"
	"github.com/relaishq/relais/internal/redistestenv"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/relaishq/relais/pkg/storage"
	"github.com/stretchr/testify/require"
)

func TestUsageCommandReadsStoppedDeploymentWithRestrictedACL(t *testing.T) {
	addr := redistestenv.Address(t)
	if addr == "" {
		t.Skip("requires dedicated Redis")
	}
	ctx := t.Context()
	id := rand.Text()
	prefix := "usage-test:" + id + ":"
	user, password := "usage-"+id, rand.Text()
	cfg := storage.RedisConfig{Addr: addr, Prefix: prefix}
	options, err := cfg.ConnectionOptions()
	require.NoError(t, err)
	admin := redis.NewClient(options.Simple())
	t.Cleanup(func() { _ = admin.Close() })
	root := prefix + "control:{control}"
	key := root + ":usage"
	t.Cleanup(func() {
		for _, k := range []string{key, root, root + ":creates", root + ":live"} {
			require.NoError(t, admin.Del(context.Background(), k).Err())
		}
	})
	writer, err := sessionstore.NewRedis(ctx, cfg, make([]byte, 32))
	require.NoError(t, err)
	require.NoError(t, writer.ConfigureUsage(time.Hour))
	guard, err := writer.ClaimControl(ctx, "former", 10*time.Second)
	require.NoError(t, err)
	require.NoError(t, writer.PutControlRecord(sessionstore.WithMembershipReservation(ctx), guard, "create:first", json.RawMessage(`{}`)))
	l := sessionstore.Lease{SessionID: "first", Worker: testowner.ID("worker-9001"), Epoch: 1}
	require.NoError(t, writer.PutControlRecord(sessionstore.WithMembershipAdmission(ctx, l), guard, "create:first", nil))
	require.NoError(t, writer.ReleaseControl(ctx, guard))
	require.NoError(t, writer.Close())
	require.NoError(t, admin.Do(ctx, "ACL", "SETUSER", user, "on", ">"+password, "-@all", "+ping", "+time", "+eval_ro", "+hgetall", "~"+key).Err())
	t.Cleanup(func() { require.NoError(t, admin.Do(context.Background(), "ACL", "DELUSER", user).Err()) })
	t.Setenv("RELAIS_REDIS_ADDR", addr)
	t.Setenv("RELAIS_REDIS_PREFIX", prefix)
	t.Setenv("RELAIS_REDIS_USERNAME", user)
	t.Setenv("RELAIS_REDIS_PASSWORD", password)
	before, err := admin.Dump(ctx, key).Result()
	require.NoError(t, err)
	origin, err := admin.HGet(ctx, key, "origin").Int64()
	require.NoError(t, err)
	var out bytes.Buffer
	checkClaim := func(want string) {
		t.Helper()
		var wire map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(out.Bytes(), &wire))
		var got time.Time
		require.NoError(t, json.Unmarshal(wire["origin"], &got))
		require.Equal(t, time.UnixMilli(origin).UTC(), got)
		require.JSONEq(t, `"`+want+`"`, string(wire["durability"]))
	}
	require.NoError(t, runUsage([]string{"-durable-store"}, &out))
	checkClaim("operator_asserted")
	var report sessionstore.UsageReport
	require.NoError(t, json.Unmarshal(out.Bytes(), &report))
	require.True(t, report.Current.Complete)
	require.Equal(t, 1, *report.Current.Peak)
	require.EqualValues(t, 1, report.Current.Watermark)
	after, err := admin.Dump(ctx, key).Result()
	require.NoError(t, err)
	require.Equal(t, before, after)
	out.Reset()
	require.NoError(t, runUsage(nil, &out))
	checkClaim("unverified")
	require.NoError(t, json.Unmarshal(out.Bytes(), &report))
	require.False(t, report.Current.Complete)
	require.Nil(t, report.Current.Peak)
	t.Setenv("RELAIS_REDIS_PASSWORD", "incorrect")
	require.Error(t, runUsage(nil, &out))
	t.Setenv("RELAIS_REDIS_PASSWORD", "")
	require.Error(t, runUsage(nil, &out))
}

func TestSettingsRequireStoreProfile(t *testing.T) {
	oldFlags, oldArgs := flag.CommandLine, os.Args
	t.Cleanup(func() { flag.CommandLine, os.Args = oldFlags, oldArgs })
	const wrongUnit = "-cold-carrier-unit must be a template unit name up to its @, such as relais-function@, and excludes -cold-carrier-process"
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"-durable-store"}, "-durable-store requires -scale-to-zero-store"},
		{[]string{"-scale-to-zero-store", "-durable-store"}, "control requires -relay and either -worker or -worker-registration"},
		{[]string{"-cold-carrier-worker=function"}, "-cold-carrier-worker requires -scale-to-zero-store"},
		{[]string{"-scale-to-zero-store", "-cold-carrier-worker=function"}, "control requires -relay and either -worker or -worker-registration"},
		{[]string{"-scale-to-zero-store", "-relay=r", "-worker=w", "-cold-carrier-unit=relais-function@", "-cold-carrier-process=/worker"}, wrongUnit},
		{[]string{"-scale-to-zero-store", "-relay=r", "-worker=w", "-cold-carrier-unit=relais-function@", "-cold-carrier-arg=-agent=demo"}, "-cold-carrier-arg and -cold-carrier-env require -cold-carrier-process"},
		{[]string{"-scale-to-zero-store", "-relay=r", "-worker=w", "-cold-carrier-unit=relais-function"}, wrongUnit},
		{[]string{"-scale-to-zero-store", "-relay=r", "-worker=w", "-cold-carrier-unit=--now@"}, wrongUnit},
		{[]string{"-scale-to-zero-store", "-relay=r", "-worker=w", "-cold-carrier-unit=../function@"}, wrongUnit},
		{[]string{"-usage-window=1h"}, "a non-default -usage-window requires -scale-to-zero-store"},
		{[]string{"-usage-window=24h"}, "control requires -relay and either -worker or -worker-registration"},
		{[]string{"-scale-to-zero-store", "-usage-window=1h"}, "control requires -relay and either -worker or -worker-registration"},
	} {
		flag.CommandLine = flag.NewFlagSet("control", flag.ContinueOnError)
		os.Args = append([]string{"control"}, tc.args...)
		require.EqualError(t, run(), tc.want)
	}
}
