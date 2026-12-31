//go:build !windows

package metrics

import (
	runtimemetrics "runtime/metrics"
	"syscall"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/relaishq/relais/internal/processrss"
)

func processResources() []Sample {
	var usage syscall.Rusage
	if syscall.Getrusage(syscall.RUSAGE_SELF, &usage) != nil {
		return nil
	}
	rss, _ := processrss.Peak() // Zero means unavailable.
	cpu := float64(usage.Utime.Sec+usage.Stime.Sec) + float64(usage.Utime.Usec+usage.Stime.Usec)/1e6
	memory := []runtimemetrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}, {Name: "/memory/classes/heap/unused:bytes"}}
	runtimemetrics.Read(memory)
	return []Sample{
		{Name: "relais_process_heap_in_use_bytes", Help: "Current Go heap spans in use, sampled at scrape.", Type: prometheus.GaugeValue, Value: float64(memory[0].Value.Uint64() + memory[1].Value.Uint64())},
		{Name: "relais_process_cpu_seconds_total", Help: "Process user plus system CPU seconds, sampled at scrape.", Type: prometheus.CounterValue, Value: cpu},
		{Name: "relais_process_rss_peak_bytes", Help: "Lifetime peak resident memory, including setup; sampled at scrape.", Type: prometheus.GaugeValue, Value: float64(rss)},
		{Name: "relais_process_heap_bytes", Help: "Current Go heap object bytes, sampled at scrape.", Type: prometheus.GaugeValue, Value: float64(memory[0].Value.Uint64())},
	}
}
