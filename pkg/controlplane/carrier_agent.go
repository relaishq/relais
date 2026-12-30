package controlplane

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"

	"github.com/relaishq/relais/internal/privateapi"
)

// recordHostAgents stores the agent of each running media host, once for each
// process. At a cold call the hosts are off and control is often new, so only
// the store can say which agent takes the call over. A dial-out host is stored
// with its hello.
func (p *Plane) recordHostAgents(ctx context.Context) {
	if p.config.CarrierCredentials == nil {
		return
	}
	p.mu.Lock()
	var hosts []*registration
	for _, w := range p.workers {
		if p.hostPlacementLocked(w) && w.linkInstance == "" && w.instance != "" && w.agentInstance != w.instance && w.observation.knowledge().eligible && !w.retiring {
			hosts = append(hosts, w)
		}
	}
	p.mu.Unlock()
	for _, w := range hosts {
		if err := p.recordHostAgent(ctx, w); err != nil {
			p.restartLog("agent:"+w.name, "worker agent record name=%s error=%v", w.name, err)
		}
	}
}

func (p *Plane) recordHostAgent(ctx context.Context, w *registration) error {
	w.instanceMu.Lock() // serializes writes of the worker's record
	defer w.instanceMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, discoveryStatusTimeout)
	defer cancel()
	status, err := w.recoveryInventory(ctx)
	if err != nil {
		return err
	}
	p.mu.Lock()
	current := p.workers[w.name] == w && !w.retiring && w.observation.idle == nil && w.instance == status.Instance
	p.mu.Unlock()
	if !current {
		return nil
	}
	saved, err := p.linkRecord(ctx, w.name)
	if err != nil {
		return err
	}
	if saved.Agent != status.Agent {
		saved.Agent = status.Agent
		if err := p.controlRecord(ctx, "worker:"+w.name, saved); err != nil {
			return err
		}
	}
	p.mu.Lock()
	w.agentInstance = status.Instance
	p.mu.Unlock()
	return nil
}

// hostTakesAgent reports that every known media host can take over a call of
// this agent. An agent without a known host waits for one. Echo does not: a
// deployment without an agent has nothing to compare.
func (p *Plane) hostTakesAgent(ctx context.Context, worker, agent string) (bool, error) {
	records, err := p.linkRecords(ctx)
	if err != nil {
		return false, err
	}
	known := false
	for key, data := range records {
		name, ok := strings.CutPrefix(key, "worker:")
		if !ok || p.carrierWorkerName(name) {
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
