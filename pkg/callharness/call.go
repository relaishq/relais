package callharness

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/interceptor"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
	"github.com/pion/sdp/v3"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
)

// echoDrain is how long Hangup waits for the last echoed packets to arrive
// before it stops recording.
const echoDrain = 500 * time.Millisecond

const (
	opusPayloadType = 111
	vp8PayloadType  = 96
)

// CallOptions shape the call the caller makes.
type CallOptions struct {
	// RecordAudioHashes keeps the ordered SHA-256 of every received audio
	// payload for ReceivedAudio. Off by default: it grows with the call.
	RecordAudioHashes bool
	// AudioTrace observes audio boundaries synchronously. It must be fast,
	// concurrent-safe and must not call back into the caller.
	AudioTrace func(AudioReceipt)
	// ExternalWorker selects a named worker on an external control endpoint.
	// Empty preserves the existing Worker index/automatic placement behavior.
	ExternalWorker string
	// RelayLossEvidence enables the dedicated operator caller's episode record.
	// It does not change the shared Report JSON or enable relay changes itself.
	RelayLossEvidence bool
	RelayChange       bool // advertise relay-change support and open the event stream
	// MediaProgress declares A (ADR 0016 section 5) and reports per-MID
	// progress after each restart. The Pion caller has no audio decoder, so
	// its report uses fresh per-MID packet progress: a protocol stand-in for
	// control tests, never decode proof. WithholdMediaProgress declares A but
	// never reports, as a caller whose decoder fails.
	MediaProgress         bool
	WithholdMediaProgress bool
	// Freshness configures the caller's bounded recovery evaluation.
	// Defaults stay strict (2s recovery + 3s stability), including under race.
	// Acceptance callers such as #27 can set RecoveryLimit: 2*time.Second
	// explicitly and use RequireFreshnessRecovered with the required policy
	// (StrictAcceptancePolicy by default) without race. Phase-1
	// scenarios report freshness without gating it, with or without race.
	// These defaults and measured recovery times remain strict. Allow
	// enough media to observe Freshness.EvaluationWindow().
	Freshness FreshnessPolicy
	// SendTiming observes each successful RTP socket write. It must be fast
	// and safe for concurrent audio/video sends. Scheduled is the delivered
	// tick that triggered the frame; actual is after the UDP write.
	SendTiming func(kind string, scheduled, actual time.Time)
	// SendPacing counts successful frames and dropped ticker opportunities.
	// Video fragments count as one frame. The callback must be concurrent-safe.
	SendPacing func(kind string, sent, skipped uint64)
	Recording  RecordingOptions
	// SRTPDiagnostics authenticates a separate copy of received media for
	// bounded packet/index diagnostics. It never changes Pion's accounting.
	SRTPDiagnostics bool

	// InitialSequenceNumbers replaces random RTP starts for wrap tests. Nil
	// keeps Pion's random starts. Both tracks keep their normal packetizers.
	InitialSequenceNumbers *RTPSequenceNumbers

	// Video adds a VP8 video track next to the Opus audio track, on the same
	// bundled connection.
	Video bool
	// VideoData optionally supplies a VP8 IVF fixture. Nil uses the embedded
	// 320x240/30 fps fixture (natural keyframe interval one second);
	// LongKeyframeIntervalVideo has a keyframe only at its start.
	VideoData []byte
	// VideoFrameSent, if set, observes every video frame the caller writes,
	// including which keyframes answered a PLI or FIR. It runs on the send
	// path and must be fast and concurrency-safe.
	VideoFrameSent func(VideoFrameSent)
	// H264Video makes the caller send the H.264 fixture instead of VP8 (it
	// implies Video and BrowserLikeOffer), for a model bridge whose adapter
	// takes H.264. The worker echoes none of it. VideoData, VideoFrameSent
	// and DropVideoFrame are for VP8 only.
	H264Video bool
	// DropVideoFrame, if set, chooses video frames whose packets the caller
	// socket discards after packetization, as a network loss would: the
	// receiver sees an RTP sequence and PictureID gap. VideoFrameSent does
	// not report dropped frames.
	DropVideoFrame func(VideoFrameSent) bool

	// BrowserLikeOffer makes the caller offer what a browser offers rather
	// than just the codecs it sends: every codec Pion knows (VP8, VP9, H264,
	// H265 and AV1, each with RTX), RED, ULPFEC, telephone-event and comfort
	// noise, extra RTP header extensions, and an RTX ssrc-group for video.
	BrowserLikeOffer bool

	// Worker is the index of the media worker that takes the call (see
	// Options.Workers); 0 is the first in an owned topology.
	// In external mode the number is the literal registration name: the zero
	// value CallOptions{} pins to "0", which must exist.
	// -1 leaves placement unpinned on relay/control-plane topologies.
	Worker int
}

