package callharness

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/pion/webrtc/v4/pkg/media/ivfreader"
	"github.com/relaishq/relais/internal/agenthost"
	agent "github.com/relaishq/relais/pkg/agent/v2"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/relaishq/relais/pkg/vp8decode"
	"github.com/stretchr/testify/require"
)

// videoSeen records each VideoInput an agent accepted. Its picture is
// hashed in Handle; the agent owns the picture.
type videoSeen struct {
	SSRC           uint32
	Timestamp      uint32
	At             time.Time
	FirstAfterWait bool
	Keyframe       bool
	Width, Height  int
	Sum            [32]byte
}

type videoLog struct {
	mu   sync.Mutex
	seen []videoSeen
}

func (l *videoLog) all() []videoSeen {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]videoSeen(nil), l.seen...)
}

type videoTestAgent struct{ log *videoLog }

func (a videoTestAgent) Handle(_ context.Context, e agent.Event) (agent.Effects, error) {
	if e.Kind != agent.VideoInput {
		return agent.Effects{}, nil
	}
	p := e.Video.Picture
	h := sha256.New()
	h.Write(p.Y)
	h.Write(p.Cb)
	h.Write(p.Cr)
	seen := videoSeen{SSRC: e.Video.Track.SSRC, Timestamp: e.Video.Timestamp, At: e.At, FirstAfterWait: e.Video.FirstAfterWait,
		Keyframe: e.Video.Keyframe, Width: p.Rect.Dx(), Height: p.Rect.Dy()}
	copy(seen.Sum[:], h.Sum(nil))
	a.log.mu.Lock()
	a.log.seen = append(a.log.seen, seen)
	a.log.mu.Unlock()
	return agent.Effects{}, nil
}
func (videoTestAgent) Save(context.Context) (agent.State, error)  { return agent.State{Version: 1}, nil }
func (videoTestAgent) Restore(context.Context, agent.State) error { return nil }

// referencePictures decodes the caller fixture and hashes each picture.
func referencePictures(t *testing.T) map[[32]byte]bool {
	t.Helper()
	dec, err := vp8decode.New(vp8decode.DefaultMaxPixels)
	require.NoError(t, err)
	reader, _, err := ivfreader.NewWith(bytes.NewReader(callerVideo))
	require.NoError(t, err)
	sums := map[[32]byte]bool{}
	for {
		frame, _, err := reader.ParseNextFrame()
		if errors.Is(err, io.EOF) {
			return sums
		}
		require.NoError(t, err)
		pic, err := dec.Decode(frame)
		require.NoError(t, err)
		sums[sha256.Sum256(pic.I420)] = true
	}
}

// TestVideoAgentReceivesDecodedFrames: a Go agent that declares video input
// at 2 fps receives decodable caller pictures on a live in-process call
// (memory store): each equals the reference decode of a fixture frame, none
// twice, never above the rate. ADR 0019 slice 1 part 2.
func TestVideoAgentReceivesDecodedFrames(t *testing.T) {
	log := &videoLog{}
	regs := make([]agenthost.Registration, 2)
	for i := range regs {
		regs[i] = agenthost.Registration{Name: "video-test/v1", Factory: func(agent.FactoryArgs) agent.Agent { return videoTestAgent{log} },
			Video: &agent.VideoInputConfig{Rate: 2}}
	}
	// Like the other agent harness tests, allow a slow loaded runner a 2 s
	// Save budget; VideoInput Handle keeps its own 20 ms deadline.
	sys := startAgentHarness(t, sessionstore.NewMemory(), agentHarnessSettings{v2: regs, callbackBudget: 2 * time.Second})
	want := referencePictures(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	call, err := sys.h.Dial(ctx, CallOptions{Video: true})
	require.NoError(t, err)
	require.NoError(t, call.SendMedia(ctx, 4*time.Second))

	seen := log.all()
	stats := sys.workers[0].VideoStats()
	t.Logf("delivered %d; worker video stats %+v / %+v; sessions %d %d", len(seen), stats, sys.workers[1].VideoStats(), sys.workers[0].SessionCount(), sys.workers[1].SessionCount())
	require.GreaterOrEqual(t, len(seen), 3, "decoded caller pictures reach the agent")
	require.True(t, seen[0].FirstAfterWait, "the first delivery follows the keyframe wait")
	frames := map[[2]uint32]bool{}
	for i, s := range seen {
		require.Equal(t, [2]int{320, 240}, [2]int{s.Width, s.Height})
		require.True(t, want[s.Sum], "delivery %d (RTP timestamp %d) equals a reference decode of the fixture", i, s.Timestamp)
		key := [2]uint32{s.SSRC, s.Timestamp}
		require.False(t, frames[key], "delivery %d repeats a frame", i)
		frames[key] = true
	}
	// Event.At trails the host's rate clock by scheduling jitter, so count:
	// apart from first-after-wait frames, at most one per 1/Rate.
	paced := 0
	for _, s := range seen[1:] {
		if !s.FirstAfterWait {
			paced++
		}
	}
	span := seen[len(seen)-1].At.Sub(seen[0].At)
	require.LessOrEqual(t, paced, int(span/(500*time.Millisecond))+1, "never above Rate: %d in %v", paced, span)
	require.LessOrEqual(t, len(seen), 4*2+2, "about Rate per second")
	require.Zero(t, sys.workers[1].VideoStats().Decodes, "the idle worker decodes nothing")
	_, err = call.Hangup(ctx)
	require.NoError(t, err)
}
