package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"time"

	"github.com/relaishq/relais/internal/activation"
	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/pkg/controlplane"
)

// deploymentHealth asks activation only when control cannot serve. Activation
// reads the wake record; it neither reserves a wake nor starts a unit.
func deploymentHealth(ctx context.Context, client *http.Client, control string, wake *wakeFrontend) string {
	state := probeHealth(ctx, client, control)
	if state != controlplane.ControlUnavailable || wake == nil || wake.launcher == nil {
		return state
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	select {
	case wake.healthSlot <- struct{}{}:
		defer func() { <-wake.healthSlot }()
	case <-ctx.Done():
		return state
	}
	var health activation.Health
	if err := privateapi.Do(ctx, wake.launcher, "http://activation", "GET", "/private/wake-health", nil, &health, nil); err == nil {
		switch health.State {
		case activation.IntentionallyIdle, activation.CannotActivate:
			return health.State
		}
	}
	return state
}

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
	case controlplane.Serving, activation.IntentionallyIdle, controlplane.RelayRedundancyMissing:
		w.WriteHeader(http.StatusOK)
	case activation.CannotActivate:
		w.WriteHeader(http.StatusServiceUnavailable)
	default:
		state = controlplane.ControlUnavailable
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	_ = json.NewEncoder(w).Encode(controlplane.Health{State: state})
}