// RTPSequenceNumbers selects deterministic starts for the caller's tracks.
type RTPSequenceNumbers struct {
	Audio uint16
	Video uint16
}

// KeyframeRequest is an RTCP message that asks a sender for a keyframe.
type KeyframeRequest int

const (
	// PLI is a Picture Loss Indication (RFC 4585).
	PLI KeyframeRequest = iota
	// FIR is a Full Intra Request (RFC 5104).
	FIR
)

// Call is one call made by the caller: a Pion PeerConnection that sends
// pre-encoded Opus audio (and VP8 video) and records everything it observes.
type Call struct {
	relayRestartMu    sync.Mutex
	relayGeneration   uint64
	relayAttemptUntil time.Time
	mediaProgress     int // 0 off, 1 report, 2 withhold
	progressReports   atomic.Int64
	inboundMedia      atomic.Pointer[time.Time]
	liveMedia         atomic.Bool
	iceStalled        atomic.Bool
	// iceRestarts is odd while CreateOffer restarts the caller's ICE agent;
	// it advances once on entry and once on return (see restartRaced).
	iceRestarts atomic.Uint64

	eventsCancel context.CancelFunc
	restartErr   error
	harness      *Harness
	pc           *webrtc.PeerConnection
	audio        *webrtc.TrackLocalStaticSample
	video        *webrtc.TrackLocalStaticSample // nil for an audio-only call
	rec          *recorder

	audioSSRC   uint32
	videoSSRC   uint32
	offer       string
	answer      AnswerFacts
	resourceURL string // the call's signaling resource, from Location
	localUfrag  string
	remoteUfrag string

	// keyframeWanted holds the caller-clock time of the pending request;
	// the video sender answers it the way a browser's encoder would.
	keyframeWanted   atomic.Pointer[keyframeResponseRequest]
	videoData        []byte
	h264             bool
	initialSequences *RTPSequenceNumbers

	// socket is the caller's UDP socket, which observes its consent checks
	// (consent.go).
	socket     *callerSocket
	sendPacing func(string, uint64, uint64)

	// mu guards closing and the reader goroutines' lifecycle: a reader starts
	// only under mu while closing is false, so close's Wait never races an
	// Add.
	mu            sync.Mutex
	closing       bool
	echoVideoSSRC uint32
	haveEchoVideo bool
	firSequence   uint8
	readers       sync.WaitGroup

	recordingCancel context.CancelFunc
	closeOnce       sync.Once
	closeErr        error

	// dialMu guards dtlsStates, the DTLS transport's state changes, which
	// the dial report reads (dial_report.go). dialReport is set once the
	// call connects.
	dialMu     sync.Mutex
	dtlsStates []StateChange
	dialReport DialReport
}

// Dial starts a call: it makes one WHIP-style offer/answer exchange with the
// system and waits until the caller's connection is "connected". It fails
// with ErrHarnessClosed once the harness is closing. Every error it returns
// is a *DialError that carries what the caller observed.
func (h *Harness) Dial(ctx context.Context, opts CallOptions) (*Call, error) {
	return h.dial(ctx, opts, nil)
}

