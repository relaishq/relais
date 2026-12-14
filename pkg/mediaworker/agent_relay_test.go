package mediaworker

import (
	"net/netip"
	"testing"

	"github.com/relaishq/relais/internal/agenthost"
	agent "github.com/relaishq/relais/pkg/agent/v2"
	"github.com/stretchr/testify/require"
)

func TestAgentRelayAdmission(t *testing.T) {
	for _, split := range []bool{false, true} {
		t.Run(map[bool]string{false: "legacy", true: "split"}[split], func(t *testing.T) {
			ctx := t.Context()
			w := configuredCarrierTestWorker(t, Config{SplitCheckpoints: split, Agent: AgentConfig{Factory: agenthost.Factory(agenthost.Registration{
				Name: "unit/v1", Factory: func(agent.FactoryArgs) agent.Agent { return &v2SmallOnly{state: agent.State{Version: 1}} },
			})}})
			cfg, _ := localCarrierServer(t, nil)
			raw := testOffer(testOfferAttrs{audio: []string{"a=candidate:1 1 udp 100 127.0.0.1 31234 typ host"}})
			_, _, _, err := w.createCarrierSession(ctx, raw, cfg, netip.Addr.IsLoopback, carrierLoopback)
			require.NoError(t, err)
			slot := RelaySlot{ID: "r1", Leg: w.cfg.Relay.Addr, Public: w.cfg.Relay.PublicAddr}
			err = w.ConfigureRelays(ctx, relayEnrollment([]RelaySlot{slot}, 1))
			require.NoError(t, err)
			_, _, _, err = w.CreateSessionAtRelay(ctx, raw, slot.ID)
			require.NoError(t, err)
		})
	}
}

func TestAgentCarrierCapability(t *testing.T) {
	w := configuredCarrierTestWorker(t, Config{ListenAddr: "0.0.0.0:0", SplitCheckpoints: true})
	require.True(t, w.StatusSnapshot().CarrierCapable)
}
