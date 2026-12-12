package main

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/relaishq/relais/internal/clusterprocess"
	"github.com/relaishq/relais/internal/relayruntime"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/relaishq/relais/pkg/storage"
	"github.com/stretchr/testify/require"
)

func runtimeIdentity(t *testing.T, path string) relayruntime.Identity {
	t.Helper()
	var id relayruntime.Identity
	require.Eventually(t, func() bool {
		c, err := net.DialTimeout("unix", path, time.Second)
		if err != nil {
			return false
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(time.Second))
		return json.NewDecoder(c).Decode(&id) == nil
	}, 5*time.Second, 10*time.Millisecond)
	return id
}

func sendWithoutReading(t *testing.T, path string, stop relayruntime.Stop) {
	t.Helper()
	c, err := net.Dial("unix", path)
	require.NoError(t, err)
	require.NoError(t, c.SetDeadline(time.Now().Add(time.Second)))
	var id relayruntime.Identity
	require.NoError(t, json.NewDecoder(c).Decode(&id))
	require.Equal(t, stop.Identity, id)
	require.NoError(t, json.NewEncoder(c).Encode(stop))
	require.NoError(t, c.Close())
}

type filteredRedisReplies struct {
	io.Writer
	drop func() bool
}

func (w filteredRedisReplies) Write(data []byte) (int, error) {
	if w.drop() {
		return 0, io.ErrUnexpectedEOF
	}
	return w.Writer.Write(data)
}

func proposeRelayIdle(t *testing.T, addr, prefix string) (*sessionstore.Redis, sessionstore.ControlLease, sessionstore.IdleObservation) {
	t.Helper()
	ctx := t.Context()
	db, err := sessionstore.NewRedis(ctx, storage.RedisConfig{Addr: addr, Prefix: prefix}, make([]byte, 32))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	guard, err := db.ClaimControl(ctx, "control", 30*time.Second)
	require.NoError(t, err)
	obs, err := db.ObserveIdle(ctx, guard)
	require.NoError(t, err)
	ok, err := db.ProposeIdle(ctx, guard, obs, obs.StoreTime.Add(time.Second))
	require.NoError(t, err)
	require.True(t, ok)
	return db, guard, obs
}

type storedRelayState struct {
	Joined   map[string]bool
	Released bool
}

func readRelayState(ctx context.Context, raw *redis.Client, key string) (storedRelayState, error) {
	var state storedRelayState
	data, err := raw.HGet(ctx, key, "state:default").Bytes()
	if err != nil {
		return state, err
	}
	err = json.Unmarshal(data, &state)
	return state, err
}

type dropReleaseReply struct{ *sessionstore.RedisOwners }

func (s dropReleaseReply) ReleaseRelay(ctx context.Context, lease sessionstore.RelayLease) error {
	if err := s.RedisOwners.ReleaseRelay(ctx, lease); err != nil {
		return err
	}
	return io.ErrUnexpectedEOF
}

