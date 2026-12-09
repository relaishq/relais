package packettrace

import (
	"bytes"
	"compress/gzip"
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
