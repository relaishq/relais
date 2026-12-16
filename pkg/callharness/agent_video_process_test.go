//go:build !race && !windows

package callharness

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/clusterprocess"
	"github.com/relaishq/relais/internal/redistestcluster"
	"github.com/relaishq/relais/internal/redistestenv"
	"github.com/relaishq/relais/internal/workerprobe"
	legacy "github.com/relaishq/relais/pkg/agent"
	agent "github.com/relaishq/relais/pkg/agent/v2"
	"github.com/relaishq/relais/pkg/agent/videodemo"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/workerapp"
	"github.com/stretchr/testify/require"
)

// The ADR 0019 slice 1 video gate on real local processes: relais-relay,
// relais-control and three workers that run the video demo agent, on a
// dedicated throwaway Redis. A worker is this test binary run as
// TestVideoAgentProcessWorker. It writes each picture its agent handled and
// each keyframe request it sent to its output, so the records outlive a
// SIGKILL of the worker.

const (
	videoProcessWorkerEnv = "RELAIS_VIDEO_PROCESS_WORKER"
	videoProcessArgsEnv   = "RELAIS_VIDEO_PROCESS_ARGS"
)

// videoProcessLine is one record a worker process writes to stdout.
type videoProcessLine struct {
	Session string             `json:"session,omitempty"`
	Picture *videodemo.Picture `json:"picture,omitempty"`
	Probe   bool               `json:"probe,omitempty"` // test seams installed
	Held    string             `json:"held,omitempty"`  // a checkpoint waits on the hold
	HTTP    string             `json:"http,omitempty"`  // workerapp readiness
	Media   string             `json:"media,omitempty"` // workerapp readiness
}

// videoProcessCommand is one line the test writes to a worker's stdin.
type videoProcessCommand struct {
	Faults *workerprobe.VideoFaults `json:"faults,omitempty"`
	Hold   *bool                    `json:"hold,omitempty"` // hold or release background checkpoints
}

