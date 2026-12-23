// Package realtime is the vendor-neutral boundary between the media worker and
// a hosted realtime model (ADR 0021). An Adapter talks to one vendor; the core
// sees only declared formats, declared commands, normalized events and typed
// failures. No vendor names, URLs or event shapes belong in this package.
//
// Every packet, sink callback and close carries a Scope. The host drops any
// callback whose Scope is not the current one, so a late callback from an old
// model generation can never reach the caller.
package realtime

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

// Scope names one authorized model session: the call, the ownership lease
// epoch and the per-call model generation.
type Scope struct {
	Call       string
	Epoch      uint64
	Generation uint64
}

// Adapter opens model sessions at one vendor.
type Adapter interface {
	// Name is versioned and part of the registration identity, for example
	// "openai-gpt-live/v1".
	Name() string
	Capabilities() Capabilities
	// Open returns after the vendor is ready for media and commands, or with a
	// *Failure. Nothing is sent to the vendor's media path before Open returns.
	Open(ctx context.Context, req OpenRequest, sink Sink) (Session, error)
}

// Capabilities are fixed per adapter and checked once at worker startup.
type Capabilities struct {
	Input, Output AudioFormat
	Video         []VideoFormat // caller to model; empty means none
	Commands      []CommandKind // what Send accepts; others return ErrUnsupported
	History       HistoryLimits // vendor limits for OpenRequest.History
}

const (
	EncodingOpus = "opus"
	EncodingH264 = "h264"
	// FramingRTP carries RTP payloads on the 48 kHz Opus RTP clock (RFC 7587).
	FramingRTP = "rtp"
	// FramingRaw carries one codec packet per message with no RTP timing.
	FramingRaw = "raw"
)

type AudioFormat struct {
	Encoding  string          // v1: EncodingOpus only
	Framing   string          // FramingRTP or FramingRaw
	Durations []time.Duration // accepted or produced packet durations; empty means any valid Opus
	Channels  int             // 1 or 2: the encoded constraint, not the RTP clock
}

type VideoFormat struct {
	Encoding          string   // EncodingH264
	PacketizationMode int      // 1
	Profiles          []string // profile_idc and profile_iop pairs, e.g. "42e0"
	MaxLevel          string   // e.g. "1f"
}

type HistoryLimits struct{ MaxItems, MaxBytes int }

type Speaker string

const (
	SpeakerUser      Speaker = "user"
	SpeakerAssistant Speaker = "assistant"
)

// HistoryItem is one committed (or partial) utterance of saved text history.
type HistoryItem struct {
	Speaker    Speaker
	Text       string
	Generation uint64
	StartMS    int64
	Partial    bool
}

// MaxVendorSettingsBytes caps OpenRequest.Vendor.
const MaxVendorSettingsBytes = 4 << 10

type OpenRequest struct {
	Scope        Scope
	Instructions string
	History      []HistoryItem // committed, oldest first, already trimmed to Capabilities.History
	Video        *VideoFormat  // the call's fixed selection; nil means none
	Vendor       json.RawMessage
	// Authorize, when set, is called once, on the connection that carries
	// the vendor create request, immediately before its first byte is
	// written: after local setup such as ICE gathering, after the TCP
	// connection and TLS. A non-nil error means the adapter writes no
	// request and Open fails. The host rechecks its permit there and counts
	// the create as sent when it passes.
	Authorize func() error
}

type CommandKind string

const (
	CommandClose      CommandKind = "close"
	CommandTextAppend CommandKind = "text_append"
)

type Command struct {
	Kind CommandKind
	Text string
}

var (
	// ErrUnsupported is returned by Send for a command the adapter did not declare.
	ErrUnsupported = errors.New("realtime: command not supported by adapter")
	// ErrClosed is returned by Send after the session ended.
	ErrClosed = errors.New("realtime: session closed")
)

// Session is one live model session. WriteAudio never blocks. It reports
// whether the session took the packet: false when its queue is full or it is
// not live, so the host keeps the packet. WriteVideo may block while the
// model's network does, so that the host's video queue holds the backlog. It
// reports whether the packet was sent: false costs the model a keyframe. The
// host calls it from one writer, apart from audio and outside every lock.
type Session interface {
	WriteAudio(Packet) bool
	WriteVideo(Packet) bool
	Send(Command) error
	// Close ends the session gracefully. It can block up to the adapter's close
	// timeout, so never call it under a lock.
	Close()
	Done() <-chan struct{}
	// Result is valid after Done.
	Result() Result
}

// Sink receives model output. Every call carries the session's Scope; the host
// drops stale scopes. Calls may come from adapter goroutines and must not block.
type Sink interface {
	Audio(Scope, Packet)
	KeyframeRequest(Scope)
	Event(Scope, Event)
}

type Packet struct {
	Payload []byte // unchanged RTP payload or raw codec packet
	Seq     uint64 // extended sequence; meaningful only with Timing
	RTPTime uint32 // source RTP timestamp; meaningful only with Timing
	Timing  bool   // false for raw-framed packets; timing then comes from the Opus TOC
	Marker  bool
}

type EventKind string

const (
	EventReady        EventKind = "ready"
	EventTranscript   EventKind = "transcript"
	EventResponseDone EventKind = "response_done"
	// EventSpeechStarted: the vendor heard the caller start speaking. While
	// the model talks, that is a barge-in: the host flushes buffered model
	// audio (ADR 0021 "Bounds and generations").
	EventSpeechStarted EventKind = "speech_started"
	EventUsage         EventKind = "usage"
	EventWarning       EventKind = "warning"
	EventClosed        EventKind = "closed"
	EventVendor        EventKind = "vendor"
)

// Event is a normalized model event. Only the field named by Kind is set.
type Event struct {
	Kind              EventKind
	ProviderSessionID string // EventReady; opaque, never logged
	Transcript        *TranscriptFragment
	Usage             *Usage
	Warning           string   // EventWarning: an internal code only
	Failure           *Failure // EventClosed; nil after a requested close
	Vendor            *VendorEvent
}

type TranscriptFragment struct {
	Speaker    Speaker
	Text       string
	StartMS    int64
	EndMS      int64
	Cumulative bool // the text replaces the open utterance instead of appending
}

// WarningVideoRejected is the EventWarning of a model that refused the
// requested video: this session takes none, and its audio continues.
const WarningVideoRejected = "video_rejected"

// VendorEvent is opt-in and never interpreted by the core.
type VendorEvent struct {
	Type string
	Data json.RawMessage
}

type Usage struct {
	Seconds   float64
	Confirmed bool // false when the vendor's final usage never arrived
}

type Result struct {
	Failure *Failure // nil after a requested close that the vendor confirmed or that timed out cleanly
	Usage   Usage
}
