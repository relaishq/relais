package operatorrehearsal

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	j "github.com/relaishq/relais/internal/operatorevidence/workerjudge"
	pt "github.com/relaishq/relais/internal/packettrace"
	"github.com/relaishq/relais/pkg/callharness"
	"github.com/stretchr/testify/require"
)

func TestOmissionChoosesOneFutureEchoAfterAgreeingPairs(t *testing.T) {
	o := newEchoOmission()
	o.listening = true
	send := func(ord uint32, outSSRC uint32, at time.Duration) {
		e := pt.Event{Hop: pt.Packetized, Flow: 53000, Ordinal: ord, SentAt: int64(at), Header: pt.Header{SSRC: 42, Seq: uint16(65532 + ord), TS: ord * 960}}
		o.observe(e)
		e.Hop, e.SSRC, e.Seq, e.TS = pt.Matched, outSSRC, e.Seq+4, e.TS+3000
		o.observe(e)
	}
	// Even agreeing echoes immediately after call 3 starts cannot arm the drop.
	send(1, 23, 0)
	send(2, 23, 20*time.Millisecond)
	require.Empty(t, o.chosen)
	send(3, 23, 3*time.Second-time.Nanosecond)
	require.Empty(t, o.chosen)
	send(4, 23, 3*time.Second)
	require.Empty(t, o.chosen)
	send(5, 24, 3020*time.Millisecond)
	require.Empty(t, o.chosen)
	send(6, 24, 3040*time.Millisecond)
	require.Len(t, o.chosen, 1)
	e := <-o.chosen
	require.EqualValues(t, 106, e.Ordinal)
	require.EqualValues(t, 106, e.Seq)
	require.EqualValues(t, 106*960+3000, e.TS)
	require.EqualValues(t, 53000, e.Flow)
	require.EqualValues(t, 24, e.SSRC)
	send(7, 24, 3060*time.Millisecond)
	require.Empty(t, o.chosen)
}
func TestOmissionCounterFailureStillRemovesScopedTable(t *testing.T) {
	d := &Deployment{trace: newWorkerTrace(true)}
	d.trace.drop.table = "relais_pt_0123456789ab"
	var commands [][]string
	d.Runner = commandRunner(func(ctx context.Context, c Command) CommandResult {
		commands = append(commands, c.Args)
		if c.Label == "read-echo-omission" {
			return CommandResult{Err: errors.New("unavailable")}
		}
		zero := 0
		return CommandResult{Code: &zero}
	})
	require.Error(t, d.finishOmission())
	require.Len(t, commands, 2)
	require.Equal(t, []string{"nft", "delete", "table", "ip", "relais_pt_0123456789ab"}, commands[1])
}
func TestOmissionNeedsIndependentCounterFindingAndJudge(t *testing.T) {
	r := omissionReceipt{Ordinal: 135, Packets: 1}
	m := traceManifest{traceCoverage: traceCoverage{Complete: true}, Calls: []pt.CallSummary{{Call: 1, Settled: 90}, {Call: 2, Settled: 90}, {Call: 3, Settled: 2000, Losses: 1, Localized: 1, Findings: []pt.Finding{{Ordinal: 135, Result: "localized", LastPresent: "caller-ingress", FirstAbsent: "socket-read"}}}}}
	result := j.Result{Cases: []j.CaseResult{
		{Case: "A", Procedure: "complete", Cleanup: "confirmed", Verdict: j.Verdict{Outcome: "pass"}, Calls: []j.Row{
			{Ordinal: 1, Audio: j.TrackResult{Settled: 90, Returned: 90}},
			{Ordinal: 2, Audio: j.TrackResult{Settled: 90, Returned: 90}},
			{Ordinal: 3, Audio: j.TrackResult{Settled: 2000, Returned: 1999, BudgetedLosses: 1}},
		}},
		{Case: "B", Verdict: j.Verdict{Outcome: "not-run"}},
	}}
	require.True(t, r.verified(m, result))
	dir := t.TempDir()
	report := workerReport{Result: result, Cleanup: true, BootControls: true, Omission: &r}
	require.NoError(t, report.finishResult(dir, &m, nil))
	require.True(t, r.Verified)
	require.False(t, report.Passed)
	m.Calls[0].Settled--
	require.Error(t, report.finishResult(dir, &m, nil))
	require.False(t, r.Verified)
	require.False(t, report.Passed)
	m.Calls[0].Settled++
	m.Complete = false
	require.Error(t, report.finishResult(dir, &m, nil))
	require.False(t, r.Verified)
	m.Complete = true

	r.Packets = 2
	require.False(t, r.verified(m, result))
	r.Packets = 1
	m.Calls[2].Findings[0].FirstAbsent = "track-read"
	require.False(t, r.verified(m, result))
	m.Calls[2].Findings[0].FirstAbsent = "socket-read"
	target := &result.Cases[0].Calls[2].Audio
	target.BudgetedLosses = 0
	require.False(t, r.verified(m, result))
	target.BudgetedLosses = 1
	target.Returned++
	require.False(t, r.verified(m, result))
	target.Returned--
	for i := range 2 {
		audio := &result.Cases[0].Calls[i].Audio
		audio.Returned--
		require.False(t, r.verified(m, result), "extra judge audio loss on call %d", i+1)
		audio.Returned++
	}
	result.Cases[0].Calls[1].Video = j.TrackResult{Settled: 2000, Returned: 1999, BudgetedLosses: 1}
	require.False(t, r.verified(m, result))
}
func TestTraceSetupFailurePublishesIncompleteValidatedArchive(t *testing.T) {
	dir := t.TempDir()
	trace := newWorkerTrace(false)
	m, err := trace.finish(dir)
	require.NoError(t, err)
	require.False(t, m.Complete)
	r := workerReport{}
	require.Error(t, r.finishResult(dir, &m, errors.New("setup failed")))
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 2)
	f, err := os.Open(filepath.Join(dir, "trace.json.gz"))
	require.NoError(t, err)
	defer f.Close()
	a, err := pt.Read(f)
	require.NoError(t, err)
	require.False(t, a.Complete())
	digest, err := fileHash(f.Name())
	require.NoError(t, err)
	require.Equal(t, digest, m.SHA256)
}
func TestWorkerWorkflowAlwaysTracesAndRestrictsOmissionToDispatch(t *testing.T) {
	raw, err := os.ReadFile("../../.github/workflows/operator-rehearsal.yml")
	require.NoError(t, err)
	_, job, found := strings.Cut(string(raw), "\n  part-w:\n")
	require.True(t, found)
	require.Contains(t, job, "if: github.event_name == 'workflow_dispatch' && (inputs.part_w || inputs.part_w_omit_echo)\n")
	require.Contains(t, job, "-prepared -trace-workers -omit-echo=${{ inputs.part_w_omit_echo }}")
}