// TestVideoAgentProcessWorker is the worker process, not a test.
func TestVideoAgentProcessWorker(t *testing.T) {
	if os.Getenv(videoProcessWorkerEnv) != "1" {
		t.Skip("worker subprocess of TestVideoAgentProcessGate")
	}
	args := strings.Split(os.Getenv(videoProcessArgsEnv), "\n")
	var name, media string
	for i := 0; i+1 < len(args); i++ {
		switch args[i] {
		case "-name":
			name = args[i+1]
		case "-media":
			media = args[i+1]
		}
	}
	var out sync.Mutex
	emit := func(line videoProcessLine) {
		out.Lock()
		defer out.Unlock()
		_ = json.NewEncoder(os.Stdout).Encode(line)
	}
	log := &videodemo.Log{Sink: func(session string, p videodemo.Picture) { emit(videoProcessLine{Session: session, Picture: &p}) }}
	defer workerprobe.Enable()()
	addr := netip.MustParseAddrPort(media)
	var hold struct {
		sync.Mutex
		release  chan struct{}
		reported bool
	}
	holdCheckpoints := func(ctx context.Context, id string) {
		hold.Lock()
		release, first := hold.release, hold.release != nil && !hold.reported
		hold.reported = hold.reported || first
		hold.Unlock()
		if release == nil {
			return
		}
		if first {
			emit(videoProcessLine{Held: id})
		}
		select {
		case <-ctx.Done():
		case <-release:
		}
	}
	go func() {
		// The worker registers its probe while it starts.
		for workerprobe.SetBeforeSnapshot(addr, holdCheckpoints) != nil {
			time.Sleep(5 * time.Millisecond)
		}
		emit(videoProcessLine{Probe: true})
		commands := bufio.NewScanner(os.Stdin)
		for commands.Scan() {
			var c videoProcessCommand
			if json.Unmarshal(commands.Bytes(), &c) != nil {
				continue
			}
			if c.Faults != nil {
				_ = workerprobe.SetVideoFaults(addr, *c.Faults)
			}
			if c.Hold != nil {
				hold.Lock()
				if *c.Hold && hold.release == nil {
					hold.release, hold.reported = make(chan struct{}), false
				} else if !*c.Hold && hold.release != nil {
					close(hold.release)
					hold.release = nil
				}
				hold.Unlock()
			}
		}
		os.Exit(0) // the test went away
	}()
	err := workerapp.Run(context.Background(), args, workerapp.Options{DefaultAgent: videodemo.Name, Agents: []workerapp.Registration{{
		Name: videodemo.Name, Factory: log.Factory(name), Video: &agent.VideoInputConfig{Rate: videoGateRate}}}})
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

// videoProcess is one worker process.
type videoProcess struct {
	name    int
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	done    chan struct{}
	ready   chan videoProcessLine
	probe   chan struct{}
	life    *workerLifetime
	log     string
	started time.Time
}

func (p *videoProcess) send(c videoProcessCommand) error {
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	_, err = p.stdin.Write(append(b, '\n'))
	return err
}

// videoProcessTopology is relay, control and three workers on one Redis.
type videoProcessTopology struct {
	t                    *testing.T // the current (sub)test
	root                 *testing.T // owns the processes
	g                    *videoGate
	dir, binary          string
	env                  []string
	relayMedia, relayLeg string
	controlURL           string
	media, http          [3]string
	mu                   sync.Mutex
	workers              [3]*videoProcess
	faults               workerprobe.VideoFaults
	held                 chan string
	logs                 []string
}

func videoProcessRedis(t *testing.T) string {
	if addr := redistestenv.Address(t); addr != "" {
		return addr
	}
	return redistestcluster.Standalone(t)
}

func startVideoProcessTopology(t *testing.T) *videoProcessTopology {
	t.Helper()
	if testing.Short() {
		t.Skip("real-process video agent gate")
	}
	if os.Getenv("RELAIS_TEST_REDIS_REQUIRE") != "1" {
		t.Skip("set RELAIS_TEST_REDIS_REQUIRE=1: the process gate needs a dedicated Redis (RELAIS_TEST_REDIS_ADDR) or redis-server to start one")
	}
	redis := videoProcessRedis(t)
	dir := t.TempDir()
	root, err := filepath.Abs("../..")
	require.NoError(t, err)
	for _, name := range []string{"relais-relay", "relais-control"} {
		build := exec.Command("go", "build", "-o", filepath.Join(dir, name), "./cmd/"+name)
		build.Dir = root
		out, err := build.CombinedOutput()
		require.NoError(t, err, "%s", out)
	}
	binary, err := os.Executable()
	require.NoError(t, err)
	key := make([]byte, 32)
	_, err = rand.Read(key)
	require.NoError(t, err)
	var env []string
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if name == "RELAIS_WORKER_CREDENTIAL" || name == "RELAIS_MOVE_DIAGNOSTICS" || name == "RELAIS_PRIVATE_NETS" || strings.HasPrefix(name, "RELAIS_SESSIONSTORE_") || strings.HasPrefix(name, "RELAIS_REDIS_") || strings.HasPrefix(name, "RELAIS_VIDEO_PROCESS_") {
			continue
		}
		env = append(env, entry)
	}
	env = append(env, "RELAIS_REDIS_ADDR="+redis, "RELAIS_REDIS_PREFIX=relais:video-process:"+rand.Text()+":")
	secrets := []string{"RELAIS_WORKER_CREDENTIAL=" + rand.Text(), "RELAIS_SESSIONSTORE_KEY=" + hex.EncodeToString(key)}
	topo := &videoProcessTopology{t: t, root: t, g: newVideoGate(t), dir: dir, binary: binary, env: append(env, secrets...), held: make(chan string, 8)}
	t.Cleanup(func() {
		if t.Failed() {
			topo.dumpLogs()
		}
	})

	start := func(name string, env []string, args ...string) clusterprocess.Ready {
		child, err := clusterprocess.Start(dir, name, env, args...)
		require.NoError(t, err)
		t.Cleanup(child.Stop)
		topo.logs = append(topo.logs, filepath.Join(dir, name+".log"))
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		ready, err := child.Ready(ctx)
		require.NoError(t, err)
		return ready
	}
	relay := start("relay", env, filepath.Join(dir, "relais-relay"), "-media", "127.0.0.1:0", "-leg", "127.0.0.1:0", "-http", "127.0.0.1:0")
	topo.relayMedia, topo.relayLeg = relay.Media, relay.Leg
	controlAddr, err := clusterprocess.FreeTCP()
	require.NoError(t, err)
	topo.controlURL = "http://" + controlAddr
	controlArgs := []string{filepath.Join(dir, "relais-control"), "-http", controlAddr, "-relay", relay.HTTP}
	for i := range 3 {
		topo.media[i], err = clusterprocess.FreeUDP()
		require.NoError(t, err)
		topo.http[i], err = clusterprocess.FreeTCP()
		require.NoError(t, err)
		controlArgs = append(controlArgs, "-worker", strconv.Itoa(i)+"=http://"+topo.http[i])
	}
	for i := range 3 {
		topo.startWorker(i)
	}
	start("control", topo.env, controlArgs...)
	topo.waitControl(20*time.Second, "control readiness with three live workers", func(s controlplane.Status) bool {
		live := 0
		for i := range 3 {
			if videoWorkerLive(s, i, time.Time{}) {
				live++
			}
		}
		return s.Ready && live == 3 && !s.Pool.Stale && s.Pool.Ready == 3
	})
	return topo
}

