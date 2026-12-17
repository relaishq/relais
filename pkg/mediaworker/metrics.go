package mediaworker

import (
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/relaishq/relais/pkg/metrics"
)

// Lifetime observations survive local session removal and are never restored
// from snapshots. This prevents counting a moved session's packets twice.
type workerMetrics struct {
	admissionCalls, admissionWallNS, admissionCPUNS, admissionCPUUnknown atomic.Uint64
	forcedWallNS, forcedMaxNS                                            atomic.Uint64
	agentEvents                                                          atomic.Uint64
	saveCalls, saveWallNS, saveCPUNS, saveCPUUnknown                     atomic.Uint64
	forcedAttempts, forcedSuccesses, forcedFailures, snapshotDebitBytes  atomic.Uint64
	snapshotBudgetSkips, snapshotIntervalSkips                           atomic.Uint64
	exportHTTPPeakBytes                                                  atomic.Uint64
	packetsIn, packetsOut, decryptFailures                               atomic.Uint64
	replayRejections                                                     atomic.Uint64
	dtlsSequenceDrops                                                    atomic.Uint64
	earlyPacketDrops                                                     atomic.Uint64
	heldSendDrops                                                        atomic.Uint64
	bytesIn, bytesOut                                                    atomic.Uint64
	handovers, takeovers                                                 atomic.Uint64
	handoverErrors, takeoverErrors                                       atomic.Uint64

	readBurstDrain burstHistogram
}

// readBurstGap is the longest wait for the next packet that still counts as
// one read burst. A queued packet is read in a few microseconds; a longer
// wait is taken as idle, though a scheduling or syscall stall that long also
// splits a burst. The waits it allows are part of the burst, so a burst is a
// busy period, not a backlog.
const readBurstGap = 100 * time.Microsecond

// readBurstBuckets are the histogram's upper bounds. A lone packet takes
// about 10 µs; issue #139 saw bursts near 80 ms.
var readBurstBuckets = [...]time.Duration{
	50 * time.Microsecond, 100 * time.Microsecond, 250 * time.Microsecond, 500 * time.Microsecond,
	time.Millisecond, 2500 * time.Microsecond, 5 * time.Millisecond, 10 * time.Millisecond,
	25 * time.Millisecond, 50 * time.Millisecond, 100 * time.Millisecond, 250 * time.Millisecond,
}

var readBurstDesc = prometheus.NewDesc("relais_worker_read_burst_drain_seconds",
	"Approximate busy periods of the UDP read loop (a heuristic): from reading a burst's first packet to finishing its last, while no wait for the next packet exceeds 100 microseconds. Includes the short waits; not packet queueing delay. Recorded when the next packet arrives or the loop stops.",
	nil, nil)

// burstHistogram is relais_worker_read_burst_drain_seconds. Like the
// counters above it is a lifetime observation, and its zero value is ready.
type burstHistogram struct {
	counts [len(readBurstBuckets) + 1]atomic.Uint64 // per bucket, not cumulative; the last is +Inf
	sumNS  atomic.Uint64
}

func (h *burstHistogram) observe(d time.Duration) {
	i := 0
	for i < len(readBurstBuckets) && d > readBurstBuckets[i] {
		i++
	}
	h.counts[i].Add(1)
	h.sumNS.Add(uint64(d))
}

func (h *burstHistogram) Describe(ch chan<- *prometheus.Desc) { ch <- readBurstDesc }

// Collect may see an observation in a bucket before its sum, never a count
// that disagrees with the buckets.
func (h *burstHistogram) Collect(ch chan<- prometheus.Metric) {
	buckets := make(map[float64]uint64, len(readBurstBuckets))
	var count uint64
	for i, bound := range readBurstBuckets {
		count += h.counts[i].Load()
		buckets[bound.Seconds()] = count
	}
	count += h.counts[len(readBurstBuckets)].Load()
	ch <- prometheus.MustNewConstHistogram(readBurstDesc, count, time.Duration(h.sumNS.Load()).Seconds(), buckets)
}

// readBursts finds the read loop's busy periods (issue #139). It costs two
// clock reads per packet and one histogram observation per burst: no
// allocation and no lock. The worker's single read loop owns it.
type readBursts struct {
	drain       *burstHistogram
	start, done time.Time
}

// read notes that the loop read a packet at now. A wait over readBurstGap
// since the previous packet was finished ends the burst that packet closed.
func (b *readBursts) read(now time.Time) {
	if now.Sub(b.done) <= readBurstGap {
		return
	}
	if !b.start.IsZero() {
		b.drain.observe(b.done.Sub(b.start))
	}
	b.start = now
}

