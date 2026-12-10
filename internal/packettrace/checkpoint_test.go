package packettrace

import (
	"math"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRetiredWorkerDoesNotHideReplacementLoss(t *testing.T) {
	for _, name := range []string{"complete", "retired-no-final"} {
		t.Run(name, func(t *testing.T) {
			f, err := os.Open("testdata/" + name + ".json.gz")
			require.NoError(t, err)
			defer f.Close()
			a, err := Read(f)
			require.NoError(t, err)
			r := Analyze(a)[0]
			require.Equal(t, 1, r.Localized)
			require.Equal(t, "caller-ingress", r.Findings[0].LastPresent)
			require.Equal(t, "socket-read", r.Findings[0].FirstAbsent)
		})
	}
}

// Each call has a distinct flow and a missing second echo. The first chunk
// carries all headers, including both matched neighbors. A quiet checkpoint
// follows before delivery closes. Losing it also loses evidence about late
// or reordered returns.
func checkpointCalls(t *testing.T) *Archive {
	a := &Archive{Version: 2, Expected: 1<<(ReplacementOne+1) - 2}
	for s := Application; s <= ReplacementOne; s++ {
		a.Streams = append(a.Streams, &Stream{Source: s, Ready: 1, Clock: &ClockOffset{}})
	}
	for call, owner := range []Source{WorkerOne, ReplacementOne, ReplacementOne} {
		input := fixture(t, [3]Source{owner, owner, owner}, SocketRead)
		id := uint8(call + 1)
		start := int64(1000*call + 1)
		d := input.Calls[0]
		d.Call, d.Through = id, start+850
		a.Calls = append(a.Calls, d)
		for idx, s := range a.Streams {
			for part := 0; part < 2; part++ {
				from, to := start+int64(part)*500, start+int64(part+1)*500
				c := Chunk{Sequence: s.ChunkCount + 1, Window: &Window{Start: from, End: to, Before: s.Stats,
					RecordsBefore: s.Records, StartDrained: true, EndDrained: true}}
				if part == 0 {
					for _, chunk := range input.Streams[idx].Chunks {
						for _, e := range chunk.Events {
							e.Flow += uint16(call)
							if e.Call != 0 {
								e.Call = id
							}
							e.At = from + int64(len(c.Events)+1)
							c.Events = append(c.Events, e)
						}
					}
				}
				s.Records += uint64(len(c.Events))
				if s.Source != Application {
					s.Stats.Reads++
					s.Stats.Packets += uint64(len(c.Events))
				}
				c.Window.RecordsThrough, c.Stats = s.Records, s.Stats
				s.Chunks = append(s.Chunks, c)
				s.ChunkCount++
				s.Final = to
			}
		}
	}
	require.NoError(t, a.Validate())
	return a
}

func TestOpenTailOnlyWithholdsLossOnRetiringPath(t *testing.T) {
	a := checkpointCalls(t)
	s := a.Streams[WorkerOne-1]
	// The host shipped its first chunk. All call 1's headers arrived, but
	// it disappeared before it could certify the rest of that call.
	s.Chunks = s.Chunks[:1]
	s.ChunkCount, s.Stats, s.Records = 1, s.Chunks[0].Stats, s.Chunks[0].Window.RecordsThrough
	s.Final = 0
	r := Analyze(a)
	require.Len(t, r, 3)
	require.Equal(t, []int{0, 1, 1}, []int{r[0].Localized, r[1].Localized, r[2].Localized})
	require.Equal(t, "unlocalized", r[0].Findings[0].Result)
	require.Equal(t, []Tail{{Source: WorkerOne, After: s.Chunks[0].Window.End}}, r[2].UncoveredTails)
	require.True(t, r[0].Incomplete)
	require.False(t, r[2].Incomplete)
	// Without Final a clean durable checkpoint can still cover an earlier loss.
	a.Calls[0].Through = s.Chunks[0].Window.End
	require.Equal(t, 1, Analyze(a)[0].Localized)
}

func TestRelayCheckpointDamageOnlyWithholdsOverlappingLoss(t *testing.T) {
	for _, kind := range []string{"missing", "kernel", "user", "parse", "cap"} {
		t.Run(kind, func(t *testing.T) {
			a := checkpointCalls(t)
			s := a.Streams[RelayTwo-1]
			if kind == "missing" {
				s.Chunks = append(s.Chunks[:3], s.Chunks[4:]...)
			} else {
				add := func(stats *Stats) {
					switch kind {
					case "kernel":
						stats.KernelDrops++
						stats.Packets++
					case "user":
						stats.UserDrops++
					case "parse":
						stats.ParseFailures++
						stats.Packets++
					case "cap":
						stats.CapHits++
						stats.Packets++
					}
				}
				for n := 3; n < len(s.Chunks); n++ {
					add(&s.Chunks[n].Stats)
					if n > 3 {
						add(&s.Chunks[n].Window.Before)
					}
				}
				add(&s.Stats)
			}
			require.NoError(t, a.Validate())
			r := Analyze(a)
			require.Equal(t, []int{1, 0, 1}, []int{r[0].Localized, r[1].Localized, r[2].Localized})
			require.Equal(t, "unlocalized", r[1].Findings[0].Result)
		})
	}
}

func TestClockBoundWidensBothEdgesAndUnknownClockWithholdsLoss(t *testing.T) {
	a := checkpointCalls(t)
	s := a.Streams[RelayTwo-1]
	const shift = 17000
	s.Ready += shift
	s.Final += shift
	for i := range s.Chunks {
		c := &s.Chunks[i]
		c.Window.Start += shift
		c.Window.End += shift
		for j := range c.Events {
			c.Events[j].At += shift
		}
	}
	s.Clock = nil
	r := Analyze(a)[1]
	require.Zero(t, r.Localized)
	require.True(t, r.Incomplete)
	s.Clock = &ClockOffset{OffsetNS: -shift}
	require.Equal(t, 1, Analyze(a)[1].Localized)
	s.Chunks = append(s.Chunks[:2], s.Chunks[3:]...)
	a.Calls[2].Through = 2999
	s.Clock.UncertaintyNS = 3
	// The end alone exceeds the last relay checkpoint.
	require.Zero(t, Analyze(a)[2].Localized)
	s.Clock.UncertaintyNS = 2
	require.Equal(t, 1, Analyze(a)[2].Localized)
	// The start alone precedes the remaining interval.
	s.Chunks = append(s.Chunks[:2], s.Chunks[3:]...)
	a.Calls[2].Through = 2850
	s.Clock.UncertaintyNS = 100
	require.Zero(t, Analyze(a)[2].Localized)
	_, ok := (ClockOffset{OffsetNS: math.MinInt64}).local(interval{1, 3})
	require.False(t, ok)
}

func TestCheckpointSealsQuietAndFullChunksAndRetriesImmutableBytes(t *testing.T) {
	j := NewCheckpointJournal()
	w := j.Open(Application)
	add := func() { w.Add(Event{Call: 1, Flow: 10, Hop: SocketRead}) }
	for range chunkSize + 1 {
		add()
	}
	first, ok := j.Checkpoint(Application, 1)
	require.True(t, ok)
	require.Len(t, first.Chunks[0].Events, chunkSize)
	second, ok := j.Checkpoint(Application, 2)
	require.True(t, ok)
	require.Len(t, second.Chunks[0].Events, 1)
	quiet, ok := j.Checkpoint(Application, 3)
	require.True(t, ok)
	require.Empty(t, quiet.Chunks[0].Events)
	require.GreaterOrEqual(t, quiet.Chunks[0].Window.Start, second.Chunks[0].Window.End)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range chunkSize * 4 {
			add()
		}
		w.Close()
	}()
	for range 20 {
		copy, ok := j.Checkpoint(Application, 1)
		require.True(t, ok)
		require.Equal(t, first, copy)
		copy.Chunks[0].Events[0].Flow = 99
		copy.Chunks[0].Window.Start = 0
	}
	<-done
	s := j.Archive().Streams[0]
	last, ok := j.Checkpoint(Application, s.ChunkCount)
	require.True(t, ok)
	require.Equal(t, s.Final, last.Final)
	require.Equal(t, s.Records, last.Records)
	_, ok = j.Checkpoint(Application, s.ChunkCount+1)
	require.False(t, ok)
	require.NoError(t, j.Archive().Validate())
}

