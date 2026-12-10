package packettrace

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPublicSchemaRejectsPrivateFieldsAndDamagedGzip(t *testing.T) {
	var out bytes.Buffer
	z := gzip.NewWriter(&out)
	_, err := z.Write([]byte(`{"Version":1,"Streams":[],"payload":"private"}`))
	require.NoError(t, err)
	require.NoError(t, z.Close())
	_, err = Read(&out)
	require.Error(t, err)
	out.Reset()
	a := fixture(t, [3]Source{WorkerOne, WorkerOne, WorkerOne}, SocketRead)
	require.NoError(t, a.Write(&out))
	_, err = Read(bytes.NewReader(out.Bytes()[:out.Len()-3]))
	require.Error(t, err)
}
func TestFinalApplicationReceiptDetectsMissingEvent(t *testing.T) {
	a := fixture(t, [3]Source{WorkerOne, WorkerOne, WorkerOne}, SocketRead)
	c := &a.Streams[Application-1].Chunks[0]
	c.Events = c.Events[1:]
	r := Analyze(a)[0]
	require.True(t, r.Incomplete)
	require.Zero(t, r.Localized)
}

func TestStatisticsReadsAccumulateAcrossChunkBoundaries(t *testing.T) {
	j := NewJournal()
	w := j.Open(Caller)
	w.Account(Stats{Reads: 1, Packets: chunkSize, KernelDrops: 2})
	for range chunkSize + 1 {
		w.Add(Event{Hop: CallerIn, Flow: 33})
	}
	w.Account(Stats{Reads: 1, Packets: 5, KernelDrops: 1})
	w.Close()
	s := j.Archive().Streams[0]
	require.EqualValues(t, chunkSize, s.Chunks[0].Stats.Packets)
	require.EqualValues(t, 2, s.Chunks[0].Stats.KernelDrops)
	require.Equal(t, Stats{Reads: 2, Packets: chunkSize + 5, KernelDrops: 3}, s.Stats)
	require.Equal(t, s.Stats, s.Chunks[1].Stats)
}

func TestEventBudgetFitsTwoRehearsals(t *testing.T) {
	// Widest accepted values, including the signed recorder time.
	e := Event{Header: Header{math.MaxUint32, math.MaxUint16, math.MaxUint32},
		At: math.MaxInt64, Hop: SocketRead, Flow: math.MaxUint16, Call: 5,
		Ordinal: math.MaxUint32, Length: math.MaxUint16, Bytes: math.MaxUint16,
		ErrorCode: 3, SentAt: math.MinInt64}
	raw, err := json.Marshal(e)
	require.NoError(t, err)
	require.LessOrEqual(t, len(raw)+1, 160, "JSON event plus array separator")
	require.GreaterOrEqual(t, maxEvents, 830000, "about twice a 423,000-event job")
	require.LessOrEqual(t, maxEvents*160+(1<<20), MaxBytes)
}

func TestFinalizedArchiveIgnoresLateCallerReceipts(t *testing.T) {
	j := NewJournal()
	w := j.Open(Application)
	e := Event{Hop: Packetized, Flow: 17, Call: 1, Ordinal: 1}
	w.Add(e)
	w.Close()
	a := j.Archive()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 1024 {
			w.Add(e)
		}
	}()
	err := a.Write(io.Discard)
	<-done
	require.NoError(t, err)
	require.EqualValues(t, 1, a.Streams[0].Records)
	require.Zero(t, a.Streams[0].Stats.UserDrops)
}

func TestArchiveRejectsInvalidStreamAndEventFields(t *testing.T) {
	for _, tc := range []struct {
		name       string
		invalidate func(*Stream, *Event)
	}{
		{"unknown-source", func(s *Stream, _ *Event) { s.Source = 31 }},
		{"invalid-window", func(s *Stream, _ *Event) { s.Ready, s.Final = 2, 1 }},
		{"excessive-chunks", func(s *Stream, _ *Event) { s.ChunkCount = maxEvents }},
		{"before-ready", func(s *Stream, e *Event) { e.At = s.Ready - 1 }},
		{"after-final", func(s *Stream, e *Event) { e.At = s.Final + 1 }},
		{"missing-call", func(_ *Stream, e *Event) { e.Call = 0 }},
		{"invalid-flow", func(_ *Stream, e *Event) { e.Flow = 0 }},
		{"wrong-hop", func(_ *Stream, e *Event) { e.Hop = WorkerIn }},
		{"non-socket-error", func(_ *Stream, e *Event) { e.ErrorCode = 2 }},
		{"unknown-error", func(_ *Stream, e *Event) { e.Hop = SocketRead; e.ErrorCode = 4 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := fixture(t, [3]Source{WorkerOne, WorkerOne, WorkerOne}, SocketRead)
			s := a.Streams[0]
			tc.invalidate(s, &s.Chunks[0].Events[0])
			require.Error(t, a.Validate())
		})
	}
}
