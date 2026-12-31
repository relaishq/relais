package sessionstore

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/redistestenv"
	"github.com/relaishq/relais/pkg/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Pre-lease wake must not grant write access to the control restart journal.
func TestControlJournalRefusesWritesBeforeFirstLease(t *testing.T) {
	forComponentStores(t, func(t *testing.T, store Store) {
		ctx := context.Background()
		control := store.(ControlStore)
		err := control.PutControlRecord(ctx, ControlLease{}, "create:first", json.RawMessage("true"))
		require.ErrorIs(t, err, ErrLeaseLost)
		first, err := control.ClaimControl(ctx, "control", time.Second)
		require.NoError(t, err)
		records, err := control.ControlRecords(ctx, first)
		require.NoError(t, err)
		require.Empty(t, records)
	})
}

func TestConcurrentFirstReservationsShareGenerationBeforeLease(t *testing.T) {
	forComponentStores(t, func(t *testing.T, store Store) {
		ctx := context.Background()
		wakes := store.(WakeStore)
		reqs := []WakeRequest{{ID: "first"}, {ID: "second"}, {ID: "first"}}
		reservations := make([]WakeReservation, len(reqs))
		errs := make([]error, len(reqs))
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i, req := range reqs {
			wg.Go(func() {
				<-start
				reservations[i], errs[i] = wakes.ReserveWake(ctx, req, 10*time.Second)
			})
		}
		close(start)
		wg.Wait()
		for _, err := range errs {
			require.NoError(t, err)
		}
		a, b := reservations[0], reservations[1]
		require.NotEmpty(t, a.Generation)
		require.Equal(t, a.Generation, b.Generation)
		require.Equal(t, a, reservations[2], "duplicate reservation recovers the same attempt")
		require.NotEmpty(t, a.Attempt)
		require.NotEqual(t, a.Attempt, b.Attempt)
		require.Equal(t, "first", a.RequestID)
		require.Equal(t, "second", b.RequestID)
		require.False(t, a.Dispatched)
		_, err := wakes.MarkWakeDispatched(ctx, ControlLease{}, a)
		require.ErrorIs(t, err, ErrLeaseLost)
		require.ErrorIs(t, wakes.SettleWake(ctx, ControlLease{}, a), ErrLeaseLost)
		lease, err := store.(ControlStore).ClaimControl(ctx, "first-control", 10*time.Second)
		require.NoError(t, err)
		pending, err := wakes.PendingWakes(ctx, lease)
		require.NoError(t, err)
		require.ElementsMatch(t, []WakeReservation{a, b}, pending)
		for _, res := range pending {
			require.NoError(t, wakes.SettleWake(ctx, lease, res))
		}
		next, err := wakes.ReserveWake(ctx, WakeRequest{ID: "third"}, time.Second)
		require.NoError(t, err)
		require.Equal(t, a.Generation, next.Generation, "an empty queue is not an idle commit")
	})
}

func TestWakeQuotaAllowsOnlyIdenticalRetriesAtCapacity(t *testing.T) {
	forComponentStores(t, func(t *testing.T, store Store) {
		ctx := context.Background()
		wakes := store.(WakeStore)
		for _, req := range []WakeRequest{{}, {ID: strings.Repeat("x", 129)}, {ID: string([]byte{0xff})}} {
			_, err := wakes.ReserveWake(ctx, req, time.Second)
			require.Error(t, err)
		}
		for _, ttl := range []time.Duration{0, time.Microsecond, 11 * time.Second} {
			_, err := wakes.ReserveWake(ctx, WakeRequest{ID: "invalid"}, ttl)
			require.Error(t, err)
		}
		req := WakeRequest{ID: "first", Digest: sha256.Sum256([]byte("offer"))}
		first, err := wakes.ReserveWake(ctx, req, 10*time.Second)
		require.NoError(t, err)
		for i := 1; i < MaxWakeReservations; i++ {
			_, err := wakes.ReserveWake(ctx, WakeRequest{ID: fmt.Sprint(i)}, 10*time.Second)
			require.NoError(t, err)
		}
		_, err = wakes.ReserveWake(ctx, WakeRequest{ID: "one too many"}, time.Second)
		require.ErrorIs(t, err, ErrWakeCapacity)
		retry, err := wakes.ReserveWake(ctx, req, time.Second)
		require.NoError(t, err)
		require.Equal(t, first, retry)
		req.Digest = sha256.Sum256([]byte("different offer"))
		_, err = wakes.ReserveWake(ctx, req, time.Second)
		require.ErrorIs(t, err, ErrWakeConflict)
	})
}