func TestPendingSocketCannotCertifyAnUnshippedDatagram(t *testing.T) {
	j := NewCheckpointJournal()
	next := Stats{Reads: 1, Packets: 2}
	w := j.open(Caller, 1024, func() Stats { delta := next; next = Stats{Reads: 1}; return delta })
	w.Add(Event{Flow: 2, Hop: CallerIn})
	first, ok := j.Checkpoint(Caller, 1)
	require.True(t, ok)
	require.False(t, first.Chunks[0].Window.EndDrained)
	windows, last := certified(&first)
	require.Empty(t, windows)
	require.Zero(t, last)
	w.Add(Event{Flow: 2, Hop: CallerIn})
	w.Close()
	s := j.Archive().Streams[0]
	require.NoError(t, j.Archive().Validate())
	windows, last = certified(s)
	require.Equal(t, []interval{{s.Ready, s.Chunks[1].Window.End}}, windows)
	require.Equal(t, 2, last)
}

func TestCheckpointReaderRejectsContradictoryBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Chunk)
	}{
		{"reversed window", func(c *Chunk) { c.Window.End = c.Window.Start - 1 }},
		{"counter discontinuity", func(c *Chunk) { c.Window.Before.Reads++ }},
		{"record inventory", func(c *Chunk) { c.Window.RecordsThrough++ }},
		{"drain discontinuity", func(c *Chunk) { c.Window.StartDrained = false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := checkpointCalls(t)
			tc.change(&a.Streams[RelayTwo-1].Chunks[1])
			require.Error(t, a.Validate())
		})
	}
}

