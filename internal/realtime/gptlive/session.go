package gptlive

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
	"github.com/relaishq/relais/internal/realtime"
)

type session struct {
	scope        realtime.Scope
	sink         realtime.Sink
	logger       *slog.Logger
	closeTimeout time.Duration
	providerID   string
	errorCode    func(errorBody) string

	pc     *webrtc.PeerConnection
	dc     *webrtc.DataChannel
	track  *webrtc.TrackLocalStaticRTP
	audio  chan realtime.Packet
	opened chan struct{} // data channel open
	ready  chan struct{} // session.started
	failed chan *realtime.Failure
	closed chan struct{} // session.closed received
	dcDone chan struct{} // data channel read loop ended: every received message was handled
	done   chan struct{}

	seqOffset uint16
	tsOffset  uint32
	dropped   atomic.Uint64

	mu       sync.Mutex
	started  bool
	closing  bool
	finished bool
	result   realtime.Result

	closeOnce sync.Once
	pcOnce    sync.Once
	doneOnce  sync.Once
}

func (a *Adapter) newSession(scope realtime.Scope, sink realtime.Sink) (*session, error) {
	pc, err := a.api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		return nil, err
	}
	var offsets [6]byte
	_, _ = rand.Read(offsets[:])
	s := &session{
		scope: scope, sink: sink, logger: a.cfg.Logger, closeTimeout: a.cfg.CloseTimeout, errorCode: a.errorCode, pc: pc,
		audio: make(chan realtime.Packet, audioQueuePackets), opened: make(chan struct{}), ready: make(chan struct{}),
		failed: make(chan *realtime.Failure, 1), closed: make(chan struct{}), dcDone: make(chan struct{}), done: make(chan struct{}),
		seqOffset: binary.BigEndian.Uint16(offsets[:2]), tsOffset: binary.BigEndian.Uint32(offsets[2:]),
	}
	if s.track, err = webrtc.NewTrackLocalStaticRTP(opusCapability, "audio", "relais-model"); err == nil {
		var sender *webrtc.RTPSender
		if sender, err = pc.AddTrack(s.track); err == nil {
			go drainRTCP(sender)
			s.dc, err = pc.CreateDataChannel(eventsLabel, nil)
		}
	}
	if err != nil {
		s.closePeer()
		return nil, err
	}
	var openOnce sync.Once
	s.dc.OnOpen(func() { openOnce.Do(func() { close(s.opened) }) })
	s.dc.OnMessage(func(m webrtc.DataChannelMessage) {
		time.Sleep(a.variant.handleDelay)
		s.handle(m.Data)
	})
	var dcOnce sync.Once
	s.dc.OnClose(func() {
		dcOnce.Do(func() { close(s.dcDone) })
		s.lost()
	})
	pc.OnTrack(func(t *webrtc.TrackRemote, r *webrtc.RTPReceiver) {
		go drainReceiverRTCP(r)
		if t.Kind() == webrtc.RTPCodecTypeAudio {
			go s.readAudio(t)
		}
	})
	pc.OnConnectionStateChange(func(st webrtc.PeerConnectionState) {
		if st == webrtc.PeerConnectionStateFailed || st == webrtc.PeerConnectionStateClosed {
			go s.peerEnded()
		}
	})
	return s, nil
}

func drainRTCP(sender *webrtc.RTPSender) {
	buf := make([]byte, 1500)
	for {
		if _, _, err := sender.Read(buf); err != nil {
			return
		}
	}
}

func drainReceiverRTCP(r *webrtc.RTPReceiver) {
	buf := make([]byte, 1500)
	for {
		if _, _, err := r.Read(buf); err != nil {
			return
		}
	}
}

// offer returns a fully gathered offer: Pion then writes every candidate and
// a=end-of-candidates.
func (s *session) offer(ctx context.Context, ungathered bool) (string, *realtime.Failure) {
	offer, err := s.pc.CreateOffer(nil)
	if err != nil {
		return "", realtime.NewFailure(realtime.ReasonNetwork, "peer_setup")
	}
	if ungathered {
		if err := s.pc.SetLocalDescription(offer); err != nil {
			return "", realtime.NewFailure(realtime.ReasonNetwork, "peer_setup")
		}
		return offer.SDP, nil
	}
	gathered := webrtc.GatheringCompletePromise(s.pc)
	if err := s.pc.SetLocalDescription(offer); err != nil {
		return "", realtime.NewFailure(realtime.ReasonNetwork, "peer_setup")
	}
	select {
	case <-gathered:
	case <-ctx.Done():
		return "", realtime.NewFailure(realtime.ReasonNetwork, "ice_gathering")
	}
	return s.pc.LocalDescription().SDP, nil
}