func TestWakeExpiryPrunesOnlyUndispatchedAttempts(t *testing.T) {
	forComponentStores(t, func(t *testing.T, store Store) {
		ctx := context.Background()
		wakes := store.(WakeStore)
		control := store.(ControlStore)
		first, err := control.ClaimControl(ctx, "first", 10*time.Second)
		require.NoError(t, err)
		const ttl = 2 * time.Second
		possible, err := wakes.ReserveWake(ctx, WakeRequest{ID: "sent"}, ttl)
		require.NoError(t, err)
		missing, err := wakes.ReserveWake(ctx, WakeRequest{ID: "abandoned"}, ttl)
		require.NoError(t, err)
		retry, err := wakes.ReserveWake(ctx, WakeRequest{ID: missing.RequestID}, 10*time.Second)
		require.NoError(t, err)
		require.Equal(t, missing, retry)
		marked, err := wakes.MarkWakeDispatched(ctx, first, possible)
		require.NoError(t, err)
		require.True(t, marked.Dispatched)
		require.ErrorIs(t, wakes.SettleWake(ctx, first, possible), ErrWakeConflict,
			"a delayed cancel based on non-dispatch cannot clear a possibly dispatched create")
		require.NoError(t, control.ReleaseControl(ctx, first))
		next, err := control.ClaimControl(ctx, "successor", 10*time.Second)
		require.NoError(t, err)
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			rows, err := wakes.PendingWakes(ctx, next)
			require.NoError(c, err)
			require.Equal(c, []WakeReservation{marked}, rows)
		}, 6*time.Second, 50*time.Millisecond)
		retry, err = wakes.ReserveWake(ctx, WakeRequest{ID: "sent"}, time.Second)
		require.NoError(t, err)
		require.Equal(t, marked, retry)
		_, err = wakes.MarkWakeDispatched(ctx, next, retry)
		require.ErrorIs(t, err, ErrWakeDispatched)
		require.ErrorIs(t, wakes.SettleWake(ctx, first, marked), ErrLeaseLost)
		_, err = wakes.MarkWakeDispatched(ctx, next, missing)
		require.ErrorIs(t, err, ErrWakeExpired)
		replacement, err := wakes.ReserveWake(ctx, WakeRequest{ID: missing.RequestID}, time.Second)
		require.NoError(t, err)
		require.Equal(t, missing.Generation, replacement.Generation)
		require.NotEqual(t, missing.Attempt, replacement.Attempt)
		_, err = wakes.MarkWakeDispatched(ctx, next, missing)
		require.ErrorIs(t, err, ErrWakeExpired)
		require.ErrorIs(t, wakes.SettleWake(ctx, next, missing), ErrWakeExpired)
		require.NoError(t, wakes.SettleWake(ctx, next, marked))
		rows, err := wakes.PendingWakes(ctx, next)
		require.NoError(t, err)
		require.Equal(t, []WakeReservation{replacement}, rows)
	})
}

