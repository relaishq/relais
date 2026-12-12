package sessionstore

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"time"

	"github.com/relaishq/relais/pkg/storage"
)

// RedisOwners exposes live leases, route metadata and connection lifecycle.
// It holds no snapshot encryption keys and has no snapshot read/write API.
// Lookups share Redis's fenced lease/expiry semantics, including expiry pruning.
type RedisOwners struct{ leases *Redis }

func NewRedisOwners(ctx context.Context, cfg storage.RedisConfig) (*RedisOwners, error) {
	store, err := newKeylessRedis(ctx, cfg, "owners")
	if err != nil {
		return nil, err
	}
	return &RedisOwners{leases: store}, nil
}

func newKeylessRedis(ctx context.Context, cfg storage.RedisConfig, label string) (*Redis, error) {
	if strings.TrimSpace(cfg.Addr) == "" && len(cfg.Addrs) == 0 {
		return nil, errors.New("sessionstore: Redis address required")
	}
	for _, addr := range cfg.Addrs {
		if strings.TrimSpace(addr) == "" {
			return nil, errors.New("sessionstore: empty Redis cluster address")
		}
	}
	if strings.ContainsAny(cfg.Prefix, "{}") {
		return nil, errors.New("sessionstore: prefix cannot contain braces")
	}
	client, stopRefresh, err := connectRedis(cfg, label)
	if err != nil {
		return nil, err
	}
	leases := &Redis{client: client, stopRefresh: stopRefresh, prefix: cfg.Prefix, retention: 5 * time.Minute}
	if err := leases.retryRead(ctx, "session_ping", func() error { return client.Ping(ctx).Err() }); err != nil {
		stopRefresh()
		_ = client.Close()
		return nil, err
	}
	return leases, nil
}
func (r *RedisOwners) Owner(ctx context.Context, id string) (netip.AddrPort, error) {
	return r.leases.Owner(ctx, id)
}

// ObserveIdle lets the runtime check the existing control-fenced proposal
// without loading snapshot keys on the relay host.
func (r *RedisOwners) ObserveIdle(ctx context.Context, guard ControlLease) (IdleObservation, error) {
	return r.leases.ObserveIdle(ctx, guard)
}

func (r *RedisOwners) Close() error { return r.leases.Close() }