func TestJoinedRelayPersistsReceiptBeforeReply(t *testing.T) {
	owners, addr, prefix := commandStore(t)
	ctx := t.Context()
	db, guard, obs := proposeRelayIdle(t, addr, prefix)
	raw := redis.NewClient(&redis.Options{Addr: addr})
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	key := prefix + "control:{control}:idle-relays"
	dir := shortRuntimeDir(t)
	start := func(name, endpoint string, args ...string) (*clusterprocess.Child, relayruntime.Member) {
		path := filepath.Join(dir, name)
		c := startCommand(t, endpoint, prefix, append(args, "-host-id", "receipt-host", "-runtime-generation", obs.Generation, "-runtime-socket", path)...)
		return c, relayruntime.Member{Instance: runtimeIdentity(t, path).Instance, Socket: path}
	}
	a, active := start("active", addr)
	ready := readyCommand(t, a)
	fixed := []string{"-standby", "-media", ready.Media, "-leg", ready.Leg, "-http", strings.TrimPrefix(ready.HTTP, "http://")}
	_, observer := start("observer", addr, fixed...)
	// Hold every Redis reply to the second observer once its exact receipt
	// exists at the primary. Even an internal transport retry must fail closed.
	var dropFor atomic.Pointer[string]
	proxy := newRedisReplyProxy(t, addr, func() bool {
		id := dropFor.Load()
		if id == nil {
			return false
		}
		state, err := readRelayState(ctx, raw, key)
		return err == nil && state.Joined[*id]
	})
	_, other := start("other", proxy.listener.Addr().String(), fixed...)
	l, err := owners.GetRelay(ctx, "default")
	require.NoError(t, err)
	missing := other
	missing.Socket = filepath.Join(dir, "unreachable")
	plan := relayruntime.Slot{Control: guard, Generation: obs.Generation, Sequence: obs.Sequence, Slot: l.Key, Forwarder: active.Instance, Epoch: l.Epoch, Members: []relayruntime.Member{active, missing, observer}}
	_, err = relayruntime.StopSlot(ctx, owners, plan)
	require.Error(t, err)
	shrunk := plan
	shrunk.Members = []relayruntime.Member{active, observer}
	_, err = relayruntime.StopSlot(ctx, owners, shrunk)
	require.ErrorIs(t, err, sessionstore.ErrWakeConflict)
	roster, err := raw.HGet(ctx, key, "roster:default").Result()
	require.NoError(t, err)
	var members map[string]string
	require.NoError(t, json.Unmarshal([]byte(roster), &members))
	require.Equal(t, map[string]string{active.Instance: strconv.FormatUint(l.Epoch, 10), observer.Instance: "0", other.Instance: "0"}, members)
	stop := relayruntime.Stop{Identity: relayruntime.Identity{Slot: l.Key, Instance: observer.Instance, Generation: obs.Generation}, Sequence: obs.Sequence}
	sendWithoutReading(t, observer.Socket, stop)
	require.Eventually(t, func() bool {
		state, err := readRelayState(ctx, raw, key)
		return err == nil && state.Joined[observer.Instance] && !state.Released
	}, 3*time.Second, 10*time.Millisecond)
	reply, err := deliverStop(t, observer, stop)
	require.NoError(t, err)
	require.Equal(t, stop, reply.Stopped)

	otherStop := stop
	otherStop.Instance = other.Instance
	dropFor.Store(&other.Instance)
	reply, err = deliverStop(t, other, otherStop)
	require.Error(t, err)
	require.Zero(t, reply.Stopped)
	state, err := readRelayState(ctx, raw, key)
	require.NoError(t, err)
	require.Equal(t, map[string]bool{observer.Instance: true, other.Instance: true}, state.Joined)
	require.False(t, state.Released)
	beforeRelease, err := owners.GetRelay(ctx, l.Key)
	require.NoError(t, err)
	require.Equal(t, l.Holder, beforeRelease.Holder)

	dropFor.Store(nil)
	plan.Members[1] = other
	_, err = relayruntime.StopSlot(ctx, dropReleaseReply{owners}, plan)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	state, err = readRelayState(ctx, raw, key)
	require.NoError(t, err)
	require.Equal(t, map[string]bool{active.Instance: true, observer.Instance: true, other.Instance: true}, state.Joined)
	require.False(t, state.Released, "a lost release reply needs primary settlement")
	receipts, err := relayruntime.StopSlot(ctx, owners, plan)
	require.NoError(t, err)
	require.Len(t, receipts, 3)
	released, err := owners.GetRelay(ctx, l.Key)
	require.NoError(t, err)
	require.Equal(t, l.Epoch, released.Epoch)
	require.Empty(t, released.Holder)
	state, err = readRelayState(ctx, raw, key)
	require.NoError(t, err)
	require.True(t, state.Released)
	require.Equal(t, map[string]bool{active.Instance: true, observer.Instance: true, other.Instance: true}, state.Joined)
	require.NoError(t, db.WithdrawIdle(ctx, guard, obs))
	requireStopRefusal(t, observer, stop, relayruntime.Superseded)
}

