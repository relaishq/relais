package operatorrehearsal

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/netip"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	j "github.com/relaishq/relais/internal/operatorevidence/workerjudge"
	"github.com/relaishq/relais/internal/operatorgates/workerloss"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/stretchr/testify/require"
)

func TestWorkerReceiptsBindControlProcessAddressAndEpoch(t *testing.T) {
	id := strings.Repeat("a", 32)
	m := groupMember{slot: "member-1", ip: "10.42.10.101", id: strings.Repeat("c", 64)}
	digest := strings.Repeat("1", 64)
	for _, mode := range []string{"bound", "missing-pair", "missing-challenge", "wrong-address", "retired-epoch"} {
		t.Run(mode, func(t *testing.T) {
			d := &Deployment{Runner: commandRunner(func(_ context.Context, c Command) CommandResult {
				require.Contains(t, c.Args, "_SYSTEMD_INVOCATION_ID="+id)
				require.Equal(t, " first-registration ", c.Args[len(c.Args)-1])
				addr, challenge := m.ip+":24711", digest
				if mode == "wrong-address" {
					addr = "10.42.11.12:24711"
				}
				if mode == "missing-challenge" {
					challenge = ""
				}
				line := "INFO first-registration registration=worker-1 process=p1 address=" + addr + " decision=admitted heartbeat=verified challenge=fresh-verified verified_nonce_sha256=" + challenge + " inventory=0 sessions=0"
				raw, e := json.Marshal(map[string]string{"MESSAGE": line})
				require.NoError(t, e)
				return CommandResult{Code: code(0), Stdout: raw}
			})}
			g := &simulatedGroup{d: d, control: id}
			ad, err := g.admission(t.Context(), j.Binding{}, m)
			if mode == "wrong-address" {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			status := controlplane.WorkerStatus{Name: "worker-1", Address: netip.MustParseAddrPort(m.ip + ":24711"), RelayPairEpochs: map[string]uint64{"preview": 4, "preview-two": 4}}
			if mode == "retired-epoch" {
				status.RelayPairEpochs["preview-two"] = 3
			}
			if mode == "missing-pair" {
				delete(status.RelayPairEpochs, "preview-two")
			}
			w, pairs, err := g.workerObservation(t.Context(), m, status)
			if mode == "missing-challenge" {
				require.Empty(t, ad.AnsweredChallenge)
				require.Error(t, err)
				return
			}
			require.Equal(t, digest, ad.AnsweredChallenge)
			require.NoError(t, err)
			require.Equal(t, m.id, w.Instance)
			if mode == "bound" {
				require.Equal(t, uint64(4), pairs["preview"])
				require.Equal(t, uint64(4), pairs["preview-two"])
			} else {
				require.NotEqual(t, uint64(4), pairs["preview-two"])
			}
		})
	}
}

func TestSimulatedGroupRefusesForeignOwnerAndZone(t *testing.T) {
	g := &simulatedGroup{name: "simulated-1"}
	v := workerloss.View{Snapshot: j.Snapshot{Group: g.name, Members: []j.Member{{Worker: j.Worker{Instance: "member-a"}}}, Zones: []string{simZoneOne, simZoneTwo}}}
	_, err := g.Terminate(t.Context(), j.Binding{}, v, j.Worker{Instance: "other"})
	require.ErrorIs(t, err, workerloss.ErrRefused)
	_, err = g.SetZones(t.Context(), j.Binding{}, v, []string{"other"})
	require.ErrorIs(t, err, workerloss.ErrRefused)
	want := j.Binding{Run: "foreign"}
	_, err = g.Read(t.Context(), want, g.name)
	require.ErrorIs(t, err, workerloss.ErrRefused)
}

func TestGroupReportsProcessEndForAbruptFaults(t *testing.T) {
	for _, tc := range []struct{ name, mode, step string }{
		{"owner loss even in orderly job", "orderly", "terminate"},
		{"abrupt zone return", "abrupt", "restore"},
		{"orderly zone return", "orderly", "restore"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g, status := readyWorkerGroup()
				g.origin, g.mode, g.zones = time.Now().Add(-time.Second), tc.mode, []string{simZoneOne}
				g.d.containerIDs = map[string]string{}
				for i := range g.members {
					m := &g.members[i]
					m.slot, m.zone, m.id = m.id, simZoneOne, strings.Repeat([]string{"a", "b"}[i], 64)
					g.d.containerIDs[m.slot] = m.id
				}
				status.Calls = []controlplane.CallStatus{{ID: "s1", Owner: status.Workers[0].Name, Address: status.Workers[0].Address, Epoch: 1}}
				b := j.Binding{Run: g.name, Step: "before"}
				v, err := g.Read(t.Context(), b, g.name)
				require.NoError(t, err)
				victim := v.Members[1].Worker
				if tc.step == "terminate" {
					victim = v.Members[0].Worker
				}
				runner := g.d.Runner
				var commands [][]string
				g.d.Runner = commandRunner(func(ctx context.Context, cmd Command) CommandResult {
					switch cmd.Label {
					case "kill-worker", "orderly-worker-shutdown", "remove-worker":
						commands = append(commands, cmd.Args)
						time.Sleep(20 * time.Millisecond)
						return CommandResult{Code: code(0)}
					default:
						return runner.Run(ctx, cmd)
					}
				})
				var a j.Action
				b.Step = "fault"
				if tc.step == "terminate" {
					a, err = g.Terminate(t.Context(), b, v, victim)
				} else {
					a, err = g.SetZones(t.Context(), b, v, []string{simZoneOne, simZoneTwo})
				}
				require.NoError(t, err)
				defer g.presence.cancel()
				// The fixture has no replacement boot template. The confirmed
				// retirement remains observable even when launch fails.
				log, err := g.Follow(t.Context(), a, v.Cursor)
				require.EqualError(t, err, "worker-group-template-missing")
				require.Len(t, log.Activities, 1)
				require.Equal(t, victim.Instance, log.Activities[0].Instance)
				stop := []string{"docker", "kill", victim.Instance}
				if tc.step == "restore" && tc.mode == "orderly" {
					stop = []string{"docker", "stop", "--time", "90", victim.Instance}
					require.Nil(t, log.Kill)
				} else {
					require.Equal(t, &workerloss.WorkerKill{Process: victim.Process, End: j.Bounds{Lower: time.Second, Upper: 1020 * time.Millisecond}}, log.Kill)
				}
				require.Equal(t, [][]string{stop, {"docker", "rm", "-f", victim.Instance}}, commands)
			})
		})
	}
}