func TestRedisWakeRecoversLostStoreRepliesAcrossClients(t *testing.T) {
	ctx := context.Background()
	control := testRedis(t)
	cfg := storage.RedisConfig{Addr: redistestenv.Address(t), Prefix: control.prefix}
	ingress, err := NewRedisWakeIngress(ctx, cfg)
	require.NoError(t, err)
	_, canControl := any(ingress).(ControlStore)
	require.False(t, canControl)
	_, canReadSnapshots := any(ingress).(Store)
	require.False(t, canReadSnapshots)
	hook := &lostResponseHook{op: "reserve"}
	ingress.store.client.AddHook(redisFaultHook{hook})
	req := WakeRequest{ID: "lost-reply"}
	_, err = ingress.ReserveWake(ctx, req, 10*time.Second)
	require.ErrorIs(t, err, ErrTransient)
	require.Equal(t, 1, hook.calls)
	require.NoError(t, ingress.Close())

	lease, err := control.ClaimControl(ctx, "controller", 10*time.Second)
	require.NoError(t, err)
	rows, err := control.PendingWakes(ctx, lease)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	ingress, err = NewRedisWakeIngress(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, ingress.Close()) })
	retry, err := ingress.ReserveWake(ctx, req, 10*time.Second)
	require.NoError(t, err)
	require.Equal(t, rows[0], retry, "restarted ingress recovers the committed generation and attempt")

	dispatched := &lostResponseHook{op: "dispatch"}
	control.client.AddHook(redisFaultHook{dispatched})
	unknown, err := control.MarkWakeDispatched(ctx, lease, retry)
	require.ErrorIs(t, err, ErrTransient)
	require.Zero(t, unknown)
	require.Equal(t, 1, dispatched.calls)
	res, err := ingress.ReserveWake(ctx, req, time.Second)
	require.NoError(t, err)
	require.True(t, res.Dispatched)
	require.Equal(t, retry.Attempt, res.Attempt)
	// A controller that cannot prove its mark succeeded must reconcile it.
	dispatched.op = ""
	_, err = control.MarkWakeDispatched(ctx, lease, retry)
	require.ErrorIs(t, err, ErrWakeDispatched)
	require.NoError(t, control.SettleWake(ctx, lease, res))
}

// A dead first launcher can leave a full queue before any control has existed.
// The next signaling reservation must reclaim capacity without controller help.
func TestWakeReclaimsAbandonedCapacityBeforeControlExists(t *testing.T) {
	forComponentStores(t, func(t *testing.T, store Store) {
		ctx := context.Background()
		wakes := store.(WakeStore)
		for i := range MaxWakeReservations - 1 {
			_, err := wakes.ReserveWake(ctx, WakeRequest{ID: fmt.Sprint(i)}, 10*time.Second)
			require.NoError(t, err)
		}
		last, err := wakes.ReserveWake(ctx, WakeRequest{ID: "abandoned"}, 2*time.Second)
		require.NoError(t, err)
		req := WakeRequest{ID: "next"}
		_, err = wakes.ReserveWake(ctx, req, time.Second)
		require.ErrorIs(t, err, ErrWakeCapacity)
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			replacement, err := wakes.ReserveWake(ctx, req, time.Second)
			require.NoError(c, err)
			require.Equal(c, last.Generation, replacement.Generation)
		}, 6*time.Second, 50*time.Millisecond)
	})
}

