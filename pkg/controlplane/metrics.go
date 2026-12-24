package controlplane

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/relaishq/relais/internal/failurereport"
	"github.com/relaishq/relais/internal/loglimit"
	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/metrics"
)

type planeMetrics struct {
	calls, callErrors, moves, moveErrors           atomic.Uint64
	takeovers, takeoverErrors, drains, drainErrors atomic.Uint64
	detections, uncertainMoveResumes               atomic.Uint64
	// setupAnswered and setupFailed count public call setups once, at their
	// terminal outcome; calls and callErrors count internal creates.
	setupAnswered, setupFailed atomic.Uint64
	setupMu                    sync.Mutex
	setupKeys                  map[string]time.Time // counted request keys, kept while a replay can arrive
	started                    time.Time            // identifies this control process to scrapers
	setupLog                   loglimit.Lines
}

// countSetup records one public call setup at its terminal outcome: a
// delivered answer, or a refusal stored as the call's outcome, with or without
// a retry by the caller. Retryable refusals and pending results are not
// outcomes. A replay of a counted key (same request ID) is not counted again;
// key "" is never a replay. It reports whether it counted this result.
func (p *Plane) countSetup(key string, answered bool) bool {
	if key != "" {
		m := &p.metrics
		now := time.Now()
		m.setupMu.Lock()
		if _, counted := m.setupKeys[key]; counted {
			m.setupMu.Unlock()
			return false
		}
		for k, until := range m.setupKeys {
			if now.After(until) {
				delete(m.setupKeys, k)
			}
		}
		if m.setupKeys == nil {
			m.setupKeys = make(map[string]time.Time)
		}
		// A key is not accepted after its own expiry, at most this far ahead.
		m.setupKeys[key] = now.Add(mediaworker.CreateRetryWindow + time.Second)
		m.setupMu.Unlock()
	}
	if answered {
		p.metrics.setupAnswered.Add(1)
	} else {
		p.metrics.setupFailed.Add(1)
	}
	return true
}

// failSetup counts one failed public call setup and names its cause in the
// log. The reason is a fixed word; deploy/aws/README.md explains each one.
func (p *Plane) failSetup(key, worker, reason string) {
	if p.countSetup(key, false) {
		p.metrics.setupLog.Print(fmt.Sprintf("warning: call setup failed reason=%s worker=%s", reason, privateapi.LogValue(worker)))
	}
}

// workerRefusalReason is the reason word for a worker refusal stored as the
// call's outcome. create_failed means that the worker could not finish: its
// own log line names the step (mediaworker.Worker.CreateKeyed).
func workerRefusalReason(disposition string) string {
	if disposition == "failed" {
		return "create_failed"
	}
	return disposition
}

// createEndReason is the reason word when control ends a call that the worker
// created: err is what stopped it, nil for an answer that cannot be published.
func createEndReason(err error) string {
	switch {
	case err == nil:
		return "answer_size"
	case errors.Is(err, mediaworker.ErrRelayUnsupported):
		return "relay_unsupported"
	case errors.Is(err, mediaworker.ErrCreateFailed):
		return "call_ended"
	}
	return "relay_confirmation"
}

// storedEndReason is the reason word when an earlier request, or an earlier
// control process, decided to end the call: only the public failure is stored.
// A new stored field would stop v0.5.0 from finishing the create after a
// rollback, because it writes the record back without fields it does not know.
func storedEndReason(intent createIntent) string {
	if intent.Public.Failure == "relay_unsupported" {
		return "relay_unsupported"
	}
	return "ended_by_control"
}

// countLossLocked records one definitive call loss by its terminal cause.
func (p *Plane) countLossLocked(cause string) {
	p.lostCount++
	p.lossesByCause[cause]++
	p.config.Failures.Report(failurereport.CallLost(cause))
}

