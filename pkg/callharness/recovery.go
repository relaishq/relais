package callharness

import (
	"encoding/binary"
	"time"
)

// VideoRecovery attributes a decoded frame using the VP8 PictureID and exact
// encoded payload observed at the caller, never worker-internal replay flags.
// Source identities include the send epoch; recent payload matching expires.
type VideoRecovery struct {
	// SourceVideoSkippedSequenceNumbers measures the old-live to new-live
	// sequence gap excluding inserted replay packets. The first replay index
	// uses a stale snapshot, so its observed jump can be smaller than the
	// margin; the resumed source stream must still carry the full margin.
	SourceVideoSkippedSequenceNumbers int
	ReplayPackets                     int

	// CachedPictureIDs includes even incomplete replayed frames, identified
	// from received RTP payload descriptors after media resumed. This proves
	// an interrupted keyframe's packets were never replayed.
	CachedPictureIDs []uint16
	MediaResumedAt   time.Duration
	// Both common-start metrics begin at the kill, for every mode. Cached
	// output can precede control-plane completion, so completion is unsuitable.
	FirstDecodedAfterKill time.Duration
	// FirstDecodedRepeated says the first returned decodable picture reuses
	// a prior decode. Its cache provenance is known, but no new decode ran.
	FirstDecodedRepeated bool
	// FirstDecodedLiveAfterKill measures a decoded frame sent at/after
	// MediaResumedAt, and is zero when no such live frame decoded.
	FirstDecodedLiveAfterKill time.Duration
	LivePath                  string
	// FirstDecodedPLIAfterKill measures the first newly decoded response to a
	// keyframe request received by the caller at/after the kill. It is zero
	// without that evidence, even when a natural keyframe restores video first.
	FirstDecodedPLIAfterKill     time.Duration
	KeyframeInterval             time.Duration
	FirstDecodedAfterMediaResume time.Duration
	FrameInterval                time.Duration
	WithinFrameInterval          bool
	Path                         string // "Cache", "Keyframe", "Live", or empty if no decoded frame
	PictureID                    uint16
	FrameSentAt                  time.Duration
}

type sentVideoFrame struct {
	identity    uint64
	at          time.Duration
	data        string
	pli         bool
	requestedAt time.Duration
	duration    time.Duration
	written     bool
	returnedAt  time.Duration
}

func (r *recorder) sendingVideo(frame []byte, request *keyframeResponseRequest, interval time.Duration) []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	// Identities count attempted frames: Pion's payloader advances the
	// PictureID for every frame it packetizes, written or not, so a frame
	// whose write failed still consumes its identity.
	identity := r.videoAttempts
	r.videoAttempts++
	frame = identifyVP8(frame, identity)
	data := string(frame)
	r.sentFrames[kindVideo][data] = struct{}{}
	if identity == 0 {
		r.firstVideoSentAt = r.since(time.Now())
	}
	id := uint16(identity & 0x7fff)
	r.sentVideoFrames[id] = sentVideoFrame{identity: identity, at: r.since(time.Now()), data: data, pli: request != nil, duration: interval}
	r.videoSends = append(r.videoSends, evidenceRef{at: r.sentVideoFrames[id].at, video: id, generation: identity})
	if request != nil {
		source := r.sentVideoFrames[id]
		source.requestedAt = request.at
		r.sentVideoFrames[id] = source
	}
	r.frameInterval = interval
	return frame
}

