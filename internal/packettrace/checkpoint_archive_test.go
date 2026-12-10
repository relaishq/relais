package packettrace

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSevenIndependentJournalsAtOneSecondCadence(t *testing.T) {
	archive := &Archive{Version: 2, Expected: 1<<(ReplacementOne+1) - 2}
	for source := Application; source <= ReplacementOne; source++ {
		j := NewCheckpointJournal()
		w := j.open(source, 0, func() Stats { return Stats{Reads: 1} })
		for seq := 1; seq <= 25*60; seq++ {
			// Advance the local journal clock without sleeping.
			j.origin = j.origin.Add(-time.Second)
			_, ok := j.Checkpoint(source, seq)
			require.True(t, ok)
		}
		w.Close()
		s := j.Archive().Streams[0]
		s.Clock = &ClockOffset{}
		archive.Streams = append(archive.Streams, s)
	}
	var wire bytes.Buffer
	require.NoError(t, archive.Write(&wire))
	decoded, err := Read(&wire)
	require.NoError(t, err)
	require.True(t, decoded.Complete())
	require.Len(t, decoded.Streams, 7)
	for _, s := range decoded.Streams {
		require.Len(t, s.Chunks, 1501)
	}
}

func TestDirtyFinalizedLegacyStreamReportsTail(t *testing.T) {
	a := fixture(t, [3]Source{WorkerOne, WorkerOne, WorkerOne}, SocketRead)
	s := a.Streams[WorkerOne-1]
	s.Stats.KernelDrops++
	require.Equal(t, []Tail{{Source: WorkerOne, Until: s.Final}}, Analyze(a)[0].UncoveredTails)
}

func TestCallbackAfterDeliveryOnlyWithholdsItsRelatedLoss(t *testing.T) {
	a := checkpointCalls(t)
	app := a.Streams[Application-1]
	// Give call 2 a second independent loss on the same flow with distinct
	// ordinals and headers. The last callback matches only its first loss.
	for si, s := range a.Streams {
		for _, e := range s.Chunks[2].Events {
			e.At += 100
			e.Seq += 20
			if e.Ordinal != 0 {
				e.Ordinal += 20
				e.SentAt += 1000
			}
			s.Chunks[2].Events = append(s.Chunks[2].Events, e)
		}
		added := uint64(len(s.Chunks[2].Events) / 2)
		s.Records += added
		for n := 2; n < len(s.Chunks); n++ {
			c := &s.Chunks[n]
			if n > 2 {
				c.Window.RecordsBefore += added
			}
			c.Window.RecordsThrough += added
			if si != 0 {
				c.Stats.Packets += added
				if n > 2 {
					c.Window.Before.Packets += added
				}
			}
		}
		if si != 0 {
			s.Stats.Packets += added
		}
	}
	d := &a.Calls[1]
	d.LostAt = append(d.LostAt, 1040)
	d.Lost++
	d.Settled += 3
	require.Equal(t, 2, Analyze(a)[1].Localized)
	// Enqueue a socket read for the inferred echo header after Collect.
	for _, e := range a.Streams[Caller-1].Chunks[2].Events {
		if e.Hop == CallerIn && e.Seq == 7 {
			e.At, e.Call, e.Hop = d.Through+1, 2, SocketRead
			app.Chunks[3].Events = append(app.Chunks[3].Events, e)
		}
	}
	require.Len(t, app.Chunks[3].Events, 1)
	app.Records++
	app.Stats.Late[2]++
	for n := 3; n < len(app.Chunks); n++ {
		app.Chunks[n].Window.RecordsThrough++
		app.Chunks[n].Stats.Late[2]++
		if n > 3 {
			app.Chunks[n].Window.Before.Late[2]++
			app.Chunks[n].Window.RecordsBefore++
		}
	}
	var wire bytes.Buffer
	require.NoError(t, a.Write(&wire))
	decoded, err := Read(&wire)
	require.NoError(t, err)
	rows := Analyze(decoded)
	require.Equal(t, []int{1, 1, 1}, []int{rows[0].Localized, rows[1].Localized, rows[2].Localized})
	require.EqualValues(t, 1, rows[1].LateApplicationEvents)
	require.Zero(t, rows[0].LateApplicationEvents)
	require.True(t, rows[1].Findings[0].Incomplete)
	require.Equal(t, "localized", rows[1].Findings[1].Result)
}

