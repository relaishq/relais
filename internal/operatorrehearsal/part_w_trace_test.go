package operatorrehearsal

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	j "github.com/relaishq/relais/internal/operatorevidence/workerjudge"
	pt "github.com/relaishq/relais/internal/packettrace"
	"github.com/stretchr/testify/require"
)

func TestOmissionChoosesOneFutureEchoAfterAgreeingPairs(t *testing.T) {
	o := newEchoOmission()
	o.listening = true
	send := func(ord uint32, outSSRC uint32) {
		e := pt.Event{Hop: pt.Packetized, Flow: 53000, Ordinal: ord, Header: pt.Header{SSRC: 42, Seq: uint16(65532 + ord), TS: ord * 960}}
		o.observe(e)
		e.Hop, e.SSRC, e.Seq, e.TS = pt.Matched, outSSRC, e.Seq+4, e.TS+3000
		o.observe(e)
	}
	send(1, 23)
	send(2, 24)
	require.Empty(t, o.chosen)
	send(3, 24)
	e := <-o.chosen
	require.EqualValues(t, 103, e.Ordinal)
	require.EqualValues(t, 103, e.Seq)
	require.EqualValues(t, 103*960+3000, e.TS)
	require.EqualValues(t, 53000, e.Flow)
	require.EqualValues(t, 24, e.SSRC)
	send(4, 24)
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
	cause := []string{"audio-content-lost"}
	m := traceManifest{Complete: true, Calls: []pt.CallSummary{{Call: 1}, {Call: 2}, {Call: 3, Losses: 1, Localized: 1, Findings: []pt.Finding{{Ordinal: 135, Result: "localized", LastPresent: "caller-ingress", FirstAbsent: "socket-read"}}}}}
	result := j.Result{Cases: []j.CaseResult{{Case: "A", Procedure: "complete", Cleanup: "confirmed", Verdict: j.Verdict{Outcome: "fail", Causes: cause}, Calls: []j.Row{{}, {}, {Ordinal: 3, Audio: j.TrackResult{Settled: 90, Returned: 89}, Verdict: j.Verdict{Outcome: "fail", Causes: cause}}}}, {Verdict: j.Verdict{Outcome: "not-run"}}}}
	require.True(t, r.verified(m, result))
	r.Packets = 2
	require.False(t, r.verified(m, result))
	r.Packets = 1
	m.Calls[2].Findings[0].FirstAbsent = "track-read"
	require.False(t, r.verified(m, result))
	m.Calls[2].Findings[0].FirstAbsent = "socket-read"
	result.Cases[0].Calls[2].Causes = []string{"audio-loss-unqualified"}
	require.False(t, r.verified(m, result))
}
func TestTraceSetupFailurePublishesIncompleteValidatedArchive(t *testing.T) {
	dir := t.TempDir()
	trace := newWorkerTrace(false)
	m, err := trace.finish(dir)
	require.NoError(t, err)
	require.False(t, m.Complete)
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
	require.Contains(t, job, "if: github.event_name == 'workflow_dispatch' && inputs.part_w")
	require.Contains(t, job, "-prepared -trace-workers -omit-echo=${{ inputs.part_w_omit_echo }}")
}

func TestReplacementRefusesServiceBootUntilCaptureCanArm(t *testing.T) {
	cfg := fixtureConfig()
	cfg.RelayTwo, cfg.WorkerLoss = true, true
	top, err := loadTemplateAt(t.Context(), "../..", workerTemplateCommit, cfg)
	require.NoError(t, err)
	dir := t.TempDir()
	ca := filepath.Join(dir, "tls", "store", "ca.crt")
	require.NoError(t, os.MkdirAll(filepath.Dir(ca), 0700))
	require.NoError(t, os.WriteFile(ca, []byte("fixture"), 0600))
	id := strings.Repeat("a", 64)
	var created, inspected bool
	d := &Deployment{Work: dir, Topology: top, trace: newWorkerTrace(false), containerIDs: map[string]string{}, Runner: commandRunner(func(_ context.Context, c Command) CommandResult {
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
			t.Fatal("service boot ran before trace readiness")
		}
		return CommandResult{Code: code(0)}
	})}
	g := simulatedGroup{d: d, next: 1, pending: &groupChurn{zone: simZoneOne}}
	require.Error(t, g.launch(t.Context()))
	require.True(t, inspected)
	require.Empty(t, g.history)
	require.NotZero(t, d.trace.journal.Archive().Expected&(1<<pt.ReplacementOne))
}

func TestTraceMustAccountForEveryMeasuredJudgeRow(t *testing.T) {
	m := traceManifest{Complete: true, Calls: []pt.CallSummary{{Call: 3, Settled: 100, Losses: 1}, {Call: 4, Settled: 50}}}
	r := j.Result{Cases: []j.CaseResult{{Case: "A", Calls: []j.Row{{Ordinal: 3, Audio: j.TrackResult{Settled: 100, Returned: 99}}}}, {Case: "B", Calls: []j.Row{{Ordinal: 1, Audio: j.TrackResult{Settled: 50, Returned: 50}}}}}}
	require.True(t, m.covers(r))
	m.Calls[0].Losses = 0
	require.False(t, m.covers(r))
	m.Calls = m.Calls[1:]
	require.False(t, m.covers(r))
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
