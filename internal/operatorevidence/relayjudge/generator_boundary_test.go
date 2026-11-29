package relayjudge

import (
	"testing"
	"time"

	"github.com/relaishq/relais/internal/loadgen"
)

func TestGeneratorSaturationBudgetBoundaryAndOverlap(t *testing.T) {
	start := time.Unix(0, 0)
	samples := make([]loadgen.Stats, 100)
	for i := range samples {
		samples[i] = loadgen.Stats{At: start.Add(time.Duration(i+1) * time.Second), Interval: time.Second}
	}
	samples[1].CPUPerGOMAXPROCS = 86
	end := samples[99].At
	if !generatorWindow(samples, start, end, nil) {
		t.Fatal("one percent outside the event")
	}
	window := []wallWindow{{start.Add(time.Second), start.Add(2 * time.Second)}}
	if generatorWindow(samples, start, end, window) {
		t.Fatal("saturated event")
	}
	samples[2].CPUPerGOMAXPROCS = 86
	if generatorWindow(samples, start, end, nil) {
		t.Fatal("two percent")
	}
}