func TestWorkerHandoffReadsTheAffectedLeaseAndControlClock(t *testing.T) {
	for _, mode := range []string{"move", "takeover", "unknown-relay", "pending-relay", "missing-start", "reversed"} {
		t.Run(mode, func(t *testing.T) {
			now := time.Now().UTC()
			addr := netip.MustParseAddrPort("10.42.11.12:24711")
			before := j.Snapshot{Control: "control", Owners: []j.Owner{{Session: "first", Registration: "old", Process: "p1", Epoch: 8}},
				Members: []j.Member{{Worker: j.Worker{Registration: "next", Process: "p2", Address: addr.String()}}}}
			path := "move"
			if mode == "takeover" {
				path = mode
			}
			status := controlplane.Status{Calls: []controlplane.CallStatus{{ID: "first", Owner: "next", Address: addr, Epoch: 9, LastMoveKind: path}}}
			assignment := &controlplane.CallRelayStatus{Slot: "preview-two"}
			switch mode {
			case "takeover":
				assignment.Slot = "preview"
			case "unknown-relay":
				assignment.Slot = "private-slot-name"
			case "pending-relay":
				assignment.Pending = "preview"
			}
			status.Calls[0].Relay = assignment
			start := now.Add(-time.Second)
			status.Calls[0].LastMove = &now
			if mode != "missing-start" && mode != "takeover" {
				status.Calls[0].LastMoveStart = &start
			}
			if mode == "reversed" {
				start = now.Add(time.Second)
			}
			if mode == "takeover" {
				status.Takeovers = []controlplane.MoveResult{{ID: "first", Kind: mode, From: "old", To: "next", End: now}}
			}
			encoded, err := json.Marshal(status)
			require.NoError(t, err)
			g := simulatedGroup{
				control: "control", origin: now.Add(-2 * time.Second),
				handoffRelays: map[string]*workerHandoffRelays{"B": {}},
				client: &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
					require.Equal(t, "http://10.42.1.10:24710/status", r.URL.String())
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(encoded))}, nil
				})},
				d: &Deployment{Topology: &Topology{Hosts: map[string]Host{"shared": {IP: "10.42.1.10"}}}, Runner: commandRunner(func(context.Context, Command) CommandResult {
					t.Fatal("a completed handoff must be observable in private control status")
					return CommandResult{}
				})},
			}
			h, err := g.Handoff(t.Context(), j.Binding{Case: "B"}, before, j.Action{ID: "simulated-1"})
			require.Equal(t, map[string]int{"move": 2, "takeover": 1}[mode], g.handoffRelays["B"].AssignedSlot)
			if mode == "missing-start" || mode == "reversed" {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, path, h.Path)
			require.Equal(t, "completed", h.Result)
			require.Equal(t, before.Owners[0], h.From)
			require.Equal(t, j.Owner{Session: "first", Registration: "next", Process: "p2", Epoch: 9}, h.To)
			require.NotNil(t, h.Completion)
			if path == "move" {
				require.Equal(t, before.Control, h.OriginProcess)
				require.NotNil(t, h.ActualStart)
				require.Less(t, h.ActualStart.Upper, h.Completion.Lower)
			} else {
				require.Nil(t, h.ActualStart)
			}
		})
	}
}