func (h *Harness) dial(ctx context.Context, opts CallOptions, configureICE func(*webrtc.SettingEngine)) (call *Call, err error) {
	rec := newRecorder()
	rec.recordAudio = opts.RecordAudioHashes
	if opts.AudioTrace != nil {
		rec.trace = &audioTrace{record: opts.AudioTrace, rec: rec}
	}
	rec.relayLossEvidence = opts.RelayLossEvidence
	// A failed dial reads its evidence before it closes the call, so the
	// teardown does not appear in the report.
	defer func() {
		if err != nil {
			failure := newDialError(err, h, rec, call)
			if call != nil {
				_ = call.close()
				call = nil
			}
			err = failure
		}
	}()
	if h.external != nil {
		rec.distributed = h.external.Distributed
	}
	if opts.SRTPDiagnostics {
		rec.crypto = newCryptoObserver(rec.start)
	}
	rec.freshnessPolicy = opts.Freshness.defaults()
	rec.recording = opts.Recording.defaults()
	if rec.distributed != nil && rec.recording.History < 180*time.Second {
		return nil, errors.New("callharness: distributed history must be at least 180s")
	}
	minimumHistory := rec.freshnessPolicy.RecoveryLimit + rec.freshnessPolicy.StabilityWindow + baselineWindow + 3*time.Second
	if rec.recording.History < minimumHistory {
		return nil, fmt.Errorf("callharness: recording history must be at least %s", minimumHistory)
	}

	socket, err := h.newCallerSocket(rec)
	if err != nil {
		return nil, err
	}
	socket.observer.sendTiming = opts.SendTiming
	socket.observer.videoFrameSent, socket.observer.dropVideoFrame = opts.VideoFrameSent, opts.DropVideoFrame
	checks := h.iceChecks
	if checks == 0 {
		checks = callerICEChecks
	}
	api, err := newCallerAPI(rec, opts.BrowserLikeOffer || opts.H264Video, socket, checks, configureICE)
	if err != nil {
		return nil, errors.Join(err, socket.close())
	}
	pc, err := api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		return nil, errors.Join(fmt.Errorf("callharness: new PeerConnection: %w", err), socket.close())
	}
	call = &Call{harness: h, pc: pc, rec: rec, socket: socket, sendPacing: opts.SendPacing, videoData: opts.VideoData, initialSequences: opts.InitialSequenceNumbers}
	if err := h.addCall(call); err != nil {
		return nil, errors.Join(err, call.close())
	}
	pc.SCTP().Transport().OnStateChange(call.dtlsStateChange)

	connected := make(chan struct{})
	var connectedOnce sync.Once
	failed := make(chan webrtc.PeerConnectionState, 1)
	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		rec.connectionState(state)
		switch state {
		case webrtc.PeerConnectionStateConnected:
			connectedOnce.Do(func() { close(connected) })
		case webrtc.PeerConnectionStateFailed, webrtc.PeerConnectionStateClosed:
			select {
			case failed <- state:
			default:
			}
		default:
		}
	})
	iceStalled := &call.iceStalled
	pc.OnICEConnectionStateChange(func(state webrtc.ICEConnectionState) {
		rec.iceConnectionState(state)
		iceStalled.Store(state == webrtc.ICEConnectionStateDisconnected || state == webrtc.ICEConnectionStateFailed)
	})
	pc.OnTrack(call.onTrack)

	pc.OnNegotiationNeeded(rec.negotiationNeeded)
	call.audio, call.audioSSRC, err = call.addTrack(
		webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: opusSampleRate, Channels: 2}, kindAudio)
	if err != nil {
		return call, err
	}
	rec.sentAudio.SSRC = call.audioSSRC
	if opts.Video || opts.H264Video {
		capability := webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: vp8ClockRate}
		if call.h264 = opts.H264Video; call.h264 {
			capability = h264Capability
		}
		call.video, call.videoSSRC, err = call.addTrack(capability, kindVideo)
		if err != nil {
			return call, err
		}
		rec.sentVideo.SSRC = call.videoSSRC
	}

	// Applying the offer can suppress the initial negotiationneeded event.
	// Let the initial tracks request it before starting their exchange.
	select {
	case <-rec.initialNegotiationNeeded:
	case state := <-failed:
		return call, fmt.Errorf("callharness: connection %s before initial offer", state)
	case <-ctx.Done():
		return call, ctx.Err()
	}
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		return call, err
	}
	gathered := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(offer); err != nil {
		return call, err
	}
	select {
	case <-gathered:
	case <-ctx.Done():
		return call, ctx.Err()
	}

	call.offer = pc.LocalDescription().SDP
	rec.offerAnswerExchange()
	answer, resourceURL, err := h.postOfferWithWorker(ctx, opts.Worker, opts.ExternalWorker, call.offer, opts.RelayChange, opts.RelayChange && (opts.MediaProgress || opts.WithholdMediaProgress))
	if err != nil {
		return call, err
	}
	call.resourceURL = resourceURL
	if call.answer, err = parseAnswer(answer); err != nil {
		return call, fmt.Errorf("callharness: parse answer: %w", err)
	}
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: answer}); err != nil {
		return call, err
	}
	rec.markNegotiated(pc)
	call.localUfrag = iceUfrag(pc.LocalDescription())
	call.remoteUfrag = iceUfrag(pc.RemoteDescription())
	if opts.RelayChange {
		if opts.MediaProgress {
			call.mediaProgress = 1
		} else if opts.WithholdMediaProgress {
			call.mediaProgress = 2
		}
		call.startRelayEvents()
	}

	select {
	case <-connected:
		maintenance, cancel := context.WithCancel(context.Background())
		call.mu.Lock()
		if call.closing {
			call.mu.Unlock()
			cancel()
			return call, ErrHarnessClosed
		}
		call.recordingCancel = cancel
		call.readers.Add(1)
		call.mu.Unlock()
		go func() { defer call.readers.Done(); call.maintainRecording(maintenance) }()
		call.dialReport = dialReport(rec, call)
		call.dialReport.Outcome = DialConnected
		return call, nil
	case state := <-failed:
		return call, fmt.Errorf("callharness: connection %s before connecting", state)
	case <-ctx.Done():
		return call, fmt.Errorf("callharness: waiting for connected: %w", ctx.Err())
	}
}

