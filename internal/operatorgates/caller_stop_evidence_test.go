package operatorgates

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/operatorcaller"
	"github.com/relaishq/relais/internal/operatorevidence"
	"github.com/relaishq/relais/internal/operatorgates/clocks"
	"github.com/relaishq/relais/internal/releasecompat"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/operator"
)

type stopEvidenceJudge struct {
	err  error
	pool *operatorevidence.Pool
}

func (j stopEvidenceJudge) Judge(_ context.Context, pool operatorevidence.Pool) (operatorevidence.Summary, error) {
	if j.pool != nil {
		*j.pool = pool
	}
	return operatorevidence.Summary{Status: operator.Passed}, j.err
}

func stoppedCallerRuntime(t *testing.T, clock *FakeClock) (*CallerRuntime, map[string][]byte) {
	t.Helper()
	id := operatorcaller.Identity{RunID: "run-stop", Gate: operator.Rollout, Phase: operatorcaller.Survivor, CallerID: "1", Attempt: "1", PublicSHA: strings.Repeat("a", 40)}
	m := operatorcaller.Manifest{Version: 1, Identity: id, ArmedAt: clock.Wall().UnixMilli(), CreatedAt: clock.Wall().UnixMilli(), Deadline: clock.Wall().Add(25 * time.Minute).UnixMilli(), Plan: operatorcaller.NewPlan(id.Phase, 60, id.PublicSHA), Endpoints: operatorcaller.Endpoints{RunID: id.RunID, Signaling: "https://signal.test/calls", Relay: "192.0.2.1:24780", DriftPPM: 1}}
	values := map[string][]byte{}
	store := budgetCallerStore{read: func(key string) operatorcaller.ReadResult {
		data, found := values[key]
		return operatorcaller.ReadResult{Found: found, Data: data}
	}}
	b, err := operatorcaller.NewBroker(m, operatorcaller.NewMailbox(store), oracleCallerClock{clock}, &oracleCallerFence{})
	if err != nil {
		t.Fatal(err)
	}
	at := clock.Wall().Add(-time.Second)
	host := operatorcaller.Host{SchemaVersion: 1, AvailableCPUs: 2, LogicalCPUs: 2, CPUModel: "synthetic", CallerGOMAXPROCS: 2, CapturedAt: at}
	burst := operatorcaller.Burst{StartedAt: at, FinishedAt: at}
	for range operatorcaller.ClockBurstCount {
		burst.Probes = append(burst.Probes, operatorcaller.Probe{RTTNS: 1000000, CallerSend: at, CallerReceive: at, ServerReceive: at, ServerSend: at})
	}
	reg, err := operatorcaller.Register(m.Plan, id.RunID, []string{"original"}, burst, host, at, nil)
	if err != nil {
		t.Fatal(err)
	}
	b.Registration = &reg
	firstFault := clock.Wall()
	b.FirstFaultAt = &firstFault
	pool := &EvidenceRuntime{RunID: id.RunID, Judge: stopEvidenceJudge{}}
	phase := operatorevidence.Phase{Clocks: clocks.Evidence{At: at}, Inventory: releasecompat.Pool{Complete: true}, DeployedSHA: id.PublicSHA}
	return NewCallerRuntime(b, clock, 20*time.Minute, pool, phase), values
}

