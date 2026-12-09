package operatorrehearsal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"strings"
	"testing"
	"time"

	j "github.com/relaishq/relais/internal/operatorevidence/workerjudge"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/stretchr/testify/require"
)

func TestWorkerRunPassedRequiresTheRequestedShutdownPath(t *testing.T) {
	row := j.Row{Verdict: j.Verdict{Outcome: "pass"}}
	r := j.Result{Cases: []j.CaseResult{
		{Verdict: row.Verdict, Procedure: "complete", Cleanup: "confirmed", Calls: []j.Row{row, row, row}},
		{Verdict: row.Verdict, Procedure: "complete", Cleanup: "confirmed", Calls: []j.Row{row, row}},
	}}
	r.Cases[1].Moves = 1
	require.True(t, workerRunPassed(r, "orderly"))
	require.False(t, workerRunPassed(r, "abrupt"))
	r.Cases[1].Moves = 0
	r.Cases[1].Takeovers = 1
	r.Cases[1].HealthyOwnerTakeover = "pass"
	require.False(t, workerRunPassed(r, "orderly"))
	require.True(t, workerRunPassed(r, "abrupt"))
	require.False(t, workerRunPassed(j.Result{}, "orderly"))
}

func workerStatusClient(status func() controlplane.Status) *http.Client {
	return &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		var data []byte
		switch r.URL.Host {
		case "control:24710":
			var err error
			data, err = json.Marshal(status())
			if err != nil {
				return nil, err
			}
		case "relay:24700", "relay-two:24700":
			data = []byte(`{"continuity":{"epoch":4}}`)
		default:
			return nil, errors.New("unexpected status endpoint")
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(data))}, nil
	})}
}

func readyWorkerGroup() (*simulatedGroup, *controlplane.Status) {
	g := &simulatedGroup{name: "sim", control: "control-process",
		members: [2]groupMember{{id: "one", ip: "10.42.10.11"}, {id: "two", ip: "10.42.11.12"}},
		d: &Deployment{owner: "group", Topology: &Topology{Hosts: map[string]Host{
			"shared": {IP: "control"}, "relay": {IP: "relay"}, "relay-two": {IP: "relay-two"},
		}}},
	}
	status := &controlplane.Status{Ready: true, Relays: []controlplane.RelayStatus{{Name: "preview"}, {Name: "preview-two"}}}
	var admissions []string
	for _, m := range g.members {
		address := netip.MustParseAddrPort(m.ip + ":24711")
		status.Workers = append(status.Workers, controlplane.WorkerStatus{Name: m.id, Address: address, LastHeartbeat: time.Now(), RelayPairEpochs: map[string]uint64{"preview": 4, "preview-two": 4}})
		msg := fmt.Sprintf("INFO first-registration registration=%s process=%s address=%s decision=admitted heartbeat=verified challenge=fresh-verified verified_nonce_sha256=%s inventory=0 sessions=0", m.id, m.id, address, strings.Repeat("1", 64))
		admissions = append(admissions, fmt.Sprintf(`{"MESSAGE":%q}`, msg))
	}
	g.client = workerStatusClient(func() controlplane.Status { return *status })
	g.d.Runner = commandRunner(func(_ context.Context, cmd Command) CommandResult {
		if cmd.Label == "control-receipt" {
			return CommandResult{Code: code(0), Stdout: []byte(strings.Join(admissions, "\n"))}
		}
		for _, m := range g.members {
			if cmd.Label == "member-identity" && cmd.Args[len(cmd.Args)-1] == m.id {
				return CommandResult{Code: code(0), Stdout: []byte(m.id + " true group " + m.ip)}
			}
		}
		return CommandResult{Code: code(1)}
	})
	return g, status
}