// connect applies the answer and waits, under the open deadline, for the data
// channel and then session.started.
func (s *session) connect(ctx context.Context, raw string, endpoint realtime.Endpoint, commandBeforeStarted bool) *realtime.Failure {
	answer, f := checkAnswer(raw, endpoint)
	if f != nil {
		return f
	}
	if err := s.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: answer}); err != nil {
		return realtime.NewFailure(realtime.ReasonRejected, "answer_refused")
	}
	select {
	case <-s.opened:
	case f := <-s.failed:
		return f
	case <-ctx.Done():
		return realtime.NewFailure(realtime.ReasonNetwork, "datachannel_timeout")
	}
	if commandBeforeStarted {
		_ = s.sendEvent(map[string]string{"type": "session.input_audio.mute", "event_id": "early_1"})
	}
	select {
	case <-s.ready:
		return nil
	case f := <-s.failed:
		return f
	case <-ctx.Done():
		return realtime.NewFailure(realtime.ReasonNetwork, "ready_timeout")
	}
}

type serverEvent struct {
	Type   string  `json:"type"`
	Delta  string  `json:"delta"`
	Start  int64   `json:"start_ms"`
	End    int64   `json:"end_ms"`
	Reason string  `json:"reason"`
	Usage  *usage  `json:"usage"`
	Error  *errInf `json:"error"`
}
type usage struct {
	Seconds *float64 `json:"seconds"`
}
type errInf struct {
	Type string `json:"type"`
	Code string `json:"code"`
}

func (s *session) handle(data []byte) {
	var ev serverEvent
	if json.Unmarshal(data, &ev) != nil {
		return
	}
	switch ev.Type {
	case "session.started":
		s.mu.Lock()
		first := !s.started && !s.finished
		s.started = true
		s.mu.Unlock()
		if first {
			close(s.ready)
		}
	case "error":
		var e errorBody
		if ev.Error != nil {
			e.Error.Type, e.Error.Code = ev.Error.Type, ev.Error.Code
		}
		code := s.errorCode(e)
		s.mu.Lock()
		started := s.started
		s.mu.Unlock()
		if !started {
			// A startup rejection: OpenAI sends error before closing.
			select {
			case s.failed <- realtime.NewFailure(realtime.ReasonRejected, code):
			default:
			}
			return
		}
		s.logger.Warn("model warning", "adapter", Name, "generation", s.scope.Generation, "code", code)
		s.emit(realtime.Event{Kind: realtime.EventWarning, Warning: code})
	case "session.input_transcript.delta", "session.output_transcript.delta":
		speaker := realtime.SpeakerUser
		if ev.Type == "session.output_transcript.delta" {
			speaker = realtime.SpeakerAssistant
		}
		s.emit(realtime.Event{Kind: realtime.EventTranscript, Transcript: &realtime.TranscriptFragment{Speaker: speaker, Text: ev.Delta, StartMS: ev.Start, EndMS: ev.End}})
	case "session.closed":
		// Usage is confirmed only when the vendor reported it.
		var u realtime.Usage
		if ev.Usage != nil && ev.Usage.Seconds != nil {
			u = realtime.Usage{Seconds: *ev.Usage.Seconds, Confirmed: true}
		}
		s.mu.Lock()
		closing := s.closing
		s.mu.Unlock()
		var f *realtime.Failure
		if !closing || ev.Reason != "close_requested" {
			reason, ok := closeReasons[ev.Reason]
			code := ev.Reason
			if !ok {
				reason, code = realtime.ReasonRemoteHangup, realtime.CodeUnknown
				if ev.Reason == "close_requested" {
					code = "close_requested"
				}
			}
			f = realtime.NewFailure(reason, code)
		}
		s.finish(f, u)
		select {
		case <-s.closed:
		default:
			close(s.closed)
		}
	}
}

func (s *session) emit(ev realtime.Event) {
	s.mu.Lock()
	live := s.started && !s.finished
	s.mu.Unlock()
	if live {
		s.sink.Event(s.scope, ev)
	}
}

func (s *session) sendEvent(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return s.dc.SendText(string(b))
}

// lost handles a data channel or peer connection that ended without
// session.closed.
// peerEnded reports transport loss only after the data channel has handled
// every message that reached this side. A vendor may send its terminal event
// (a startup error or session.closed) and close at once. DTLS keeps order, so
// that event is already in the SCTP receive queue when the close arrives,
// and Pion's read loop hands queued messages to OnMessage before it reports
// the closed stream through OnClose. Closing the peer connection ends the
// read loop after a Failed state too.
func (s *session) peerEnded() {
	select {
	case <-s.opened:
	default:
		s.lost() // no data channel, so no event can be pending
		return
	}
	s.closePeer()
	timer := time.NewTimer(deliveryGrace)
	defer timer.Stop()
	select {
	case <-s.dcDone:
	case <-timer.C:
	}
	s.lost()
}

func (s *session) lost() {
	s.mu.Lock()
	started, closing := s.started, s.closing
	s.mu.Unlock()
	if !started {
		select {
		case s.failed <- realtime.NewFailure(realtime.ReasonNetwork, "transport_closed"):
		default:
		}
		return
	}
	var f *realtime.Failure
	if !closing {
		f = realtime.NewFailure(realtime.ReasonConnectionLost, "transport_closed")
	}
	s.finish(f, realtime.Usage{})
}

