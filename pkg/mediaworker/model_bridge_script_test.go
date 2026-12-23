package mediaworker

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/realtime"
)

// scriptAdapter opens model sessions that stay live until closed, and hands
// each open's scope, request and sink to the test, so the test can play the
// vendor through the sink.
type scriptAdapter struct {
	caps   realtime.Capabilities
	opened chan scriptOpen
	// hold, when set, keeps each authorized Open from returning until it
	// is closed, from the holdFrom'th authorized Open on (every one when
	// zero); capacity bounds each new session's queue (scriptSession).
	hold     chan struct{}
	holdFrom int64
	sent     atomic.Int64 // authorized Opens
	capacity int
	// warn, when set, is raised as each Open's warning before it returns.
	warn string
	// blockVideo, when set, holds every WriteVideo until it is closed or
	// the session ends.
	blockVideo chan struct{}
	// unsent, when set, runs at each Open before Authorize: a failure it
	// returns ends that open with nothing sent.
	unsent func() *realtime.Failure
}

type scriptOpen struct {
	req        realtime.OpenRequest
	sink       realtime.Sink
	session    *scriptSession
	authorized time.Time // when Authorize passed: the create was sent
}

func newScriptAdapter(caps realtime.Capabilities) *scriptAdapter {
	return &scriptAdapter{caps: caps, opened: make(chan scriptOpen, 8)}
}

func (a *scriptAdapter) Name() string                        { return "script/v1" }
func (a *scriptAdapter) Capabilities() realtime.Capabilities { return a.caps }
func (a *scriptAdapter) Open(_ context.Context, req realtime.OpenRequest, sink realtime.Sink) (realtime.Session, error) {
	if a.unsent != nil {
		if f := a.unsent(); f != nil {
			return nil, f
		}
	}
	if err := req.Authorize(); err != nil {
		return nil, realtime.NewFailure(realtime.ReasonNetwork, "not_authorized")
	}
	authorized := time.Now()
	s := &scriptSession{done: make(chan struct{}), capacity: a.capacity, blockVideo: a.blockVideo}
	if a.warn != "" {
		sink.Event(req.Scope, realtime.Event{Kind: realtime.EventWarning, Warning: a.warn})
	}
	a.opened <- scriptOpen{req: req, sink: sink, session: s, authorized: authorized}
	if n := a.sent.Add(1); a.hold != nil && n >= a.holdFrom {
		<-a.hold
	}
	return s, nil
}

func (a *scriptAdapter) next(t *testing.T) scriptOpen {
	t.Helper()
	select {
	case o := <-a.opened:
		return o
	case <-time.After(10 * time.Second):
		t.Fatal("the host never opened a model session")
		return scriptOpen{}
	}
}

type scriptSession struct {
	once   sync.Once
	done   chan struct{}
	mu     sync.Mutex
	result realtime.Result
	audio  []realtime.Packet // caller audio handed to this session, in order
	at     []time.Time       // when each was accepted
	// capacity, when set, bounds the accepted packets not yet consumed; a
	// write past it is refused, as a full adapter queue refuses it.
	capacity, pending int
	refused           int

	video      []realtime.Packet // caller video handed to this session, in order
	blockVideo chan struct{}
}

func (s *scriptSession) WriteAudio(p realtime.Packet) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.capacity > 0 && s.pending >= s.capacity {
		s.refused++
		return false
	}
	s.pending++
	s.audio = append(s.audio, p)
	s.at = append(s.at, time.Now())
	return true
}

// consume empties the adapter queue.
func (s *scriptSession) consume() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pending = 0
}

// received is the caller audio handed to this session so far.
func (s *scriptSession) received() []realtime.Packet {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.audio)
}

func (s *scriptSession) WriteVideo(p realtime.Packet) bool {
	s.mu.Lock()
	s.video = append(s.video, p)
	s.mu.Unlock()
	if s.blockVideo != nil {
		select {
		case <-s.blockVideo:
		case <-s.done:
		}
	}
	return len(p.Payload) <= 1460 // as gptlive
}

// saw is the caller video handed to this session so far.
func (s *scriptSession) saw() []realtime.Packet {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.video)
}

func (s *scriptSession) Send(realtime.Command) error { return realtime.ErrUnsupported }
func (s *scriptSession) Close()                      { s.end(nil) }
func (s *scriptSession) Done() <-chan struct{}       { return s.done }
func (s *scriptSession) Result() realtime.Result     { s.mu.Lock(); defer s.mu.Unlock(); return s.result }
func (s *scriptSession) drop(f *realtime.Failure)    { s.end(f) }
func (s *scriptSession) end(f *realtime.Failure) {
	s.once.Do(func() {
		s.mu.Lock()
		s.result = realtime.Result{Failure: f}
		s.mu.Unlock()
		close(s.done)
	})
}