func TestReplacementCaptureBeforeServiceBoot(t *testing.T) {
	for _, mode := range []struct {
		name       string
		diagnostic bool
	}{{"normal", false}, {"omission", true}} {
		t.Run(mode.name, func(t *testing.T) {
			cfg := fixtureConfig()
			cfg.RelayTwo, cfg.WorkerLoss = true, true
			top, err := loadTemplateAt(t.Context(), "../..", workerTemplateCommit, cfg)
			require.NoError(t, err)
			dir := t.TempDir()
			ca := filepath.Join(dir, "tls", "store", "ca.crt")
			require.NoError(t, os.MkdirAll(filepath.Dir(ca), 0700))
			require.NoError(t, os.WriteFile(ca, []byte("fixture"), 0600))
			id := strings.Repeat("a", 64)
			var created, inspected, booted bool
			d := &Deployment{Work: dir, Topology: top, trace: newWorkerTrace(mode.diagnostic), containerIDs: map[string]string{}, Runner: commandRunner(func(_ context.Context, c Command) CommandResult {
				switch c.Label {
				case "host-member-1":
					created = true
					return CommandResult{Code: code(0), Stdout: []byte(id)}
				case "systemd":
					return CommandResult{Code: code(0), Stdout: []byte("running")}
				case "trace-namespace":
					require.True(t, created)
					require.Equal(t, []string{"docker", "inspect", "--format", "{{.State.Pid}}", id}, c.Args)
					inspected = true
					return CommandResult{Code: code(1)}
				case "boot-member-1":
					require.True(t, inspected)
					booted = true
				}
				return CommandResult{Code: code(0)}
			})}
			g := simulatedGroup{d: d, next: 1, pending: &groupChurn{zone: simZoneOne}}
			err = g.launch(t.Context())
			if mode.diagnostic {
				require.Error(t, err)
				require.Empty(t, g.history)
			} else {
				require.NoError(t, err)
				require.Len(t, g.history, 1)
			}
			require.Equal(t, !mode.diagnostic, booted)
			require.True(t, inspected)
			require.NotZero(t, d.trace.journal.Archive().Expected&(1<<pt.ReplacementOne))
		})
	}
}