// Reservation and supervision need only the wake hash. A separate selector
// permits checking journal existence while protecting the contents.
func TestRedisWakeIngressReservesWithOnlyWakeHashAccess(t *testing.T) {
	ctx := context.Background()
	control := testRedis(t)
	user, password := "wake-"+rand.Text(), rand.Text()
	cfg := storage.RedisConfig{Addr: redistestenv.Address(t), Prefix: control.prefix, Username: user, Password: password}
	require.NoError(t, control.client.Do(ctx, "ACL", "SETUSER", user, "on", ">"+password,
		"~"+control.controlKey()+":wake", "+ping", "+hello", "+eval", "+evalsha", "+time", "+hgetall", "+hget", "+hmget", "+hset", "+hsetnx", "+hdel").Err())
	t.Cleanup(func() { require.NoError(t, control.client.Do(ctx, "ACL", "DELUSER", user).Err()) })

	ingress, err := NewRedisWakeIngress(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, ingress.Close()) })
	generation, err := ingress.DesiredGeneration(ctx)
	require.NoError(t, err)
	require.Empty(t, generation)
	launchGeneration := func(want string) {
		t.Helper()
		got, err := ingress.WorkerLaunchGeneration(ctx)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	wakeState := func(want string, wantIdle bool) {
		t.Helper()
		got, idle, err := ingress.WakeState(ctx)
		require.NoError(t, err)
		require.Equal(t, want, got)
		require.Equal(t, wantIdle, idle)
	}
	launchGeneration("")
	wakeState("", false)
	beforeCommands, beforeBytes := storeTraffic(t, "wake_ingress")
	res, err := ingress.ReserveWake(ctx, WakeRequest{ID: "first"}, 10*time.Second)
	require.NoError(t, err)
	launchGeneration(res.Generation)
	wakeState(res.Generation, false)
	commands, bytes := storeTraffic(t, "wake_ingress")
	require.Greater(t, commands, beforeCommands)
	require.Greater(t, bytes, beforeBytes)
	lease, err := control.ClaimControl(ctx, "controller", 10*time.Second)
	require.NoError(t, err)
	_, err = ingress.CreateRecorded(ctx, "create:test")
	require.ErrorContains(t, err, "NOPERM")
	// Permit only an existence check on the separate create hash.
	require.NoError(t, control.client.Do(ctx, "ACL", "SETUSER", user, "(+hexists ~"+control.createRecordsKey()+")").Err())
	require.NoError(t, control.PutControlRecord(ctx, lease, "create:test", json.RawMessage(`true`)))
	present, err := ingress.CreateRecorded(ctx, "create:test")
	require.NoError(t, err)
	require.True(t, present)
	require.ErrorContains(t, ingress.store.client.HGet(ctx, control.createRecordsKey(), "record:create:test").Err(), "NOPERM")
	_, err = ingress.store.MarkWakeDispatched(ctx, lease, res)
	require.ErrorContains(t, err, "NOPERM")
	require.ErrorContains(t, ingress.store.SettleWake(ctx, lease, res), "NOPERM")
	rows, err := control.PendingWakes(ctx, lease)
	require.NoError(t, err)
	require.Equal(t, []WakeReservation{res}, rows)
	require.NoError(t, control.SettleWake(ctx, lease, res))
	generation, err = ingress.DesiredGeneration(ctx)
	require.NoError(t, err)
	require.Equal(t, res.Generation, generation, "an empty wake queue before committed idle still needs service")

	obs, err := control.ObserveIdle(ctx, lease)
	require.NoError(t, err)
	ok, err := control.ProposeIdle(ctx, lease, obs, lease.ExpiresAt)
	require.NoError(t, err)
	require.True(t, ok)
	launchGeneration("")
	obs.Proposed = true
	require.NoError(t, control.SwapWorkerIdle(ctx, lease, obs, "worker", nil, json.RawMessage(`{"instance":"old"}`)))
	queued, err := ingress.ReserveWake(ctx, WakeRequest{ID: "during-stop"}, time.Second)
	require.NoError(t, err)
	require.Equal(t, generation, queued.Generation)
	launchGeneration(queued.Generation)
	_, err = control.MarkWakeDispatched(ctx, lease, queued)
	require.ErrorIs(t, err, ErrDispatchFenced)
	require.ErrorContains(t, ingress.store.client.HGetAll(ctx, control.retirementKey()).Err(), "NOPERM")
}

// A dispatched attempt survives a controller change. Its successor must prove
// settlement against the same receipt even if the controller wrote no other rows.
func TestControlRestartKeepsDispatchedWakeWithoutJournal(t *testing.T) {
	forComponentStores(t, func(t *testing.T, store Store) {
		ctx := t.Context()
		wakes, control := store.(WakeStore), store.(ControlStore)
		res, err := wakes.ReserveWake(ctx, WakeRequest{ID: "first"}, 10*time.Second)
		require.NoError(t, err)
		first, err := control.ClaimControl(ctx, "first", 10*time.Second)
		require.NoError(t, err)
		marked, err := wakes.MarkWakeDispatched(ctx, first, res)
		require.NoError(t, err)
		require.NoError(t, control.ReleaseControl(ctx, first))
		next, err := control.ClaimControl(ctx, "next", 10*time.Second)
		require.NoError(t, err)
		records, err := control.ControlRecords(ctx, next)
		require.NoError(t, err)
		require.Empty(t, records)
		pending, err := wakes.PendingWakes(ctx, next)
		require.NoError(t, err)
		require.Equal(t, []WakeReservation{marked}, pending)
		require.ErrorIs(t, wakes.SettleWake(ctx, next, res), ErrWakeConflict)
	})
}