// startWorker starts worker i at its fixed addresses and waits until it
// serves and its test seams are in place.
func (topo *videoProcessTopology) startWorker(i int) *videoProcess {
	t := topo.t
	t.Helper()
	gen := len(topo.logs)
	logPath := filepath.Join(topo.dir, fmt.Sprintf("worker-%d-%d.log", i, gen))
	logFile, err := os.Create(logPath)
	require.NoError(t, err)
	topo.logs = append(topo.logs, logPath)
	args := []string{"-name", strconv.Itoa(i), "-media", topo.media[i], "-http", topo.http[i], "-control", topo.controlURL,
		"-relay-leg", topo.relayLeg, "-relay-media", topo.relayMedia, "-srtp-diagnostics"}
	cmd := exec.Command(topo.binary, "-test.run=^TestVideoAgentProcessWorker$", "-test.count=1")
	cmd.Env = append(append([]string(nil), topo.env...), videoProcessWorkerEnv+"=1", videoProcessArgsEnv+"="+strings.Join(args, "\n"))
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	stderr, err := cmd.StderrPipe()
	require.NoError(t, err)
	p := &videoProcess{name: i, cmd: cmd, stdin: stdin, done: make(chan struct{}), ready: make(chan videoProcessLine, 1), probe: make(chan struct{}),
		life: &workerLifetime{name: strconv.Itoa(i)}, log: logPath, started: time.Now()}
	require.NoError(t, cmd.Start())
	var logMu sync.Mutex
	writeLog := func(line []byte) {
		logMu.Lock()
		defer logMu.Unlock()
		_, _ = logFile.Write(append(line, '\n'))
	}
	var readers sync.WaitGroup
	readers.Go(func() {
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 64<<10), 1<<20)
		probed := false
		for scanner.Scan() {
			line := scanner.Bytes()
			var v videoProcessLine
			if json.Unmarshal(line, &v) != nil {
				writeLog(line)
				continue
			}
			switch {
			case v.Picture != nil:
				topo.g.log.Add(v.Session, *v.Picture)
			case v.Probe && !probed:
				probed = true
				close(p.probe)
			case v.Held != "":
				topo.held <- v.Held
			case v.HTTP != "":
				p.ready <- v
			}
			writeLog(line)
		}
	})
	readers.Go(func() {
		scanner := bufio.NewScanner(stderr)
		scanner.Buffer(make([]byte, 64<<10), 1<<20)
		for scanner.Scan() {
			line := scanner.Bytes()
			_, trace, ok := bytes.Cut(line, []byte("SRTP_EGRESS "))
			if !ok {
				writeLog(line)
				continue
			}
			if !bytes.Contains(trace, []byte(`"keyframe-request"`)) {
				continue
			}
			var packet mediaworker.PacketTrace
			if json.Unmarshal(trace, &packet) == nil {
				topo.g.trace(packet)
			}
			writeLog(line)
		}
	})
	go func() {
		_ = cmd.Wait()
		readers.Wait()
		_ = logFile.Close()
		close(p.done)
	}()
	topo.root.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-p.done
	})
	select {
	case ready := <-p.ready:
		require.Equal(t, "http://"+topo.http[i], ready.HTTP, "worker %d bound another HTTP address", i)
		require.Equal(t, topo.media[i], ready.Media, "worker %d bound another media address", i)
	case <-p.done:
		t.Fatalf("worker %d exited before readiness; log %s", i, logPath)
	case <-time.After(20 * time.Second):
		t.Fatalf("worker %d readiness timeout; log %s", i, logPath)
	}
	select {
	case <-p.probe:
	case <-time.After(5 * time.Second):
		t.Fatalf("worker %d test seams missing", i)
	}
	topo.mu.Lock()
	faults := topo.faults
	topo.workers[i] = p
	topo.mu.Unlock()
	require.NoError(t, p.send(videoProcessCommand{Faults: &faults}))
	return p
}