func TestWorkerReadClassifiesRetiredRelayEpoch(t *testing.T) {
	g, s := readyWorkerGroup()
	b := j.Binding{Run: g.name}
	v, err := g.Read(t.Context(), b, g.name)
	require.NoError(t, err)
	require.True(t, v.Settled)
	require.Len(t, v.Members[0].Ready, 2)
	s.Workers[0].RelayPairEpochs["preview-two"] = 3
	v, err = g.Read(t.Context(), b, g.name)
	require.NoError(t, err)
	require.False(t, v.Settled)
	require.Equal(t, []j.Relay{{Slot: "preview", Epoch: 4}}, v.Members[0].Ready)
	require.Equal(t, []j.Relay{{Slot: "preview-two", Epoch: 4}}, v.Members[0].Unready)
	require.Empty(t, v.Members[1].Unready)
}

func TestWorkerReportCapturesRelayActivityBeforeThirdDial(t *testing.T) {
	g, s := readyWorkerGroup()
	previous := g.client.Transport
	reads := 0
	g.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "relay:24700" && r.URL.Host != "relay-two:24700" {
			return previous.RoundTrip(r)
		}
		reads++
		body := fmt.Sprintf(`{"instance":"private-relay-process","continuity":{"epoch":4},"stats":{"PlannedReleases":%d,"Replays":%d,"FlowsPromoted":%d}}`, reads, reads+10, reads+20)
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	b := j.Binding{Run: g.name, Case: "A", Step: "before"}
	_, err := g.Read(t.Context(), b, g.name)
	require.NoError(t, err)
	b.Step = "after"
	s.Workers[0].Dead = true
	_, err = g.Read(t.Context(), b, g.name)
	require.NoError(t, err)
	require.Nil(t, g.handoffRelays["A"].After)
	s.Workers[0].Dead = false
	for range 2 { // The second settled read follows the third dial.
		_, err = g.Read(t.Context(), b, g.name)
		require.NoError(t, err)
	}
	require.Equal(t, [2]workerRelayCounters{{4, 1, 11, 21}, {4, 2, 12, 22}}, g.handoffRelays["A"].Before)
	require.Equal(t, &[2]workerRelayCounters{{4, 5, 15, 25}, {4, 6, 16, 26}}, g.handoffRelays["A"].After)
	raw, err := json.Marshal(workerReport{HandoffRelays: g.handoffRelays})
	require.NoError(t, err)
	require.NotContains(t, string(raw), "private-relay-process")
}

func TestWorkerClosedRequiresReadySettledIdleGroup(t *testing.T) {
	for _, mode := range []string{"idle", "still owned", "control unavailable", "unsettled", "lost before hangup", "pre-hangup status failed", "hangup unconfirmed"} {
		t.Run(mode, func(t *testing.T) {
			g, s := readyWorkerGroup()
			p := workerCaller{group: g}
			b := j.Binding{Run: g.name, Step: "close"}
			ids := []j.CallID{{Ordinal: 1, Session: "s1"}, {Ordinal: 2, Session: "s2"}}
			for _, id := range ids {
				p.calls = append(p.calls, &localWorkerCall{id: id, hungUp: true})
				s.Calls = append(s.Calls, controlplane.CallStatus{ID: id.Session, Owner: "two", Epoch: 7, Address: s.Workers[1].Address})
			}
			if mode == "lost before hangup" {
				s.Calls = s.Calls[:1]
			}
			if mode == "pre-hangup status failed" {
				g.controlStart = time.Now() // status lacks a matching rebuild
			}
			p.observeOwnersBeforeHangup(t.Context())
			if mode == "hangup unconfirmed" {
				p.calls[1].hungUp = false
			}
			g.controlStart = time.Time{}
			s.Calls = nil
			switch mode {
			case "still owned":
				s.Calls = []controlplane.CallStatus{{ID: "s1", Owner: "two", Epoch: 7, Address: s.Workers[1].Address}}
			case "control unavailable":
				s.Ready = false
			case "unsettled":
				s.Workers[0].Dead = true
			}
			c, err := p.Closed(t.Context(), b, ids)
			require.NoError(t, err)
			require.Equal(t, b, c.Binding)
			require.Equal(t, g.control, c.Control)
			idle := mode != "still owned" && mode != "control unavailable" && mode != "unsettled"
			require.Equal(t, idle, c.Idle)
			require.Equal(t, idle, c.Unassisted)
			switch mode {
			case "idle":
				require.Equal(t, []string{"s1", "s2"}, c.Released)
			case "lost before hangup", "hangup unconfirmed":
				require.Equal(t, []string{"s1"}, c.Released)
			default:
				require.Empty(t, c.Released)
			}
		})
	}
}