// processed notes that the loop finished the packet at now.
func (b *readBursts) processed(now time.Time) {
	b.done = now
}

// end records the open burst when the loop stops.
func (b *readBursts) end() {
	if !b.start.IsZero() {
		b.drain.observe(b.done.Sub(b.start))
	}
}

func (w *Worker) metricSamples() []metrics.Sample {
	a := w.AgentStats()
	return append([]metrics.Sample{
		metrics.Counter("relais_worker_agent_admission_calls_total", "State size/admission validations, including refused candidates.", w.metrics.admissionCalls.Load()),
		metrics.Counter("relais_worker_agent_admission_wall_nanoseconds_total", "Wall time in state admission, separate from application Save.", w.metrics.admissionWallNS.Load()),
		metrics.Counter("relais_worker_agent_admission_cpu_nanoseconds_total", "Linux thread CPU in state admission, separate from application Save.", w.metrics.admissionCPUNS.Load()),
		metrics.Counter("relais_worker_agent_admission_cpu_unavailable_total", "Admission validations without thread CPU evidence.", w.metrics.admissionCPUUnknown.Load()),
		metrics.Counter("relais_worker_agent_forced_checkpoint_wall_nanoseconds_total", "Forced intent checkpoint wall time from serialization lock wait through acknowledgement/failure.", w.metrics.forcedWallNS.Load()),
		metrics.Gauge("relais_worker_agent_forced_checkpoint_max_nanoseconds", "Largest forced intent checkpoint wall duration in this worker lifetime.", int(w.metrics.forcedMaxNS.Load())),
		metrics.Counter("relais_worker_agent_checkpoint_skips_total", "Checkpoint skips, including byte budget deferrals and SaveInterval coalescing; excludes store failures.", w.metrics.snapshotBudgetSkips.Load()+w.metrics.snapshotIntervalSkips.Load()),
		metrics.Counter("relais_worker_agent_checkpoint_budget_skips_total", "Checkpoint skips due to byte budget or held history; excludes interval coalescing and store failures.", w.metrics.snapshotBudgetSkips.Load()),
		metrics.Counter("relais_worker_agent_checkpoint_interval_skips_total", "Checkpoint skips due to SaveInterval coalescing; excludes budget deferrals and store failures.", w.metrics.snapshotIntervalSkips.Load()),
		metrics.Counter("relais_worker_agent_events_total", "V2 Handle invocations including refused callbacks.", w.metrics.agentEvents.Load()),
		metrics.Counter("relais_worker_agent_save_calls_total", "V2 Save invocations, including initial and rejected saves.", w.metrics.saveCalls.Load()),
		metrics.Counter("relais_worker_agent_save_wall_nanoseconds_total", "Wall time inside V2 Save, excluding host serialization.", w.metrics.saveWallNS.Load()),
		metrics.Counter("relais_worker_agent_save_cpu_nanoseconds_total", "Linux thread CPU inside V2 Save, excluding other goroutines and host serialization.", w.metrics.saveCPUNS.Load()),
		metrics.Counter("relais_worker_agent_save_cpu_unavailable_total", "V2 saves without thread CPU evidence; zero CPU is not a measurement on unsupported systems.", w.metrics.saveCPUUnknown.Load()),
		metrics.Counter("relais_worker_agent_forced_checkpoint_attempts_total", "Forced V2 intent checkpoint attempts including failed clock calls.", w.metrics.forcedAttempts.Load()),
		metrics.Counter("relais_worker_agent_forced_checkpoint_successes_total", "Acknowledged forced V2 intent checkpoints.", w.metrics.forcedSuccesses.Load()),
		metrics.Counter("relais_worker_agent_forced_checkpoint_failures_total", "Failed forced V2 intent checkpoints.", w.metrics.forcedFailures.Load()),
		metrics.Counter("relais_worker_agent_snapshot_debit_bytes_total", "Successful V2 snapshot bytes debited; failed writes debit zero.", w.metrics.snapshotDebitBytes.Load()),
		metrics.Gauge("relais_worker_export_http_peak_bytes", "Largest actual encoded export HTTP response body in this worker lifetime.", int(w.metrics.exportHTTPPeakBytes.Load())),
		metrics.Counter("relais_worker_udp_bytes_in_total", "UDP payload bytes received, excluding relay headers.", w.metrics.bytesIn.Load()),
		metrics.Counter("relais_worker_udp_bytes_out_total", "UDP payload bytes sent, excluding relay headers.", w.metrics.bytesOut.Load()),
		metrics.Counter("relais_worker_agent_input_drops_total", "Agent audio inputs dropped by bounds or deadlines.", a.InputDrops),
		metrics.Counter("relais_worker_agent_callback_deadlines_total", "Agent callbacks exceeding their deadline.", a.CallbackDeadlines),
		metrics.Counter("relais_worker_agent_oversized_states_total", "Agent states exceeding their size limit.", a.OversizedStates),
		metrics.Counter("relais_worker_agent_save_failures_total", "Agent serialization failures, excluding checkpoint store failures.", a.SaveFailures),
		metrics.Counter("relais_worker_agent_unknown_versions_total", "Agent states rejected for unknown versions.", a.UnknownVersions),
		metrics.Counter("relais_worker_agent_restore_failures_total", "Agent restore failures.", a.RestoreFailures),
		metrics.Counter("relais_worker_agent_callback_failures_total", "Other terminal agent callback failures.", a.CallbackFailures),
		metrics.Gauge("relais_worker_active_sessions", "Sessions currently registered on this worker.", w.SessionCount()),
		metrics.Counter("relais_worker_packets_in_total", "Caller datagrams read by this worker, excluding private relay barriers.", w.metrics.packetsIn.Load()),
		metrics.Counter("relais_worker_packets_out_total", "Caller datagrams successfully sent by this worker.", w.metrics.packetsOut.Load()),
		metrics.Counter("relais_worker_decryption_failures_total", "Caller SRTP and SRTCP authentication or decryption failures seen by this worker.", w.metrics.decryptFailures.Load()),
		metrics.Counter("relais_worker_replay_rejections_total", "Caller SRTP and SRTCP packets rejected by the replay window as duplicate or too old.", w.metrics.replayRejections.Load()),
		metrics.Counter("relais_worker_dtls_sequence_guard_drops_total", "Outgoing DTLS datagrams dropped by the checkpoint sequence guard.", w.metrics.dtlsSequenceDrops.Load()),
		metrics.Counter("relais_worker_early_packet_drops_total", "Oldest caller SRTP and SRTCP packets dropped when the pre-key queue is full.", w.metrics.earlyPacketDrops.Load()),
		metrics.Counter("relais_worker_held_send_drops_total", "First outbound packets dropped when the queue waiting for a track-opened checkpoint is full.", w.metrics.heldSendDrops.Load()),
		metrics.Counter("relais_worker_handovers_resumed_total", "New session adoptions with zero crash sequence margin, including zero-margin rollback.", w.metrics.handovers.Load()),
		metrics.Counter("relais_worker_takeovers_resumed_total", "New session adoptions with a crash sequence margin.", w.metrics.takeovers.Load()),
		metrics.Counter("relais_worker_handover_resume_errors_total", "Failed zero-margin resume requests; retries are separate attempts.", w.metrics.handoverErrors.Load()),
		metrics.Counter("relais_worker_takeover_resume_errors_total", "Failed crash-margin resume requests; retries are separate attempts.", w.metrics.takeoverErrors.Load()),
	}, w.videoMetricSamples()...)
}