func (p *Plane) metricSamples() []metrics.Sample {
	p.mu.Lock()
	calls := 0
	for _, c := range p.calls {
		c.stateMu.Lock()
		if c.liveAtEpochLocked(c.lease.Epoch) {
			calls++
		}
		c.stateMu.Unlock()
	}
	losses := make([]metrics.Sample, 0, 3)
	for _, cause := range []string{"ownership_expired", "checkpoint_unsafe", "checkpoint_missing", "recovery_failed"} {
		sample := metrics.Counter("relais_control_losses_total", "Definitively lost calls by terminal cause.", p.lossesByCause[cause])
		sample.Labels = prometheus.Labels{"cause": cause}
		losses = append(losses, sample)
	}
	var reconnects uint64
	var downtime float64
	for _, w := range p.workers {
		if link := p.linkStatusLocked(w); link != nil {
			reconnects += link.Reconnects
			downtime += link.DownSeconds
		}
	}
	downMetric := metrics.Gauge("relais_control_worker_link_down_seconds", "Cumulative command link downtime across registered workers.", 0)
	downMetric.Value = downtime
	losses = append(losses, metrics.Counter("relais_control_worker_link_reconnects_total", "Accepted worker command link reconnects.", reconnects), downMetric)
	pool := p.poolLocked(time.Now())
	p.mu.Unlock()
	losses = append(losses, poolMetrics(pool)...)
	for outcome, n := range map[string]uint64{"answered": p.metrics.setupAnswered.Load(), "failed": p.metrics.setupFailed.Load()} {
		sample := metrics.Counter("relais_control_call_setups_total", "Public call setups by final result, counted once per call: answered, or failed (refused, or ended before an answer). Pending results are counted once known; an answer that no caller got is not counted.", n)
		sample.Labels = prometheus.Labels{"outcome": outcome}
		losses = append(losses, sample)
	}
	start := metrics.Gauge("relais_control_start_time_seconds", "Unix time this control process started; a new value means its counters restarted from zero.", 0)
	start.Value = float64(p.metrics.started.UnixNano()) / 1e9
	losses = append(losses, start)
	// Absent until control's first lease reply, and without a lease store:
	// an alert must read absence as unknown, never as healthy.
	if p.restart != nil {
		if state := p.restart.storeLease.Load(); state != 0 {
			healthy := 0
			if state == storeLeaseAcknowledged {
				healthy = 1
			}
			losses = append(losses, metrics.Gauge("relais_control_store_lease_healthy", "Whether the store acknowledges control's lease requests: 0 from the first failed request of an outage (control_store_unavailable) until the store acknowledges again.", healthy))
		}
	}
	return append(losses, []metrics.Sample{
		metrics.Gauge("relais_control_active_calls", "Calls currently tracked by the control plane.", calls),
		metrics.Counter("relais_control_calls_total", "Successfully created calls.", p.metrics.calls.Load()),
		metrics.Counter("relais_control_call_errors_total", "Failed call creation requests.", p.metrics.callErrors.Load()),
		metrics.Counter("relais_control_moves_total", "Successfully completed planned moves, including drains and retained retries.", p.metrics.moves.Load()),
		metrics.Counter("relais_control_uncertain_move_resumes_total", "Planned move target-resume attempts observed with uncertain outcomes; not a count of injected faults or confirmed commits.", p.metrics.uncertainMoveResumes.Load()),
		metrics.Counter("relais_control_move_errors_total", "Failed planned coordination attempts after target selection, including drain moves.", p.metrics.moveErrors.Load()),
		metrics.Counter("relais_control_takeovers_total", "Successfully completed crash takeovers.", p.metrics.takeovers.Load()),
		metrics.Counter("relais_control_takeover_errors_total", "Terminal failed crash takeovers; transient retries are excluded.", p.metrics.takeoverErrors.Load()),
		metrics.Counter("relais_control_drains_total", "Successfully completed worker drain requests.", p.metrics.drains.Load()),
		metrics.Counter("relais_control_drain_errors_total", "Failed or partially failed worker drain requests.", p.metrics.drainErrors.Load()),
		metrics.Counter("relais_control_detection_events_total", "Worker transitions from live to declared dead; recovery retries are excluded.", p.metrics.detections.Load()),
	}...)
}

func poolMetrics(pool PoolSample) []metrics.Sample {
	valid, stale := 0, 0
	if pool.Demand != nil {
		valid = 1
	}
	if pool.Stale {
		stale = 1
	}
	samples := []metrics.Sample{
		metrics.Gauge("relais_control_pool_sample_valid", "Whether a pool observation exists; missing demand is never zero.", valid),
		metrics.Gauge("relais_control_pool_sample_stale", "Whether the pool observation is missing, failed to refresh or too old.", stale),
	}
	samples = append(samples, metrics.Gauge("relais_control_worker_call_cap", "Configured per-worker call budget; zero means unlimited.", pool.Cap))
	for _, reason := range []string{"no_target", "at_capacity"} {
		sample := metrics.Counter("relais_control_refusals_total", "Definite call admission refusals by reason.", pool.Refusals[reason])
		sample.Labels = prometheus.Labels{"reason": reason}
		samples = append(samples, sample)
	}
	// Until an observation exists these values are unavailable, not zero.
	if pool.SampledAt.IsZero() {
		return samples
	}
	if pool.Demand != nil {
		samples = append(samples, metrics.Gauge("relais_control_pool_demand", "Observed calls plus incoming reservations.", *pool.Demand))
	}
	samples = append(samples,
		metrics.Gauge("relais_control_pool_reservations", "Observed incoming placement reservations.", pool.Reservations),
		metrics.Gauge("relais_control_pool_over_cap_calls", "Observed live calls exceeding per-worker budgets after recovery.", pool.OverCapCalls),
		metrics.Gauge("relais_control_pool_never_answered_workers", "Configured workers whose address is still unknown, making aggregate demand unavailable.", pool.NeverAnswered),
	)
	timestamp := metrics.Gauge("relais_control_pool_sample_timestamp_seconds", "Unix timestamp of the pool observation.", 0)
	timestamp.Value = float64(pool.SampledAt.UnixNano()) / 1e9
	samples = append(samples, timestamp)
	age := metrics.Gauge("relais_control_pool_sample_age_seconds", "Seconds since the pool observation.", 0)
	age.Value = pool.AgeSeconds
	samples = append(samples, age)
	for state, n := range map[string]int{"ready": pool.Ready, "draining": pool.Draining, "unreachable": pool.Unreachable, "pending": pool.Pending} {
		sample := metrics.Gauge("relais_control_pool_workers", "Observed workers by placement state.", n)
		sample.Labels = prometheus.Labels{"state": state}
		samples = append(samples, sample)
	}
	return samples
}