func TestWriterCountsCallbackAfterDeliveryInDurableReceipt(t *testing.T) {
	j := NewCheckpointJournal()
	w := j.Open(Application)
	e := Event{Call: 1, Hop: TrackRead, Flow: 50}
	w.Add(e)
	j.RecordDelivery(Delivery{Call: 1})
	w.Add(e)
	w.Add(Event{Call: 2, Hop: TrackRead, Flow: 51})
	receipt, ok := j.Checkpoint(Application, 1)
	require.True(t, ok)
	require.Equal(t, [6]uint64{1: 1}, receipt.Stats.Late)
	require.Equal(t, receipt.Stats.Late, receipt.Chunks[0].Stats.Late)
	w.Close()
	var wire bytes.Buffer
	require.NoError(t, j.Archive().Write(&wire))
	decoded, err := Read(&wire)
	require.NoError(t, err)
	require.EqualValues(t, 1, Analyze(decoded)[0].LateApplicationEvents)
}

func TestCounterWithoutLateReceiptWithholdsOnlyItsCall(t *testing.T) {
	a := checkpointCalls(t)
	s := a.Streams[Application-1]
	s.Stats.Late[1]++
	// Only the final stream receipt survives a seventh chunk after all three calls.
	s.ChunkCount++
	s.Records++
	s.Final++
	r := Analyze(a)
	require.EqualValues(t, 1, r[0].LateApplicationEvents)
	require.True(t, r[0].Findings[0].Incomplete)
	require.Equal(t, []int{0, 1, 1}, []int{r[0].Localized, r[1].Localized, r[2].Localized})
}

func TestDirtyFinalCheckpointAtPreviousTimestampReportsTail(t *testing.T) {
	a := checkpointCalls(t)
	s := a.Streams[RelayTwo-1]
	c := &s.Chunks[len(s.Chunks)-1]
	c.Window.End = c.Window.Start
	c.Stats.KernelDrops++
	c.Stats.Packets++
	s.Stats = c.Stats
	require.NoError(t, a.Validate())
	require.Equal(t, []Tail{{Source: RelayTwo, After: c.Window.Start, Until: s.Final}}, Analyze(a)[0].UncoveredTails)
}

func TestCheckpointEventBudgetAppliesPerSource(t *testing.T) {
	a := &Archive{Version: 2, Expected: 1<<RelayOne | 1<<RelayTwo}
	events := make([]Event, chunkSize)
	for i := range events {
		events[i] = Event{At: 1, Flow: 23, Hop: RelayPublicIn}
	}
	for _, source := range []Source{RelayOne, RelayTwo} {
		s := &Stream{Source: source, Ready: 1}
		for range maxCheckpointEvents / chunkSize {
			before := s.Records
			s.Records += chunkSize
			s.ChunkCount++
			s.Chunks = append(s.Chunks, Chunk{Sequence: s.ChunkCount, Events: events, Window: &Window{
				Start: 1, End: 1, RecordsBefore: before, RecordsThrough: s.Records,
			}})
		}
		a.Streams = append(a.Streams, s)
	}
	require.NoError(t, a.Validate())
	a.Streams[0].Records = maxCheckpointEvents + 1
	require.Error(t, a.Validate())
	a.Streams[0].Records = maxCheckpointEvents
	a.Streams[0].ChunkCount = maxCheckpoints + 1
	require.Error(t, a.Validate())
}

func TestCheckpointReadBoundsEachStreamAndLegacyArchive(t *testing.T) {
	checkBudget := func(a *Archive) ([]byte, int64) {
		t.Helper()
		raw, err := json.Marshal(a)
		require.NoError(t, err)
		var largest int
		for _, s := range a.Streams {
			data, err := json.Marshal(s)
			require.NoError(t, err)
			largest = max(largest, len(data))
		}
		budget := int64(largest + 512)
		require.Greater(t, int64(len(raw)), budget)
		return raw, budget
	}
	raw, budget := checkBudget(checkpointCalls(t))
	_, err := decodeArchive(bytes.NewReader(raw), budget)
	require.NoError(t, err)
	_, err = decodeArchive(bytes.NewReader(raw), budget/2)
	require.Error(t, err)
	raw, budget = checkBudget(fixture(t, [3]Source{WorkerOne, WorkerOne, WorkerOne}, SocketRead))
	_, err = decodeArchive(bytes.NewReader(raw), budget)
	require.Error(t, err)
}