func TestWorkerRetirementBindsPresenceAndJournal(t *testing.T) {
	for _, mode := range []string{"retired", "never present", "address reused", "still recovering", "foreign event", "worker list missing", "unnamed worker row"} {
		t.Run(mode, func(t *testing.T) {
			g, s := readyWorkerGroup()
			worker := s.Workers[0]
			victim := j.Worker{Instance: "old", Registration: worker.Name, Process: "p-old", Address: worker.Address.String()}
			g.origin = time.Now().Add(-time.Minute)
			last := g.origin.Add(time.Second)
			reads := 0
			g.client = workerStatusClient(func() controlplane.Status {
				reads++
				if mode == "worker list missing" && reads > 1 {
					return controlplane.Status{}
				}
				if mode == "unnamed worker row" && reads > 1 {
					unnamed := worker
					unnamed.Name = ""
					return controlplane.Status{Workers: []controlplane.WorkerStatus{unnamed, s.Workers[1]}}
				}
				if reads > 1 || mode == "never present" {
					return controlplane.Status{Workers: s.Workers[1:]}
				}
				if mode == "address reused" {
					worker.Address = s.Workers[1].Address
				}
				if mode == "still recovering" {
					worker.Calls, worker.Recovering = 1, true
				}
				return controlplane.Status{Workers: []controlplane.WorkerStatus{worker}}
			})
			eventProcess := victim.Process
			if mode == "foreign event" {
				eventProcess = "other-process"
			}
			g.d.Runner = commandRunner(func(_ context.Context, cmd Command) CommandResult {
				require.Contains(t, cmd.Args, "_SYSTEMD_INVOCATION_ID="+g.control)
				require.Contains(t, cmd.Args, " registration-retired ")
				msg := fmt.Sprintf("INFO registration-retired registration=%s process=%s address=%s last_control_contact=%s", victim.Registration, eventProcess, victim.Address, last.Format(time.RFC3339Nano))
				return CommandResult{Code: code(0), Stdout: []byte(fmt.Sprintf(`{"MESSAGE":%q}`, msg))}
			})
			wait := 5 * time.Second
			if mode == "worker list missing" || mode == "unnamed worker row" {
				wait = time.Second
			}
			ctx, cancel := context.WithTimeout(t.Context(), wait)
			defer cancel()
			g.watchRetirement(ctx, victim)
			t.Cleanup(func() { g.presence.cancel(); <-g.presence.done })
			b := j.Binding{Run: g.name, Step: "retirement"}
			r, err := g.Retirement(ctx, b, j.Snapshot{Control: g.control}, victim.Instance)
			switch mode {
			case "worker list missing", "unnamed worker row":
				require.ErrorIs(t, err, context.DeadlineExceeded)
			case "never present", "address reused":
				require.EqualError(t, err, "retirement-clock-missing")
			case "foreign event":
				require.EqualError(t, err, "retirement-event-missing")
			default:
				require.NoError(t, err)
				require.Equal(t, b, r.Binding)
				require.Equal(t, victim, r.Worker)
				require.Equal(t, g.control, r.Control)
				require.LessOrEqual(t, r.LastContact.Lower, time.Second)
				require.GreaterOrEqual(t, r.LastContact.Upper, time.Second)
				require.Less(t, r.LastContact.Upper-r.LastContact.Lower, time.Millisecond)
				require.Greater(t, r.LastPresent, r.LastContact.Upper)
				require.Greater(t, r.FirstAbsent, r.LastPresent)
				require.Equal(t, mode == "retired", r.Recovered)
				require.NotNil(t, r.Leases)
				if mode == "retired" {
					require.Zero(t, *r.Leases)
				} else {
					require.Equal(t, 1, *r.Leases)
				}
			}
		})
	}
}