// videoRecovery runs under r.mu. A forward sequence jump identifies resumed
// media even when in-flight old-worker packets arrive just after the kill.
// Search from the kill, not the control plane's completion: the first cached
// keyframe can arrive before ResumeSession has returned to the detector.
func (r *recorder) videoRecovery(start, limit time.Duration) VideoRecovery {
	result := VideoRecovery{FrameInterval: r.frameInterval, KeyframeInterval: r.keyframeInterval}
	for _, track := range r.tracks {
		for i := 1; i < len(track.arrivals); i++ {
			at := track.arrivals[i]
			if at <= start || at >= limit {
				continue
			}
			// The snapshot may lag up to 5500 old-worker indexes. Replay
			// starts at the snapshot plus the default 8192 safety margin.
			if int16(track.headers[i].seq-track.headers[i-1].seq) < 8192-5500 {
				continue
			}
			if result.MediaResumedAt == 0 || at < result.MediaResumedAt {
				result.MediaResumedAt = at
			}
			break
		}
	}
	if result.MediaResumedAt == 0 {
		result.MediaResumedAt = r.contentResume(start, limit)
	}
	if result.MediaResumedAt == 0 {
		return result
	}
	for _, track := range r.tracks {
		if track.video == nil {
			continue
		}
		// The old worker's last packet may arrive after the kill instant, as
		// when it released a held first frame in one burst (#738). Before a
		// sequence-jump resume nothing else arrives. On the contentResume
		// fallback a new-owner packet can precede MediaResumedAt; that only
		// shrinks the measured gap, so it can give a false FAIL, never a PASS.
		before := -1
		for i, at := range track.arrivals {
			if at < result.MediaResumedAt {
				before = i
			} else {
				break
			}
		}
		seen := map[uint16]bool{}
		haveLive := false
		for i, mark := range track.headers {
			at := track.arrivals[i]
			source := r.sentVideoFrames[mark.pictureID]
			if at < result.MediaResumedAt || at >= limit || !mark.havePictureID || source.at == 0 {
				continue
			}
			if !haveLive {
				if source.at < start {
					result.ReplayPackets++
				} else {
					if before >= 0 {
						result.SourceVideoSkippedSequenceNumbers = int(int16(mark.seq-track.headers[before].seq)) - 1 - result.ReplayPackets
					}
					haveLive = true
				}
			}
		}
		for i, mark := range track.headers {
			at := track.arrivals[i]
			source := r.sentVideoFrames[mark.pictureID]
			if at < result.MediaResumedAt || at >= limit || !mark.havePictureID || source.at == 0 || source.at >= start || seen[mark.pictureID] {
				continue
			}
			result.CachedPictureIDs = append(result.CachedPictureIDs, mark.pictureID)
			seen[mark.pictureID] = true
		}
	}
	for _, track := range r.tracks {
		if track.video == nil {
			continue
		}
		for _, f := range track.video.frames {
			if !f.decodable || f.at < result.MediaResumedAt || f.at >= limit {
				continue
			}
			if !f.repeated && f.source.pli && f.source.requestedAt >= start && f.source.at >= f.source.requestedAt && result.FirstDecodedPLIAfterKill == 0 {
				result.FirstDecodedPLIAfterKill = f.at - start
			}
			if !f.repeated && f.source.at >= result.MediaResumedAt && result.FirstDecodedLiveAfterKill == 0 {
				result.FirstDecodedLiveAfterKill = f.at - start
				result.LivePath = "Live"
				if f.source.pli {
					result.LivePath = "Keyframe"
				}
			}
			if result.Path != "" {
				continue
			}
			result.FirstDecodedAfterKill = f.at - start
			result.FirstDecodedRepeated = f.repeated
			result.FirstDecodedAfterMediaResume = f.at - result.MediaResumedAt
			result.PictureID, result.FrameSentAt = f.pictureID, f.source.at
			switch {
			case f.source.at > 0 && f.source.at < start:
				result.Path = "Cache"
			case f.source.pli && f.source.at >= start:
				result.Path = "Keyframe"
			default:
				result.Path = "Live"
			}
			result.WithinFrameInterval = result.FirstDecodedAfterMediaResume <= result.FrameInterval
		}
	}
	return result
}

func (f sentVideoFrame) unit() contentUnit {
	return contentUnit{at: f.at, duration: f.duration, written: f.written, returnedAt: f.returnedAt}
}

// contentResume authenticates the first complete returning unit after an
// observed outage gap. This fallback does not require a relay sequence margin.
// Normal pacing (three frame intervals, at least 50ms) is not an outage.
func (r *recorder) contentResume(start, limit time.Duration) time.Duration {
	var units []contentUnit
	for _, u := range r.sentAudioUnits {
		units = append(units, u)
	}
	for _, f := range r.sentVideoFrames {
		units = append(units, f.unit())
	}
	units = append(units, r.repeatedAudioReturns...)
	units = append(units, r.repeatedVideoReturns...)
	var resumed time.Duration
	for _, track := range r.tracks {
		interval := opusFrameDuration
		if track.video != nil {
			interval = r.frameInterval
			if interval == 0 {
				interval = time.Second / 30
			}
		}
		for i := 1; i < len(track.arrivals); i++ {
			at := track.arrivals[i]
			if at <= start || at >= limit || at-track.arrivals[i-1] <= max(50*time.Millisecond, 3*interval) {
				continue
			}
			for _, unit := range units {
				if !unit.written || unit.returnedAt < unit.at || unit.returnedAt < at || unit.returnedAt >= limit {
					continue
				}
				if resumed == 0 || unit.returnedAt < resumed {
					resumed = unit.returnedAt
				}
			}
		}
	}
	return resumed
}

// The fixture decodes identically with this trailer (Go/ffmpeg tested). It
// makes looped fixture payloads unique across PictureID epochs, so a delayed
// previous-epoch echo cannot authenticate as a new send with the same ID.
func identifyVP8(frame []byte, identity uint64) []byte {
	marked := make([]byte, len(frame)+16)
	copy(marked, frame)
	copy(marked[len(frame):], "RelaisV1")
	binary.BigEndian.PutUint64(marked[len(frame)+8:], identity)
	return marked
}

// A delayed previous epoch can reuse PictureID without claiming the current
// full identity. It has no retained source, so remains unknown; wrong bytes
// claiming the current identity still constitute a conflict.
func previousVP8Epoch(frame []byte, source sentVideoFrame, pictureID uint16) bool {
	if len(frame) < 16 || len(source.data) < 16 || string(frame[len(frame)-16:len(frame)-8]) != "RelaisV1" || source.data[len(source.data)-16:len(source.data)-8] != "RelaisV1" {
		return false
	}
	identity := binary.BigEndian.Uint64(frame[len(frame)-8:])
	return identity&0x7fff == uint64(pictureID) && identity>>15 < source.identity>>15
}