// addTrack adds one of the caller's tracks and reads the RTCP sent to it.
func (c *Call) addTrack(capability webrtc.RTPCodecCapability, kind string) (*webrtc.TrackLocalStaticSample, uint32, error) {
	options := []func(*webrtc.TrackLocalStaticRTP){webrtc.WithPayloader(func(_ webrtc.RTPCodecCapability) (rtp.Payloader, error) {
		if capability.MimeType == webrtc.MimeTypeH264 {
			return &codecs.H264Payloader{}, nil
		}
		if kind == kindVideo {
			return &codecs.VP8Payloader{EnablePictureID: true}, nil
		}
		return &codecs.OpusPayloader{}, nil
	})}
	if c.initialSequences != nil {
		sequence := c.initialSequences.Audio
		if kind == kindVideo {
			sequence = c.initialSequences.Video
		}
		options = append(options, webrtc.WithRTPSequenceNumber(sequence))
	}
	track, err := webrtc.NewTrackLocalStaticSample(capability, kind, "caller", options...)
	if err != nil {
		return nil, 0, err
	}
	sender, err := c.pc.AddTrack(track)
	if err != nil {
		return nil, 0, err
	}
	var ssrc uint32
	if encodings := sender.GetParameters().Encodings; len(encodings) > 0 {
		ssrc = uint32(encodings[0].SSRC)
	}

	c.startReader(func() {
		// Reading RTCP also runs the sender's interceptors.
		for {
			packets, _, err := sender.ReadRTCP()
			if err != nil {
				return
			}
			c.inboundMedia.Store(timePointer(time.Now()))
			for range keyframeRequests(packets, ssrc) {
				requestedAt := c.rec.keyframeRequestReceived(kind)
				if kind == kindVideo && requestedAt != nil {
					c.keyframeWanted.Store(requestedAt)
				}
			}
		}
	})

	return track, ssrc, nil
}

// keyframeRequests returns the PLI and FIR packets in packets that ask for a
// keyframe on ssrc.
func keyframeRequests(packets []rtcp.Packet, ssrc uint32) []rtcp.Packet {
	var requests []rtcp.Packet
	for _, packet := range packets {
		switch p := packet.(type) {
		case *rtcp.PictureLossIndication:
			if p.MediaSSRC == ssrc {
				requests = append(requests, p)
			}
		case *rtcp.FullIntraRequest:
			for _, entry := range p.FIR {
				if entry.SSRC == ssrc {
					requests = append(requests, p)

					break
				}
			}
		}
	}

	return requests
}

func (c *Call) onTrack(track *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
	kind := track.Kind().String()
	record := c.rec.addTrack(kind, uint32(track.SSRC()), uint8(track.PayloadType()))
	if kind == kindVideo {
		c.mu.Lock()
		c.echoVideoSSRC = uint32(track.SSRC())
		c.haveEchoVideo = true
		c.mu.Unlock()
	}

	c.startReader(func() {
		var assembler *vp8Assembler
		var sampler *onlineSampler
		if kind == kindVideo {
			assembler = &vp8Assembler{}
			if c.rec.recording.DecodeEvery > 0 {
				sampler = c.newOnlineSampler(record)
				defer close(sampler.queue)
			}
		}
		recordFrames := func(frames []*vp8Frame, incomplete int) {
			if incomplete > 0 {
				c.rec.videoIncomplete(record, incomplete)
			}
			for _, frame := range frames {
				size, decodeErr, repeated := c.rec.decodeVideoFrame(record, frame, time.Now())
				if repeated {
					continue
				}
				accepted := c.rec.videoFrame(record, frame, size, decodeErr, time.Now())
				if accepted && sampler != nil {
					sampler.frame(frame, size, decodeErr)
				}
			}
		}
		for {
			if assembler != nil {
				_ = track.SetReadDeadline(time.Now().Add(frameReorderWindow))
			}
			pkt, _, err := track.ReadRTP()
			arrived := time.Now()
			if err != nil {
				if assembler != nil {
					frames, n := assembler.pushAll(nil, arrived)
					recordFrames(frames, n)
				}
				if timeout, ok := err.(net.Error); ok && timeout.Timeout() {
					continue
				}
				return
			}
			if c.rec.trace != nil && record.kind == kindAudio {
				c.rec.trace.header(AudioTrackRead, &pkt.Header, contentUnit{})
			}
			c.inboundMedia.Store(timePointer(arrived))
			c.rec.packet(record, pkt, arrived)
			if assembler != nil {
				frames, n := assembler.pushAll(pkt, arrived)
				recordFrames(frames, n)
			}
		}
	})
}

