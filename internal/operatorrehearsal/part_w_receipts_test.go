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

func TestWorkerHandoffReadsTheAffectedLeaseAndControlClock(t *testing.T) {
	for _, mode := range []string{"move", "takeover", "missing-start", "reversed"} {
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
				client: &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
					require.Equal(t, "http://10.42.1.10:24710/status", r.URL.String())
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(encoded))}, nil
				})},
				d: &Deployment{Topology: &Topology{Hosts: map[string]Host{"shared": {IP: "10.42.1.10"}}}, Runner: commandRunner(func(context.Context, Command) CommandResult {
					t.Fatal("a completed handoff must be observable in private control status")
					return CommandResult{}
				})},
			}
			h, err := g.Handoff(t.Context(), j.Binding{}, before, j.Action{ID: "simulated-1"})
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
			if mode == "move" {
				require.Equal(t, before.Control, h.OriginProcess)
				require.NotNil(t, h.ActualStart)
				require.Less(t, h.ActualStart.Upper, h.Completion.Lower)
			} else {
				require.Nil(t, h.ActualStart)
			}
		})
	}
}