// videoMetricSamples stay zero on a worker whose sessions have no video agent.
func (w *Worker) videoMetricSamples() []metrics.Sample {
	v := w.VideoStats()
	samples := []metrics.Sample{
		metrics.Counter("relais_worker_agent_video_frames_total", "Video frames finished by agent video taps: delivered plus skipped, once taps close.", v.Frames),
		metrics.Counter("relais_worker_agent_video_delivered_total", "Decoded pictures accepted by agents as VideoInput.", v.Delivered),
		metrics.Counter("relais_worker_agent_video_decodes_total", "VP8 frames decoded for agents.", v.Decodes),
		metrics.Counter("relais_worker_agent_video_decode_nanoseconds_total", "Wall time decoding VP8 frames for agents, inside decode slots.", uint64(v.DecodeTime)),
		metrics.Counter("relais_worker_agent_video_keyframe_requests_loss_total", "Agent-wait keyframe requests of start, adoption or loss waits.", v.KeyframeRequestsLoss),
		metrics.Counter("relais_worker_agent_video_keyframe_requests_overload_total", "Agent-wait keyframe requests of overload waits.", v.KeyframeRequestsOverload),
		metrics.Counter("relais_worker_agent_video_handle_deadlines_total", "VideoInput Handle calls past their 20 ms deadline; each frame is dropped as callback.", v.HandleDeadlines),
		metrics.Gauge("relais_worker_agent_video_mailbox_oldest_age_milliseconds", "Age of the oldest undelivered picture in a video mailbox.", int(w.videoMailboxMaxAge().Milliseconds())),
	}
	for _, reason := range videoSkipReasons {
		samples = append(samples, metrics.Counter("relais_worker_agent_video_skipped_"+reason+"_total", "Agent video frames not delivered: "+reason+".", v.Skipped[reason]))
	}
	return samples
}