// startReader runs fn on a goroutine that Hangup waits for.
func (c *Call) startReader(fn func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing {
		return
	}
	c.readers.Add(1)
	go func() {
		defer c.readers.Done()
		fn()
	}()
}

// SendMedia plays the pre-encoded media in real time, looping it, for the
// given duration: Opus audio, and VP8 or H.264 video when the call has video.
func (c *Call) SendMedia(ctx context.Context, duration time.Duration) error {
	c.inboundMedia.Store(timePointer(time.Now()))
	c.liveMedia.Store(true)
	defer c.liveMedia.Store(false)
	end := time.Now().Add(duration)

	var wg sync.WaitGroup
	var audioErr, videoErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		audioErr = c.sendAudio(ctx, end)
	}()
	if c.video != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if c.h264 {
				videoErr = c.sendH264(ctx, end)
			} else {
				videoErr = c.sendVideo(ctx, end)
			}
		}()
	}
	wg.Wait()

	return errors.Join(audioErr, videoErr)
}

func (c *Call) sendAudio(ctx context.Context, end time.Time) error {
	src, err := newOpusSource(callerAudio)
	if err != nil {
		return err
	}

	ticker := time.NewTicker(opusFrameDuration)
	defer ticker.Stop()

	pacer := framePacer{period: opusFrameDuration, start: time.Now(), observe: c.sendPacing, kind: kindAudio}
	pacer.scheduled = pacer.start
	defer pacer.finish(end)
	for time.Now().Before(end) {
		if c.socket.observer.sendTiming != nil {
			c.socket.observer.audioSchedule.Store(timePointer(pacer.scheduled))
		}
		frame, frameDuration, err := src.next()
		if err != nil {
			return err
		}
		// The echo can arrive before WriteSample returns, so the frame is
		// registered first; it is counted once the write succeeds.
		frame, err = c.rec.sendingAudio(frame, frameDuration)
		if err != nil {
			return err
		}
		restarts := c.iceRestarts.Load()
		if err := c.audio.WriteSample(media.Sample{Data: frame, Duration: frameDuration}); err != nil {
			if !c.restartRaced(err, restarts) {
				return fmt.Errorf("callharness: send audio: %w", err)
			}
		} else {
			c.rec.sent(kindAudio, false)
			pacer.sentFrame()
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case tick := <-ticker.C:
			pacer.next(tick)
		}
	}

	return nil
}

// restartRaced reports a media write that failed only because the caller's
// own ICE restart overlapped it: Pion's Agent.Restart closes the old pair's
// connection, and a write that already chose that pair fails with
// io.ErrClosedPipe. A browser keeps sending through its ICE restart, so the
// caller drops that frame (it is not counted as sent) and continues. restarts
// is iceRestarts read before the write. Any other failure, a closed pipe
// joined with any other error, or a closed pipe outside a restart, still
// ends the send.
func (c *Call) restartRaced(err error, restarts uint64) bool {
	return onlyClosedPipe(err) && (restarts%2 == 1 || c.iceRestarts.Load() != restarts)
}

// onlyClosedPipe reports an error made only of io.ErrClosedPipe. WriteSample
// joins its per-packet errors into one value that matches io.ErrClosedPipe
// when any part does, and does not expose the parts; its message has one
// line per part, so every line must be the closed-pipe message. This is a
// narrow check for the pinned Pion stale-pair path, which returns the bare
// sentinel: a wrapped closed pipe with extra text fails closed (the send ends),
// and an unrelated error whose text equals the sentinel's is not told apart.
func onlyClosedPipe(err error) bool {
	if !errors.Is(err, io.ErrClosedPipe) {
		return false
	}
	for _, line := range strings.Split(err.Error(), "\n") {
		if line != io.ErrClosedPipe.Error() {
			return false
		}
	}
	return true
}