func TestWithdrawnFirstStopKeepsStandbyEligibleForTakeover(t *testing.T) {
	owners, addr, prefix := commandStore(t)
	db, guard, obs := proposeRelayIdle(t, addr, prefix)
	ctx := t.Context()
	active := startCommand(t, addr, prefix, "-host-id", "receipt-host")
	ready := readyCommand(t, active)
	before, err := owners.GetRelay(ctx, "default")
	require.NoError(t, err)

	path := filepath.Join(shortRuntimeDir(t), "standby")
	standby := startCommand(t, addr, prefix, "-standby", "-host-id", "receipt-host",
		"-runtime-generation", obs.Generation, "-runtime-socket", path,
		"-media", ready.Media, "-leg", ready.Leg, "-http", strings.TrimPrefix(ready.HTTP, "http://"))
	id := runtimeIdentity(t, path)
	stop := relayruntime.Stop{Identity: id, Sequence: obs.Sequence}
	require.NoError(t, db.FreezeRelayIdle(ctx, guard, sessionstore.RelayIdleRoster{
		RelayIdleProposal: stop.StoreReceipt().RelayIdleProposal,
		Members:           []string{before.Forwarder.Owner, id.Instance},
		Forwarder:         before.Forwarder.Owner,
		Epoch:             before.Epoch,
	}))
	require.NoError(t, db.WithdrawIdle(ctx, guard, obs))
	requireStopRefusal(t, relayruntime.Member{Instance: id.Instance, Socket: path}, stop, relayruntime.Superseded)

	// A standby that joined and only then refused the receipt cannot take over.
	active.Stop()
	readyCommand(t, standby)
	after, err := owners.GetRelay(ctx, id.Slot)
	require.NoError(t, err)
	require.Equal(t, id.Instance, after.Forwarder.Owner)
	require.Greater(t, after.Epoch, before.Epoch)
}

func TestStandbyWinningInFlightClaimCannotSignObserverStop(t *testing.T) {
	owners, addr, prefix := commandStore(t)
	db, guard, obs := proposeRelayIdle(t, addr, prefix)
	ctx := t.Context()
	active := startCommand(t, addr, prefix, "-host-id", "receipt-host")
	ready := readyCommand(t, active)
	before, err := owners.GetRelay(ctx, "default")
	require.NoError(t, err)
	t.Setenv("RELAIS_TEST_HOLD_CLAIM_UNTIL_STOP", "1")
	path := filepath.Join(shortRuntimeDir(t), "candidate")
	c := startCommand(t, addr, prefix, "-standby", "-host-id", "receipt-host", "-runtime-generation", obs.Generation, "-runtime-socket", path, "-media", ready.Media, "-leg", ready.Leg, "-http", strings.TrimPrefix(ready.HTTP, "http://"))
	id := runtimeIdentity(t, path)
	stop := relayruntime.Stop{Identity: id, Sequence: obs.Sequence}
	roster := sessionstore.RelayIdleRoster{RelayIdleProposal: stop.StoreReceipt().RelayIdleProposal, Members: []string{before.Holder.Owner, id.Instance}, Forwarder: before.Holder.Owner, Epoch: before.Epoch}
	require.NoError(t, db.FreezeRelayIdle(ctx, guard, roster))
	active.Stop()
	wait, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	require.NoError(t, c.WaitLog(wait, "HOLD_CLAIM_REPLY"))
	member := relayruntime.Member{Instance: id.Instance, Socket: path}
	reply, err := deliverStop(t, member, stop)
	require.Error(t, err)
	require.Zero(t, reply.Stopped)
	readyCommand(t, c)
	l, err := owners.GetRelay(ctx, id.Slot)
	require.NoError(t, err)
	require.Equal(t, id.Instance, l.Forwarder.Owner)
	require.Greater(t, l.Epoch, before.Epoch)
	requireStopRefusal(t, member, stop, relayruntime.WrongEpoch)
	raw := redis.NewClient(&redis.Options{Addr: addr})
	defer raw.Close()
	state, err := readRelayState(ctx, raw, prefix+"control:{control}:idle-relays")
	require.NoError(t, err)
	require.Empty(t, state.Joined)
	require.False(t, state.Released)
}
