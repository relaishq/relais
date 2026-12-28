package operatorgates

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/relaishq/relais/pkg/operator"
	"github.com/relaishq/relais/pkg/relay"
)

func TestRelayWaitCharacterization(t *testing.T) {
	for _, tc := range []struct {
		name    string
		change  func(*relay.RelayStatus)
		expired bool
		code    string
	}{
		{name: "first-read-rejoined"},
		{name: "deadline-workers", change: func(s *relay.RelayStatus) { s.Stats.Workers = 1 }, expired: true, code: "missing-relay-evidence"},
		{name: "deadline-continuity", change: func(s *relay.RelayStatus) {
			s.Stats.Workers, s.Stats.WorkerPackets = 1, 0
		}, expired: true, code: "relay-continuity-failed"},
		{name: "deadline-packets", change: func(s *relay.RelayStatus) { s.Stats.WorkerPackets = 0 }, expired: true, code: "relay-continuity-failed"},
		{name: "self-fence", change: func(s *relay.RelayStatus) { s.Stats.SelfFences = 1 }, code: "relay-self-fence"},
		{name: "self-fence-before-packets", change: func(s *relay.RelayStatus) {
			s.Stats.SelfFences, s.Stats.WorkerPackets = 1, 0
		}, code: "relay-self-fence"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTrialCluster(t)
			if tc.expired {
				// The first post-stop read ends at 4 s; its 500 ms sleep
				// reaches the gate end without another host request.
				c.g.end = 4500 * time.Millisecond
			}
			c.g.p.Step = func(ctx context.Context, op, slot string, end time.Duration, extra ProcessExtra) (StepResult, error) {
				r, err := c.step(ctx, op, slot, end, extra)
				if op == "relay-inspect" && c.relay > 0 && tc.change != nil {
					tc.change(&r.Inspection.Status)
				}
				return r, err
			}
			err := c.g.relay(context.Background(), false, 1)
			if code(err) != tc.code || c.g.unknown || c.count("relay-inspect") != 2 {
				t.Fatalf("relay wait result: err=%v unknown=%v inspections=%d", err, c.g.unknown, c.count("relay-inspect"))
			}
			wantRestarts := 0
			if tc.code == "" {
				wantRestarts = 1
				if c.g.evidence.RelayEpochDelta == nil || *c.g.evidence.RelayEpochDelta != 1 || c.g.evidence.RoutesRestored == nil || *c.g.evidence.RoutesRestored != 1 {
					t.Fatalf("missing continuity evidence: %+v", c.g.evidence)
				}
			}
			if c.count("relay-replenish") != wantRestarts || c.g.evidence.Restarts != wantRestarts {
				t.Fatalf("relay replenish/restarts: ops=%v evidence=%+v", c.ops, c.g.evidence)
			}
			if got := c.g.evidence.ExpiredWait; tc.expired {
				if got == nil || got.Purpose != "relay-rejoined" || got.Polls != 1 || got.WaitedMS != 1500 || c.clock.Elapsed() != c.g.end {
					t.Fatalf("deadline diagnostic: %+v elapsed=%v", got, c.clock.Elapsed())
				}
			} else if got != nil {
				t.Fatalf("unexpected expired wait: %+v", got)
			}
		})
	}
}

func TestRelayWaitsForFullRejoin(t *testing.T) {
	for _, tc := range []struct {
		name     string
		original int
		change   func(*relay.RelayStatus)
	}{
		{"worker-packets", 1, func(s *relay.RelayStatus) { s.Stats.WorkerPackets = 0 }},
		{"restored-routes", 1, func(s *relay.RelayStatus) { s.Stats.RoutesRestored = 0 }},
		{"all-original-routes", 2, func(s *relay.RelayStatus) { s.Stats.RoutesRestored = 1 }},
		{"new-instance", 1, func(s *relay.RelayStatus) { s.Instance = "relay-0" }},
		{"higher-epoch", 1, func(s *relay.RelayStatus) { s.Continuity.Epoch = 1 }},
		{"public-address", 1, func(s *relay.RelayStatus) { s.Public = netip.MustParseAddrPort("192.0.2.10:3478") }},
		{"private-address", 1, func(s *relay.RelayStatus) { s.Private = netip.MustParseAddrPort("10.0.0.10:3478") }},
		{"continuity-evidence", 1, func(s *relay.RelayStatus) { s.Continuity = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTrialCluster(t)
			var polls []time.Duration
			c.g.p.Step = func(ctx context.Context, op, slot string, end time.Duration, extra ProcessExtra) (StepResult, error) {
				postStop := op == "relay-inspect" && c.relay > 0
				if postStop {
					polls = append(polls, c.clock.Elapsed())
				}
				r, err := c.step(ctx, op, slot, end, extra)
				if postStop {
					r.Inspection.Status.Stats.RoutesRestored = uint64(tc.original)
					if len(polls) == 1 {
						tc.change(&r.Inspection.Status)
					}
				}
				return r, err
			}
			if err := c.g.relay(context.Background(), false, tc.original); err != nil {
				t.Fatalf("relay rejected a transient rejoin status: %v; ops=%v", err, c.ops)
			}
			// Each fake read takes 1 s. The remaining 500 ms is the poll sleep.
			if len(polls) != 2 || polls[1]-polls[0] != 1500*time.Millisecond || c.count("relay-replenish") != 1 {
				t.Fatalf("relay did not wait then replenish: polls=%v ops=%v", polls, c.ops)
			}
			e := c.g.evidence
			if c.g.unknown || e.ExpiredWait != nil || e.Restarts != 1 || e.RelayEpochDelta == nil || *e.RelayEpochDelta != 1 || e.RoutesRestored == nil || *e.RoutesRestored != uint64(tc.original) {
				t.Fatalf("rejoin evidence: unknown=%v evidence=%+v", c.g.unknown, e)
			}
		})
	}
}