func TestWakeCreateJournalTransitions(t *testing.T) {
	forComponentStores(t, func(t *testing.T, store Store) {
		ctx := t.Context()
		wakes, control := store.(WakeCreateStore), store.(ControlStore)
		req := WakeRequest{ID: "create:first", Digest: sha256.Sum256([]byte("bound request"))}
		res, err := wakes.ReserveWake(ctx, req, 10*time.Second)
		require.NoError(t, err)
		intent := json.RawMessage(`{"worker":"a"}`)
		outcome := json.RawMessage(`{"worker":"a","result":"created"}`)
		binding := fmt.Sprintf("%x", req.Digest)
		require.ErrorIs(t, wakes.BeginWakeCreate(ctx, ControlLease{}, res, binding, intent), ErrLeaseLost)
		lease, err := control.ClaimControl(ctx, "control", 10*time.Second)
		require.NoError(t, err)
		require.ErrorIs(t, wakes.BeginWakeCreate(ctx, lease, res, "other offer", intent), ErrWakeConflict)
		require.ErrorIs(t, wakes.FinishWakeCreate(ctx, lease, res, outcome), ErrWakeConflict)
		stale := res
		stale.Attempt += "-old"
		require.ErrorIs(t, wakes.BeginWakeCreate(ctx, lease, stale, binding, intent), ErrWakeExpired)
		records, err := control.ControlRecords(ctx, lease)
		require.NoError(t, err)
		require.Empty(t, records)
		rows, err := wakes.PendingWakes(ctx, lease)
		require.NoError(t, err)
		require.Equal(t, []WakeReservation{res}, rows)
		require.NoError(t, wakes.BeginWakeCreate(ctx, lease, res, binding, intent))
		require.ErrorIs(t, wakes.BeginWakeCreate(ctx, lease, res, binding, intent), ErrWakeConflict)
		require.ErrorIs(t, wakes.FinishWakeCreate(ctx, lease, stale, outcome), ErrWakeExpired)
		require.ErrorIs(t, wakes.FinishWakeCreate(ctx, ControlLease{}, res, outcome), ErrLeaseLost)
		records, err = control.ControlRecords(ctx, lease)
		require.NoError(t, err)
		require.JSONEq(t, string(intent), string(records[req.ID]))
		marked := res
		marked.Dispatched = true
		rows, err = wakes.PendingWakes(ctx, lease)
		require.NoError(t, err)
		require.Equal(t, []WakeReservation{marked}, rows)
		require.NoError(t, wakes.FinishWakeCreate(ctx, lease, marked, outcome))
		fresh, err := wakes.ReserveWake(ctx, req, 10*time.Second)
		require.NoError(t, err)
		require.NotEqual(t, res.Attempt, fresh.Attempt)
		require.NoError(t, wakes.FinishWakeCreate(ctx, lease, marked, outcome), "lost acknowledgement")
		require.ErrorIs(t, wakes.BeginWakeCreate(ctx, lease, fresh, binding, intent), ErrWakeConflict)
		records, err = control.ControlRecords(ctx, lease)
		require.NoError(t, err)
		require.JSONEq(t, string(outcome), string(records[req.ID]))
		rows, err = wakes.PendingWakes(ctx, lease)
		require.NoError(t, err)
		require.Equal(t, []WakeReservation{fresh}, rows)
	})
}

