package controlplane

import (
	"context"
	"net/http"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/agenthost"
	"github.com/relaishq/relais/internal/privateapi"
	legacy "github.com/relaishq/relais/pkg/agent"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

func namedAgent(name string) mediaworker.AgentConfig {
	return mediaworker.AgentConfig{Default: name, CallbackTimeout: 5 * time.Second, Registrations: map[string]legacy.Factory{name: agenthost.Factory(agenthost.Registration{Name: name, Factory: agenthost.ModelBridgeFactory})}}
}

// agentOf reports the identity that a worker with cfg has.
func agentOf(t *testing.T, cfg mediaworker.AgentConfig) string {
	t.Helper()
	w, err := mediaworker.New(mediaworker.Config{Agent: cfg, ListenAddr: "127.0.0.1:0"})
	require.NoError(t, err)
	defer func() { require.NoError(t, w.Close()) }()
	return w.StatusSnapshot().Agent
}

// The function answers only with an agent that every known media host runs. If
// not, no session begins, the function ends and the request waits for the host.
func TestColdCallNeedsAgentOfHost(t *testing.T) {
	voice, other, echo := namedAgent("voice/v1"), namedAgent("other/v1"), mediaworker.AgentConfig{}
	for _, c := range []struct {
		name     string
		function mediaworker.AgentConfig
		hosts    []mediaworker.AgentConfig
		drained  string
		answered bool
	}{
		{"same", voice, []mediaworker.AgentConfig{voice}, "", true},
		{"unknown", voice, nil, "", false},
		{"different", voice, []mediaworker.AgentConfig{other}, "", false},
		{"one-host-different", voice, []mediaworker.AgentConfig{voice, other}, "", false},
		{"different-host-drained", voice, []mediaworker.AgentConfig{voice, other}, "b", true},
		{"only-host-drained", voice, []mediaworker.AgentConfig{voice}, "a", false},
		{"host-echo", voice, []mediaworker.AgentConfig{echo}, "", false},
		{"function-echo", echo, []mediaworker.AgentConfig{voice}, "", false},
		{"echo", echo, []mediaworker.AgentConfig{echo}, "", true},
		{"echo-unknown", echo, nil, "", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			forCarrierStores(t, func(t *testing.T, store carrierTestStore) {
				r := newRetireRig(t, store)
				r.agent = c.function
				logged := captureLog(t)
				for i, host := range c.hosts {
					name := string(rune('a' + i))
					require.NoError(t, r.p.controlRecord(t.Context(), "worker:"+name, FixedWorker{Name: name, URL: "http://host", Address: netip.MustParseAddrPort("127.0.0.1:1"), Agent: agentOf(t, host)}))
				}
				if c.drained != "" {
					require.NoError(t, r.p.controlRecord(t.Context(), "drain:"+c.drained, true))
				}
				in, key := r.reserve(t)
				answer, err := r.p.publicCreate(t.Context(), key, in)
				if c.answered {
					require.NoError(t, err)
					require.True(t, sessionstore.IsCarrierCall(answer.ID))
					require.NotContains(t, logged.String(), "cold call waits")
					return
				}
				require.ErrorIs(t, err, ErrNoTarget)
				for range 3 {
					_, err = again(t, r.p, key, in)
					require.ErrorIs(t, err, ErrNoTarget)
				}
				require.Contains(t, logged.String(), "cold call waits for the media host")
				if len(c.hosts) != 0 && c.drained == "" {
					require.Contains(t, logged.String(), "host_agent=")
				}
				require.Zero(t, r.worker.SessionCount())
				require.Zero(t, r.turn.AllocationCount())
				row, _ := createRow(t, r.p, key)
				require.Empty(t, row.Worker, "the request must stay free for a host")
				require.Eventually(t, func() bool { r.p.retireDynamicWorkers(t.Context()); return r.function() == nil }, 5*time.Second, 10*time.Millisecond, "control kept the function")
			})
		})
	}
}

// A fixed carrier worker with another agent answers no cold call either.
func TestFixedCarrierWorkerNeedsAgentOfHost(t *testing.T) {
	provider, _, _ := localColdTURN(t)
	rig, relay := newRunningRelayRig(t, provider, "a")
	rig.joinDialOut(t, relay, nil)
	require.NoError(t, rig.p.controlRecord(t.Context(), "worker:b", FixedWorker{Name: "b", URL: "http://host", Address: rig.addr, Agent: "voice/v1#1"}))
	in := eligibleColdInput(t)
	res, err := rig.p.store.(sessionstore.WakeStore).ReserveWake(t.Context(), in.WakeRequest(mediaworker.NewCreateKey()), 10*time.Second)
	require.NoError(t, err)
	in.Wake = &res
	_, _, err = rig.p.coldPlacement(t.Context(), in)
	require.ErrorIs(t, err, errCarrierHostWait)
}

