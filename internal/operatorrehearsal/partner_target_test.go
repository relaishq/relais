package operatorrehearsal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/pkg/callharness"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/sessionstore"
)

// fakePartner is a two-worker deployment held in memory. Its private client
// serves control and worker status without sockets; its call returns audio on
// every snapshot. It records each operation the procedure asks for.
type fakePartner struct {
	mu        sync.Mutex
	agent     string // what worker status reports
	killErr   error
	owner     string
	workers   map[string]netip.AddrPort
	takeovers []controlplane.MoveResult
	moves     uint64
	ops       []string
	call      *fakeCall
	// unenrolled is how many drain-step status reads still show the
	// restarted worker awaiting relay enrollment; drain has no target then.
	// killSnaps marks the caller's audio reads at the kill: the crash step
	// reads status before it checks returned audio, the drain step after.
	unenrolled, pending, killSnaps int
	drainErr                       error // control's drain refusal, sent as plain text
	drainPad                       int   // trailing spaces after control's drain reply
}

func newFakePartner() *fakePartner {
	return &fakePartner{agent: partnerAgentName, owner: "worker-a", workers: map[string]netip.AddrPort{
		"worker-a": netip.MustParseAddrPort("10.0.0.1:24790"), "worker-b": netip.MustParseAddrPort("10.0.0.2:24790"),
	}}
}

func (f *fakePartner) Agent() string   { return partnerAgentName }
func (f *fakePartner) Control() string { return "http://control.test:24710" }
func (f *fakePartner) Private() *http.Client {
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		f.serve(w, r)
		return w.Result(), nil
	})}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func (f *fakePartner) other(name string) string {
	if name == "worker-a" {
		return "worker-b"
	}
	return "worker-a"
}

// moveTo hands the call to the other worker and returns control's result.
func (f *fakePartner) moveTo(to, kind string) controlplane.MoveResult {
	now := time.Now()
	r := controlplane.MoveResult{ID: "call-1", Kind: kind, From: f.owner, To: to, Start: now.Add(-40 * time.Millisecond), End: now}
	f.owner = to
	f.ops = append(f.ops, kind+":"+r.From+">"+to)
	return r
}

func (f *fakePartner) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	switch {
	case r.Host == "control.test:24710" && r.Method == http.MethodGet && r.URL.Path == "/status":
		s := controlplane.Status{Takeovers: f.takeovers, Calls: []controlplane.CallStatus{{ID: "call-1", Owner: f.owner, Address: f.workers[f.owner], Epoch: 1 + f.moves + uint64(len(f.takeovers)), TakeoverCount: uint64(len(f.takeovers))}}}
		for _, name := range []string{"worker-a", "worker-b"} {
			s.Workers = append(s.Workers, controlplane.WorkerStatus{Name: name, Address: f.workers[name], LastHeartbeat: time.Now()})
		}
		s.Pool = controlplane.PoolSample{Ready: 2}
		if f.pending > 0 {
			if f.call.snapshots() > f.killSnaps {
				f.pending--
			}
			s.Pool = controlplane.PoolSample{Ready: 1, Pending: 1}
		}
		reply(s)
	case r.Host == "control.test:24710" && r.Method == http.MethodPost && r.URL.Path == "/calls/call-1/move":
		f.moves++
		reply(f.moveTo(r.URL.Query().Get("to"), "move"))
	case r.Host == "control.test:24710" && r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/workers/") && strings.HasSuffix(r.URL.Path, "/drain"):
		switch {
		case f.drainErr != nil:
			http.Error(w, f.drainErr.Error(), http.StatusConflict)
			return
		case f.pending > 0:
			http.Error(w, controlplane.ErrNoTarget.Error(), http.StatusConflict)
			return
		}
		if name := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/workers/"), "/drain"); name != f.owner {
			reply(controlplane.DrainResult{Error: "drained a worker without the call"})
			return
		}
		f.moves++
		reply(controlplane.DrainResult{Moves: []controlplane.MoveResult{f.moveTo(f.other(f.owner), "drain")}})
		_, _ = io.WriteString(w, strings.Repeat(" ", f.drainPad))
	case strings.HasSuffix(r.Host, ":24701") && r.URL.Path == "/status" && r.URL.Query().Get("agent-session") == "call-1":
		if r.Host != f.workers[f.owner].Addr().String()+":24701" {
			http.Error(w, "no such session", http.StatusNotFound)
			return
		}
		reply(map[string]any{"agent_session": map[string]string{"id": "call-1", "name": f.agent}})
	default:
		http.Error(w, "unexpected request", http.StatusNotFound)
	}
}