func TestCallerRuntimeRetainsAbortedReceipt(t *testing.T) {
	for _, judgeFails := range []bool{false, true} {
		t.Run(map[bool]string{false: "judge-returned", true: "judge-failed"}[judgeFails], func(t *testing.T) {
			_, clock := testProcedure(t)
			r, values := stoppedCallerRuntime(t, clock)
			var judged operatorevidence.Pool
			judge := stopEvidenceJudge{pool: &judged}
			if judgeFails {
				judge.err = fault("media-unavailable")
			}
			r.Pool.Judge = judge
			job := r.Broker.Manifest.Job()
			values[job+"/finished.json"] = []byte(`{"runId":"run-stop","job":"caller-1","done":false,"stopped":true,"exitCode":1,"sessions":["original"]}`)
			values[job+"/stop.json"] = []byte(`{"runId":"run-stop","job":"caller-1","reason":"Generator saturation hard ceiling"}`)
			values[job+"/caller.jsonl"] = []byte("raw report")
			_, err := r.Media(context.Background())
			wantCode := "precondition-failed:caller"
			if judgeFails {
				wantCode = "media-unavailable"
			}
			if code(err) != wantCode || !r.Pool.missing || len(r.Pool.phases) != 1 {
				t.Fatalf("aborted evidence qualified or lost cause: err %v missing %t phases %d", err, r.Pool.missing, len(r.Pool.phases))
			}
			if !judged.Missing || len(judged.Phases) != 1 || judged.Phases[0].CallerCompletion == nil || judged.Phases[0].CallerCompletion.StopReason != "generator-saturation-hard-ceiling" {
				t.Fatalf("aborted receipt did not reach judge artifacts: %+v", judged)
			}
			var retained struct {
				CallerJSONL string `json:"callerJsonl"`
				Completion  struct {
					Stopped    bool     `json:"stopped"`
					Done       bool     `json:"done"`
					ExitCode   int      `json:"exitCode"`
					Sessions   []string `json:"sessions"`
					StopReason string   `json:"stopReason"`
				} `json:"callerCompletion"`
			}
			if err := json.Unmarshal(r.Pool.phases[0].Raw, &retained); err != nil {
				t.Fatal(err)
			}
			if retained.CallerJSONL != "raw report" || !retained.Completion.Stopped || retained.Completion.Done || retained.Completion.ExitCode != 1 || len(retained.Completion.Sessions) != 1 || retained.Completion.StopReason != "generator-saturation-hard-ceiling" {
				t.Fatalf("aborted receipt missing from artifacts: %+v", retained)
			}
		})
	}
}

type runtimeStopBroker struct {
	GateBroker
	caller *CallerRuntime
}

func publishCallerStop(r *CallerRuntime, values map[string][]byte) {
	values[r.Broker.Manifest.Job()+"/stop.json"] = []byte(`{"runId":"run-stop","job":"caller-1","reason":"Generator saturation hard ceiling"}`)
}

func (b runtimeStopBroker) CheckStopped(ctx context.Context) error {
	return b.caller.CheckStopped(ctx)
}

func TestTrialReadyObservesMailboxStop(t *testing.T) {
	g, clock, polls := trialReadyProcedure(t, 0)
	r, values := stoppedCallerRuntime(t, clock)
	g.p.Broker = runtimeStopBroker{g.p.Broker, r}
	step := g.p.Step
	g.p.Step = func(ctx context.Context, op, slot string, end time.Duration, extra ProcessExtra) (StepResult, error) {
		out, err := step(ctx, op, slot, end, extra)
		if *polls == 2 {
			publishCallerStop(r, values)
		}
		return out, err
	}
	err := g.trials(context.Background(), TrialTarget{Moves: 1}, "stable")
	var cause *ProcedureError
	if !errors.As(err, &cause) || cause.Code != "precondition-failed:caller" || *polls != 2 || clock.Elapsed() != ConsentWindow+time.Second {
		t.Fatalf("mailbox caller stop did not terminate polling: err %v polls %d elapsed %v", err, *polls, clock.Elapsed())
	}
	// A definite caller stop cannot clear an earlier uncertain command.
	r.Broker.Fence.Halt("command-result-unknown")
	if err := r.CheckStopped(context.Background()); code(err) != "command-result-unknown" {
		t.Fatal("caller stop cleared the uncertainty latch", err)
	}
}

