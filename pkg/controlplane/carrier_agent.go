package controlplane

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"

	"github.com/relaishq/relais/internal/privateapi"
)

// storedAgent is the agent in a worker's record, which is written together with
// the instance. At a cold call the hosts are off and control is often new, so
// only the store can say which agent takes the call over.
func (p *Plane) storedAgent(agent string) string {
	if p.config.CarrierCredentials == nil {
		return ""
	}
	return agent
}

// hostTakesAgent reports that every known media host can take over a call of
// this agent. A host that the operator drains takes no calls, so it does not
// count. An agent without a known host waits for one. Echo does not: a
// deployment without an agent has nothing to compare.
func (p *Plane) hostTakesAgent(ctx context.Context, worker, agent string) (bool, error) {
	records, err := p.linkRecords(ctx)
	if err != nil {
		return false, err
	}
	known := false
	for key, data := range records {
		name, ok := strings.CutPrefix(key, "worker:")
		if !ok || p.carrierWorkerName(name) || records["drain:"+name] != nil {
			continue
		}
		var host FixedWorker
		if err := json.Unmarshal(data, &host); err != nil {
			return false, err
		}
		if host.Agent != agent {
			slog.Warn("cold call waits for the media host: the carrier worker and the host run different agents or builds; an empty name is echo or a host that reported none",
				"worker", worker, "agent", privateapi.LogValue(agent), "host", name, "host_agent", privateapi.LogValue(host.Agent))
			return false, nil
		}
		known = true
	}
	if agent != "" && !known {
		slog.Warn("cold call waits for the media host: no host has reported its agent yet", "worker", worker, "agent", privateapi.LogValue(agent))
		return false, nil
	}
	return true, nil
}