func TestCheckpointMetadataBudgetRecordsUncoveredTail(t *testing.T) {
	j := NewCheckpointJournal()
	w := j.Open(Application)
	j.chunks = maxCheckpoints - 1
	_, ok := j.Checkpoint(Application, 1)
	require.True(t, ok)
	w.Add(Event{Call: 1, Flow: 1, Hop: SocketRead})
	w.Close()
	last, ok := j.Checkpoint(Application, 1)
	require.True(t, ok)
	require.Positive(t, last.Final)
	require.Positive(t, last.Stats.CapHits)
	require.Zero(t, last.Chunks[0].Stats.CapHits)
	require.False(t, j.Archive().Complete())
}

func TestUnknownIngressRequiresCoverageOfPossibleReceivers(t *testing.T) {
	for _, tc := range []struct {
		gap       Hop
		alternate Source
	}{
		{WorkerIn, WorkerTwo}, {RelayPublicIn, RelayOne}, {RelayPrivateIn, RelayOne},
	} {
		a := fixture(t, [3]Source{WorkerOne, WorkerOne, WorkerOne}, tc.gap)
		require.Equal(t, 1, Analyze(a)[0].Localized)
		a.Streams[tc.alternate-1].Final = 0
		r := Analyze(a)[0]
		require.Zero(t, r.Localized)
		require.True(t, r.Findings[0].Incomplete)
	}
}

func TestMissingEarlierWriteDoesNotHideLaterAnchoredLoss(t *testing.T) {
	a := checkpointCalls(t)
	// The first and third flows belong to the same call. Their write
	// inventories use disjoint ordinals and recorder times.
	app := a.Streams[Application-1]
	for chunk := 0; chunk < 2; chunk++ {
		for n := range app.Chunks[chunk].Events {
			e := &app.Chunks[chunk].Events[n]
			e.Call = 3
			if e.Ordinal != 0 {
				e.Ordinal += 10
				e.SentAt += 1000
			}
		}
	}
	a.Calls = a.Calls[1:]
	a.Calls[1].Settled += 3
	a.Calls[1].Lost++
	a.Calls[1].LostAt = append([]int64{1040}, a.Calls[1].LostAt...)
	app.Chunks = app.Chunks[1:]
	require.NoError(t, a.Validate())
	r := Analyze(a)[1]
	require.True(t, r.Incomplete)
	require.Equal(t, "unlocalized", r.Findings[0].Result)
	require.Equal(t, "localized", r.Findings[1].Result)
}

func TestFinalReceiptDoesNotCoverMissingTrailingChunk(t *testing.T) {
	a := checkpointCalls(t)
	s := a.Streams[RelayTwo-1]
	s.Chunks = s.Chunks[:5]
	r := Analyze(a)
	require.Equal(t, 1, r[1].Localized)
	require.Zero(t, r[2].Localized)
	require.Equal(t, []Tail{{Source: RelayTwo, After: s.Chunks[4].Window.End, Until: s.Final}}, r[2].UncoveredTails)
}

func TestLossNeedsCoverageOfItsEarlierMappingAnchor(t *testing.T) {
	a := checkpointCalls(t)
	s := a.Streams[RelayTwo-1]
	// The relay's retained receipts include both complete matches. A missing
	// quiet chunk before the target write could conceal a replay of the first.
	c := &s.Chunks[4]
	c.Window.Start += 10
	for n := range c.Events {
		c.Events[n].At += 10
	}
	c.Sequence++
	s.Chunks[5].Sequence++
	s.ChunkCount++
	require.NoError(t, a.Validate())
	app := a.Streams[Application-1].Chunks[4]
	for _, e := range app.Events {
		if e.Hop == Packetized && e.Ordinal == 2 {
			require.Greater(t, e.At, c.Window.Start)
		}
	}
	r := Analyze(a)[2]
	require.Zero(t, r.Localized)
	require.True(t, r.Findings[0].Incomplete)
}