func TestTrialTakeoverObservesMailboxStop(t *testing.T) {
	for _, tc := range []struct {
		name        string
		publishStop bool
		wantCode    string
		wantPolls   int
	}{
		{"live", false, "gate-deadline", 9},
		{"stopped", true, "precondition-failed:caller", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTrialCluster(t)
			r, values := stoppedCallerRuntime(t, c.clock)
			c.g.p.Broker = runtimeStopBroker{c.g.p.Broker, r}
			c.g.end = 15 * time.Second
			polls := 0
			c.g.p.Step = func(ctx context.Context, op, slot string, end time.Duration, extra ProcessExtra) (StepResult, error) {
				out, err := c.step(ctx, op, slot, end, extra)
				if op == "status" && c.kills > 0 {
					out.Status.Calls = nil
					polls++
					if tc.publishStop && polls == 2 {
						publishCallerStop(r, values)
					}
				}
				return out, err
			}
			err := c.g.trials(context.Background(), TrialTarget{Takeovers: 1}, "stable")
			wait := c.g.evidence.ExpiredWait
			if code(err) != tc.wantCode || polls != tc.wantPolls {
				t.Fatalf("takeover polling outcome: err %v, polls %d, expired wait %+v", err, polls, wait)
			}
			if tc.publishStop {
				if wait != nil || r.Broker.Stop == nil || r.Broker.Stop.Reason != "generator-saturation-hard-ceiling" {
					t.Fatalf("takeover caller stop: receipt %+v, expired wait %+v", r.Broker.Stop, wait)
				}
			} else if wait == nil || wait.Purpose != "trial-takeover" || wait.Polls != polls || !slices.Contains(wait.Last, "calls-none") {
				t.Fatalf("missing takeover deadline diagnosis: %+v", wait)
			}
		})
	}
}

func TestTrialSettledRestartsWorkerAfterCallerStop(t *testing.T) {
	c := newTrialCluster(t)
	r, values := stoppedCallerRuntime(t, c.clock)
	c.g.p.Broker = runtimeStopBroker{c.g.p.Broker, r}
	sleep := c.g.p.Sleep
	c.g.p.Sleep = func(ctx context.Context, d time.Duration) error {
		if d == ConsentWindow {
			publishCallerStop(r, values)
		}
		return sleep(ctx, d)
	}
	err := c.g.trials(context.Background(), TrialTarget{Takeovers: 1}, "stable")
	if code(err) != "precondition-failed:caller" || c.count("worker-start") != 1 {
		t.Fatalf("caller stop interrupted worker settlement: err %v, steps %v", err, c.ops)
	}
}

// restartCluster runs the control-restart gate until the named wait. The call
// is then gone from status, and onPoll sees each later status read. The
// returned function publishes the caller's stop record.
func restartCluster(t *testing.T, purpose string, onPoll func(poll int, s *controlplane.Status)) (*trialCluster, *CallerRuntime, func(), *int) {
	t.Helper()
	c := newTrialCluster(t)
	r, values := stoppedCallerRuntime(t, c.clock)
	c.g.p.Broker = runtimeStopBroker{c.g.p.Broker, r}
	c.g.end -= RestoreReserve
	current, polls := "", 0
	c.g.p.Wait = func(p string) { current = p }
	c.g.p.Step = func(ctx context.Context, op, slot string, end time.Duration, extra ProcessExtra) (StepResult, error) {
		out, err := c.step(ctx, op, slot, end, extra)
		if op == "status" && current == purpose {
			polls++
			out.Status.Calls, out.Status.Takeovers = nil, nil
			onPoll(polls, &out.Status)
		}
		return out, err
	}
	return c, r, func() { publishCallerStop(r, values) }, &polls
}

