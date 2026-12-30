package controlplane

import (
	"context"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/agenthost"
	legacy "github.com/relaishq/relais/pkg/agent"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

func namedAgent(name string) mediaworker.AgentConfig {
	return mediaworker.AgentConfig{Default: name, Registrations: map[string]legacy.Factory{name: agenthost.Factory(agenthost.Registration{Name: name, Factory: agenthost.ModelBridgeFactory})}}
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
		answered bool
	}{
		{"same", voice, []mediaworker.AgentConfig{voice}, true},
		{"unknown", voice, nil, false},
		{"different", voice, []mediaworker.AgentConfig{other}, false},
		{"one-host-different", voice, []mediaworker.AgentConfig{voice, other}, false},
		{"host-echo", voice, []mediaworker.AgentConfig{echo}, false},
		{"function-echo", echo, []mediaworker.AgentConfig{voice}, false},
		{"echo", echo, []mediaworker.AgentConfig{echo}, true},
		{"echo-unknown", echo, nil, true},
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
				if len(c.hosts) != 0 {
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

// Control stores the agent while the host runs, because at the next cold call
// the host is off and control is new.
func TestHostAgentOutlivesHostAndControl(t *testing.T) {
	forCarrierStores(t, func(t *testing.T, store carrierTestStore) {
		voice := namedAgent("voice/v1")
		p := New(&fakeRelay{}, store)
		authorizeLongControl(t, p)
		addr := netip.MustParseAddrPort("127.0.0.1:1")
		host, err := mediaworker.New(mediaworker.Config{Name: "a", Agent: voice, ListenAddr: "127.0.0.1:0", Relay: &mediaworker.RelayConfig{Addr: addr, PublicAddr: addr, Owners: store}})
		require.NoError(t, err)
		defer host.Close()
		server := httptest.NewServer(host.PrivateHandler())
		defer server.Close()
		require.NoError(t, p.register("a", host.LocalAddr(), &RemoteWorker{URL: server.URL, Client: server.Client()}, host.OwnerID().Instance, true))
		stored := func(p *Plane) string {
			row, err := p.linkRecord(t.Context(), "a")
			require.NoError(t, err)
			require.Equal(t, "a", row.Name)
			return row.Agent
		}
		p.recordHostAgents(t.Context())
		require.Empty(t, stored(p), "a deployment without a carrier stores no agent")

		p.config.CarrierCredentials, p.config.CarrierWorker = StaticCarrierCredentials{}, "function"
		p.recordHostAgents(t.Context())
		require.Equal(t, agentOf(t, voice), stored(p))
		p.mu.Lock()
		w := p.workers["a"]
		p.mu.Unlock()
		require.NoError(t, p.saveRegistration(t.Context(), "a", w.addr, w.worker, w.instance))
		require.Equal(t, agentOf(t, voice), stored(p), "another write of the record must keep it")
		require.Equal(t, w.instance, w.agentInstance)

		// The host's next process runs another agent.
		require.NoError(t, p.controlRecord(t.Context(), "worker:a", FixedWorker{Name: "a", URL: server.URL, Address: w.addr, Instance: w.instance, Agent: "old#1"}))
		p.recordHostAgents(t.Context())
		require.Equal(t, "old#1", stored(p), "one read for each process")
		w.agentInstance = "previous"
		p.recordHostAgents(t.Context())
		require.Equal(t, agentOf(t, voice), stored(p))

		server.Close()
		p.BeginShutdown()
		require.NoError(t, store.ReleaseControl(context.WithoutCancel(t.Context()), p.restart.guard.Load().lease))
		next := New(&fakeRelay{}, store)
		authorizeLongControl(t, next)
		next.config.CarrierCredentials, next.config.CarrierWorker = StaticCarrierCredentials{}, "function"
		require.NoError(t, next.rebuild(t.Context(), []FixedWorker{{Name: "a", URL: server.URL}}))
		next.recordHostAgents(t.Context())
		same, err := next.hostTakesAgent(t.Context(), "function", agentOf(t, voice))
		require.NoError(t, err)
		require.True(t, same)
	})
}

// A dial-out host reports its agent in the hello.
func TestDialOutHostAgentIsStored(t *testing.T) {
	rig := newAdmissionRig(t, nil, sessionstore.NewMemory())
	authorizeLongControl(t, rig.p)
	status := mediaworker.WorkerStatus{Instance: sessionstore.DialOutInstancePrefix + "A", InventoryKnown: true, Agent: "voice/v1#1"}
	stream, err := rig.openWorkerWithStatus(t, "a", 1, 0, rig.addr, status)
	require.NoError(t, err)
	stream.run(statusHandler())
	row, err := rig.p.linkRecord(t.Context(), "a")
	require.NoError(t, err)
	require.Equal(t, status.Agent, row.Agent)
}