// sendVideo sends one VP8 frame per frame interval. When the worker asks for
// a keyframe, the caller rewinds to an already encoded keyframe on its next
// 33 ms tick, with no encoder delay. Real browser timing is #13's concern.
func (c *Call) sendVideo(ctx context.Context, end time.Time) error {
	data := c.videoData
	if data == nil {
		data = callerVideo
	}
	src, err := newVP8Source(data)
	if err != nil {
		return err
	}

	c.rec.mu.Lock()
	c.rec.keyframeInterval = src.keyframeInterval()
	c.rec.mu.Unlock()
	ticker := time.NewTicker(src.frameDuration)
	defer ticker.Stop()

	pacer := framePacer{period: src.frameDuration, start: time.Now(), observe: c.sendPacing, kind: kindVideo}
	pacer.scheduled = pacer.start
	defer pacer.finish(end)
	for time.Now().Before(end) {
		if c.socket.observer.sendTiming != nil {
			c.socket.observer.videoSchedule.Store(timePointer(pacer.scheduled))
		}
		requestedAt := c.keyframeWanted.Swap(nil)
		if requestedAt != nil {
			if err := src.rewind(); err != nil {
				return err
			}
		}
		frame, keyframe, err := src.next()
		if err != nil {
			return err
		}
		if o := c.socket.observer; o.videoFrameSent != nil || o.dropVideoFrame != nil {
			sent := &VideoFrameSent{Position: src.position, Keyframe: keyframe, Loop: keyframe && src.looped && requestedAt == nil}
			if requestedAt != nil {
				sent.KeyframeRequestAt = requestedAt.wall
			}
			sent.dropped = o.dropVideoFrame != nil && o.dropVideoFrame(*sent)
			o.videoFrame.Store(sent)
		}
		frame = c.rec.sendingVideo(frame, requestedAt, src.frameDuration) // records the observable PictureID before writing
		restarts := c.iceRestarts.Load()
		if err := c.video.WriteSample(media.Sample{Data: frame, Duration: src.frameDuration}); err != nil {
			if !c.restartRaced(err, restarts) {
				return fmt.Errorf("callharness: send video: %w", err)
			}
		} else {
			c.rec.sent(kindVideo, keyframe)
			pacer.sentFrame()
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case tick := <-ticker.C:
			pacer.next(tick)
		}
	}

	return nil
}

// RequestKeyframe asks the system for a keyframe on the echoed video, as a
// browser's receiver does when it cannot decode. It fails until the echoed
// video track has arrived.
func (c *Call) RequestKeyframe(request KeyframeRequest) error {
	c.mu.Lock()
	echo, ok := c.echoVideoSSRC, c.haveEchoVideo
	c.firSequence++
	sequence := c.firSequence
	c.mu.Unlock()
	if !ok {
		return errors.New("callharness: no echoed video track to request a keyframe on")
	}

	var packet rtcp.Packet
	switch request {
	case PLI:
		packet = &rtcp.PictureLossIndication{SenderSSRC: c.videoSSRC, MediaSSRC: echo}
	case FIR:
		packet = &rtcp.FullIntraRequest{
			SenderSSRC: c.videoSSRC,
			FIR:        []rtcp.FIREntry{{SSRC: echo, SequenceNumber: sequence}},
		}
	default:
		return fmt.Errorf("callharness: unknown keyframe request %d", request)
	}
	if err := c.pc.WriteRTCP([]rtcp.Packet{packet}); err != nil {
		return fmt.Errorf("callharness: send keyframe request: %w", err)
	}
	c.rec.keyframeRequestSent()

	return nil
}

// Hangup ends the call and returns what the caller observed. It waits
// briefly for the last echoed packets, stops recording, sends the WHIP-style
// DELETE, closes the PeerConnection and runs the full video decode.
func (c *Call) Hangup(ctx context.Context) (*Report, error) {
	return c.hangup(ctx, nil)
}

