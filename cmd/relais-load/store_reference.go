package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"runtime/debug"
	"strings"

	"github.com/redis/go-redis/v9"
	"github.com/relaishq/relais/internal/redisendpoint"
)

type referenceConfig struct {
	Addr       string            `json:"addr"`
	Revision   string            `json:"revision"`
	Modified   bool              `json:"modified"`
	Redis      map[string]string `json:"redis"`
	Processes  int               `json:"generator_processes"`
	GOMAXPROCS int               `json:"generator_gomaxprocs"`
	Seed       int64             `json:"seed"`
	Workers    int               `json:"workers"`
	// Control and every worker run with -scale-to-zero-store.
	StoreProfile bool `json:"store_profile"`
}

func validateStoreLoad(fs *flag.FlagSet, addr string) error {
	var incompatible error
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "store-load", "callers", "processes", "duration", "bin", "output", "seed", "gomaxprocs":
		default:
			incompatible = fmt.Errorf("-%s is incompatible with -store-load", f.Name)
		}
	})
	if incompatible != nil {
		return incompatible
	}
	if err := redisendpoint.ValidateDev(addr); err != nil {
		return err
	}
	host, _, _ := net.SplitHostPort(addr)
	if host != "127.0.0.1" {
		return errors.New("store-load requires a dedicated 127.0.0.1 endpoint")
	}
	return nil
}

func readReferenceConfig(ctx context.Context, c config) (*referenceConfig, error) {
	r := &referenceConfig{Addr: c.ReferenceAddr, Processes: c.Processes, GOMAXPROCS: c.GOMAXPROCS, Seed: c.Seed, Workers: c.Workers, StoreProfile: true, Redis: map[string]string{}}
	if build, ok := debug.ReadBuildInfo(); ok {
		for _, setting := range build.Settings {
			switch setting.Key {
			case "vcs.revision":
				r.Revision = setting.Value
			case "vcs.modified":
				r.Modified = setting.Value == "true"
			}
		}
	}
	if r.Revision == "" {
		return nil, errors.New("store-load requires a VCS-stamped build")
	}
	client := redis.NewClient(&redis.Options{Addr: c.ReferenceAddr, MaxRetries: -1})
	defer func() { _ = client.Close() }()
	info, err := client.Info(ctx, "all").Result()
	if err != nil {
		return nil, err
	}
	for _, line := range strings.Split(info, "\r\n") {
		key, value, _ := strings.Cut(line, ":")
		switch key {
		case "redis_version", "redis_mode", "role", "connected_slaves", "aof_enabled", "aof_last_write_status":
			r.Redis[key] = value
		}
	}
	for _, key := range []string{"appendonly", "appendfsync", "no-appendfsync-on-rewrite", "maxmemory-policy"} {
		settings, err := client.ConfigGet(ctx, key).Result()
		if err != nil {
			return nil, err
		}
		r.Redis[key] = settings[key]
	}
	for key, want := range map[string]string{"redis_mode": "standalone", "role": "master", "connected_slaves": "0", "aof_enabled": "1", "aof_last_write_status": "ok", "appendonly": "yes", "appendfsync": "always", "no-appendfsync-on-rewrite": "no", "maxmemory-policy": "noeviction"} {
		if r.Redis[key] != want {
			return nil, fmt.Errorf("redis-reference requires %s=%s, observed %q", key, want, r.Redis[key])
		}
	}
	return r, nil
}