// finish records the result once, reports it, and releases the peer
// connection outside every lock.
func (s *session) finish(f *realtime.Failure, u realtime.Usage) {
	s.mu.Lock()
	if s.finished {
		s.mu.Unlock()
		return
	}
	s.finished = true
	s.result = realtime.Result{Failure: f, Usage: u}
	s.mu.Unlock()
	if f != nil {
		s.logger.Warn("model session ended", "adapter", Name, "generation", s.scope.Generation, "reason", f.Reason, "code", f.Code)
	}
	s.sink.Event(s.scope, realtime.Event{Kind: realtime.EventUsage, Usage: &u})
	s.sink.Event(s.scope, realtime.Event{Kind: realtime.EventClosed, Failure: f})
	s.doneOnce.Do(func() { close(s.done) })
	go s.closePeer()
}

func (s *session) closePeer() { s.pcOnce.Do(func() { _ = s.pc.Close() }) }

// abort releases a session that never became ready. It sends no command:
// the client sends nothing before session.started, so the vendor sees the
// peer connection close instead.
func (s *session) abort() {
	s.mu.Lock()
	s.finished = true
	s.mu.Unlock()
	s.doneOnce.Do(func() { close(s.done) })
	s.closePeer()
}

func (s *session) readAudio(t *webrtc.TrackRemote) {
	var ext seqExtender
	for {
		p, _, err := t.ReadRTP()
		if err != nil {
			return
		}
		seq := ext.extend(p.SequenceNumber)
		// RTP and the data channel are not ordered with each other: audio
		// that overtakes session.started waits for it in arrival order.
		select {
		case <-s.ready:
		case <-s.done:
			return
		}
		s.mu.Lock()
		live := s.started && !s.finished
		s.mu.Unlock()
		if live {
			s.sink.Audio(s.scope, realtime.Packet{Payload: slices.Clone(p.Payload), Seq: seq, RTPTime: p.Timestamp, Timing: true, Marker: p.Marker})
		}
	}
}

// seqExtender turns 16-bit RTP sequence numbers into a monotonic 64-bit
// index, starting far from zero so early reordering cannot underflow.
type seqExtender struct {
	init bool
	high uint64
}

func (e *seqExtender) extend(seq uint16) uint64 {
	if !e.init {
		e.init, e.high = true, 1<<32|uint64(seq)
		return e.high
	}
	ext := uint64(int64(e.high) + int64(int16(seq-uint16(e.high))))
	e.high = max(e.high, ext)
	return ext
}

// The adapter owns the leg's numbering: fixed per-session offsets keep the
// caller's loss gaps visible to the model.
func (s *session) writeAudio() {
	for {
		select {
		case <-s.done:
			return
		case p := <-s.audio:
			h := rtp.Header{Version: 2, SequenceNumber: uint16(p.Seq) + s.seqOffset, Timestamp: p.RTPTime + s.tsOffset, Marker: p.Marker}
			if err := s.track.WriteRTP(&rtp.Packet{Header: h, Payload: p.Payload}); err != nil {
				s.dropped.Add(1)
			}
		}
	}
}

func (s *session) WriteAudio(p realtime.Packet) bool {
	s.mu.Lock()
	live := s.started && !s.finished
	s.mu.Unlock()
	if !live || !p.Timing {
		s.dropped.Add(1)
		return false
	}
	p.Payload = slices.Clone(p.Payload)
	select {
	case s.audio <- p:
		return true
	default:
		s.dropped.Add(1)
		return false
	}
}

// WriteVideo drops: this adapter declares no video in slice 1.
func (s *session) WriteVideo(realtime.Packet) { s.dropped.Add(1) }

func (s *session) Send(c realtime.Command) error {
	if c.Kind != realtime.CommandClose {
		return realtime.ErrUnsupported
	}
	select {
	case <-s.done:
		return realtime.ErrClosed
	default:
	}
	s.Close()
	return nil
}

// Close sends session.close and waits up to the close timeout for
// session.closed and its final usage.
func (s *session) Close() {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closing = true
		finished := s.finished
		s.mu.Unlock()
		if !finished {
			if s.sendEvent(map[string]string{"type": "session.close", "event_id": "close_1"}) == nil {
				timer := time.NewTimer(s.closeTimeout)
				select {
				case <-s.closed:
				case <-s.done:
				case <-timer.C:
				}
				timer.Stop()
			}
			// No session.closed: the final usage is unconfirmed.
			s.finish(nil, realtime.Usage{})
		}
		s.closePeer()
	})
	<-s.done
}

func (s *session) Done() <-chan struct{} { return s.done }

func (s *session) Result() realtime.Result {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.result
}

// Dropped counts media writes the session refused or could not forward.
func (s *session) Dropped() uint64 { return s.dropped.Load() }