func TestControlRestartWaitsObserveMailboxStop(t *testing.T) {
	for _, purpose := range []string{"control-reconstructed", "control-reconstructed-degraded", "restart-takeover"} {
		t.Run(purpose+"/live", func(t *testing.T) {
			c, _, _, polls := restartCluster(t, purpose, func(int, *controlplane.Status) {})
			err := c.g.process(context.Background(), operator.ControlRestart)
			wait := c.g.evidence.ExpiredWait
			if code(err) != "gate-deadline" || c.clock.Elapsed() < c.g.end || wait == nil || wait.Purpose != purpose || wait.Polls != *polls || !slices.Contains(wait.Last, "calls-none") {
				t.Fatalf("live caller wait changed: err %v polls %d elapsed %v expired wait %+v", err, *polls, c.clock.Elapsed(), wait)
			}
		})
		t.Run(purpose+"/stopped", func(t *testing.T) {
			var stop func()
			c, r, publish, polls := restartCluster(t, purpose, func(poll int, _ *controlplane.Status) {
				if poll == 2 {
					stop()
				}
			})
			stop = publish
			out := runProcessGate(context.Background(), operator.ControlRestart, c.g)
			if out.Completed || out.Status != operator.Inconclusive || out.Reason != "precondition-failed" || out.ProcedureReason != "precondition-failed:caller" || out.Category != "caller" || *polls != 3 || out.Process.ExpiredWait != nil {
				t.Fatalf("stopped caller polled to the gate end: polls %d elapsed %v result %+v", *polls, c.clock.Elapsed(), out)
			}
			if r.Broker.Stop == nil || r.Broker.Stop.Reason != "generator-saturation-hard-ceiling" || c.dead["w1"] || c.dead["w2"] {
				t.Fatalf("caller stop lost its reason or worker restoration: stop %+v dead %v", r.Broker.Stop, c.dead)
			}
		})
	}
}

// Control can omit the call from one status and record its loss in the next.
func TestCallerStopDoesNotHideCallLoss(t *testing.T) {
	for _, lostAt := range []int{1, 2} {
		t.Run(fmt.Sprintf("poll-%d", lostAt), func(t *testing.T) {
			c, _, stop, polls := restartCluster(t, "control-reconstructed", func(poll int, s *controlplane.Status) {
				if poll >= lostAt {
					s.LostCount = 1
				}
			})
			stop()
			out := runProcessGate(context.Background(), operator.ControlRestart, c.g)
			if out.Status != operator.Failure || out.ProcedureReason != "known-call-loss" || *polls != lostAt {
				t.Fatalf("caller stop hid a known call loss: polls %d result %+v", *polls, out)
			}
		})
	}
}

type deadlineBroker struct {
	GateBroker
	check func(context.Context)
}

func (b deadlineBroker) CheckStopped(ctx context.Context) error { b.check(ctx); return nil }

// The read after the stop may show a finished takeover or be refused. The gate
// must then feed nothing to the stopped caller, and must restore the worker.
func TestCallerStopWinsOverLateRecovery(t *testing.T) {
	for _, last := range []string{"recovered", "refused"} {
		t.Run(last, func(t *testing.T) {
			c, r, stop, _ := restartCluster(t, "restart-takeover", func(int, *controlplane.Status) {})
			hidden, wait := c.g.p.Step, c.g.p.Wait
			current, polls, recovered := "", 0, false
			c.g.p.Wait = func(p string) { current = p; wait(p) }
			c.g.p.Step = func(ctx context.Context, op, slot string, end time.Duration, extra ProcessExtra) (StepResult, error) {
				if op != "status" || current != "restart-takeover" {
					return c.step(ctx, op, slot, end, extra)
				}
				polls++
				if polls == 1 {
					stop()
					return hidden(ctx, op, slot, end, extra)
				}
				if last == "refused" {
					return StepResult{}, fault("deadline-before-submission")
				}
				out, err := c.step(ctx, op, slot, end, extra)
				recovered = recovered || len(out.Status.Takeovers) > 0
				return out, err
			}
			out := runProcessGate(context.Background(), operator.ControlRestart, c.g)
			if out.ProcedureReason != "precondition-failed:caller" || out.Status != operator.Inconclusive || recovered != (last == "recovered") {
				t.Fatalf("late status replaced the caller stop: recovered %v polls %d result %+v", recovered, polls, out)
			}
			if r.Broker.Fence.Latched() || c.dead["w1"] || c.dead["w2"] {
				t.Fatalf("caller stop lost worker restoration: dead %v", c.dead)
			}
		})
	}
}

