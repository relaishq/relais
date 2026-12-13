package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/clusterprocess"
	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/internal/relayruntime"
	"github.com/relaishq/relais/internal/workerauth"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/relaishq/relais/pkg/workerapp"
	"github.com/stretchr/testify/require"
)

func TestPartialStopWorkerChild(t *testing.T) {
	if os.Getenv("RELAIS_TEST_PARTIAL_STOP_WORKER") != "1" {
		return
	}
	args := os.Args[slices.Index(os.Args, "--")+1:]
	require.NoError(t, workerapp.Run(t.Context(), args, workerapp.Options{}))
}

func stopPartialWorker(t *testing.T, db *sessionstore.Redis, guard sessionstore.ControlLease, obs sessionstore.IdleObservation, endpoint, prefix string, relay clusterprocess.Ready) {
	t.Helper()
	bin, err := os.Executable()
	require.NoError(t, err)
	t.Setenv("RELAIS_WORKER_CREDENTIAL", rand.Text())
	credential, err := workerauth.Load()
	require.NoError(t, err)
	env := append(os.Environ(), "RELAIS_TEST_PARTIAL_STOP_WORKER=1", "RELAIS_SESSIONSTORE_KEY="+strings.Repeat("00", 32))
	child, err := clusterprocess.Start(t.TempDir(), "worker", env, bin, "-test.run=^TestPartialStopWorkerChild$", "--",
		"-scale-to-zero-store", "-name", "w", "-control", "http://127.0.0.1:1", "-redis", endpoint, "-redis-prefix", prefix,
		"-relay-leg", relay.Leg, "-relay-media", relay.Media, "-http", "127.0.0.1:0", "-media", "127.0.0.1:0", "-frame-cache-off")
	require.NoError(t, err)
	t.Cleanup(child.Stop)
	ready := readyCommand(t, child)
	client := credential.WorkerClient(&http.Client{}, "w")
	status, err := (&controlplane.RemoteWorker{URL: ready.HTTP, Client: client}).Status(t.Context())
	require.NoError(t, err)
	record := mediaworker.IdleWorkerRecord{Target: mediaworker.IdleWorkerTarget{
		Generation: obs.Generation, Sequence: obs.Sequence, Name: "w", Instance: status.Instance, Address: status.Address,
	}}
	obs.Proposed = true
	require.NoError(t, db.SwapWorkerIdle(t.Context(), guard, obs, "w", nil, record.Bytes()))
	cmd := mediaworker.IdleWorkerCommand{Authority: guard, Target: record.Target}
	var got mediaworker.IdleWorkerTarget
	require.NoError(t, privateapi.Do(t.Context(), client, ready.HTTP, http.MethodPost, "/idle-retirement", cmd, &got, mediaworker.RemoteErrors))
	require.Equal(t, record.Target, got)
	prior := record.Bytes()
	record.Confirmed = true
	require.NoError(t, db.SwapWorkerIdle(t.Context(), guard, obs, "w", prior, record.Bytes()))
	cmd.Close = true
	// Close delivery can race the worker's service shutdown. Wait for its PID.
	_ = privateapi.Do(t.Context(), client, ready.HTTP, http.MethodPost, "/idle-retirement", cmd, &got, mediaworker.RemoteErrors)
	select {
	case <-child.Done():
		require.NoError(t, child.Err())
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not exit")
	}
}

type beforeRelayRelease struct {
	*sessionstore.RedisOwners
	joined func()
}

func (s beforeRelayRelease) CheckRelayIdleReceipts(ctx context.Context, guard sessionstore.ControlLease, roster sessionstore.RelayIdleRoster) error {
	if err := s.RedisOwners.CheckRelayIdleReceipts(ctx, guard, roster); err != nil {
		return err
	}
	s.joined()
	return nil
}

func TestDispatchAfterParticipantsJoinProcesses(t *testing.T) {
	for _, path := range []string{"warm-public", "keyed", "cold"} {
		t.Run(path, func(t *testing.T) {
			ctx := t.Context()
			owners, addr, prefix := commandStore(t)
			db, guard, obs := proposeRelayIdle(t, addr, prefix)
			dir := shortRuntimeDir(t)
			start := func(name string, flags ...string) (*clusterprocess.Child, relayruntime.Member) {
				socket := filepath.Join(dir, name)
				child := startCommand(t, addr, prefix, append(flags, "-host-id", "wake-host", "-runtime-generation", obs.Generation, "-runtime-socket", socket)...)
				return child, relayruntime.Member{Instance: runtimeIdentity(t, socket).Instance, Socket: socket}
			}
			forwarder, active := start("active")
			ready := readyCommand(t, forwarder)
			_, standby := start("observer", "-standby", "-media", ready.Media, "-leg", ready.Leg, "-http", strings.TrimPrefix(ready.HTTP, "http://"))
			stopPartialWorker(t, db, guard, obs, addr, prefix, ready)
			lease, err := owners.GetRelay(ctx, "default")
			require.NoError(t, err)
			slot := relayruntime.Slot{Control: guard, Generation: obs.Generation, Sequence: obs.Sequence, Slot: lease.Key, Forwarder: active.Instance, Epoch: lease.Epoch, Members: []relayruntime.Member{active, standby}}
			called := false
			_, err = relayruntime.StopSlot(ctx, beforeRelayRelease{owners, func() {
				called = true
				_, err := (&controlplane.RemoteRelay{URL: ready.HTTP}).Status(ctx)
				require.Error(t, err, "the joined forwarder still serves its listener")
				req := sessionstore.WakeRequest{ID: mediaworker.NewCreateKey()}
				res := sessionstore.WakeReservation{RequestID: req.ID}
				if path == "cold" {
					res, err = db.ReserveWake(ctx, req, 10*time.Second)
					require.NoError(t, err)
					require.Equal(t, obs.Generation, res.Generation)
				}
				row := json.RawMessage(`{"worker":"w"}`)
				if path == "keyed" {
					err = db.PutControlRecord(sessionstore.WithMembershipReservation(ctx), guard, req.ID, row)
				} else {
					err = db.BeginWakeCreate(ctx, guard, res, hex.EncodeToString(req.Digest[:]), row)
				}
				require.ErrorIs(t, err, sessionstore.ErrDispatchFenced)
				require.NoError(t, db.QueueRetirementWake(ctx, guard, req, res, 10*time.Second))
				rows, err := db.PendingWakes(ctx, guard)
				require.NoError(t, err)
				require.Len(t, rows, 1)
				reserved := rows[0]
				require.Equal(t, obs.Generation, reserved.Generation)
				require.False(t, reserved.Dispatched)
				if path == "cold" {
					require.Equal(t, res, reserved)
				}
				pending, err := db.HasPendingCreate(ctx, guard, req.ID)
				require.NoError(t, err)
				require.False(t, pending)
			}}, slot)
			require.True(t, called)
			require.Error(t, err)
			current, err := owners.GetRelay(ctx, "default")
			require.NoError(t, err)
			require.Equal(t, lease.Forwarder, current.Forwarder)
			require.Equal(t, lease.Epoch, current.Epoch)
		})
	}
}
