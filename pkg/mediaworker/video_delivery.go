package mediaworker

import (
	"errors"
	"fmt"
	"image"
	"slices"
	"strconv"
	"time"

	"github.com/relaishq/relais/internal/agenthost"
	"github.com/relaishq/relais/internal/workerprobe"
	agent "github.com/relaishq/relais/pkg/agent/v2"
	"github.com/relaishq/relais/pkg/vp8decode"
)

// errVideoDropped reports a VideoInput that the actor restored and dropped:
// a Handle deadline outside Save, or snapshot admission refused its state.
var errVideoDropped = errors.New("mediaworker: video input dropped")

// initVideoTap gives a session whose Go agent declares video input its tap
// and decoder. The bridge forwards encoded video instead (ADR 0019 slice 4).
// The tap starts waiting for a live keyframe; video inside the resume
// notice's duplicate windows never reaches the agent.
func (s *session) initVideoTap(reg agenthost.Registration, opts ResumeOptions) (*vp8decode.Decoder, error) {
	if reg.Video == nil || reg.Name == "bridge" {
		return nil, nil
	}
	if err := ValidateVideoInput(reg.Video); err != nil {
		return nil, fmt.Errorf("mediaworker: agent video input: %w", err)
	}
	cfg := s.worker.cfg.Agent.Video
	dec, err := vp8decode.New(cfg.MaxPixels)
	if err != nil {
		return nil, fmt.Errorf("mediaworker: agent video input: %w", err)
	}
	s.video = newVideoTap(&s.worker.video, reg.Video.Effective(cfg.MaxRate), slices.Clone(opts.DuplicateWindows))
	s.video.faults = workerprobe.VideoFaultsFor(s.worker.localAddr)
	return dec, nil
}

// videoDecodeLoop decodes every queued frame in order, one at a time, inside
// a worker-wide decode slot. A picture that the rate rule can deliver is
// copied into the mailbox; the others are counted and never copied.
func (s *session) videoDecodeLoop(dec *vp8decode.Decoder) {
	t := s.video
	needKey := true
	for {
		if s.ctx.Err() != nil {
			t.close(false)
			return
		}
		f, ok := t.next()
		if !ok {
			select {
			case <-s.ctx.Done():
			case <-t.signal:
			}
			continue
		}
		if needKey && !f.keyframe {
			t.skipWaiting()
			continue
		}
		select {
		case s.worker.videoSlots <- struct{}{}:
		case <-s.ctx.Done():
			t.close(true)
			return
		}
		if f.keyframe && dec.KeyframeFits(f.data) {
			// A keyframe that fits ends a too_large wait before decode, so a
			// decode failure of this keyframe asks for another one.
			t.keyframeFits()
		}
		start := time.Now()
		first := f.first || needKey
		var pic *vp8decode.Picture
		shown, err := dec.DecodeShown(f.data)
		if err == nil && shown && t.wants(time.Now(), first) {
			pic, err = dec.CopyPicture(t.buffer())
		}
		<-s.worker.videoSlots
		now := time.Now()
		s.worker.video.decodes.Add(1)
		s.worker.video.decodeNS.Add(uint64(now.Sub(start)))
		switch {
		case errors.Is(err, vp8decode.ErrDecodePanic):
			s.log.Warnf("session %s: agent video input ends: %v", s.id, err)
			t.decodeFailed(skipDecodePanic, now)
		case errors.Is(err, vp8decode.ErrTooLarge):
			s.log.Warnf("session %s: agent video input waits for a smaller keyframe: %v", s.id, err)
			needKey = true
			t.decodeFailed(skipTooLarge, now)
		case err != nil:
			needKey = true
			t.decodeFailed(skipDecodeError, now)
		default:
			needKey = false
			t.decoded(now, f)
			if pic == nil {
				// Not due under the rate rule, or a frame the stream does not
				// show; neither has a picture to deliver.
				t.skip(skipRate)
				continue
			}
			f.first = first
			t.offer(f, pic, now)
		}
	}
}

// deliverVideo dispatches the mailbox picture as a VideoInput when no audio
// input is waiting. The actor calls it; it is a no-op without a video tap.
func (s *session) deliverVideo() error {
	t, h := s.video, s.unit.agent
	if t == nil || h.v2.pendingInput != nil || len(h.queue) > 0 || !h.latest.V2.Started {
		return nil
	}
	p, skipped := t.take(time.Now())
	if p == nil {
		return nil
	}
	f := p.frame
	frame := &agent.VideoFrame{Track: agent.VideoTrack{Kind: "video", SSRC: f.ssrc}, Index: f.index, Timestamp: f.timestamp,
		Picture: ycbcr(p.pic), Keyframe: f.keyframe, FirstAfterWait: f.first, ArrivedAt: f.arrived, Skipped: cloneSkipped(skipped)}
	id := "video/" + strconv.FormatUint(uint64(f.ssrc), 10) + "/" + strconv.FormatUint(f.index, 10)
	_, err := (acceptedEvents{s}).submit(agent.Event{ID: agent.EventID(id), Kind: agent.VideoInput, Video: frame}, eventLive)
	if err != nil && s.ctx.Err() != nil {
		t.settle(false, nil, skipFence) // the session stopped mid-dispatch
		return nil
	}
	t.settle(err == nil, skipped, skipCallback)
	if err == nil || errors.Is(err, errVideoDropped) || errors.Is(err, errTaskAdmissionBackpressure) {
		return nil
	}
	return err
}

func cloneSkipped(m map[string]uint64) map[string]uint64 {
	out := make(map[string]uint64, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// ycbcr wraps an owned I420 copy as a 4:2:0 picture without copying again.
func ycbcr(p *vp8decode.Picture) *image.YCbCr {
	w, h := p.Width, p.Height
	cw, ch := (w+1)/2, (h+1)/2
	y, c := w*h, cw*ch
	return &image.YCbCr{Y: p.I420[:y:y], Cb: p.I420[y : y+c : y+c], Cr: p.I420[y+c : y+2*c : y+2*c],
		YStride: w, CStride: cw, SubsampleRatio: image.YCbCrSubsampleRatio420, Rect: image.Rect(0, 0, w, h)}
}

// videoMailboxMaxAge is the oldest undelivered mailbox picture on the worker.
func (w *Worker) videoMailboxMaxAge() time.Duration {
	w.mu.Lock()
	taps := make([]*videoTap, 0)
	for _, s := range w.sessions {
		if s.video != nil {
			taps = append(taps, s.video)
		}
	}
	w.mu.Unlock()
	now := time.Now()
	var oldest time.Duration
	for _, t := range taps {
		oldest = max(oldest, t.mailboxAge(now))
	}
	return oldest
}