func TestCallerStopReadKeepsRestoreReserve(t *testing.T) {
	c, _, _, _ := restartCluster(t, "control-reconstructed", func(int, *controlplane.Status) {})
	reads := 0
	c.g.p.Broker = deadlineBroker{c.g.p.Broker, func(ctx context.Context) {
		reads++
		left := c.g.end - c.clock.Elapsed()
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > left || left <= operator.HostSubmissionMinimum {
			t.Fatalf("stop read can use the restore reserve: deadline %v left %v", ok, left)
		}
	}}
	if err := c.g.process(context.Background(), operator.ControlRestart); code(err) != "gate-deadline" || reads == 0 {
		t.Fatalf("live caller wait changed: err %v reads %d", err, reads)
	}
}

func TestWorkerReplacementFinishesAfterCallerStop(t *testing.T) {
	c := newTrialCluster(t)
	r, values := stoppedCallerRuntime(t, c.clock)
	c.g.p.Broker = runtimeStopBroker{c.g.p.Broker, r}
	publishCallerStop(r, values)
	c.dead["w2"] = true
	reads := map[string]int{}
	current := ""
	c.g.p.Wait = func(p string) { current = p }
	c.g.p.Step = func(ctx context.Context, op, slot string, end time.Duration, extra ProcessExtra) (StepResult, error) {
		out, err := c.step(ctx, op, slot, end, extra)
		if op == "status" {
			reads[current]++
			// Each wait needs a third poll. A wait that sees the stop ends on its second.
			out.Status.Workers[1].Recovering = reads[current] < 3
		}
		return out, err
	}
	if err := c.g.replace(context.Background(), "w2"); err != nil || c.count("worker-start") != 1 || reads["worker-settled"] != 3 || reads["worker-alive"] != 3 {
		t.Fatalf("caller stop interrupted worker replacement: err %v reads %v steps %v", err, reads, c.ops)
	}
}

func TestCallerRuntimeJudgeUncertaintyWins(t *testing.T) {
	for _, stopped := range []bool{false, true} {
		t.Run(map[bool]string{false: "caller-completed", true: "caller-stopped"}[stopped], func(t *testing.T) {
			g, clock := testProcedure(t)
			r, values := stoppedCallerRuntime(t, clock)
			r.Pool.Judge = stopEvidenceJudge{err: errors.New("judge-source-differs")}
			job := r.Broker.Manifest.Job()
			finished := map[string]any{"runId": r.RunID(), "job": "caller-1", "done": true, "stopped": stopped, "exitCode": 0, "sessions": []string{"original"}}
			var err error
			values[job+"/finished.json"], err = json.Marshal(finished)
			if err != nil {
				t.Fatal(err)
			}
			values[job+"/caller.jsonl"] = []byte("raw report")
			if stopped {
				values[job+"/stop.json"] = []byte(`{"runId":"run-stop","job":"caller-1","reason":"Generator saturation hard ceiling"}`)
			}
			var mediaErr error
			g.p.Media = func(ctx context.Context) (*MediaSummary, error) {
				media, err := r.Media(ctx)
				mediaErr = err
				return media, err
			}
			out := g.finish(context.Background(), nil, false)
			if code(mediaErr) != "command-result-unknown" || !strings.Contains(mediaErr.Error(), "judge-source-differs") || !g.unknown || out.Status == operator.Passed || out.Completed || out.AwaitingPool || out.Reason != "command-result-unknown" {
				t.Fatalf("judge uncertainty lost precedence or its latch: err %v unknown %t result %+v", mediaErr, g.unknown, out)
			}
		})
	}
}