// Control stores the agent with the process that runs it, because at the next
// cold call the host is off and control is new. The status that admits a
// process brings both.
func TestHostAgentOutlivesHostAndControl(t *testing.T) {
	forCarrierStores(t, func(t *testing.T, store carrierTestStore) {
		control := func() *Plane {
			p := New(&idleTestRelay{}, store)
			p.config.CarrierCredentials, p.config.CarrierWorker = StaticCarrierCredentials{}, "function"
			p.ConfigureWorkerRegistration(fixtureCredential, false)
			authorizeLongControl(t, p)
			_, err := p.EnableStoreProfile(t.Context())
			require.NoError(t, err)
			return p
		}
		p := control()
		status := mediaworker.WorkerStatus{Address: netip.MustParseAddrPort("127.0.0.1:17001"), Instance: "first", Agent: "voice/v1#1", InventoryKnown: true, StoreProfile: true}
		var reads atomic.Int32
		server := fixtureServer("a", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			reads.Add(1)
			privateapi.Write(w, status)
		}))
		defer server.Close()
		remote := p.HTTPWorker("a", server.URL, nil)
		stored := func(instance, agent string) {
			t.Helper()
			row, err := p.linkRecord(t.Context(), "a")
			require.NoError(t, err)
			require.Equal(t, "a", row.Name)
			require.Equal(t, [2]string{instance, agent}, [2]string{row.Instance, row.Agent})
		}
		require.NoError(t, p.Register("a", status.Address, remote))
		stored("first", "voice/v1#1")
		reads.Store(0)
		_, err := p.remoteHeartbeat(t.Context(), "a", HeartbeatRequest{Address: status.Address, Instance: "first"})
		require.NoError(t, err)
		require.Zero(t, reads.Load(), "a heartbeat of a known process waited for a status")

		// The host's next process runs another agent.
		status.Instance, status.Agent = "next", "other/v1#1"
		next := HeartbeatRequest{Address: status.Address, Instance: "next"}
		_, err = p.remoteHeartbeat(t.Context(), "a", next)
		require.Error(t, err, "the takeover of its predecessor's calls comes first")
		stored("first", "voice/v1#1")
		w := p.workers["a"]
		w.observation.recoveryFinished(true)
		challenge, err := p.remoteHeartbeat(t.Context(), "a", next)
		require.NoError(t, err)
		next.Token = challenge.Token
		_, err = p.remoteHeartbeat(t.Context(), "a", next)
		require.NoError(t, err)
		stored("next", "other/v1#1")
		require.Equal(t, "other/v1#1", w.agent)

		// A process that reports no agent clears it, and so does another address.
		require.NoError(t, p.saveRegistration(t.Context(), "a", status.Address, remote, "third", ""))
		stored("third", "")
		require.NoError(t, p.saveRegistration(t.Context(), "a", status.Address, remote, "next", "other/v1#1"))
		require.NoError(t, p.saveRegistration(t.Context(), "a", netip.MustParseAddrPort("127.0.0.1:17002"), remote, "", ""))
		stored("", "")
		require.NoError(t, p.saveRegistration(t.Context(), "a", status.Address, remote, "next", "other/v1#1"))

		server.Close()
		p.BeginShutdown()
		require.NoError(t, store.ReleaseControl(context.WithoutCancel(t.Context()), p.restart.guard.Load().lease))
		p = control()
		require.NoError(t, p.rebuild(t.Context(), []FixedWorker{{Name: "a", URL: server.URL}}))
		stored("next", "other/v1#1")
		require.Equal(t, "other/v1#1", p.workers["a"].agent)
		same, err := p.hostTakesAgent(t.Context(), "function", "other/v1#1")
		require.NoError(t, err)
		require.True(t, same)
	})
}

// A dial-out host reports its agent in the hello.
func TestDialOutHostAgentIsStored(t *testing.T) {
	for _, carrier := range []bool{false, true} {
		rig := newAdmissionRig(t, nil, sessionstore.NewMemory())
		want := ""
		if carrier {
			rig.p.config.CarrierCredentials, rig.p.config.CarrierWorker = StaticCarrierCredentials{}, "function"
			want = "voice/v1#1"
		}
		authorizeLongControl(t, rig.p)
		status := mediaworker.WorkerStatus{Instance: sessionstore.DialOutInstancePrefix + "A", InventoryKnown: true, Agent: "voice/v1#1"}
		stream, err := rig.openWorkerWithStatus(t, "a", 1, 0, rig.addr, status)
		require.NoError(t, err)
		stream.run(statusHandler())
		row, err := rig.p.linkRecord(t.Context(), "a")
		require.NoError(t, err)
		require.Equal(t, status.Instance, row.Instance)
		require.Equal(t, want, row.Agent)
	}
}