// The next attempt of a key takes the place of the exact finished row, in one
// step with its dispatch and membership. No other state of the key lets it begin.
func TestReplaceWakeCreate(t *testing.T) {
	for _, warm := range []bool{false, true} {
		t.Run(map[bool]string{false: "cold", true: "warm"}[warm], func(t *testing.T) {
			forComponentStores(t, func(t *testing.T, store Store) {
				ctx := t.Context()
				creates, control, journal := store.(PublicCreateStore), store.(ControlStore), store.(MembershipJournal)
				req := WakeRequest{ID: "create:again"}
				binding := fmt.Sprintf("%x", req.Digest)
				started, failed, second := json.RawMessage(`{"worker":"fn"}`), json.RawMessage(`{"worker":"fn","result":"none"}`), json.RawMessage(`{"worker":"a"}`)
				lease, err := control.ClaimControl(ctx, "control", 10*time.Second)
				require.NoError(t, err)
				reserve := func() WakeReservation {
					res, err := creates.ReserveWake(ctx, req, 10*time.Second)
					require.NoError(t, err)
					return res
				}
				requireRow := func(want json.RawMessage, reserved bool) {
					t.Helper()
					row, _, err := creates.CreateRecord(ctx, lease, req.ID, "", false)
					require.NoError(t, err)
					require.Equal(t, string(want), string(row))
					pending, err := journal.HasPendingCreate(ctx, lease, req.ID)
					require.NoError(t, err)
					require.Equal(t, reserved, pending)
				}
				first := reserve()
				require.ErrorIs(t, creates.ReplaceWakeCreate(ctx, lease, first, binding, failed, second), ErrWakeConflict, "no row")
				require.NoError(t, creates.BeginWakeCreate(ctx, lease, first, binding, started))
				unfinished := req
				unfinished.ID = "create:unfinished"
				warmFirst := WakeReservation{RequestID: unfinished.ID}
				require.NoError(t, creates.BeginWakeCreate(ctx, lease, warmFirst, binding, started))
				require.ErrorIs(t, creates.ReplaceWakeCreate(ctx, lease, warmFirst, binding, started, second), ErrWakeConflict, "unfinished row")
				require.NoError(t, creates.FinishWakeCreate(ctx, lease, first, failed))

				next := WakeReservation{RequestID: req.ID}
				if !warm {
					next = reserve()
				}
				require.ErrorIs(t, creates.BeginWakeCreate(ctx, lease, next, binding, second), ErrWakeConflict)
				require.ErrorIs(t, creates.ReplaceWakeCreate(ctx, lease, next, binding, started, second), ErrWakeConflict, "another row")
				require.ErrorIs(t, creates.ReplaceWakeCreate(ctx, ControlLease{}, next, binding, failed, second), ErrLeaseLost)
				requireRow(failed, false)
				require.NoError(t, creates.ReplaceWakeCreate(ctx, lease, next, binding, failed, second))
				requireRow(second, true)
				require.ErrorIs(t, creates.ReplaceWakeCreate(ctx, lease, next, binding, failed, second), ErrWakeConflict, "repeated")
				require.ErrorIs(t, creates.FinishWakeCreate(ctx, lease, first, failed), ErrWakeExpired, "a late write of the first attempt")
				requireRow(second, true)
				rows, err := creates.PendingWakes(ctx, lease)
				require.NoError(t, err)
				require.Len(t, rows, map[bool]int{false: 1, true: 0}[warm])
			})
		})
	}
}

func TestRedisWakeCreateRefusesPartialJournalWrites(t *testing.T) {
	ctx := t.Context()
	admin := testRedis(t)
	user, password := "wake-control-"+rand.Text(), rand.Text()
	controlKey := admin.controlKey()
	// The first write is allowed. Deny the second to exercise Redis script
	// errors, which do not roll back commands already executed.
	require.NoError(t, admin.client.Do(ctx, "ACL", "SETUSER", user, "on", ">"+password,
		"+ping", "+hello", "+eval", "+evalsha", "+time", "+hmget", "+hget", "+hexists", "+hlen",
		"%R~"+admin.retirementKey(), "~"+controlKey, "~"+admin.createRecordsKey(), "~"+admin.cleanupRecordsKey(), "~"+admin.liveKey(), "~"+controlKey+":wake", "(+hset ~"+controlKey+":wake)").Err())
	t.Cleanup(func() { require.NoError(t, admin.client.Do(context.Background(), "ACL", "DELUSER", user).Err()) })
	control, err := NewRedis(ctx, storage.RedisConfig{Addr: redistestenv.Address(t), Prefix: admin.prefix, Username: user, Password: password}, make([]byte, 32))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, control.Close()) })
	req := WakeRequest{ID: "create:acl"}
	res, err := admin.ReserveWake(ctx, req, 10*time.Second)
	require.NoError(t, err)
	lease, err := admin.ClaimControl(ctx, "control", 10*time.Second)
	require.NoError(t, err)
	binding := fmt.Sprintf("%x", req.Digest)
	intent := json.RawMessage(`{"worker":"a"}`)
	require.Error(t, control.BeginWakeCreate(ctx, lease, res, binding, intent))
	records, err := admin.ControlRecords(ctx, lease)
	require.NoError(t, err)
	require.Empty(t, records)
	require.NoError(t, admin.BeginWakeCreate(ctx, lease, res, binding, intent), "failed journal write must restore the undispatched row")
	require.NoError(t, admin.client.Do(ctx, "ACL", "SETUSER", user, "+hset").Err())
	outcome := json.RawMessage(`{"result":"created"}`)
	require.Error(t, control.FinishWakeCreate(ctx, lease, res, outcome))
	records, err = admin.ControlRecords(ctx, lease)
	require.NoError(t, err)
	require.JSONEq(t, string(intent), string(records[req.ID]))
	rows, err := admin.PendingWakes(ctx, lease)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.True(t, rows[0].Dispatched)
	require.NoError(t, admin.client.Do(ctx, "ACL", "SETUSER", user, "+hdel").Err())
	require.NoError(t, control.FinishWakeCreate(ctx, lease, res, outcome))
}

