package sessionstore

import (
	"context"
	"errors"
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
func (r *RedisOwners) Owner(ctx context.Context, id string) (OwnerID, error) {
	return r.leases.Owner(ctx, id)
}

// ObserveIdle lets the runtime check the existing control-fenced proposal
// without loading snapshot keys on the relay host.
func (r *RedisOwners) ObserveIdle(ctx context.Context, guard ControlLease) (IdleObservation, error) {
	return r.leases.ObserveIdle(ctx, guard)
}

// The runtime and each relay use deployment metadata without snapshot keys.
func (r *RedisOwners) FreezeRelayIdle(ctx context.Context, guard ControlLease, roster RelayIdleRoster) error {
	return r.leases.FreezeRelayIdle(ctx, guard, roster)
}

func (r *RedisOwners) PrepareRelayIdleStop(ctx context.Context, guard ControlLease, receipt RelayIdleReceipt) error {
	return r.leases.PrepareRelayIdleStop(ctx, guard, receipt)
}

func (r *RedisOwners) CheckRelayIdleReceipts(ctx context.Context, guard ControlLease, roster RelayIdleRoster) error {
	return r.leases.CheckRelayIdleReceipts(ctx, guard, roster)
}

func (r *RedisOwners) CompleteRelayIdle(ctx context.Context, guard ControlLease, roster RelayIdleRoster) error {
	return r.leases.CompleteRelayIdle(ctx, guard, roster)
}

func (r *RedisOwners) CheckRelayIdleMember(ctx context.Context, receipt RelayIdleReceipt) error {
	return r.leases.CheckRelayIdleMember(ctx, receipt)
}

func (r *RedisOwners) RecordRelayRejoin(ctx context.Context, slot, generation, predecessor, instance string) error {
	return r.leases.RecordRelayRejoin(ctx, slot, generation, predecessor, instance)
}

func (r *RedisOwners) RecordRelayIdleReceipt(ctx context.Context, receipt RelayIdleReceipt) error {
	return r.leases.RecordRelayIdleReceipt(ctx, receipt)
}

func (r *RedisOwners) Close() error { return r.leases.Close() }

func (r *RedisOwners) CheckRouteAuthority(ctx context.Context, epoch uint64) error {
	return r.leases.CheckRouteAuthority(ctx, epoch)
}