// A caller stop explains missing packets only when it came before the restart.
// Every other failure keeps its code, with a stopped and with a live caller.
func TestRelayRestartWithStoppedCaller(t *testing.T) {
	const before, after, never = "before", "after", "never"
	noPackets := func(s *relay.RelayStatus) { s.Stats.WorkerPackets = 0 }
	selfFence := func(s *relay.RelayStatus) { s.Stats.SelfFences = 1 }
	wrongAddress := func(s *relay.RelayStatus) { s.Public = netip.MustParseAddrPort("192.0.2.10:3478") }
	sameInstance := func(s *relay.RelayStatus) { s.Instance = "relay-0" }
	for _, tc := range []struct {
		name    string
		strict  bool
		stopped string
		initial func(*relay.RelayStatus) // the inspection before the restart
		change  func(*relay.RelayStatus) // every inspection after it
		code    string
		stops   int
	}{
		{"stopped-before", false, before, nil, noPackets, "precondition-failed:caller", 0},
		{"stopped-before-strict", true, before, nil, noPackets, "precondition-failed:caller", 0},
		{"stopped-before-known-failure", false, before, selfFence, nil, "known-relay-failure", 0},
		{"stopped-before-known-failure-strict", true, before, selfFence, nil, "known-relay-failure", 0},
		{"stopped-after-no-packets", false, after, nil, noPackets, "relay-continuity-failed", 1},
		{"stopped-after-self-fence", false, after, nil, selfFence, "relay-self-fence", 1},
		{"stopped-after-wrong-address", false, after, nil, wrongAddress, "relay-continuity-failed", 1},
		{"stopped-after-same-instance", false, after, nil, sameInstance, "relay-continuity-failed", 1},
		{"live-wrong-address", false, never, nil, wrongAddress, "relay-continuity-failed", 1},
		{"live-same-instance", false, never, nil, sameInstance, "relay-continuity-failed", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTrialCluster(t)
			c.g.end = operator.HostSubmissionMinimum + 5*time.Second
			reads := 0
			c.g.p.Broker = stoppingGateBroker{c.g.p.Broker.(*testGateBroker), func() bool {
				reads++
				return tc.stopped == before || tc.stopped == after && c.relay > 0
			}}
			c.g.p.Step = func(ctx context.Context, op, slot string, end time.Duration, extra ProcessExtra) (StepResult, error) {
				r, err := c.step(ctx, op, slot, end, extra)
				change := tc.change
				if c.relay == 0 {
					change = tc.initial
				}
				if op == "relay-inspect" && change != nil {
					change(&r.Inspection.Status)
				}
				return r, err
			}
			err := c.g.relay(context.Background(), tc.strict, 1)
			if code(err) != tc.code || c.count("relay-stage") != tc.stops || c.count("relay-stop") != tc.stops {
				t.Fatalf("relay restart with a stopped caller: err=%v ops=%v", err, c.ops)
			}
			if tc.code == "known-relay-failure" && reads != 0 {
				t.Fatalf("a known relay failure waited for %d caller reads", reads)
			}
		})
	}
}

func TestRelayCallerReadKeepsRestoreReserve(t *testing.T) {
	// The inspection before the read takes one second.
	const floor = operator.HostSubmissionMinimum + time.Second
	for budget, want := range map[time.Duration]int{floor: 0, floor + time.Millisecond: 1, floor + 10*time.Second: 1} {
		c := newTrialCluster(t)
		c.g.end = budget
		reads := 0
		c.g.p.Broker = deadlineBroker{c.g.p.Broker, func(ctx context.Context) {
			reads++
			left := c.g.end - c.clock.Elapsed()
			if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > left {
				t.Fatalf("relay caller read can use the restore reserve: deadline %v left %v", ok, left)
			}
		}}
		if err := c.g.relay(context.Background(), false, 1); err != nil || reads != want {
			t.Fatalf("relay caller read: err=%v reads=%d want=%d", err, reads, want)
		}
	}
}
