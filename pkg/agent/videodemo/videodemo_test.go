package videodemo

import (
	"context"
	"image"
	"testing"
	"time"

	agent "github.com/relaishq/relais/pkg/agent/v2"
	"github.com/stretchr/testify/require"
)

func TestLumaReadsOnlyTheVisiblePlane(t *testing.T) {
	packed := []byte{1, 2, 3, 4, 5, 6, 9, 9, 9} // 3x2 luma, then chroma
	want := LumaI420(packed, 3, 2)
	// The same luma in a buffer with a wider stride and an offset rect, whose
	// Y starts at Rect.Min as image.YCbCr defines.
	wide := &image.YCbCr{Y: []byte{1, 2, 3, 0, 0, 4, 5, 6, 0, 0}, YStride: 5,
		Rect: image.Rect(1, 1, 4, 3), SubsampleRatio: image.YCbCrSubsampleRatio420}
	require.Equal(t, want, Luma(wide))
	packed[5] = 7
	require.NotEqual(t, want, LumaI420(packed, 3, 2))
}

func TestAgentRecordsPicturesAndKeepsItsCount(t *testing.T) {
	log := &Log{}
	a := log.Factory("w1")(agent.FactoryArgs{SessionID: "s1"})
	pic := image.NewYCbCr(image.Rect(0, 0, 4, 2), image.YCbCrSubsampleRatio420)
	at := time.Unix(10, 0)
	_, err := a.Handle(context.Background(), agent.Event{Kind: agent.VideoInput, At: at, Video: &agent.VideoFrame{Track: agent.VideoTrack{SSRC: 7}, Timestamp: 3000, Picture: pic, FirstAfterWait: true, Skipped: map[string]uint64{agent.SkipRate: 2}}})
	require.NoError(t, err)
	_, err = a.Handle(context.Background(), agent.Event{Kind: agent.Started})
	require.NoError(t, err)
	got := log.Pictures("s1")
	require.Len(t, got, 1)
	require.Equal(t, Picture{Worker: "w1", SSRC: 7, Timestamp: 3000, Width: 4, Height: 2, Luma: Luma(pic), FirstAfterWait: true, DispatchedAt: at, Skipped: map[string]uint64{agent.SkipRate: 2}}, got[0])

	state, err := a.Save(context.Background())
	require.NoError(t, err)
	b := log.Factory("w2")(agent.FactoryArgs{SessionID: "s1"})
	require.NoError(t, b.Restore(context.Background(), state))
	require.Equal(t, uint64(1), b.(*demoAgent).handled)
	require.ErrorIs(t, b.Restore(context.Background(), agent.State{Version: 2}), agent.ErrIncompatibleAgent)
}