func (c *Call) hangup(ctx context.Context, stopSending func()) (*Report, error) {
	select {
	case <-time.After(echoDrain):
	case <-ctx.Done():
	}

	if iceUfrag(c.pc.CurrentLocalDescription()) != c.localUfrag ||
		iceUfrag(c.pc.CurrentRemoteDescription()) != c.remoteUfrag {
		c.rec.iceRestartObserved()
	}
	takeoverErr := c.collectFinalTakeovers(ctx)
	if stopSending != nil {
		stopSending()
	}
	c.rec.hangup()
	remoteAddr := c.selectedRemoteAddr()

	deleteErr := c.harness.deleteCall(ctx, c.resourceURL)
	closeErr := c.close()

	report := c.rec.report()
	report.Offer = c.offer
	report.Answer = c.answer
	report.RemoteAddr = remoteAddr
	for i := range report.Tracks {
		if video := report.Tracks[i].Video; video != nil {
			frames, size := c.rec.decodeInput(i)
			switch {
			case c.rec.recording.DecodeEvery > 0:
				video.FullDecode = FullDecode{Skipped: "online sampled decoding selected"}
			case c.rec.tracks[i].video.decodeOverflow:
				video.FullDecode = FullDecode{Skipped: "offline frame limit exceeded; select online sampled decoding"}
			default:
				video.FullDecode = fullDecode(ctx, frames, size)
			}
		}
	}

	return report, errors.Join(takeoverErr, deleteErr, closeErr)
}

// close closes the PeerConnection, waits for the reader goroutines and
// closes the caller's socket. Once is enough: Hangup, a failed Dial and
// Harness.Close may all call it.
func (c *Call) close() error {
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.closing = true
		c.mu.Unlock()

		if c.recordingCancel != nil {
			c.recordingCancel()
		}
		if c.eventsCancel != nil {
			c.eventsCancel()
		}
		err := c.pc.Close()
		c.readers.Wait()
		c.closeErr = errors.Join(err, c.socket.close(), c.restartErr)
		c.harness.removeCall(c)
	})

	return c.closeErr
}

// newCallerAPI builds the caller's Pion API: Opus and VP8 (or a browser-like
// codec list), Pion's default interceptors, a host candidate on the caller's
// own loopback socket (through its UDP mux, which observes consent checks),
// iceChecks connectivity checks per candidate pair (see callerICEChecks),
// and a logger factory that counts SRTP decryption failures.
func newCallerAPI(rec *recorder, browserLike bool, socket *callerSocket, iceChecks uint16, configureICE func(*webrtc.SettingEngine)) (*webrtc.API, error) {
	mediaEngine := &webrtc.MediaEngine{}
	register := registerCallerCodecs
	if browserLike {
		register = registerBrowserLikeCodecs
	}
	if err := register(mediaEngine); err != nil {
		return nil, err
	}

	registry := &interceptor.Registry{}
	if err := webrtc.RegisterDefaultInterceptorsWithOptions(mediaEngine, registry, webrtc.WithInterceptorLoggerFactory(socket.loggers)); err != nil {
		return nil, err
	}

	if rec.trace != nil {
		registry.Add(rec.trace)
	}
	settings := webrtc.SettingEngine{LoggerFactory: socket.loggers}
	if configureICE != nil {
		configureICE(&settings)
	}
	if rec.crypto != nil {
		// The writer consumes secrets in memory only; it never logs them.
		settings.SetDTLSKeyLogWriter(rec.crypto)
	}
	settings.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	settings.SetIncludeLoopbackCandidate(true)
	settings.SetIPFilter(socket.acceptsCandidate)
	settings.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	settings.SetICEUDPMux(socket.mux)
	// Pion sends one more check than this limit before it fails the pair.
	settings.SetICEMaxBindingRequests(iceChecks - 1)

	return webrtc.NewAPI(
		webrtc.WithMediaEngine(mediaEngine),
		webrtc.WithInterceptorRegistry(registry),
		webrtc.WithSettingEngine(settings),
	), nil
}

// registerCallerCodecs registers just the codecs the caller sends.
func registerCallerCodecs(m *webrtc.MediaEngine) error {
	if err := m.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{
			MimeType:    webrtc.MimeTypeOpus,
			ClockRate:   opusSampleRate,
			Channels:    2,
			SDPFmtpLine: "minptime=10;useinbandfec=1",
		},
		PayloadType: opusPayloadType,
	}, webrtc.RTPCodecTypeAudio); err != nil {
		return err
	}

	return m.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{
			MimeType:  webrtc.MimeTypeVP8,
			ClockRate: vp8ClockRate,
			RTCPFeedback: []webrtc.RTCPFeedback{
				{Type: "goog-remb"}, {Type: "ccm", Parameter: "fir"}, {Type: "nack"}, {Type: "nack", Parameter: "pli"},
			},
		},
		PayloadType: vp8PayloadType,
	}, webrtc.RTPCodecTypeVideo)
}

