package callharness

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
	"github.com/relaishq/relais/internal/workerprobe"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/mediaworker"
)

// Kill simulates process death without a flush, export, release or close_notify.
// Recovery is driven solely by missed heartbeats, never by this action.
func (h *Harness) Kill(worker int) error {
	if h.workers.relay == nil || worker < 0 || worker >= len(h.workers.list) {
		return errors.New("callharness: kill needs a relayed worker index")
	}
	h.callsMu.Lock()
	name := strconv.Itoa(worker)
	h.failures[name] = append(h.failures[name], time.Now())
	h.callsMu.Unlock()
	return workerprobe.Kill(h.workers.list[worker].LocalAddr())
}

// RestartWorker creates an empty replacement on a new private socket after
// all the previous registration's leases have been handled.
func (h *Harness) RestartWorker(worker int) error {
	t := h.workers.relay
	if t == nil || worker < 0 || worker >= len(h.workers.list) {
		return errors.New("callharness: no relayed worker")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	old := h.workers.list[worker]
	cfg := mediaworker.Config{Name: strconv.Itoa(worker), CheckpointEnvelope: t.checkpointEnvelope, LoggerFactory: t.loggerFactory, SnapshotInterval: t.snapshotInterval, SnapshotLimits: harnessSnapshotLimits(t.snapshotInterval), SplitCheckpoints: t.splitCheckpoints,
		Agent: t.agentConfig(strconv.Itoa(worker)), PacketTrace: t.packetTrace,
		FrameCache: t.frames, DisableFrameCache: t.disableFrameCache, DisableResumePLI: t.disableResumePLI,
		Relay: &mediaworker.RelayConfig{Addr: t.relay.WorkerAddr(), PublicAddr: t.relay.PublicAddr(), Owners: t.owners, LeaseRenewInterval: t.renewInterval}}
	fresh, err := t.newWorker(cfg)
	if err != nil {
		return err
	}
	for slices.ContainsFunc(h.workers.list, func(w *mediaworker.Worker) bool { return w.LocalAddr() == fresh.LocalAddr() }) {
		// Dead registrations outlive their sockets. Hold each rejected socket
		// until return so the allocator cannot keep choosing the same port.
		defer func(rejected *mediaworker.Worker) { _ = rejected.Close() }(fresh)
		fresh, err = t.newWorker(cfg)
		if err != nil {
			return err
		}
	}
	if err := t.relay.RegisterOwner(fresh.OwnerID(), fresh.LocalAddr()); err != nil {
		return errors.Join(err, fresh.Close())
	}
	if err := t.plane.Replace(strconv.Itoa(worker), fresh.LocalAddr(), fresh); err != nil {
		return errors.Join(err, t.relay.RemoveOwner(context.Background(), fresh.OwnerID(), fresh.LocalAddr()), fresh.Close())
	}
	h.workers.list[worker] = fresh
	return t.relay.RemoveOwner(context.Background(), old.OwnerID(), old.LocalAddr())
}

func (c *Call) collectTakeovers(ctx context.Context) error {
	return c.collectStatusTakeovers(ctx, c.harness.Status)
}

func (c *Call) collectFinalTakeovers(ctx context.Context) error {
	read := c.harness.Status
	if c.harness.external != nil && c.harness.external.FinalStatus != nil {
		read = c.harness.external.FinalStatus
	}
	return c.collectStatusTakeovers(ctx, read)
}

func (c *Call) collectStatusTakeovers(ctx context.Context, read func(context.Context) (controlplane.Status, error)) error {
	// Distributed receipts carry identity and actual kill time; a sanitized
	// status event alone cannot identify the operator action.
	if c.harness.external != nil && c.harness.external.Distributed != nil {
		return nil
	}
	if c.harness.workers.relay == nil && c.harness.external == nil {
		return nil
	}
	status, err := read(ctx)
	if err != nil {
		return err
	}
	for _, res := range status.Takeovers {
		// Deferred planned moves already have an operator caller record.
		// The status history also retains those outcomes; they are not new
		// automatic crash events and must not duplicate the probe inventory.
		if res.Kind != "takeover" || res.ID != c.SessionID() {
			continue
		}
		from, _ := strconv.Atoi(res.From)
		to, _ := strconv.Atoi(res.To)
		start := res.LastHeartbeat
		if start.IsZero() {
			start = res.Start
		}
		c.harness.callsMu.Lock()
		actions := append([]time.Time{}, c.harness.failures[res.From]...)
		c.harness.callsMu.Unlock()
		for _, action := range actions {
			if !action.After(res.DetectedAt) {
				start = action
			}
		}
		var moveErr error
		if res.Error != "" {
			moveErr = errors.New(res.Error)
		}
		detection := time.Duration(0)
		if !res.DetectedAt.IsZero() {
			detection = res.DetectedAt.Sub(start)
		}
		status := &statusEvent{id: res.ID, from: res.From, detectedAt: res.DetectedAt, end: res.End}
		c.rec.move(moveRecord{status: status, kind: "takeover", lost: res.Lost, lossCause: res.LossCause, detection: detection, from: from, to: to, start: start, end: res.End, result: res.Result, err: moveErr})
	}
	return nil
}

// statusEvent identifies one control /status takeover across repeated reads.
// The caller's start for it is derived from kill times that may be recorded
// between reads (#780), so the start is not part of the identity.
type statusEvent struct {
	id, from        string
	detectedAt, end time.Time
}

func (e *statusEvent) same(o *statusEvent) bool {
	return e != nil && o != nil && e.id == o.id && e.from == o.from && e.detectedAt.Equal(o.detectedAt) && e.end.Equal(o.end)
}

// KillBeforeSnapshot gates the next periodic copy and kills without flushing,
// so a stale-snapshot kill is deterministic rather than chosen by chance.
func (h *Harness) KillBeforeSnapshot(ctx context.Context, worker int, id string) error {
	if worker < 0 || worker >= len(h.workers.list) {
		return errors.New("callharness: no worker")
	}
	addr := h.workers.list[worker].LocalAddr()
	ready := make(chan struct{})
	var once sync.Once
	err := workerprobe.SetBeforeSnapshot(addr, func(lifetime context.Context, sessionID string) {
		if sessionID != id {
			return
		}
		once.Do(func() { close(ready) })
		select {
		case <-lifetime.Done():
		case <-ctx.Done():
		}
	})
	if err != nil {
		return err
	}
	defer func() { _ = workerprobe.SetBeforeSnapshot(addr, nil) }()
	select {
	case <-ready:
		return h.Kill(worker)
	case <-ctx.Done():
		return ctx.Err()
	}
}

// KillMidKeyframe stops after n packets were echoed, before the marker packet.
// The cancellable gate prevents the worker from finishing the frame first.
func (h *Harness) KillMidKeyframe(ctx context.Context, worker int, id string, n int) error {
	if worker < 0 || worker >= len(h.workers.list) || n < 1 {
		return errors.New("callharness: invalid keyframe kill")
	}
	addr := h.workers.list[worker].LocalAddr()
	ready := make(chan struct{})
	var once sync.Once
	var timestamp uint32
	count := 0
	keyframe := false
	err := workerprobe.SetAfterEcho(addr, func(lifetime context.Context, sessionID string, raw []byte) {
		if sessionID != id {
			return
		}
		var packet rtp.Packet
		if packet.Unmarshal(raw) != nil || packet.PayloadType != vp8PayloadType {
			return
		}
		var desc codecs.VP8Packet
		payload, err := desc.Unmarshal(packet.Payload)
		if err != nil {
			return
		}
		if desc.S == 1 && desc.PID == 0 {
			timestamp, count, keyframe = packet.Timestamp, 0, isVP8Keyframe(payload)
		}
		if keyframe && timestamp == packet.Timestamp {
			count++
		}
		if keyframe && count == n && !packet.Marker {
			once.Do(func() { close(ready) })
			select {
			case <-lifetime.Done():
			case <-ctx.Done():
			}
		}
	})
	if err != nil {
		return err
	}
	defer func() { _ = workerprobe.SetAfterEcho(addr, nil) }()
	select {
	case <-ready:
		return h.Kill(worker)
	case <-ctx.Done():
		return ctx.Err()
	}
}

// WaitForSnapshot observes the initial store write before a harness starts
// media. It does not flush or inspect state; this is only a test timing seam.
func (h *Harness) WaitForSnapshot(ctx context.Context, worker int, id string) error {
	if h.workers.relay == nil || worker < 0 || worker >= len(h.workers.list) {
		return fmt.Errorf("callharness: no relayed worker %d", worker)
	}
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	addr := h.workers.list[worker].LocalAddr()
	for {
		if workerprobe.SnapshotReady(addr, id) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// ReplayStats snapshots a worker's replay diagnostics. A fresh harness per
// recovery trial makes these counters specific to that trial.
func (h *Harness) ReplayStats(worker int) (mediaworker.ReplayStats, error) {
	if worker < 0 || worker >= len(h.workers.list) {
		return mediaworker.ReplayStats{}, errors.New("callharness: no worker")
	}
	return h.workers.list[worker].ReplayStats(), nil
}
