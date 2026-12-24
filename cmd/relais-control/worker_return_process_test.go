package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/pkg/controlplane"
)

// workerReturn drives real workers that stop and come back under the same name
// and addresses, as a systemd unit does on one host.
type workerReturn struct {
	*restartProcesses
	admin *redis.Client
	key   string
	runs  int
}

func newWorkerReturn(t *testing.T, controlArgs ...string) *workerReturn {
	t.Helper()
	if testing.Short() {
		t.Skip("real worker return processes")
	}
	addr := standaloneRestartRedis(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	t.Cleanup(cancel)
	w := &workerReturn{restartProcesses: newRestartProcesses(t, ctx, restartBinaries(t), addr, false), admin: redis.NewClient(&redis.Options{Addr: addr})}
	t.Cleanup(func() { _ = w.admin.Close() })
	for _, env := range w.env {
		if prefix, ok := strings.CutPrefix(env, "RELAIS_REDIS_PREFIX="); ok {
			w.key = prefix + "control:{control}"
		}
	}
	w.startDynamicControl(controlArgs...)
	w.awaitWorker(0, false)
	w.awaitWorker(1, false)
	return w
}

// startDynamicControl uses worker registration, as the AWS template does.
func (w *workerReturn) startDynamicControl(args ...string) {
	w.t.Helper()
	w.generation++
	w.controlChild = w.start(fmt.Sprintf("control-%d", w.generation), append([]string{filepath.Join(w.bin, "relais-control"),
		"-http", w.control, "-relay", "http://" + w.relay, "-worker-registration"}, args...)...)
}

func (w *workerReturn) worker(i int) (controlplane.WorkerStatus, bool) {
	status, err := w.status()
	if err == nil {
		for _, worker := range status.Workers {
			if worker.Name == fmt.Sprint(i) {
				return worker, true
			}
		}
	}
	return controlplane.WorkerStatus{}, false
}

// stop sends the normal service stop. The worker drains and exits cleanly.
func (w *workerReturn) stop(i int) {
	w.t.Helper()
	require.NoError(w.t, w.workerChildren[i].SignalGroup(syscall.SIGTERM))
	<-w.workerChildren[i].Done()
	require.NoError(w.t, w.workerChildren[i].Err(), "worker %d did not stop cleanly", i)
}

// replacedAfter waits until control knows of a change since the last heartbeat
// of the old process, and returns how long the worker had been silent.
func (w *workerReturn) replacedAfter(i int, old controlplane.WorkerStatus) time.Duration {
	w.t.Helper()
	require.Eventually(w.t, func() bool {
		worker, ok := w.worker(i)
		return ok && (worker.Dead || worker.LastHeartbeat.After(old.LastHeartbeat))
	}, 5*time.Second, 2*time.Millisecond)
	return time.Since(old.LastHeartbeat)
}

func (w *workerReturn) awaitDead(i int) {
	w.t.Helper()
	require.Eventually(w.t, func() bool {
		worker, ok := w.worker(i)
		return ok && worker.Dead && !worker.Recovering
	}, 5*time.Second, 20*time.Millisecond)
}

func (w *workerReturn) launch(i int) {
	w.t.Helper()
	w.runs++
	w.workerChildren[i] = w.start(fmt.Sprintf("worker-%d-return-%d", i, w.runs), w.workerArgs[i]...)
}

// awaitWorker waits until the current process of worker i is an accepted
// member. Then the worker must take a call, or stay draining and refuse calls.
func (w *workerReturn) awaitWorker(i int, draining bool) {
	w.t.Helper()
	started := time.Now()
	require.Eventually(w.t, func() bool {
		worker, ok := w.worker(i)
		// Control ends the mark of a normal stop shortly after the join.
		return ok && !worker.Dead && !worker.Recovering && !worker.LivenessUnknown && worker.LastHeartbeat.After(started) && worker.Draining == draining
	}, 10*time.Second, 20*time.Millisecond, "worker %d never joined with draining=%t", i, draining)
	if !draining {
		// The relay accepts the new process shortly after control does.
		require.Eventually(w.t, func() bool { return w.create(i) == http.StatusCreated }, 5*time.Second, 50*time.Millisecond)
		return
	}
	// Longer than two passes of the job that ends the mark of a normal stop.
	require.Never(w.t, func() bool { return w.create(i) != http.StatusConflict }, 3*time.Second, 200*time.Millisecond)
	worker, ok := w.worker(i)
	require.True(w.t, ok && worker.Draining && !worker.Dead)
}

// create asks for a call on worker i and ends it again.
func (w *workerReturn) create(i int) int {
	w.t.Helper()
	offer, err := os.Open("../../pkg/callharness/testdata/chrome-offer.sdp")
	require.NoError(w.t, err)
	defer func() { _ = offer.Close() }()
	resp, err := http.Post(fmt.Sprintf("http://%s/calls?worker=%d", w.control, i), "application/sdp", offer)
	require.NoError(w.t, err)
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode == http.StatusCreated {
		req, err := http.NewRequestWithContext(w.ctx, http.MethodDelete, "http://"+w.control+resp.Header.Get("Location"), nil)
		require.NoError(w.t, err)
		ended, err := http.DefaultClient.Do(req)
		require.NoError(w.t, err)
		require.NoError(w.t, ended.Body.Close())
		require.Less(w.t, ended.StatusCode, 300)
	}
	return resp.StatusCode
}

// marked reports whether the store holds the draining mark for worker i.
func (w *workerReturn) marked(i int) bool {
	w.t.Helper()
	marked, err := w.admin.HExists(w.ctx, w.key, fmt.Sprintf("record:drain:%d", i)).Result()
	require.NoError(w.t, err)
	return marked
}

func (w *workerReturn) post(path string) error {
	return privateapi.Do(w.ctx, http.DefaultClient, "http://"+w.control, http.MethodPost, path, nil, nil, controlplane.RemoteErrors)
}

// replace is the operator step that ends the mark of an operator's drain.
func (w *workerReturn) replace(i int) {
	w.t.Helper()
	w.stop(i)
	w.awaitDead(i)
	require.NoError(w.t, w.post(fmt.Sprintf("/private/workers/%d/replace", i)))
	require.False(w.t, w.marked(i))
	w.launch(i)
	w.awaitWorker(i, false)
}

// A worker that stopped normally and came back takes calls again without an
// operator, as a crashed one does. An operator's drain stays through a restart
// until the operator calls /replace while the worker is stopped.
func TestReturnedWorkerTakesCallsProcesses(t *testing.T) {
	w := newWorkerReturn(t)

	w.kill(w.workerChildren[0])
	w.launch(0)
	w.awaitWorker(0, false)

	w.stop(0)
	require.False(t, w.marked(0), "the mark of the worker's own shutdown is not stored")
	w.awaitDead(0)
	w.launch(0)
	w.awaitWorker(0, false)

	// The new process joins before control misses the old one. Silence makes a
	// worker dead only 400 ms after its last heartbeat, so a change before that
	// comes from the join. A slow machine gets more attempts.
	for attempt := 1; ; attempt++ {
		w.stop(0)
		old, ok := w.worker(0)
		require.True(t, ok && old.Draining)
		w.launch(0)
		silence := w.replacedAfter(0, old)
		t.Logf("attempt %d: control saw the new process %v after the last heartbeat of the old one", attempt, silence)
		w.awaitWorker(0, false)
		if !old.Dead && silence < 400*time.Millisecond {
			break
		}
		require.Less(t, attempt, 10, "the worker never came back early")
	}

	// An operator's drain, before and after the worker's own stop.
	require.NoError(t, w.post("/workers/0/drain"))
	require.True(t, w.marked(0))
	w.stop(0)
	w.awaitDead(0)
	w.launch(0)
	w.awaitWorker(0, true)
	require.Error(t, w.post("/private/workers/0/replace"), "a live worker's mark cannot be cleared")
	w.replace(0)
	w.stop(0)
	require.NoError(t, w.post("/workers/0/drain"))
	require.True(t, w.marked(0))
	w.launch(0)
	w.awaitWorker(0, true)
	w.replace(0)

	// Control restarts between the stop and the return.
	w.stop(0)
	w.awaitDead(0)
	w.kill(w.controlChild)
	w.startDynamicControl()
	w.launch(0)
	w.awaitWorker(0, false)

	// Every worker stops and comes back: control serves calls again.
	for i := range 2 {
		w.stop(i)
	}
	for i := range 2 {
		w.awaitDead(i)
		w.launch(i)
	}
	for i := range 2 {
		w.awaitWorker(i, false)
	}
	require.Eventually(t, func() bool {
		status, err := w.status()
		return err == nil && status.Ready && status.Pool.Ready == 2
	}, 5*time.Second, 20*time.Millisecond)
}

// Three returns end even an operator's drain: control forgets a stopped
// registered worker after the retirement grace, and a worker at another address
// or a dial-out worker gets a new registration when it joins.
func TestReturnedWorkerLosesAnOperatorDrainProcesses(t *testing.T) {
	w := newWorkerReturn(t, "-worker-retirement-grace", "1s")
	awaitForgotten := func(i int) {
		require.Eventually(t, func() bool { _, known := w.worker(i); return !known && !w.marked(i) }, 10*time.Second, 20*time.Millisecond)
	}
	require.NoError(t, w.post("/workers/0/drain"))
	for i := range 2 {
		w.stop(i)
		require.Equal(t, i == 0, w.marked(i))
	}
	for i := range 2 {
		awaitForgotten(i)
		require.ErrorContains(t, w.post(fmt.Sprintf("/private/workers/%d/replace", i)), "unknown worker")
		w.launch(i)
	}
	for i := range 2 {
		w.awaitWorker(i, false)
	}

	w.stop(0)
	awaitForgotten(0)
	args := w.workerArgs[0]
	require.Equal(t, "-http", args[3])
	w.workerArgs[0] = append(append(slices.Clone(args[:3]), "-connect", "dial-out"), args[5:]...)
	w.launch(0)
	w.awaitWorker(0, false)
	// With the default grace of two minutes, control cannot forget the worker
	// here: the new process replaces the registration.
	w.kill(w.controlChild)
	w.startDynamicControl()
	w.awaitWorker(0, false)
	require.NoError(t, w.post("/workers/0/drain"))
	w.stop(0)
	w.awaitDead(0)
	require.True(t, w.marked(0))
	w.launch(0)
	w.awaitWorker(0, false)
	require.False(t, w.marked(0))

	require.NoError(t, w.post("/workers/1/drain"))
	w.stop(1)
	w.awaitDead(1)
	require.True(t, w.marked(1))
	w.workerArgs[1] = append(slices.Clone(w.workerArgs[1]), "-media", "127.0.0.1:0") // the last flag counts
	w.launch(1)
	w.awaitWorker(1, false)
	require.False(t, w.marked(1))
}
