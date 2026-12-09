package packettrace

import (
	"bytes"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

func fixture(t *testing.T, owners [3]Source, gap Hop) *Archive {
	t.Helper()
	return pathFixture(t, owners[:], []uint32{1, 3, 2}, 2, gap)
}
func pathFixture(t *testing.T, owners []Source, observed []uint32, lost uint32, gap Hop) *Archive {
	t.Helper()
	j := NewJournal()
	w := map[Source]*Writer{}
	for s := Application; s <= ReplacementOne; s++ {
		w[s] = j.Open(s)
	}
	// Arrival order differs from write order. Both timestamp and sequence wrap.
	for _, ord := range observed {
		h := Header{77, uint16(65534 + ord), 0xffffff00 + ord*160}
		echo := Header{81, h.Seq + 7, h.TS + 800}
		for hop := Packetized; hop <= SampleWritten; hop++ {
			if ord == lost && hop >= gap && hop != SampleWritten {
				continue
			}
			e := Event{Flow: 23000, Hop: hop, Header: h}
			if hop >= WorkerOut {
				e.Header = echo
			}
			s := Application
			switch hop {
			case CallerIn, CallerOut:
				s = Caller
			case WorkerIn, WorkerOut:
				s = owners[ord-1]
			case RelayPublicIn, RelayPrivateOut, RelayPrivateIn, RelayPublicOut:
				s = RelayTwo
			default:
				e.Call = 3
			}
			if hop == Packetized || hop == Matched || hop == SampleWritten {
				e.Ordinal = ord
				e.SentAt = int64(ord) * 20
			}
			if s != Application {
				w[s].Account(Stats{Packets: 1})
			}
			w[s].Add(e)
		}
	}
	for _, s := range w {
		s.Account(Stats{Reads: 1})
		s.Close()
	}
	a := j.Archive()
	a.Calls = []Delivery{{3, len(owners), 1, []int64{int64(lost) * 20}}}
	return a
}
func TestAdjacentHopRequiresCompleteReanchoredPath(t *testing.T) {
	for _, tc := range []struct {
		name        string
		owners      [3]Source
		change      func(*Archive)
		last, first string
	}{
		{"wrap-reorder-replacement", [3]Source{ReplacementOne, ReplacementOne, ReplacementOne}, nil, "caller-ingress", "socket-read"},
		{"owner-transition", [3]Source{WorkerOne, ReplacementOne, ReplacementOne}, nil, "", ""},
		{"missing-chunk", [3]Source{WorkerOne, WorkerOne, WorkerOne}, func(a *Archive) { s := a.Streams[Caller-1]; s.Chunks = nil }, "", ""},
		{"overflow", [3]Source{WorkerOne, WorkerOne, WorkerOne}, func(a *Archive) { a.Streams[WorkerOne-1].Stats.KernelDrops++ }, "", ""},
		{"replay", [3]Source{WorkerOne, WorkerOne, WorkerOne}, func(a *Archive) {
			s := a.Streams[WorkerOne-1]
			c := &s.Chunks[0]
			e := c.Events[len(c.Events)-1]
			c.Events = append(c.Events, e)
			s.Stats.Packets++
			s.Records++
		}, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := fixture(t, tc.owners, SocketRead)
			if tc.change != nil {
				tc.change(a)
			}
			var data bytes.Buffer
			require.NoError(t, a.Write(&data))
			a, err := Read(&data)
			require.NoError(t, err)
			s := Analyze(a)[0]
			require.Equal(t, tc.last, s.Findings[0].LastPresent)
			require.Equal(t, tc.first, s.Findings[0].FirstAbsent)
		})
	}
}
func TestJournalCapKeepsFinalIncompleteReceipt(t *testing.T) {
	j := NewJournal()
	j.limit = chunkSize + 1
	w := j.Open(Caller)
	for range chunkSize + 3 {
		w.Add(Event{Hop: CallerOut, Flow: 99})
	}
	w.Close()
	s := j.Archive().Streams[0]
	require.Len(t, s.Chunks, 2)
	require.Equal(t, 2, s.Chunks[1].Sequence)
	require.EqualValues(t, 2, s.Stats.CapHits)
	require.Positive(t, s.Final)
}
func TestGapInsideCallerAndLaterContradiction(t *testing.T) {
	a := fixture(t, [3]Source{WorkerTwo, WorkerTwo, WorkerTwo}, TrackRead)
	require.Equal(t, "socket-read", Analyze(a)[0].Findings[0].LastPresent)
	c := &a.Streams[Caller-1].Chunks[0]
	c.Events = slices.Delete(c.Events, len(c.Events)-1, len(c.Events))
	a.Streams[Caller-1].Stats.Packets--
	a.Streams[Caller-1].Records--
	require.Equal(t, "unlocalized", Analyze(a)[0].Findings[0].Result)
}

func TestCleanKernelCountersNeedAnEndToEndWitness(t *testing.T) {
	a := fixture(t, [3]Source{WorkerOne, WorkerOne, WorkerOne}, SocketRead)
	s := a.Streams[Caller-1]
	s.Chunks = nil
	s.ChunkCount = 0
	s.Stats.Packets = 0
	s.Records = 0
	require.True(t, a.Complete(), "all declared chunks arrived")
	r := Analyze(a)[0]
	require.True(t, r.Incomplete)
	require.Zero(t, r.Localized)
}
func TestMissingReplacementAndCapWithholdLocalization(t *testing.T) {
	a := fixture(t, [3]Source{WorkerOne, WorkerOne, WorkerOne}, SocketRead)
	a.Streams = a.Streams[:len(a.Streams)-1]
	require.True(t, Analyze(a)[0].Incomplete)
	a = fixture(t, [3]Source{WorkerOne, WorkerOne, WorkerOne}, SocketRead)
	a.Streams[0].Stats.CapHits = 1
	r := Analyze(a)[0]
	require.True(t, r.Incomplete)
	require.Equal(t, "unlocalized", r.Findings[0].Result)
}

func TestShortSocketWriteIsAnAttempt(t *testing.T) {
	a := fixture(t, [3]Source{WorkerOne, WorkerOne, WorkerOne}, CallerOut)
	s := a.Streams[Application-1]
	events := s.Chunks[0].Events
	for n := range events {
		if events[n].Hop == SocketWrite && events[n].Seq == 0 {
			events[n].Length = 32
			events[n].Bytes = 2
		}
	}
	f := Analyze(a)[0].Findings[0]
	require.Equal(t, "packetized", f.LastPresent)
	require.Equal(t, "socket-write", f.FirstAbsent)
}

func TestNewOwnerReanchorsAfterPriorOwner(t *testing.T) {
	a := pathFixture(t, []Source{WorkerOne, WorkerOne, ReplacementOne, ReplacementOne, ReplacementOne}, []uint32{1, 2, 3, 5, 4}, 4, WorkerOut)
	f := Analyze(a)[0].Findings[0]
	require.EqualValues(t, 4, f.Ordinal)
	require.Equal(t, "worker-ingress", f.LastPresent)
	require.Equal(t, "worker-egress", f.FirstAbsent)
	require.Equal(t, ReplacementOne, f.LastSource)
	require.Equal(t, ReplacementOne, f.FirstSource)
}