func (f *fakePartner) Dial(_ context.Context, status func(context.Context) (controlplane.Status, error)) (PartnerCall, error) {
	if _, err := status(context.Background()); err != nil {
		return nil, err
	}
	f.call = &fakeCall{started: time.Now()}
	return f.call, nil
}

// KillWorker hands the call to the other worker as a takeover; the killed
// worker restarts at once, so its next heartbeat is after the kill.
func (f *fakePartner) KillWorker(_ context.Context, addr netip.Addr) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.killErr != nil {
		return f.killErr
	}
	if f.workers[f.owner].Addr() != addr {
		return ErrCrashTargetUnknown
	}
	f.ops = append(f.ops, "kill:"+f.owner)
	r := f.moveTo(f.other(f.owner), "takeover")
	f.takeovers = append(f.takeovers, r)
	f.pending, f.killSnaps = f.unenrolled, f.call.snapshots()
	return nil
}

type fakeCall struct {
	mu      sync.Mutex
	started time.Time
	packets int
	moves   []callharness.MoveReport
	kills   []string
	closed  bool
	hungUp  bool
}

func (c *fakeCall) SessionID() string { return "call-1" }
func (c *fakeCall) SendMedia(ctx context.Context, _ time.Duration) error {
	<-ctx.Done()
	return nil
}

// RelaySnapshot returns one more audio packet on every read; the first
// arrived three seconds after the call started, as a delayed agent answers.
func (c *fakeCall) RelaySnapshot() *callharness.Report {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.packets++
	return &callharness.Report{StartedAt: c.started, Tracks: []callharness.TrackReport{{Kind: "audio", Packets: c.packets, FirstArrival: 3 * time.Second}}}
}
func (c *fakeCall) snapshots() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.packets
}
func (c *fakeCall) RecordExternalMove(controlplane.MoveResult) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.moves = append(c.moves, callharness.MoveReport{Kind: "move"})
}
func (c *fakeCall) RecordProcessKill(worker string, _ time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.kills = append(c.kills, worker)
	// The real caller learns of the takeover from control's final status.
	c.moves = append(c.moves, callharness.MoveReport{Kind: "takeover"})
}
func (c *fakeCall) HangupWhileSending(_ context.Context, stop func()) (*callharness.Report, error) {
	stop()
	r := c.RelaySnapshot()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.hungUp = true
	r.OfferAnswerExchanges, r.ConnectionStates, r.Moves = 1, []callharness.StateChange{{State: "connected"}}, c.moves
	return r, nil
}
func (c *fakeCall) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	return nil
}