// registerBrowserLikeCodecs registers a codec and header extension list
// shaped like Chrome's: Pion's defaults (Opus 111, VP8 96 and other video
// codecs with RTX) plus the extras Chrome offers.
func registerBrowserLikeCodecs(m *webrtc.MediaEngine) error {
	if err := m.RegisterDefaultCodecs(); err != nil {
		return err
	}

	extras := []struct {
		kind  webrtc.RTPCodecType
		codec webrtc.RTPCodecParameters
	}{
		{webrtc.RTPCodecTypeAudio, codecParameters("audio/red", 48000, 2, "111/111", 63)},
		{webrtc.RTPCodecTypeAudio, codecParameters("audio/CN", 8000, 0, "", 13)},
		{webrtc.RTPCodecTypeAudio, codecParameters("audio/telephone-event", 48000, 0, "", 110)},
		{webrtc.RTPCodecTypeAudio, codecParameters("audio/telephone-event", 8000, 0, "", 126)},
		{webrtc.RTPCodecTypeVideo, codecParameters("video/red", 90000, 0, "", 114)},
		{webrtc.RTPCodecTypeVideo, codecParameters(webrtc.MimeTypeRTX, 90000, 0, "apt=114", 115)},
		{webrtc.RTPCodecTypeVideo, codecParameters("video/ulpfec", 90000, 0, "", 118)},
	}
	for _, extra := range extras {
		if err := m.RegisterCodec(extra.codec, extra.kind); err != nil {
			return err
		}
	}

	extensions := []struct {
		kind webrtc.RTPCodecType
		uri  string
	}{
		{webrtc.RTPCodecTypeAudio, sdp.AudioLevelURI},
		{webrtc.RTPCodecTypeAudio, sdp.ABSSendTimeURI},
		{webrtc.RTPCodecTypeVideo, sdp.ABSSendTimeURI},
		{webrtc.RTPCodecTypeVideo, "urn:ietf:params:rtp-hdrext:toffset"},
		{webrtc.RTPCodecTypeVideo, "urn:3gpp:video-orientation"},
		{webrtc.RTPCodecTypeVideo, "http://www.webrtc.org/experiments/rtp-hdrext/playout-delay"},
		{webrtc.RTPCodecTypeVideo, "http://www.webrtc.org/experiments/rtp-hdrext/video-content-type"},
	}
	for _, extension := range extensions {
		if err := m.RegisterHeaderExtension(webrtc.RTPHeaderExtensionCapability{URI: extension.uri}, extension.kind); err != nil {
			return err
		}
	}

	return nil
}

func codecParameters(mimeType string, clockRate uint32, channels uint16, fmtp string, payloadType webrtc.PayloadType) webrtc.RTPCodecParameters {
	return webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{
			MimeType:    mimeType,
			ClockRate:   clockRate,
			Channels:    channels,
			SDPFmtpLine: fmtp,
		},
		PayloadType: payloadType,
	}
}

// iceUfrag returns the ICE username fragment in a session description.
func iceUfrag(desc *webrtc.SessionDescription) string {
	if desc == nil {
		return ""
	}
	var parsed sdp.SessionDescription
	if err := parsed.UnmarshalString(desc.SDP); err != nil {
		return ""
	}
	if ufrag, ok := parsed.Attribute("ice-ufrag"); ok {
		return ufrag
	}
	for _, md := range parsed.MediaDescriptions {
		if ufrag, ok := md.Attribute("ice-ufrag"); ok {
			return ufrag
		}
	}

	return ""
}

// SendAudioPayloads sends each payload once, unchanged, as one Opus sample
// per interval. Unlike SendMedia it stamps no identity into the payloads, so
// a fixture's hashes survive the trip (ADR 0021 fixture C).
func (c *Call) SendAudioPayloads(ctx context.Context, payloads [][]byte, interval time.Duration) error {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for _, payload := range payloads {
		if err := c.audio.WriteSample(media.Sample{Data: slices.Clone(payload), Duration: interval}); err != nil {
			return fmt.Errorf("callharness: send audio payload: %w", err)
		}
		c.rec.sent(kindAudio, false)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
	return nil
}

// ReceivedAudio is the ordered SHA-256 of every audio payload the caller
// received, echoed or not, until hangup. It is empty unless the call was
// dialed with CallOptions.RecordAudioHashes.
func (c *Call) ReceivedAudio() [][32]byte {
	c.rec.mu.Lock()
	defer c.rec.mu.Unlock()
	return slices.Clone(c.rec.receivedAudio)
}