func TestTraceMustAccountForEveryMeasuredJudgeRow(t *testing.T) {
	m := traceManifest{traceCoverage: traceCoverage{Complete: true}, Calls: []pt.CallSummary{{Call: 3, Settled: 100, Losses: 1}, {Call: 4, Settled: 50}}}
	r := j.Result{Cases: []j.CaseResult{{Case: "A", Calls: []j.Row{{Ordinal: 3, Audio: j.TrackResult{Settled: 100, Returned: 99}}}}, {Case: "B", Calls: []j.Row{{Ordinal: 1, Audio: j.TrackResult{Settled: 50, Returned: 50}}}}}}
	require.True(t, m.matchesCounts(r))
	m.Complete = false
	m.Calls[0].Incomplete = true
	require.True(t, m.matchesCounts(r), "count agreement is independent of capture coverage")
	m.Calls[0].Losses = 0
	require.False(t, m.matchesCounts(r))
	m.Calls = m.Calls[1:]
	require.False(t, m.matchesCounts(r))
}

func TestOmissionRuleBindsOnlyTheChosenEchoTuple(t *testing.T) {
	d := &Deployment{owner: "test", networkID: strings.Repeat("1", 64), trace: newWorkerTrace(true)}
	d.trace.drop.chosen <- pt.Event{Flow: 53001, Ordinal: 105, Header: pt.Header{Seq: 17, TS: 992, SSRC: 551}}
	d.Runner = commandRunner(func(_ context.Context, c Command) CommandResult {
		require.Equal(t, []string{"nft", "-f", "-"}, c.Args)
		require.Contains(t, string(c.Input), `iifname "br-111111111111" ip saddr 10.42.1.10 ip daddr 10.42.0.1 udp sport 24780 udp dport 53001 @th,64,16 & 0xc07f == 0x806f @th,80,16 17 @th,96,32 992 @th,128,32 551 limit rate 1/day burst 1 packets counter name omitted drop`)
		return CommandResult{Code: code(0)}
	})
	require.NoError(t, d.armOmissionRule(t.Context(), "10.42.1.10"))
	require.EqualValues(t, 105, d.trace.drop.receipt.Ordinal)
}

func TestNormalWorkerVerdictReportsDiagnosticGaps(t *testing.T) {
	row := j.Row{Ordinal: 1, Verdict: j.Verdict{Outcome: "pass"}, Audio: j.TrackResult{Settled: 100, Returned: 100}}
	result := j.Result{}
	var calls []pt.CallSummary
	for i, name := range []string{"A", "B"} {
		c := j.CaseResult{Case: name, Procedure: "complete", Cleanup: "confirmed", Verdict: row.Verdict}
		for n := 1; n <= 3-i; n++ {
			row.Ordinal = n
			c.Calls = append(c.Calls, row)
			calls = append(calls, pt.CallSummary{Call: traceCall(name, n), Settled: 100})
		}
		result.Cases = append(result.Cases, c)
	}
	result.Cases[1].Moves = 1
	for _, tc := range []struct {
		name            string
		complete, match bool
	}{
		{"complete", true, true}, {"incomplete", false, true}, {"different-counts", true, false}, {"both", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			r := workerReport{Mode: "orderly", BootControls: true, Cleanup: true, Result: result}
			m := traceManifest{Calls: append([]pt.CallSummary(nil), calls...)}
			m.Complete = tc.complete
			m.Calls[0].Incomplete = !tc.complete
			if !tc.match {
				m.Calls[0].Settled--
			}
			require.NoError(t, r.finishResult(dir, &m, nil))
			require.True(t, r.Passed)
			require.NoError(t, r.save(dir, nil))
			read := func(name string) map[string]any {
				raw, err := os.ReadFile(filepath.Join(dir, name))
				require.NoError(t, err)
				var obj map[string]any
				require.NoError(t, json.Unmarshal(raw, &obj))
				return obj
			}
			manifest := read("trace-manifest.json")
			report := read("report.json")
			require.Equal(t, true, report["passed"])
			require.Equal(t, tc.complete, manifest["complete"])
			require.Equal(t, tc.match, manifest["countsMatch"])
			require.Equal(t, map[string]any{"complete": tc.complete, "countsMatch": tc.match}, report["trace"])
			r.Cleanup = false
			require.Error(t, r.finishResult(dir, &m, nil))
			require.False(t, r.Passed)
		})
	}
}

func TestCallerTraceHooksKeepCaseAndCallAliases(t *testing.T) {
	trace := newWorkerTrace(false)
	var hooks callerTrace = trace
	hooks.audio("B", 1)(callharness.AudioReceipt{Boundary: callharness.AudioSocketRead, Port: 23000})
	hooks.delivered("B", 1, callharness.ContentDelivery{Sent: 1, Lost: 1, LostAt: []time.Duration{20}})
	trace.app.Close()
	a := trace.journal.Archive()
	require.NoError(t, a.Validate())
	event := a.Streams[0].Chunks[0].Events[0]
	require.Equal(t, uint8(4), event.Call)
	require.Equal(t, pt.SocketRead, event.Hop)
	require.Equal(t, []pt.Delivery{{Call: 4, Settled: 1, Lost: 1, LostAt: []int64{20}}}, a.Calls)
}
