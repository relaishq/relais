package mediaworker

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/relaishq/relais/internal/testowner"
	"github.com/relaishq/relais/pkg/agent"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// #738: a listen-only call never sends on its outbound tracks. Each crash
// takeover used to add the 8192 margin to every unsent track, so the fixture's
// video track (InitialSeq 26356) exhausted its ROC-zero runway at takeover 4.
func TestUnopenedTracksSurviveRepeatedTakeovers(t *testing.T) {
	ctx := context.Background()
	store := sessionstore.NewMemory()
	snap := dtlsFixture(t)
	lease, err := store.Claim(ctx, snap.State.ID, testowner.ID("worker-0"), time.Hour)
	require.NoError(t, err)
	owner, _ := dtlsCheckpointSession(t, store, snap, lease, ResumeOptions{})
	require.NoError(t, owner.unit.checkpoint.persist(owner.ctx, checkpointRequired))
	for takeover := 1; takeover <= 10; takeover++ {
		lease, err = store.Transfer(ctx, lease, testowner.ID(fmt.Sprintf("worker-%d", takeover)), time.Hour)
		require.NoError(t, err)
		data, err := store.GetState(ctx, snap.State.ID)
		require.NoError(t, err)
		saved, err := decodeSnapshot(data)
		require.NoError(t, err)
		_, err = saved.State.sequenceResumeAttempts(8192)
		require.NoError(t, err, "takeover %d", takeover)
		owner, _ = dtlsCheckpointSession(t, store, *saved, lease, ResumeOptions{Kind: agent.Takeover, SequenceMargin: 8192})
		require.Equal(t, snap.State.Audio.InitialSeq, owner.state.Audio.InitialSeq, "takeover %d", takeover)
		require.Equal(t, snap.State.Video.InitialSeq, owner.state.Video.InitialSeq, "takeover %d", takeover)
		require.Zero(t, owner.state.Video.AdvanceSinceSend, "takeover %d", takeover)
		require.NoError(t, owner.unit.checkpoint.persist(owner.ctx, checkpointRequired))
	}
}

// openingSession returns a restored fixture session with a running checkpoint
// writer, after the production post-adoption checkpoint.
func openingSession(t *testing.T, store sessionstore.Store, lease sessionstore.Lease) (*session, *dtlsWireConn) {
	t.Helper()
	s, wire := dtlsCheckpointSession(t, store, dtlsFixture(t), lease, ResumeOptions{})
	require.NoError(t, s.unit.checkpoint.persist(s.ctx, checkpointRequired))
	s.worker.cfg.SnapshotInterval = time.Hour
	done := make(chan struct{})
	go func() { defer close(done); s.unit.checkpoint.run(s.ctx) }()
	t.Cleanup(func() { s.fenced.Store(true); s.close(); <-done })
	return s, wire
}

func sendableAudio(s *session) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.trackSendableLocked(&s.state.Audio)
}

func sendAudio(t *testing.T, s *session) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	header := rtp.Header{Version: 2, PayloadType: s.state.Audio.PayloadType, SSRC: s.state.Audio.SSRC}
	require.NoError(t, s.sendAgentAudioLocked(header, []byte{1}, s.unit.agentState))
}

func storedTracks(t *testing.T, store sessionstore.Store, id string) sessionState {
	t.Helper()
	data, err := store.GetState(context.Background(), id)
	require.NoError(t, err)
	snap, err := decodeSnapshot(data)
	require.NoError(t, err)
	return snap.State
}

// The owner crashes after its Opened mark is durable but before (or just
// after) its first packet. The snapshot cannot tell, so takeover keeps the
// margin on that track; the never-opened sibling keeps InitialSeq.
func TestOpenedTrackCrashBeforeFirstSendKeepsMargin(t *testing.T) {
	forV2Stores(t, func(t *testing.T, store sessionstore.Store) {
		openedTrackCrashBeforeFirstSend(t, store)
	})
}

func openedTrackCrashBeforeFirstSend(t *testing.T, store sessionstore.Store) {
	ctx := context.Background()
	snap := dtlsFixture(t)
	lease, err := store.Claim(ctx, snap.State.ID, testowner.ID("worker-0"), time.Hour)
	require.NoError(t, err)
	owner, _ := openingSession(t, store, lease)
	started := time.Now()
	require.False(t, sendableAudio(owner), "the first packet waits for the durable mark")
	require.Eventually(t, func() bool { return sendableAudio(owner) }, 2*time.Second, time.Millisecond)
	t.Logf("TRACK_OPEN_HOLD store=%T hold=%s", store, time.Since(started))
	stored := storedTracks(t, store, snap.State.ID)
	require.True(t, stored.Audio.Opened)
	require.Zero(t, stored.Audio.Packets)
	require.False(t, stored.Video.Opened)

	lease, err = store.Transfer(ctx, lease, testowner.ID("worker-1"), time.Hour)
	require.NoError(t, err)
	data, err := store.GetState(ctx, snap.State.ID)
	require.NoError(t, err)
	saved, err := decodeSnapshot(data)
	require.NoError(t, err)
	restored, _ := dtlsCheckpointSession(t, store, *saved, lease, ResumeOptions{Kind: agent.Takeover, SequenceMargin: 8192})
	require.Equal(t, snap.State.Audio.InitialSeq+8192, restored.state.Audio.InitialSeq)
	require.EqualValues(t, 8192, restored.state.Audio.AdvanceSinceSend)
	require.True(t, restored.state.Audio.Opened)
	require.Equal(t, snap.State.Video.InitialSeq, restored.state.Video.InitialSeq)
	require.Zero(t, restored.state.Video.AdvanceSinceSend)
}

// A failed mark write keeps the track held: no RTP leaves unmarked, and the
// stored snapshot (still unmarked) truthfully says nothing was sent.
func TestTrackOpenedWriteFailureSendsNothing(t *testing.T) {
	ctx := context.Background()
	store := &checkpointFailStore{Store: sessionstore.NewMemory()}
	snap := dtlsFixture(t)
	lease, err := store.Claim(ctx, snap.State.ID, testowner.ID("worker-0"), time.Hour)
	require.NoError(t, err)
	owner, wire := openingSession(t, store, lease)
	store.fail.Store(true)
	failures := func() uint64 {
		owner.mu.Lock()
		defer owner.mu.Unlock()
		return owner.state.Checkpoint.Failures
	}
	before := failures()
	sendAudio(t, owner)
	require.Eventually(t, func() bool { return failures() > before }, 2*time.Second, time.Millisecond)
	for range 3 {
		sendAudio(t, owner)
		require.False(t, sendableAudio(owner))
	}
	owner.mu.Lock()
	require.True(t, owner.state.Audio.Opened)
	require.Zero(t, owner.state.Audio.Packets)
	owner.mu.Unlock()
	require.Empty(t, wire.packets, "no packet leaves before the mark is durable")
	require.False(t, storedTracks(t, store, snap.State.ID).Audio.Opened)

	store.fail.Store(false)
	require.Eventually(t, func() bool { return sendableAudio(owner) }, 2*time.Second, time.Millisecond)
	require.True(t, storedTracks(t, store, snap.State.ID).Audio.Opened)
	sendAudio(t, owner)
	owner.mu.Lock()
	require.EqualValues(t, 1, owner.state.Audio.Packets)
	require.EqualValues(t, owner.state.Audio.InitialSeq, owner.state.Audio.HighestSentIndex)
	owner.mu.Unlock()
	require.Len(t, wire.packets, 1)
}
