package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"time"

	"github.com/relaishq/relais/pkg/controlplane"
)

// Reserved for the read-only idle commit and activation outcome from #609.
const (
	intentionallyIdle = "intentionally_idle"
	cannotActivate    = "cannot_activate"
)

func probeHealth(ctx context.Context, client *http.Client, control string) string {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, control+"/private/health", nil)
	if err != nil {
		return controlplane.ControlUnavailable
	}
	resp, err := client.Do(req)
	if err != nil {
		return controlplane.ControlUnavailable
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return controlplane.ControlUnavailable
	}
	const maxBytes = 128
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	var health controlplane.Health
	if err == nil && len(body) <= maxBytes && json.Unmarshal(body, &health) == nil {
		switch health.State {
		case controlplane.Serving, controlplane.RelayRedundancyMissing:
			return health.State
		}
	}
	return controlplane.ControlUnavailable
}

func writeHealth(w http.ResponseWriter, state string) {
	w.Header().Set("Content-Type", "application/json")
	switch state {
	case controlplane.Serving, intentionallyIdle, controlplane.RelayRedundancyMissing:
		w.WriteHeader(http.StatusOK)
	case cannotActivate:
		w.WriteHeader(http.StatusServiceUnavailable)
	default:
		state = controlplane.ControlUnavailable
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	_ = json.NewEncoder(w).Encode(controlplane.Health{State: state})
}
