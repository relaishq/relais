package sessionstore

import (
	"context"
	"errors"
	"strconv"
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

func (r *RedisOwners) RelayStopWithdrawn(ctx context.Context, slot, instance string) (bool, error) {
	return r.leases.RelayStopWithdrawn(ctx, slot, instance)
}

// IdleGate reads the wake gate without a control lease and changes nothing.
// Generation is empty only before the first reservation and after a committed
// stop. Any other gate, such as the open proposal of an interrupted commit, is
// an error.
func (r *RedisOwners) IdleGate(ctx context.Context) (IdleObservation, error) {
	ctx, cancel := context.WithTimeout(ctx, transitionCommandLimit)
	defer cancel()
	return r.leases.idleGate(ctx)
}

func (r *Redis) idleGate(ctx context.Context) (IdleObservation, error) {
	var fields []any
	err := r.retryRead(ctx, "idle_gate", func() error {
		var err error
		fields, err = r.client.HMGet(ctx, r.controlKey()+":wake", "generation", "sequence", "proposed").Result()
		return err
	})
	if err != nil {
		return IdleObservation{}, err
	}
	// The first idle observation writes sequence and proposed together.
	var gate IdleObservation
	generation, active := fields[0].(string)
	sequence, used := fields[1].(string)
	gate.Generation, gate.Proposed = generation, fields[2] == "1"
	valid := active == (generation != "") && (active || fields[0] == nil && !gate.Proposed)
	if used {
		gate.Sequence, err = strconv.ParseUint(sequence, 10, 64)
		valid = valid && err == nil && (gate.Proposed || fields[2] == "0")
	} else {
		valid = valid && fields[1] == nil && fields[2] == nil
	}
	if !valid {
		return IdleObservation{}, errInvalidIdleGate
	}
	return gate, nil
}

var errInvalidIdleGate = errors.New("sessionstore: invalid idle gate")

// WorkersRetired reads the control tenure, and whether every worker that the
// idle commit checks has a confirmed stop for this proposal: every saved
// registration, and every stop target, whose registration can be gone.
func (r *RedisOwners) WorkersRetired(ctx context.Context, proposal IdleObservation) (ControlLease, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, transitionCommandLimit)
	defer cancel()
	// One script records a stop target in both hashes, so read targets first.
	// A target recorded in between then shows its unconfirmed stop below.
	var fences, fields map[string]string
	err := r.leases.retryRead(ctx, "workers_retired", func() error {
		var err error
		if fences, err = r.leases.client.HGetAll(ctx, r.leases.retirementKey()).Result(); err != nil {
			return err
		}
		fields, err = r.leases.client.HGetAll(ctx, r.leases.controlKey()).Result()
		return err
	})
	if err != nil {
		return ControlLease{}, false, err
	}
	lease := ControlLease{Holder: fields["holder"]}
	if lease.Epoch, err = strconv.ParseUint(fields["epoch"], 10, 64); err != nil {
		return ControlLease{}, false, err
	}
	retired := func(rows map[string]string, prefix string) bool {
		for field := range rows {
			name, ok := strings.CutPrefix(field, prefix)
			if ok && !workerRetired([]byte(fields["record:idle-worker:"+name]), proposal.Generation, proposal.Sequence) {
				return false
			}
		}
		return true
	}
	return lease, retired(fields, "record:worker:") && retired(fences, "worker:"), nil
}

func (r *RedisOwners) RelayIdleState(ctx context.Context) (RelayIdleState, error) {
	return r.leases.RelayIdleState(ctx)
}

func (r *RedisOwners) Close() error { return r.leases.Close() }

func (r *RedisOwners) CheckRouteAuthority(ctx context.Context, epoch uint64) error {
	return r.leases.CheckRouteAuthority(ctx, epoch)
}
