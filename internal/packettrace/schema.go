// Package packettrace records the fixed media path of the worker rehearsal.
// Only typed header fields cross the capture boundary.
package packettrace

import (
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"time"
)

const (
	MaxBytes  = 128 << 20
	chunkSize = 512
	// Budget 160 bytes per JSON event including its separator. Reserve
	// another MiB for chunk metadata, stream receipts and delivery summaries.
	maxEvents = (MaxBytes - (1 << 20)) / 160
)

type Hop uint8

const (
	Packetized Hop = iota + 1
	SocketWrite
	CallerOut
	RelayPublicIn
	RelayPrivateOut
	WorkerIn
	WorkerOut
	RelayPrivateIn
	RelayPublicOut
	CallerIn
	SocketRead
	TrackRead
	Matched
	SampleWritten
)

type Source uint8

const (
	Application Source = iota + 1
	Caller
	RelayOne
	RelayTwo
	WorkerOne
	WorkerTwo
	ReplacementOne
)

type Header struct {
	SSRC uint32 `json:"s"`
	Seq  uint16 `json:"q"`
	TS   uint32 `json:"t"`
}
type Event struct {
	Header
	At        int64  `json:"at"` // nanoseconds on the runner's monotonic clock
	Hop       Hop    `json:"h"`
	Flow      uint16 `json:"f"`           // caller UDP port, including on the private leg
	Call      uint8  `json:"c,omitempty"` // A1..A3 = 1..3, B1..B2 = 4..5
	Ordinal   uint32 `json:"o,omitempty"`
	Length    uint16 `json:"l,omitempty"`
	Bytes     uint16 `json:"n,omitempty"`
	ErrorCode uint8  `json:"e,omitempty"` // 0 OK, 1 closed, 2 timeout, 3 other
	SentAt    int64  `json:"w,omitempty"` // recorder-local send time, joins the judge's loss list
}
type Stats struct {
	Reads, Packets, KernelDrops, UserDrops, ParseFailures, CapHits uint64
}

func (s Stats) clean() bool { return s.KernelDrops|s.UserDrops|s.ParseFailures|s.CapHits == 0 }

type Chunk struct {
	Sequence int
	Events   []Event
	Stats    Stats // cumulative at the checkpoint
}
type Stream struct {
	ReceiveBufferBytes int `json:"receiveBufferBytes,omitempty"` // effective Linux SO_RCVBUF
	Source             Source
	Ready, Final       int64
	ChunkCount         int
	Records            uint64
	Chunks             []Chunk
	Stats              Stats
}
type Delivery struct {
	Call          uint8
	Settled, Lost int
	LostAt        []int64
}
type Archive struct {
	Version  int
	Expected uint32 // one bit per source required by the deployment
	Streams  []*Stream
	Calls    []Delivery
}

// Journal has one memory budget across all interfaces and caller callbacks.
// Append is synchronous. There is no lossy userspace queue.
type Journal struct {
	mu           sync.Mutex
	origin       time.Time
	archive      Archive
	count, limit int
}

func NewJournal() *Journal {
	return &Journal{origin: time.Now(), archive: Archive{Version: 1, Expected: (1 << (WorkerTwo + 1)) - 2}, limit: maxEvents}
}

type Writer struct {
	j *Journal
	s *Stream
}

// Expect preserves a missing source even when the socket cannot be armed.
func (j *Journal) Expect(source Source) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.archive.Expected |= 1 << source
}
func (j *Journal) Open(source Source) *Writer { return j.open(source, 0) }
func (j *Journal) open(source Source, receiveBufferBytes int) *Writer {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.archive.Expected |= 1 << source
	s := &Stream{Source: source, ReceiveBufferBytes: receiveBufferBytes, Ready: time.Since(j.origin).Nanoseconds() + 1}
	j.archive.Streams = append(j.archive.Streams, s)
	return &Writer{j, s}
}
func (w *Writer) Add(e Event) {
	j, s := w.j, w.s
	j.mu.Lock()
	defer j.mu.Unlock()
	if s.Final != 0 {
		// The published interval ended at Close. Late caller callbacks can
		// neither append to it nor change its final receipt.
		return
	}
	if j.count >= j.limit {
		s.Stats.CapHits++
		return
	}
	if len(s.Chunks) == 0 || len(s.Chunks[len(s.Chunks)-1].Events) == chunkSize {
		s.ChunkCount++
		s.Chunks = append(s.Chunks, Chunk{Sequence: s.ChunkCount, Events: make([]Event, 0, chunkSize)})
	}
	c := &s.Chunks[len(s.Chunks)-1]
	e.At = time.Since(j.origin).Nanoseconds() + 1
	c.Events = append(c.Events, e)
	c.Stats = s.Stats
	j.count++
	s.Records++
}
func (w *Writer) Account(delta Stats) {
	w.j.mu.Lock()
	defer w.j.mu.Unlock()
	s := &w.s.Stats
	s.Reads += delta.Reads
	s.Packets += delta.Packets
	s.KernelDrops += delta.KernelDrops
	s.ParseFailures += delta.ParseFailures
	if n := len(w.s.Chunks); n > 0 {
		w.s.Chunks[n-1].Stats = *s
	}
}
func (w *Writer) Close() {
	w.j.mu.Lock()
	defer w.j.mu.Unlock()
	w.s.Final = time.Since(w.j.origin).Nanoseconds() + 1
}