// setFaults sets the video faults of every live worker and of later restarts.
// A tap reads them when its tenure starts.
func (topo *videoProcessTopology) setFaults(faults workerprobe.VideoFaults) {
	topo.mu.Lock()
	defer topo.mu.Unlock()
	topo.faults = faults
	for _, p := range topo.workers {
		require.NoError(topo.t, p.send(videoProcessCommand{Faults: &faults}))
	}
}

func (topo *videoProcessTopology) worker(i int) *videoProcess {
	topo.mu.Lock()
	defer topo.mu.Unlock()
	return topo.workers[i]
}

func (topo *videoProcessTopology) status() (controlplane.Status, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, topo.controlURL+"/status", nil)
	if err != nil {
		return controlplane.Status{}, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return controlplane.Status{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	var s controlplane.Status
	if resp.StatusCode != http.StatusOK {
		return s, fmt.Errorf("control status %d", resp.StatusCode)
	}
	return s, json.NewDecoder(resp.Body).Decode(&s)
}

func (topo *videoProcessTopology) waitControl(timeout time.Duration, what string, done func(controlplane.Status) bool) controlplane.Status {
	topo.t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		s, err := topo.status()
		if err == nil && done(s) {
			return s
		}
		if time.Now().After(deadline) {
			topo.t.Fatalf("control did not report %s within %v (last error %v)", what, timeout, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func videoWorkerLive(s controlplane.Status, i int, after time.Time) bool {
	for _, w := range s.Workers {
		if w.Name == strconv.Itoa(i) {
			return !w.Dead && !w.Draining && !w.Recovering && !w.LivenessUnknown && w.LastHeartbeat.After(after)
		}
	}
	return false
}

// videoStats reads a worker's lifetime video counters from its metrics.
func (topo *videoProcessTopology) videoStats(i int) (mediaworker.VideoStats, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+topo.http[i]+"/metrics", nil)
	if err != nil {
		return mediaworker.VideoStats{}, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return mediaworker.VideoStats{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	stats := mediaworker.VideoStats{Skipped: map[string]uint64{}}
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		name, value, ok := strings.Cut(scanner.Text(), " ")
		metric, found := strings.CutPrefix(name, "relais_worker_agent_video_")
		if !ok || !found {
			continue
		}
		n, err := strconv.ParseFloat(value, 64)
		if err != nil {
			return stats, err
		}
		switch reason, skipped := strings.CutPrefix(metric, "skipped_"); {
		case metric == "frames_total":
			stats.Frames = uint64(n)
		case metric == "delivered_total":
			stats.Delivered = uint64(n)
		case skipped && n > 0:
			stats.Skipped[strings.TrimSuffix(reason, "_total")] = uint64(n)
		}
	}
	return stats, scanner.Err()
}

func (topo *videoProcessTopology) dumpLogs() {
	for _, path := range topo.logs {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		lines := strings.Split(strings.TrimSpace(string(data)), "\n")
		lines = lines[max(0, len(lines)-40):]
		topo.t.Logf("last lines of %s:\n%s", filepath.Base(path), strings.Join(lines, "\n"))
	}
}

// videoProcessTenure is a worker process during one call and its counters
// when the call started.
type videoProcessTenure struct {
	p        *videoProcess
	baseline mediaworker.VideoStats
	killed   bool
}

// videoProcessRun is one call through moves and SIGKILL takeovers.
type videoProcessRun struct {
	t       *testing.T
	topo    *videoProcessTopology
	h       *Harness
	call    *Call
	id      string
	stop    func()
	sending chan error
	events  []*videoEvent
	dead    int
	tenures []*videoProcessTenure
}

func (topo *videoProcessTopology) startCall(drop func(VideoFrameSent) bool) *videoProcessRun {
	t := topo.t
	t.Helper()
	r := &videoProcessRun{t: t, topo: topo, dead: -1}
	for i := range 3 {
		stats, err := topo.videoStats(i)
		require.NoError(t, err)
		r.tenures = append(r.tenures, &videoProcessTenure{p: topo.worker(i), baseline: stats})
	}
	relay, err := netip.ParseAddrPort(topo.relayMedia)
	require.NoError(t, err)
	r.h, err = Start(Options{External: &ExternalTopology{SignalingURL: topo.controlURL + "/calls", RelayAddr: relay}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.h.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	r.stop = cancel
	t.Cleanup(cancel)
	r.call, err = r.h.Dial(ctx, CallOptions{Worker: 0, Video: true, VideoData: LongKeyframeIntervalVideo, VideoFrameSent: topo.g.frameSent, DropVideoFrame: drop})
	require.NoError(t, err)
	r.id = r.call.SessionID()
	r.sending = make(chan error, 1)
	go func() { r.sending <- r.call.SendMedia(ctx, 10*time.Minute) }()
	require.Eventually(t, func() bool { return len(topo.g.log.Pictures(r.id)) > 0 }, 10*time.Second, 10*time.Millisecond, "first picture")
	return r
}

func (r *videoProcessRun) owner() int {
	s, err := r.topo.status()
	require.NoError(r.t, err)
	for _, c := range s.Calls {
		if c.ID == r.id {
			owner, err := strconv.Atoi(c.Owner)
			require.NoError(r.t, err)
			return owner
		}
	}
	r.t.Fatalf("call %s has no owner", r.id)
	return -1
}

// move makes a planned move to the next live worker, through control's HTTP
// endpoint.
func (r *videoProcessRun) move() *videoEvent {
	from := r.owner()
	to := (from + 1) % 3
	if to == r.dead {
		to = (to + 1) % 3
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	result, err := r.call.moveExternal(ctx, to)
	require.NoError(r.t, err)
	require.False(r.t, result.Lost)
	e := &videoEvent{kind: "move", at: result.End, from: from, to: to, toAddr: r.topo.media[to]}
	r.events = append(r.events, e)
	return e
}

// kill sends SIGKILL to the owning worker process and waits for control's
// automatic takeover.
func (r *videoProcessRun) kill() *videoEvent {
	from := r.owner()
	p := r.topo.worker(from)
	at := time.Now()
	require.NoError(r.t, p.cmd.Process.Kill())
	p.life.end = at
	for _, tenure := range r.tenures {
		if tenure.p == p {
			tenure.killed = true
		}
	}
	to := -1
	r.topo.waitControl(10*time.Second, "automatic takeover", func(s controlplane.Status) bool {
		for _, c := range s.Calls {
			if c.ID == r.id && c.Owner != strconv.Itoa(from) {
				to, _ = strconv.Atoi(c.Owner)
				return true
			}
		}
		return false
	})
	e := &videoEvent{kind: "takeover", at: at, from: from, to: to, toAddr: r.topo.media[to]}
	r.events = append(r.events, e)
	return e
}

// restartDead restarts the previously killed worker at its addresses and
// waits for control to admit it again, so a call cycles through all three.
func (r *videoProcessRun) restartDead(newDead int) {
	if r.dead >= 0 {
		started := time.Now()
		p := r.topo.startWorker(r.dead)
		p.life.start = started
		r.tenures = append(r.tenures, &videoProcessTenure{p: p, baseline: mediaworker.VideoStats{Skipped: map[string]uint64{}}})
		dead, ready := r.dead, 3
		if newDead >= 0 {
			ready = 2
		}
		// Placement needs control's pool to count the worker ready again.
		r.topo.waitControl(15*time.Second, "re-admission of worker "+strconv.Itoa(dead), func(s controlplane.Status) bool {
			return videoWorkerLive(s, dead, started) && !s.Pool.Stale && s.Pool.Ready == ready
		})
	}
	r.dead = newDead
}

func (r *videoProcessRun) event(kind string) *videoEvent {
	var e *videoEvent
	if kind == "move" {
		e = r.move()
	} else {
		e = r.kill()
	}
	// Resume keyframe requests stay on in the shipped worker; the report
	// names the trigger each first keyframe answered.
	r.topo.g.evaluate(r.id, e, false)
	if kind == "takeover" {
		r.restartDead(e.from)
	}
	return e
}

// finish hangs up and checks the whole call (videoGate.report). Each live
// worker's counters for the call are its metrics minus those at call start,
// once its taps have closed; a SIGKILL takes a worker's counters.
func (r *videoProcessRun) finish() videoGateReport {
	t := r.t
	time.Sleep(time.Second)
	end := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	r.stop()
	<-r.sending
	_, err := r.call.Hangup(ctx)
	require.NoError(t, err)
	var workers []videoWorkerStats
	for _, tenure := range r.tenures {
		w := videoWorkerStats{life: tenure.p.life, addr: r.topo.media[tenure.p.name]}
		if !tenure.killed {
			var stats mediaworker.VideoStats
			require.Eventually(t, func() bool {
				stats, err = r.topo.videoStats(tenure.p.name)
				return err == nil && closedStats(stats)
			}, 5*time.Second, 20*time.Millisecond, "worker %d video taps closed", tenure.p.name)
			b := tenure.baseline
			stats.Frames -= b.Frames
			stats.Delivered -= b.Delivered
			for reason, n := range b.Skipped {
				stats.Skipped[reason] -= n
			}
			w.stats, w.known = stats, true
		}
		workers = append(workers, w)
	}
	if r.dead >= 0 {
		r.restartDead(-1)
	}
	require.NoError(t, r.h.Close())
	return r.topo.g.report(r.id, r.events, end, workers)
}

// TestVideoAgentProcessGate: the video agent gate of TestVideoAgentGate on
// separate relay, control and worker processes on Redis, with real SIGKILLs.
// Ten planned moves and ten takeovers run on five calls of two each (#738).
func TestVideoAgentProcessGate(t *testing.T) {
	topo := startVideoProcessTopology(t)
	var rep videoGateReport
	var latencies []time.Duration
	for range 5 {
		r := topo.startCall(nil)
		time.Sleep(videoGateSteady)
		for _, kind := range []string{"move", "takeover", "move", "takeover"} {
			r.event(kind)
			time.Sleep(videoGateSteady)
		}
		call := r.finish()
		latencies = append(latencies, call.latencies...)
		rep.add(call)
	}
	rep.log(t)
	requireVideoGate(t, rep, latencies, 20)
}

// TestVideoAgentProcessDuplicateControl: the never-twice negative control of
// ADR 0019. The source holds its checkpoints, a dropped caller frame breaks
// its continuity so it delivers the requested keyframe K at once, and a
// SIGKILL follows 100-300 ms later. The relay replays the input since the
// held checkpoint, K included, to the target. With duplicate-window
// suppression off the target delivers K again and the duplicate gate fails;
// with it on (the control of the control) the target skips K as replay.
//
// The caller sends no video from K until the takeover, so K is the last
// replayed frame: a later replayed picture would otherwise replace K in the
// target's one-slot mailbox before the agent takes it, and the source never
// delivered that picture.
func TestVideoAgentProcessDuplicateControl(t *testing.T) {
	topo := startVideoProcessTopology(t)
	for _, c := range []struct {
		name string
		off  bool
	}{{"suppression off", true}, {"suppression on (control of the control)", false}} {
		t.Run(c.name, func(t *testing.T) {
			topo.t = t
			topo.setFaults(workerprobe.VideoFaults{NoDuplicateWindows: c.off})
			var mu sync.Mutex
			var armed, resumed, keySent bool
			var broke time.Time
			r := topo.startCall(func(f VideoFrameSent) bool {
				mu.Lock()
				defer mu.Unlock()
				switch {
				case !armed || resumed:
					return false
				case broke.IsZero():
					if f.Keyframe {
						return false
					}
					broke = time.Now() // the continuity break
					return true
				case !keySent:
					keySent = f.Keyframe
					return false
				}
				return true // no video after K until the takeover
			})
			// Past the 5 s of decoding that resets the request backoff, so
			// the source asks for K at once.
			time.Sleep(6 * time.Second)
			source := r.owner()
			hold := true
			require.NoError(t, topo.worker(source).send(videoProcessCommand{Hold: &hold}))
			select {
			case <-topo.held:
			case <-time.After(3 * time.Second):
				t.Fatal("inconclusive: the source's checkpoints were not held")
			}
			mu.Lock()
			armed = true
			mu.Unlock()
			// K is the first keyframe the caller sent after the break.
			var key VideoFrameSent
			require.Eventually(t, func() bool {
				mu.Lock()
				from := broke
				mu.Unlock()
				topo.g.mu.Lock()
				defer topo.g.mu.Unlock()
				for _, f := range topo.g.all {
					if !from.IsZero() && f.Keyframe && f.At.After(from) {
						key = f
						return true
					}
				}
				return false
			}, 3*time.Second, time.Millisecond, "inconclusive: no keyframe after the break")
			var k videodemo.Picture
			require.Eventually(t, func() bool {
				for _, p := range topo.g.log.Pictures(r.id) {
					if p.Worker == strconv.Itoa(source) && p.SSRC == key.SSRC && p.Timestamp == key.Timestamp {
						k = p
						return true
					}
				}
				return false
			}, 2*time.Second, time.Millisecond, "inconclusive: the source did not deliver K")
			require.True(t, k.Keyframe && k.FirstAfterWait, "inconclusive: the source delivered K late (%+v)", k)
			time.Sleep(time.Until(k.DispatchedAt.Add(200 * time.Millisecond)))
			e := r.kill()
			mu.Lock()
			resumed = true
			mu.Unlock()
			delay := e.at.Sub(k.DispatchedAt)
			require.True(t, delay >= 100*time.Millisecond && delay <= 300*time.Millisecond, "inconclusive: kill %v after K", delay)
			topo.g.mu.Lock()
			after := 0
			for _, f := range topo.g.all {
				if f.At.After(key.At) && f.At.Before(e.at) {
					after++
				}
			}
			topo.g.mu.Unlock()
			require.Zero(t, after, "inconclusive: the caller sent video between K and the kill")
			r.topo.g.evaluate(r.id, e, false)
			// The takeover's duplicate windows must cover K, or the relay did
			// not replay it and the control proves nothing.
			var windows []legacy.DuplicateWindow
			topo.waitControl(5*time.Second, "the takeover's duplicate windows", func(s controlplane.Status) bool {
				for _, tk := range s.Takeovers {
					if tk.ID == r.id && tk.From == strconv.Itoa(source) && len(tk.Result.DuplicateWindows) > 0 {
						windows = tk.Result.DuplicateWindows
						return true
					}
				}
				return false
			})
			covered := false
			for _, w := range windows {
				covered = covered || (w.SSRC == k.SSRC && w.First <= k.Index && k.Index <= w.Last)
			}
			require.True(t, covered, "inconclusive: duplicate windows %+v do not cover K (ssrc %d index %d)", windows, k.SSRC, k.Index)
			r.restartDead(source)
			rep := r.finish()
			rep.log(t)
			again := 0
			for _, p := range topo.g.log.Pictures(r.id) {
				if p.Worker == strconv.Itoa(e.to) && p.SSRC == k.SSRC && p.Timestamp == k.Timestamp {
					again++
				}
			}
			t.Logf("K (timestamp %d, index %d) delivered at %v; kill %v later; windows %+v; target delivered K %d times; duplicates %d",
				k.Timestamp, k.Index, k.DispatchedAt.Format("15:04:05.000"), delay.Round(time.Millisecond), windows, again, rep.duplicates)
			if c.off {
				require.Positive(t, again, "the target re-delivers K")
				require.Positive(t, rep.duplicates, "the duplicate gate fails")
				return
			}
			require.Zero(t, again+rep.duplicates)
			require.True(t, e.found, "the target delivered a first frame")
			require.Positive(t, e.first.Skipped[agent.SkipReplay], "the target skipped the replayed video")
		})
	}
}