func TestAbandonWakeOnlyReleasesExactUndispatchedAttempt(t *testing.T) {
	forComponentStores(t, func(t *testing.T, store Store) {
		ctx := t.Context()
		wakes := store.(interface {
			WakeStore
			AbandonWake(context.Context, WakeReservation) error
		})
		req := WakeRequest{ID: "abandon"}
		first, err := wakes.ReserveWake(ctx, req, 10*time.Second)
		require.NoError(t, err)
		require.NoError(t, wakes.AbandonWake(ctx, first))
		next, err := wakes.ReserveWake(ctx, req, 10*time.Second)
		require.NoError(t, err)
		require.ErrorIs(t, wakes.AbandonWake(ctx, first), ErrWakeExpired)
		lease, err := store.(ControlStore).ClaimControl(ctx, "owner", time.Second)
		require.NoError(t, err)
		marked, err := wakes.MarkWakeDispatched(ctx, lease, next)
		require.NoError(t, err)
		require.ErrorIs(t, wakes.AbandonWake(ctx, next), ErrWakeDispatched)
		rows, err := wakes.PendingWakes(ctx, lease)
		require.NoError(t, err)
		require.Equal(t, []WakeReservation{marked}, rows)
	})
}

// An unleased launcher can reclaim an expired undispatched row, but even an
// expired dispatched row must keep its exact receipt until control settles it.
func TestWakeIngressReclaimsOnlyProvableAbandonment(t *testing.T) {
	for _, operation := range []string{"reserve", "supervise"} {
		t.Run(operation, func(t *testing.T) {
			ctx := t.Context()
			control := testRedis(t)
			ingress, err := NewRedisWakeIngress(ctx, storage.RedisConfig{Addr: redistestenv.Address(t), Prefix: control.prefix})
			require.NoError(t, err)
			defer func() { require.NoError(t, ingress.Close()) }()
			lease, err := control.ClaimControl(ctx, "control", 5*time.Second)
			require.NoError(t, err)
			sent, err := ingress.ReserveWake(ctx, WakeRequest{ID: "sent"}, time.Second)
			require.NoError(t, err)
			sent, err = control.MarkWakeDispatched(ctx, lease, sent)
			require.NoError(t, err)
			orphan, err := ingress.ReserveWake(ctx, WakeRequest{ID: "abandoned"}, time.Millisecond)
			require.NoError(t, err)
			require.NoError(t, control.ReleaseControl(ctx, lease))
			time.Sleep(time.Second)
			var generation string
			if operation == "reserve" {
				next, err := ingress.ReserveWake(ctx, WakeRequest{ID: "next"}, time.Second)
				require.NoError(t, err)
				generation = next.Generation
			} else {
				generation, err = ingress.DesiredGeneration(ctx)
				require.NoError(t, err)
			}
			require.Equal(t, orphan.Generation, generation)
			hash := control.controlKey() + ":wake"
			exists, err := control.client.HExists(ctx, hash, "request:"+orphan.RequestID).Result()
			require.NoError(t, err)
			require.False(t, exists)
			raw, err := control.client.HGet(ctx, hash, "request:"+sent.RequestID).Bytes()
			require.NoError(t, err)
			var retained WakeReservation
			require.NoError(t, json.Unmarshal(raw, &retained))
			require.Equal(t, sent, retained)
		})
	}
}