// The procedure and verdict depend only on PartnerTarget, so a remote driver
// runs the same steps and the same Evaluate as the local container lane.
func TestPartnerProcedureRunsOnAnyTarget(t *testing.T) {
	f := newFakePartner()
	steps, transport, err := RunPartner(context.Background(), f)
	e := PartnerEvidence{Steps: steps, Transport: transport, Cleanup: true}
	if e.Evaluate(err); !e.Passed {
		t.Fatalf("fake deployment refused: %s %+v", e.Cause, steps)
	}
	want := []string{"move:worker-a>worker-b", "kill:worker-b", "takeover:worker-b>worker-a", "drain:worker-a>worker-b"}
	if strings.Join(f.ops, " ") != strings.Join(want, " ") || !f.call.hungUp || !f.call.closed || strings.Join(f.call.kills, " ") != "worker-b" {
		t.Fatal("procedure drove the target out of order", f.ops, f.call.kills, f.call.hungUp, f.call.closed)
	}
	if steps[0].AnsweringAgent != partnerAgentName || steps[0].FirstReturnMS < partnerAnswerDelay.Milliseconds() || steps[1].To != "worker-b" || steps[2].From != "worker-b" || steps[3].To != "worker-b" {
		t.Fatalf("step evidence %+v", steps)
	}

	for _, row := range []struct {
		name   string
		mutate func(*fakePartner)
		want   string
	}{
		{"other-agent", func(f *fakePartner) { f.agent = "echo" }, "answer:other-agent-answered"},
		{"unmapped-worker", func(f *fakePartner) { f.killErr = ErrCrashTargetUnknown }, "worker-crash:crash-target-unknown"},
		{"kill-failed", func(f *fakePartner) { f.killErr = errors.New("remote command refused") }, "worker-crash:kill-failed"},
		{"drain-no-target", func(f *fakePartner) { f.drainErr = controlplane.ErrNoTarget }, "drain:drain-failed-409-no-target"},
		{"drain-busy", func(f *fakePartner) { f.drainErr = controlplane.ErrMoveInProgress }, "drain:drain-failed-409-move-in-progress"},
		{"drain-lease-lost", func(f *fakePartner) {
			f.drainErr = fmt.Errorf("controlplane: drain: %w", sessionstore.ErrLeaseLost)
		}, "drain:drain-failed-409-lease-lost"},
		{"drain-other", func(f *fakePartner) { f.drainErr = errors.New("private detail") }, "drain:drain-failed-409"},
		// Cut at the limit, this reply still parses and reports the move.
		{"drain-too-large", func(f *fakePartner) { f.drainPad = privateapi.MaxBody }, "drain:drain-failed-200-too-large"},
	} {
		f := newFakePartner()
		row.mutate(f)
		steps, transport, err := RunPartner(context.Background(), f)
		e := PartnerEvidence{Steps: steps, Transport: transport, Cleanup: true}
		if e.Evaluate(err); e.Passed || e.Cause != row.want || !f.call.hungUp || !f.call.closed {
			t.Fatalf("MUTATION %s: passed=%v cause=%s hungUp=%v", row.name, e.Passed, e.Cause, f.call.hungUp)
		}
	}
}

// #782: right after a takeover the restarted worker's status row looks live
// while control still waits to enroll it with the relay. Drain must wait for
// the pool to count it ready instead of getting 409 no-target.
func TestPartnerDrainWaitsForReturnedWorkerEnrollment(t *testing.T) {
	f := newFakePartner()
	// A drain that ignores the pool posts after its first held read, while
	// two more held reads remain, and gets 409 no-target.
	f.unenrolled = 3
	steps, transport, err := RunPartner(context.Background(), f)
	e := PartnerEvidence{Steps: steps, Transport: transport, Cleanup: true}
	if e.Evaluate(err); !e.Passed {
		t.Fatalf("drain ran before the restarted worker was placeable: %s", e.Cause)
	}
	if f.pending != 0 {
		t.Fatal("drain did not wait for enrollment", f.pending)
	}
}

// #783: systemd's default kill-whom=all can fail the kill with EIO while the
// worker exits, so the local partner signals only the unit's main process.
func TestLocalPartnerKillsOnlyTheWorkerMainProcess(t *testing.T) {
	runner := &fakeRunner{result: CommandResult{Code: code(0)}}
	ids := fixtureContainerIDs()
	d := &Deployment{Topology: &Topology{Hosts: map[string]Host{"w1": {IP: "10.42.10.11"}, "w2": {IP: "10.42.11.12"}}}, Runner: runner, containerIDs: ids}
	l := localPartner{d: d}
	if err := l.KillWorker(context.Background(), netip.MustParseAddr("10.42.11.12")); err != nil {
		t.Fatal(err)
	}
	want := []string{"docker", "exec", ids["w2"], "systemctl", "kill", "--kill-whom=main", "--signal=SIGKILL", "relais-worker.service"}
	if len(runner.commands) != 1 || runner.commands[0].Label != "partner-kill-w2" || !slices.Equal(runner.commands[0].Args, want) {
		t.Fatalf("kill command %+v, want %q", runner.commands, want)
	}
	if err := l.KillWorker(context.Background(), netip.MustParseAddr("10.42.12.13")); !errors.Is(err, ErrCrashTargetUnknown) || len(runner.commands) != 1 {
		t.Fatal("unmapped address", err, len(runner.commands))
	}
}
