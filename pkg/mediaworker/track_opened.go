package mediaworker

import "time"

// The send gate (#738). A crash takeover reuses the SRTP master key, so it
// must not reuse an index a crashed owner may have sent after its last
// checkpoint. For an unsent track that used to mean a margin on every
// takeover, which ran out after a few takeovers of a listen-only call.
//
// Before a track's first RTP packet, the owner sets Opened and holds the
// track until a fenced checkpoint write that carries the mark is acknowledged.
// Checkpoint writes are serialized and the mark never clears, so every later
// stored snapshot carries it. A stale owner cannot write it after the lease
// moved. A takeover snapshot without the mark therefore proves that no tenure
// has sent on the track, and resumeTrack keeps InitialSeq with no margin.

// trackSendableLocked reports whether track may send an RTP packet now. On an
// unopened track it sets Opened and asks the checkpoint writer for a required
// write; the track stays held until opened acknowledges it. Without a session
// store there is no crash takeover, so the track opens at once.
// Callers hold mu.
func (s *session) trackSendableLocked(track *trackState) bool {
	if track.Packets > 0 {
		return true
	}
	opening := &s.openingAudio
	if track == &s.state.Video {
		opening = &s.openingVideo
	}
	if track.Opened && !*opening {
		return true
	}
	if s.worker.cfg.Relay == nil || s.worker.cfg.Relay.Owners == nil {
		track.Opened = true
		return true
	}
	track.Opened, *opening = true, true
	s.unit.checkpoint.request()
	if s.markGate != nil {
		s.markGate() // a blocked test gate must not hold the mark write
	}
	return false
}

// maxHeldSends bounds packets held per session while marks are written. The
// hold is normally one checkpoint write; a store outage drops the excess.
const maxHeldSends = 256

// heldDropWarnEvery limits held-queue overflow warnings per worker.
const heldDropWarnEvery = 10 * time.Second

// heldSend is one echo or legacy agent packet waiting for its track's mark.
type heldSend struct {
	track *trackState
	send  func()
}

// holdLocked queues a send until opened releases its track. Callers hold mu.
func (s *session) holdLocked(track *trackState, send func()) {
	if len(s.held) < maxHeldSends {
		s.held = append(s.held, heldSend{track, send})
		return
	}
	drops := s.worker.metrics.heldSendDrops.Add(1)
	now := time.Now().UnixNano()
	last := s.worker.heldDropWarnedAt.Load()
	if now-last >= int64(heldDropWarnEvery) && s.worker.heldDropWarnedAt.CompareAndSwap(last, now) {
		s.log.Warnf("session %s: %d packets wait for a track-opened checkpoint; dropping the excess (worker drops=%d)", s.id, maxHeldSends, drops)
	}
}

// opened releases held tracks after an acknowledged checkpoint write that was
// captured after their Opened mark was set, sending their held packets in
// arrival order before any later packet.
func (s *session) opened(audio, video bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fenced.Load() || s.ctx.Err() != nil {
		return
	}
	if audio {
		s.openingAudio = false
		if s.unit.agent != nil && s.unit.agent.v2 != nil {
			s.wakePacer()
		}
	}
	if video {
		s.openingVideo = false
	}
	kept := s.held[:0]
	for _, h := range s.held {
		if h.track == &s.state.Video && s.openingVideo || h.track == &s.state.Audio && s.openingAudio {
			kept = append(kept, h)
			continue
		}
		h.send()
	}
	clear(s.held[len(kept):])
	s.held = kept
}
