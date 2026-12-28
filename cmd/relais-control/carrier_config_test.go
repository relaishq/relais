package main

import (
	"testing"
	"time"

	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/stretchr/testify/require"
)

func TestColdCarrierProviderConfiguration(t *testing.T) {
	t.Setenv("CF_TURN_KEY_ID", "fake-id")
	t.Setenv("CF_TURN_API_TOKEN", "fake-token")
	t.Setenv("RELAIS_TURN_SHARED_SECRET", "fake-static")
	off, err := coldCarrierCredentials("static", "", "", 0)
	require.NoError(t, err)
	require.Nil(t, off)
	p, err := coldCarrierCredentials("static", "cold", "127.0.0.1:3478", 0)
	require.NoError(t, err)
	require.IsType(t, controlplane.StaticCarrierCredentials{}, p)
	p, err = coldCarrierCredentials("cloudflare", "cold", "", time.Hour)
	require.NoError(t, err)
	require.IsType(t, (*controlplane.CloudflareCarrierCredentials)(nil), p)
	for _, tc := range []struct {
		provider, worker, server string
		maxLife                  time.Duration
	}{
		{"cloudflare", "", "", time.Hour}, {"cloudflare", "cold", "127.0.0.1:3478", time.Hour},
		{"cloudflare", "cold", "", 0}, {"unknown", "cold", "", time.Hour},
		{"cloudflare", "cold", "", controlplane.CarrierLifetimeFloor}, {"static", "cold", "127.0.0.1:3478", controlplane.CarrierLifetimeFloor},
	} {
		_, err := coldCarrierCredentials(tc.provider, tc.worker, tc.server, tc.maxLife)
		require.Error(t, err)
	}
	t.Setenv("CF_TURN_API_TOKEN", "")
	_, err = coldCarrierCredentials("cloudflare", "cold", "", time.Hour)
	require.Error(t, err)
	require.NotContains(t, err.Error(), "fake-id")
}
