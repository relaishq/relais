//go:build !windows

package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/pkg/callharness"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/relaishq/relais/pkg/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Named relay slots remember the terminal route after release. Observe the
// successor's exact cleanup request as it passes through to the live relay.
func observeEndCleanup(t *testing.T, f *supervisedRuntime) <-chan sessionstore.Lease {
	t.Helper()
	s := f.sys
	forgot := make(chan sessionstore.Lease, 8)
	f.relayArgs = nil
	for _, slot := range []string{"r1", "r2"} {
		httpAddr := s.ports.reserve(t, "tcp")
		child := s.start(slot, filepath.Join(s.bin, "relais-relay"), "-relay-lease", slot, "-relay-slot", slot, "-buffer-off", "-http", httpAddr, "-media", "127.0.0.1:0", "-leg", "127.0.0.1:0")
		ready, err := child.Ready(s.ctx)
		require.NoError(t, err)
		if slot == "r1" {
			s.media = ready.Media
		}
		target, err := url.Parse(ready.HTTP)
		require.NoError(t, err)
		proxy := httputil.NewSingleHostReverseProxy(target)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/forget-tenure") {
				var lease sessionstore.Lease
				var body strings.Builder
				if err := json.NewDecoder(io.TeeReader(r.Body, &body)).Decode(&lease); err != nil {
					t.Errorf("decode cleanup: %v", err)
					return
				}
				r.Body = io.NopCloser(strings.NewReader(body.String()))
				forgot <- lease
			}
			proxy.ServeHTTP(w, r)
		}))
		t.Cleanup(server.Close)
		f.relayArgs = append(f.relayArgs, "-relay", slot+"="+server.URL)
	}
	return forgot
}

type candidateSettlement struct{ key, worker, epoch string }

// Hold the committed transfer reply before it reaches control. Observe the
// successor settling that exact candidate on the real Redis connection.
func watchControlTransfer(t *testing.T, f *supervisedRuntime, gate *operationReplyGate, dropTransfer bool) <-chan candidateSettlement {
	t.Helper()
	settled := make(chan candidateSettlement, 8)
	proxy := observeStoreReplies(t, f.admin.Options().Addr, func(args []string, reply []byte) bool {
		if len(args) < 4 || (args[0] != "evalsha" && args[0] != "eval") || reply[0] == '-' {
			return true
		}
		keys, err := strconv.Atoi(args[2])
		op := 3 + keys
		if err != nil || keys < 1 || len(args) <= op+2 {
			return true
		}
		switch args[op] {
		case "transfer":
			if dropTransfer && gate.armed.CompareAndSwap(true, false) {
				close(gate.entered)
				select {
				case <-gate.release:
				case <-f.sys.ctx.Done():
				}
				return false
			}
		case "settle":
			select {
			case settled <- candidateSettlement{args[3], args[op+1], args[op+2]}:
			case <-f.sys.ctx.Done():
			}
		}
		return true
	})
	f.controlEnv = append(slices.Clone(f.sys.env), "RELAIS_REDIS_ADDR="+proxy)
	return settled
}

