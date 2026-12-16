// Package videodemo is a keyless Go agent that reports what it sees: a luma
// checksum of each picture it receives as VideoInput (ADR 0019). It calls no
// model provider. Gates compare the checksums with a reference decode of the
// frames the caller sent.
package videodemo

import (
	"context"
	"encoding/binary"
	"hash/fnv"
	"image"
	"maps"
	"sync"
	"time"

	agent "github.com/relaishq/relais/pkg/agent/v2"
)

// Name is the demo agent's registration name.
const Name = "video-demo/v1"

// Bounds of the diagnostics a Log keeps.
const (
	maxSessions = 128
	maxPictures = 8192
)

// Picture is one VideoInput the agent handled.
type Picture struct {
	Worker         string            `json:"worker"`
	SSRC           uint32            `json:"ssrc"`
	Timestamp      uint32            `json:"timestamp"`
	Index          uint64            `json:"index"`
	Width          int               `json:"width"`
	Height         int               `json:"height"`
	Luma           uint64            `json:"luma"`
	Keyframe       bool              `json:"keyframe"`
	FirstAfterWait bool              `json:"first_after_wait"`
	ArrivedAt      time.Time         `json:"arrived_at"`
	DispatchedAt   time.Time         `json:"dispatched_at"`
	Skipped        map[string]uint64 `json:"skipped,omitempty"`
}

// Luma is a checksum of the visible luma plane: FNV-1a over its rows.
func Luma(p *image.YCbCr) uint64 {
	h := fnv.New64a()
	w, rows := p.Rect.Dx(), p.Rect.Dy()
	for y := range rows {
		start := p.YOffset(p.Rect.Min.X, p.Rect.Min.Y+y)
		_, _ = h.Write(p.Y[start : start+w])
	}
	return h.Sum64()
}

// LumaI420 is Luma of a packed I420 picture of the given size.
func LumaI420(i420 []byte, width, height int) uint64 {
	return Luma(&image.YCbCr{Y: i420[:width*height], YStride: width, Rect: image.Rect(0, 0, width, height), SubsampleRatio: image.YCbCrSubsampleRatio420})
}

// Log keeps the pictures demo agents handled, by session, in a bounded
// memory diagnostic. Its methods are safe for concurrent use.
type Log struct {
	// Sink, when set, also receives each recorded picture, for a diagnostic
	// that must outlive the worker process: a gate in another process reads
	// it and survives a SIGKILL of this one. It must return promptly.
	Sink func(session string, p Picture)

	mu       sync.Mutex
	sessions map[string][]Picture
	order    []string
}

// Factory returns the demo agent for worker, recording into l.
func (l *Log) Factory(worker string) agent.Factory {
	return func(args agent.FactoryArgs) agent.Agent {
		return &demoAgent{log: l, worker: worker, session: args.SessionID}
	}
}

// Add records a picture handled for a session, then passes it to Sink.
func (l *Log) Add(session string, p Picture) {
	l.record(session, p)
	if l.Sink != nil {
		l.Sink(session, p)
	}
}

func (l *Log) record(session string, p Picture) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.sessions == nil {
		l.sessions = map[string][]Picture{}
	}
	seen, ok := l.sessions[session]
	if !ok {
		if len(l.order) == maxSessions {
			delete(l.sessions, l.order[0])
			l.order = l.order[1:]
		}
		l.order = append(l.order, session)
	}
	if len(seen) < maxPictures {
		l.sessions[session] = append(seen, p)
	}
}

// Pictures returns a copy of the pictures handled for a session.
func (l *Log) Pictures(session string) []Picture {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]Picture(nil), l.sessions[session]...)
}

// demoAgent records each picture. Its state is the count of pictures it has
// handled, so a resumed tenure continues the count.
type demoAgent struct {
	log             *Log
	worker, session string
	handled         uint64
}

func (a *demoAgent) Handle(_ context.Context, e agent.Event) (agent.Effects, error) {
	if e.Kind != agent.VideoInput {
		return agent.Effects{}, nil
	}
	v := e.Video
	a.handled++
	a.log.Add(a.session, Picture{Worker: a.worker, SSRC: v.Track.SSRC, Timestamp: v.Timestamp, Index: v.Index,
		Width: v.Picture.Rect.Dx(), Height: v.Picture.Rect.Dy(), Luma: Luma(v.Picture), Keyframe: v.Keyframe,
		FirstAfterWait: v.FirstAfterWait, ArrivedAt: v.ArrivedAt, DispatchedAt: e.At, Skipped: maps.Clone(v.Skipped)})
	return agent.Effects{}, nil
}

func (a *demoAgent) Save(context.Context) (agent.State, error) {
	return agent.State{Version: 1, Bytes: binary.BigEndian.AppendUint64(nil, a.handled)}, nil
}

func (a *demoAgent) Restore(_ context.Context, s agent.State) error {
	if s.Version > 1 || (len(s.Bytes) != 0 && len(s.Bytes) != 8) {
		return agent.ErrIncompatibleAgent
	}
	if len(s.Bytes) == 8 {
		a.handled = binary.BigEndian.Uint64(s.Bytes)
	}
	return nil
}
