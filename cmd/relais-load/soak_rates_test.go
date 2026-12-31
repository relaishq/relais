package main

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/relaishq/relais/internal/capacity"
)

func TestSoakValuesArePerCall(t *testing.T) {
	s := &soakExecution{data: capacity.Telemetry{Processes: []capacity.Process{{
		CPUSeconds:              600,
		CPUSecondsPerCallSecond: 5,
		MeanRSSBytesPerCall:     1000,
		MeanHeapBytesPerCall:    500,
		RatesPerCallSecond:      map[string]float64{"relais_process_cpu_seconds_total": 600},
	}}}}
	p := s.finish(50, 2*time.Minute).Processes[0]
	require.InDelta(t, 0.1, p.CPUSecondsPerCallSecond, 1e-9)
	require.InDelta(t, p.RatesPerCallSecond["relais_process_cpu_seconds_total"], p.CPUSecondsPerCallSecond, 1e-9)
	require.InDelta(t, 20, p.MeanRSSBytesPerCall, 1e-9)
	require.InDelta(t, 10, p.MeanHeapBytesPerCall, 1e-9)
}