func TestSupervisedControlInterruptedOperationsProcesses(t *testing.T) {
	if testing.Short() {
		t.Skip("supervised operation recovery with live processes")
	}
	addr := standaloneRestartRedis(t)
	bin := restartBinaries(t)
	for _, operation := range []string{"create", "transfer", "resume", "end", "drain"} {
		t.Run(operation, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
			defer cancel()
			sys := newRestartProcesses(t, ctx, bin, addr, false)
			f := newSupervisedRuntime(t, sys, addr)
			store, err := sessionstore.NewRedis(ctx, storage.RedisConfig{Addr: addr, Prefix: f.prefix}, make([]byte, 32))
			require.NoError(t, err)
			defer func() { require.NoError(t, store.Close()) }()
			gate := &operationReplyGate{entered: make(chan struct{}), release: make(chan struct{})}
			var cleanup <-chan sessionstore.Lease
			var settled <-chan candidateSettlement
			worker := 0
			switch operation {
			case "create":
				gate.path = "/sessions"
			case "end":
				gate.path = "/sessions/"
				cleanup = observeEndCleanup(t, f)
			case "drain":
				gate.path = "/export"
			case "resume":
				worker = 1
				gate.path = "/resume"
				settled = watchControlTransfer(t, f, gate, false)
			case "transfer":
				settled = watchControlTransfer(t, f, gate, true)
			}
			if gate.path != "" {
				sys.workerURLs[worker] = gate.proxy(t, sys.workerURLs[worker])
			}

			f.firstWake()
			control := f.nextControl()
			sys.waitReady()
			if operation == "end" {
				// Ready needs only one placeable worker, and each named relay
				// slot pairs workers one at a time. The dial below pins worker 0.
				require.Eventually(t, func() bool {
					status, err := sys.status()
					return err == nil && status.Pool.Ready == 2
				}, 12*time.Second, 20*time.Millisecond)
			}
			h := sys.harness(t)
			call, err := h.Dial(ctx, callharness.CallOptions{Worker: 0})
			require.NoError(t, err)
			flow, stop := context.WithCancel(ctx)
			sent := make(chan struct{})
			go func() { defer close(sent); _ = call.SendMedia(flow, 40*time.Second) }()
			defer func() { stop(); <-sent }()
			require.Eventually(t, func() bool {
				track := call.RelaySnapshot().Track("audio")
				return track != nil && track.Packets >= 25
			}, 5*time.Second, 20*time.Millisecond)
			id := call.SessionID()
			source, err := store.Get(ctx, id)
			require.NoError(t, err)
			gate.armed.Store(true)
			done := make(chan error, 1)
			go func() {
				method, path := http.MethodPost, "/calls/"+id+"/move?to=1"
				switch operation {
				case "create":
					_, err := h.Dial(ctx, callharness.CallOptions{Worker: 0})
					done <- err
					return
				case "drain":
					path = "/workers/0/drain"
				case "end":
					method, path = http.MethodDelete, "/calls/"+id
				}
				done <- privateapi.Do(ctx, http.DefaultClient, "http://"+sys.control, method, path, nil, nil, controlplane.RemoteErrors)
			}()
			select {
			case <-gate.entered:
			case <-time.After(8 * time.Second):
				t.Fatal("operation never reached its committed response")
			}
			expected := controlplane.RestartOutcome{ID: id, Operation: operation, Code: "interrupted"}
			var candidate *sessionstore.Lease

			switch operation {
			case "create":
				keys, err := f.admin.HKeys(ctx, f.key+":creates").Result()
				require.NoError(t, err)
				var pending []string
				for _, key := range keys {
					if k, ok := strings.CutPrefix(key, "record:create:"); ok {
						pending = append(pending, k)
					}
				}
				require.Len(t, pending, 1)
				expected.ID, expected.Outcome = pending[0], "reconciled"
				sys.kill(sys.workerChildren[0])
			case "transfer", "resume":
				intents, err := store.ControlIntents(ctx)
				require.NoError(t, err)
				require.Len(t, intents, 1)
				require.Equal(t, id, intents[0].ID)
				require.Equal(t, source.Epoch, intents[0].Lease.Epoch)
				candidate = intents[0].Candidate
				require.NotNil(t, candidate)
				require.Greater(t, candidate.Epoch, source.Epoch)
				atFault, err := store.Get(ctx, id)
				require.NoError(t, err)
				require.Equal(t, candidate.Worker, atFault.Worker)
				require.Equal(t, candidate.Epoch, atFault.Epoch)
				require.Empty(t, settled, "settlement evidence must come from the successor")
				expected.Operation, expected.Outcome = "move", "live"
			case "end":
				expected.Outcome = "ended"
			case "drain":
				expected.ID, expected.Outcome = "0", "partial"
			}
			require.Empty(t, cleanup, "relay cleanup must come from the successor")
			resumes := gate.resumes.Load()
			sys.kill(control)
			close(gate.release)
			require.Error(t, <-done)
			f.nextControl()
			sys.waitReady()
			require.EventuallyWithT(t, func(c *assert.CollectT) {
				s, err := sys.status()
				if !assert.NoError(c, err) || !assert.NotNil(c, s.Rebuild) {
					return
				}
				assert.Contains(c, s.Rebuild.Outcomes, expected)
				switch operation {
				case "create":
					assert.Equal(c, 2, len(s.Calls)+int(s.LostCount))
					assert.Zero(c, s.Pool.Reservations)
					for _, call := range s.Calls {
						if call.ID == id {
							assert.Equal(c, "1", call.Owner)
							assert.Positive(c, call.TakeoverCount)
							return
						}
					}
					c.Errorf("existing call missing")
				case "drain":
					assert.True(c, s.Workers[0].Draining)
				}
			}, 10*time.Second, 50*time.Millisecond)
			switch operation {
			case "create":
				pending, err := f.admin.HExists(ctx, f.key+":creates", "record:create:"+expected.ID).Result()
				require.NoError(t, err)
				require.False(t, pending, "reconciled create still reserves capacity")
			case "drain":
				marked, err := f.admin.HExists(ctx, f.key, "record:drain:0").Result()
				require.NoError(t, err)
				require.True(t, marked, "the partial drain must keep its durable placement fence")
			case "resume", "transfer":
				select {
				case observed := <-settled:
					require.Equal(t, candidateSettlement{f.prefix + "lease:{sess:" + id + "}", candidate.Worker.String(), strconv.FormatUint(candidate.Epoch, 10)}, observed)
				case <-time.After(time.Second):
					t.Fatal("successor never settled the recorded candidate")
				}
				owner, err := store.Get(ctx, id)
				require.NoError(t, err)
				if operation == "resume" {
					require.Equal(t, candidate.Worker, owner.Worker)
					require.Equal(t, candidate.Epoch, owner.Epoch)
					require.Equal(t, resumes, gate.resumes.Load(), "installed target resumed twice")
				} else {
					require.Greater(t, owner.Epoch, candidate.Epoch, "missing installation must be fenced before another resume")
				}
			case "end":
				ended, err := store.Get(ctx, id)
				require.ErrorIs(t, err, sessionstore.ErrEnded)
				require.Equal(t, source.Worker, ended.Worker)
				require.Equal(t, source.Epoch, ended.Epoch)
				select {
				case lease := <-cleanup:
					require.Equal(t, id, lease.SessionID)
					require.Equal(t, source.Worker, lease.Worker)
					require.Equal(t, source.Epoch, lease.Epoch)
				case <-time.After(time.Second):
					t.Fatal("successor did not clean the ended relay tenure")
				}
			}
			intents, err := store.ControlIntents(ctx)
			require.NoError(t, err)
			require.Empty(t, intents)
			sys.assertOwners(t)
		})
	}
}
