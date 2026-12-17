package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"time"

	agent "github.com/relaishq/relais/pkg/agent/v2"
	"github.com/relaishq/relais/pkg/mediaworker"
)

type storeStallAgentEvidence struct {
	Name   string                           `json:"name"`
	Before *mediaworker.AgentSessionStatus  `json:"before"`
	During []mediaworker.AgentSessionStatus `json:"during"`
	// BeforeAt and DuringAt are when each status reply arrived, so they are
	// no earlier than the state it reports.
	BeforeAt time.Time                       `json:"before_at"`
	DuringAt []time.Time                     `json:"during_at"`
	After    *mediaworker.AgentSessionStatus `json:"after,omitempty"`
	Errors   []string                        `json:"errors,omitempty"`
}

func (s *storeStallOptions) observeAgent(ctx context.Context, endpoint string) *mediaworker.AgentSessionStatus {
	if s.Agent == nil {
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"/status?agent-session="+url.QueryEscape(s.SessionID), nil)
	var status mediaworker.WorkerStatus
	if err == nil {
		client := &http.Client{Timeout: 500 * time.Millisecond}
		var resp *http.Response
		resp, err = client.Do(req)
		if err == nil {
			if resp.StatusCode == http.StatusConflict && s.Variant == "expired" {
				_ = resp.Body.Close()
				return nil
			}
			if resp.StatusCode == http.StatusOK {
				err = json.NewDecoder(resp.Body).Decode(&status)
			} else {
				err = fmt.Errorf("agent diagnostics HTTP %d", resp.StatusCode)
			}
			_ = resp.Body.Close()
		}
	}
	if err != nil {
		s.Agent.Errors = append(s.Agent.Errors, err.Error())
		return nil
	}
	return status.AgentSession
}

// firstAgentAudio is when agent diagnostics first showed audio queued for the
// caller, or zero without agent evidence. It is the reply time of the first
// such sample, so the audio was produced no later than this.
func (e *storeStallEvidence) firstAgentAudio() time.Time {
	a := e.Agent
	if a == nil {
		return time.Time{}
	}
	if a.Before != nil && a.Before.PlaybackPackets > 0 {
		return a.BeforeAt
	}
	for i, d := range a.During {
		if d.PlaybackPackets > 0 && i < len(a.DuringAt) {
			return a.DuringAt[i]
		}
	}
	return time.Time{}
}

func judgeStoreStallAgent(e *storeStallEvidence) []string {
	a := e.Agent
	if a == nil {
		return nil
	}
	var failures []string
	check := func(ok bool, why string) {
		if !ok {
			failures = append(failures, "custom agent: "+why)
		}
	}
	check(a.Before != nil && a.Before.Name == a.Name && a.Before.CheckpointKnown, "pre-stall checkpoint missing")
	check(len(a.Errors) == 0, "diagnostics failed")
	check(len(a.During) > 0, "no in-outage local diagnostic evidence")
	if a.Before != nil {
		advanced, published := false, false
		beforeTurns := map[agent.Turn]bool{}
		for _, task := range a.Before.Tasks {
			beforeTurns[task.Turn] = true
		}
		for _, d := range a.During {
			advanced = advanced || d.Progress.Consumed > a.Before.Progress.Consumed
			for _, task := range d.Tasks {
				published = published || (!beforeTurns[task.Turn] && task.Published > 0)
			}
		}
		check(advanced, "local input did not advance during store stall")
		check(published || e.Variant == "moderate", "new local task publication not observed during store stall")
	}
	if e.Variant == "moderate" {
		check(a.After != nil, "stale takeover diagnostics missing")
		if a.After != nil {
			var state struct {
				Resume *struct {
					MoveOnly string `json:"move_only"`
				} `json:"resume"`
			}
			err := json.Unmarshal(a.After.App, &state)
			check(err == nil && state.Resume != nil && state.Resume.MoveOnly == "outcome_unknown", "stale takeover did not report unknown move-only data")
		}
	}
	return failures
}