func (j *Journal) RecordDelivery(d Delivery) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.archive.Calls = append(j.archive.Calls, d)
}

// Archive can be read after finalizing the writers and delivery inventory.
func (j *Journal) Archive() *Archive { return &j.archive }

func validSource(s Source, h Hop) bool {
	switch h {
	case Packetized, SocketWrite, SocketRead, TrackRead, Matched, SampleWritten:
		return s == Application
	case CallerOut, CallerIn:
		return s == Caller
	case RelayPublicIn, RelayPrivateOut, RelayPrivateIn, RelayPublicOut:
		return s == RelayOne || s == RelayTwo
	case WorkerIn, WorkerOut:
		return s >= WorkerOne && s < 32
	}
	return false
}

var errSchema = errors.New("invalid packet trace")

func (s *Stream) validReceipt(expected uint32) bool {
	expectedSource := s.Source >= Application && s.Source < 32 && expected&(1<<s.Source) != 0
	validWindow := s.Ready > 0 && (s.Final == 0 || s.Final >= s.Ready)
	boundedChunks := s.ChunkCount >= 0 && s.ChunkCount <= maxEvents/chunkSize+32
	validBuffer := s.ReceiveBufferBytes >= 0 && (s.Source != Application || s.ReceiveBufferBytes == 0)
	return expectedSource && validWindow && boundedChunks && validBuffer
}
func (s *Stream) validEvent(e Event, previous int64) bool {
	validError := e.ErrorCode == 0 || (e.ErrorCode <= 3 && (e.Hop == SocketRead || e.Hop == SocketWrite))
	withinWindow := e.At >= previous && (s.Final == 0 || e.At <= s.Final)
	validFlow := e.Flow != 0 && e.Call <= 5 && (s.Source == Application) == (e.Call != 0)
	return validError && withinWindow && validFlow && validSource(s.Source, e.Hop)
}

func (a *Archive) Validate() error {
	if a.Version != 1 || a.Expected&1 != 0 || len(a.Streams) > 31 || len(a.Calls) > 5 {
		return errSchema
	}
	seen := map[Source]bool{}
	total := 0
	for _, s := range a.Streams {
		if s == nil || seen[s.Source] || !s.validReceipt(a.Expected) {
			return errSchema
		}
		seen[s.Source] = true
		prev := 0
		at := s.Ready
		for _, c := range s.Chunks {
			if c.Sequence <= prev || c.Sequence > s.ChunkCount || len(c.Events) == 0 || len(c.Events) > chunkSize {
				return errSchema
			}
			prev = c.Sequence
			total += len(c.Events)
			for _, e := range c.Events {
				if !s.validEvent(e, at) {
					return errSchema
				}
				at = e.At
			}
		}
	}
	if total > maxEvents {
		return errSchema
	}
	var calls [6]bool
	for _, c := range a.Calls {
		uniqueCall := c.Call >= 1 && c.Call <= 5 && !calls[c.Call]
		validCounts := len(c.LostAt) <= c.Lost && c.Lost <= c.Settled && len(c.LostAt) <= 4096
		if !uniqueCall || !validCounts {
			return errSchema
		}
		calls[c.Call] = true
	}
	return nil
}
func (a *Archive) Complete() bool {
	if a.Validate() != nil {
		return false
	}
	var observed uint32
	const initial = (1 << (WorkerTwo + 1)) - 2
	for _, s := range a.Streams {
		observed |= 1 << s.Source
		if s.Final == 0 || !s.Stats.clean() || len(s.Chunks) != s.ChunkCount {
			return false
		}
		var count uint64
		for _, c := range s.Chunks {
			if !c.Stats.clean() {
				return false
			}
			count += uint64(len(c.Events))
		}
		if count != s.Records || s.Source != Application && (s.Stats.Reads == 0 || count != s.Stats.Packets) {
			return false
		}
	}
	return observed == a.Expected && observed&initial == initial
}

func (a *Archive) Write(w io.Writer) error {
	if err := a.Validate(); err != nil {
		return err
	}
	z := gzip.NewWriter(w)
	if err := json.NewEncoder(z).Encode(a); err != nil {
		return err
	}
	return z.Close()
}
func Read(r io.Reader) (*Archive, error) {
	z, err := gzip.NewReader(r)
	if err != nil {
		return nil, err
	}
	defer z.Close()
	l := &io.LimitedReader{R: z, N: MaxBytes + 1}
	d := json.NewDecoder(l)
	d.DisallowUnknownFields()
	var a Archive
	if err = d.Decode(&a); err != nil {
		return nil, err
	}
	if d.Decode(new(any)) != io.EOF || l.N <= 0 {
		return nil, errSchema
	}
	return &a, a.Validate()
}
