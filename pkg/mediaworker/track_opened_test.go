package mediaworker

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/srtp/v3"
	"github.com/relaishq/relais/internal/testowner"
	"github.com/relaishq/relais/internal/workerprobe"
	"github.com/relaishq/relais/pkg/agent"
	"github.com/relaishq/relais/pkg/framecache"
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
	return openingSessionAt(t, store, lease, netip.AddrPort{})
}

// openingSessionAt registers the worker address with workerprobe when valid.
func openingSessionAt(t *testing.T, store sessionstore.Store, lease sessionstore.Lease, addr netip.AddrPort) (*session, *dtlsWireConn) {
	t.Helper()
	s, wire := dtlsCheckpointSession(t, store, dtlsFixture(t), lease, ResumeOptions{})
	if addr.IsValid() {
		s.worker.localAddr = addr
		workerprobe.Register(addr, nil)
	}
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
	for !sendableAudio(owner) {
		require.Less(t, time.Since(started), 2*time.Second)
		time.Sleep(20 * time.Microsecond)
	}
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
// stored snapshot (still unmarked) truthfully says nothing was sent. Release
// sends the held packets in order, from InitialSeq.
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
	owner.mu.Lock()
	require.EqualValues(t, 4, owner.state.Audio.Packets, "the four held packets are sent at release")
	require.EqualValues(t, owner.state.Audio.InitialSeq+3, owner.state.Audio.HighestSentIndex)
	owner.mu.Unlock()
	require.Len(t, wire.packets, 4)
	sendAudio(t, owner)
	owner.mu.Lock()
	require.EqualValues(t, owner.state.Audio.InitialSeq+4, owner.state.Audio.HighestSentIndex)
	owner.mu.Unlock()
}

// A test snapshot gate that waits for the session's whole life must not hold
// a later track's mark: audio opens first, the next copy blocks in the gate,
// and video's first packet must still be sent.
func TestBlockedSnapshotGateReleasesLaterTrackMark(t *testing.T) {
	t.Cleanup(workerprobe.Enable())
	ctx := context.Background()
	store := sessionstore.NewMemory()
	snap := dtlsFixture(t)
	lease, err := store.Claim(ctx, snap.State.ID, testowner.ID("worker-0"), time.Hour)
	require.NoError(t, err)
	addr := netip.MustParseAddrPort("127.0.0.3:7380")
	owner, wire := openingSessionAt(t, store, lease, addr)
	gated := make(chan struct{}, 16)
	require.NoError(t, workerprobe.SetBeforeSnapshot(addr, func(gate context.Context, _ string) {
		gated <- struct{}{}
		<-gate.Done()
	}))
	waitGate := func() {
		t.Helper()
		select {
		case <-gated:
		case <-time.After(2 * time.Second):
			t.Fatal("no copy reached the snapshot gate")
		}
	}
	caller, receiver := echoContexts(t, owner)

	owner.handleRTP(callerPacket(t, caller, 111, 100))
	require.Equal(t, snap.State.Audio.InitialSeq, echoSequence(t, receiver, wire), "audio's mark write passes the gate")
	waitGate() // audio's first-packet copy now waits for the session's end
	owner.handleRTP(callerPacket(t, caller, 96, 7000))
	require.Equal(t, snap.State.Video.InitialSeq, echoSequence(t, receiver, wire), "video's mark ends the blocked gate")
	waitGate()
	require.True(t, storedTracks(t, store, snap.State.ID).Video.Opened)
}

// A held queue that overflows during a store outage drops the excess and
// counts it; the queued packets stay held.
func TestHeldQueueOverflowCountsDrops(t *testing.T) {
	ctx := context.Background()
	store := &checkpointFailStore{Store: sessionstore.NewMemory()}
	snap := dtlsFixture(t)
	lease, err := store.Claim(ctx, snap.State.ID, testowner.ID("worker-0"), time.Hour)
	require.NoError(t, err)
	owner, wire := openingSession(t, store, lease)
	store.fail.Store(true)
	caller, _ := echoContexts(t, owner)
	for i := range maxHeldSends + 3 {
		owner.handleRTP(callerPacket(t, caller, 111, uint16(100+i)))
	}
	require.EqualValues(t, 3, owner.worker.metrics.heldSendDrops.Load())
	owner.mu.Lock()
	require.Len(t, owner.held, maxHeldSends)
	owner.mu.Unlock()
	require.Empty(t, wire.packets)
}

func callerPacket(t *testing.T, caller *srtp.Context, payloadType uint8, seq uint16) []byte {
	t.Helper()
	raw, err := (&rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: payloadType, SequenceNumber: seq, SSRC: 456 + uint32(payloadType)}, Payload: []byte{1, 2, 3}}).Marshal()
	require.NoError(t, err)
	encrypted, err := caller.EncryptRTP(nil, raw, nil)
	require.NoError(t, err)
	return encrypted
}

// echoContexts returns the caller's sending context and a receiver for the
// worker's echoes, both keyed from the session's DTLS state.
func echoContexts(t *testing.T, s *session) (caller, receiver *srtp.Context) {
	t.Helper()
	s.mu.Lock()
	connection, ok := s.dtlsConn.ConnectionState()
	config := srtp.Config{Profile: s.state.SRTP.Profile}
	s.mu.Unlock()
	require.True(t, ok)
	require.NoError(t, config.ExtractSessionKeysFromDTLS(&connection, false))
	return testContext(t, config.Keys.RemoteMasterKey, config.Keys.RemoteMasterSalt, config.Profile),
		testContext(t, config.Keys.LocalMasterKey, config.Keys.LocalMasterSalt, config.Profile)
}

func echoSequence(t *testing.T, receiver *srtp.Context, wire *dtlsWireConn) uint16 {
	t.Helper()
	plain, err := receiver.DecryptRTP(nil, dtlsPacket(t, wire), nil)
	require.NoError(t, err)
	var p rtp.Packet
	require.NoError(t, p.Unmarshal(plain))
	return p.SequenceNumber
}

// Echo anchors its rewrite offsets on the held first packet, so the mark write
// stores Anchored && Opened && Packets == 0. The old owner then echoes and
// crashes before a checkpoint records Packets > 0. The takeover margin must
// move the echo mapping too, not only InitialSeq.
func TestEchoHoldThenTakeoverMovesAnchoredMapping(t *testing.T) {
	ctx := context.Background()
	store := &recordingStore{Store: sessionstore.NewMemory()}
	snap := dtlsFixture(t)
	lease, err := store.Claim(ctx, snap.State.ID, testowner.ID("worker-0"), time.Hour)
	require.NoError(t, err)
	owner, wire := openingSession(t, store, lease)
	caller, receiver := echoContexts(t, owner)
	initial := snap.State.Audio.InitialSeq

	release := store.hold(t)
	owner.handleRTP(callerPacket(t, caller, 111, 100))
	require.Empty(t, wire.packets, "held: the first echo waits for the durable mark")
	release()
	require.Equal(t, initial, echoSequence(t, receiver, wire), "release sends the held echo at InitialSeq")
	owner.handleRTP(callerPacket(t, caller, 111, 101))
	require.Equal(t, initial+1, echoSequence(t, receiver, wire), "release keeps the anchored source mapping")
	marked := store.markWrite(t)

	lease, err = store.Transfer(ctx, lease, testowner.ID("worker-1"), time.Hour)
	require.NoError(t, err)
	saved, err := decodeSnapshot(marked)
	require.NoError(t, err)
	require.True(t, saved.State.Audio.Anchored && saved.State.Audio.Opened)
	require.Zero(t, saved.State.Audio.Packets)
	restored, restoredWire := dtlsCheckpointSession(t, store, *saved, lease, ResumeOptions{Kind: agent.Takeover, SequenceMargin: 8192})
	restored.handleRTP(callerPacket(t, caller, 111, 102))
	require.Equal(t, initial+2+8192, echoSequence(t, receiver, restoredWire), "the echo must not reuse the old owner's indexes")
}

// The gate sends no keyframe request at release: a cut first picture recovers
// through the receiver's own request, keeping keyframe-request counts as before.
func TestHeldVideoReleaseSendsNoKeyframeRequest(t *testing.T) {
	ctx := context.Background()
	store := &recordingStore{Store: sessionstore.NewMemory()}
	snap := dtlsFixture(t)
	lease, err := store.Claim(ctx, snap.State.ID, testowner.ID("worker-0"), time.Hour)
	require.NoError(t, err)
	owner, wire := openingSession(t, store, lease)
	caller, receiver := echoContexts(t, owner)
	release := store.hold(t)
	owner.handleRTP(callerPacket(t, caller, 96, 7000))
	require.Empty(t, wire.packets, "held: the first packet waits for the durable mark")
	release()
	require.Equal(t, snap.State.Video.InitialSeq, echoSequence(t, receiver, wire), "the held packet is sent at release")
	owner.handleRTP(callerPacket(t, caller, 96, 7001))
	require.Equal(t, snap.State.Video.InitialSeq+1, echoSequence(t, receiver, wire))
	require.Empty(t, wire.packets, "no PLI follows the first released video packet")
	owner.mu.Lock()
	defer owner.mu.Unlock()
	require.Zero(t, owner.state.Video.SRTCPIndex)
}

// The v2 pacer holds queued output, and the acknowledged mark wakes it.
func TestPacerHoldsUntilTrackOpened(t *testing.T) {
	rig := catchUpPlaybackRig(t, false, 2)
	s := rig.s
	s.mu.Lock()
	s.state.Audio.Opened = false
	s.mu.Unlock()
	require.NoError(t, s.unit.checkpoint.persist(s.ctx, checkpointRequired))
	select {
	case <-s.unit.agent.v2.wakePlayback:
	default:
	}
	delay, err := s.paceOne()
	require.NoError(t, err)
	require.Equal(t, time.Hour, delay)
	require.Zero(t, s.state.Audio.Packets)
	require.Empty(t, rig.wire.packets)
	done := make(chan struct{})
	go func() { defer close(done); s.unit.checkpoint.run(s.ctx) }()
	t.Cleanup(func() { s.cancel(); <-done })
	select {
	case <-s.unit.agent.v2.wakePlayback:
	case <-time.After(2 * time.Second):
		t.Fatal("the acknowledged mark did not wake the pacer")
	}
	_, err = s.paceOne()
	require.NoError(t, err)
	s.mu.Lock()
	require.EqualValues(t, 1, s.state.Audio.Packets)
	s.mu.Unlock()
	require.Len(t, rig.wire.packets, 1)
}

// The review scenario: the old owner's mark write stored an anchored, opened,
// never-counted echo video track, then it echoed and crashed. The takeover
// replays the cached group at the moved InitialSeq. Live echo must continue
// above the replay range, not map below it and fall under ReplayFloor.
func TestAnchoredOpenedVideoReplayThenLiveEcho(t *testing.T) {
	w := newTestWorker(t)
	w.cfg.DisableResumePLI = true
	receiver := listenTestUDP(t)
	profile := srtp.ProtectionProfileAeadAes128Gcm
	keys := testSessionKeys(t, profile)
	// Anchored on caller sequence 990 at InitialSeq 1000; nothing counted as sent.
	state := sessionState{ID: "anchored-replay", ICE: iceState{RemoteAddr: receiver.LocalAddr().(*net.UDPAddr).AddrPort()}, SRTP: srtpState{Inbound: map[uint32]uint64{456: 1000}},
		Video: trackState{MID: "1", ID: "video", SSRC: 123, PayloadType: 96, InitialSeq: 1000, Anchored: true, InboundSSRC: 456, SeqOffset: 10, Opened: true}}
	sess := sessionFromState(w, state)
	defer sess.close()
	sess.srtpIn = testContext(t, keys.RemoteMasterKey, keys.RemoteMasterSalt, profile)
	sess.srtpOut = testContext(t, keys.LocalMasterKey, keys.LocalMasterSalt, profile)
	require.NoError(t, restoreInboundIndex(sess.srtpIn, keys, profile, 456, 1000))
	require.NoError(t, sess.resumeTrack(&sess.state.Video, ResumeOptions{SequenceMargin: 8192}))
	var frames []framecache.Frame
	for i := range 10 {
		frames = append(frames, framecache.Frame{Timestamp: uint32(3000 + i*3000), EchoTimestamp: 9000, SourceSSRC: 456, Arrival: time.Now(), Keyframe: i == 0,
			Packets: []framecache.Packet{{SequenceNumber: uint16(991 + i), Marker: true, Payload: []byte{0x10, 0}}}})
	}
	require.True(t, sess.reserveReplay(frames, 8192))
	burst, err := sess.encodeReplay()
	require.NoError(t, err)
	sess.sendReplay(burst)
	callerRx := testContext(t, keys.LocalMasterKey, keys.LocalMasterSalt, profile)
	read := func() uint16 {
		require.NoError(t, receiver.SetReadDeadline(time.Now().Add(time.Second)))
		buf := make([]byte, 2048)
		n, _, err := receiver.ReadFromUDP(buf)
		require.NoError(t, err, "live echo after replay must be sent")
		var h rtp.Header
		_, err = callerRx.DecryptRTP(nil, buf[:n], &h)
		require.NoError(t, err)
		return h.SequenceNumber
	}
	for i := range 10 {
		require.EqualValues(t, 1000+8192+i, read(), "replay starts at the moved InitialSeq")
	}
	reserved := sess.state.Video.HighestSentIndex

	callerTx := testContext(t, keys.RemoteMasterKey, keys.RemoteMasterSalt, profile)
	raw, err := (&rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: 96, SSRC: 456, SequenceNumber: 1001, Timestamp: 1001 * 3000, Marker: true}, Payload: []byte{0x10, 1}}).Marshal()
	require.NoError(t, err)
	encrypted, err := callerTx.EncryptRTP(nil, raw, nil)
	require.NoError(t, err)
	sess.handleRTP(encrypted)
	require.Greater(t, uint64(read()), reserved, "first live echo sits above the replay reservation")
}

// recordingStore keeps every acknowledged put, so a test can pick the exact
// mark write even when a later checkpoint follows at once.
type recordingStore struct {
	sessionstore.Store
	held sync.Mutex // see hold
	mu   sync.Mutex
	puts [][]byte
}

// hold blocks every write until the returned function is called, so a test
// can look at held packets before the checkpoint goroutine writes the mark.
func (s *recordingStore) hold(t *testing.T) (release func()) {
	s.held.Lock()
	release = sync.OnceFunc(s.held.Unlock)
	t.Cleanup(release)
	return release
}

func (s *recordingStore) PutState(ctx context.Context, lease sessionstore.Lease, data []byte) error {
	s.held.Lock()
	s.held.Unlock() //nolint:staticcheck // Wait for a holding test; no mutation is needed.
	err := s.Store.PutState(ctx, lease, data)
	if err == nil {
		s.mu.Lock()
		s.puts = append(s.puts, bytes.Clone(data))
		s.mu.Unlock()
	}
	return err
}

// markWrite returns the first stored snapshot with an opened, unsent audio track.
func (s *recordingStore) markWrite(t *testing.T) []byte {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, data := range s.puts {
		snap, err := decodeSnapshot(data)
		require.NoError(t, err)
		if snap.State.Audio.Opened && snap.State.Audio.Packets == 0 {
			return data
		}
	}
	t.Fatal("no mark write stored")
	return nil
}

// #764: a store outage starts at a track's first packet, so its mark cannot be
// acknowledged. The track is held only until OpenHoldBound, not for the whole
// outage: then the held packets leave in order from InitialSeq. The stored
// snapshot is still unmarked, but it is older than MaxResumableAge, so
// takeover refuses it. The next successful checkpoint carries the mark.
func TestStoreOutageReleasesHeldTrackAtAgeBound(t *testing.T) {
	ctx := context.Background()
	store := &checkpointFailStore{Store: sessionstore.NewMemory()}
	snap := dtlsFixture(t)
	lease, err := store.Claim(ctx, snap.State.ID, testowner.ID("worker-0"), time.Hour)
	require.NoError(t, err)
	owner, wire := dtlsCheckpointSession(t, store, snap, lease, ResumeOptions{})
	// A 15,000/s rate bound leaves a short resumable age, so the test is quick.
	owner.worker.cfg.CheckpointEnvelope = CheckpointEnvelope{MaxRTPPacketRate: 15000}.Defaults()
	owner.worker.cfg.SnapshotInterval = time.Hour
	require.NoError(t, owner.unit.checkpoint.persist(owner.ctx, checkpointRequired))
	done := make(chan struct{})
	go func() { defer close(done); owner.unit.checkpoint.run(owner.ctx) }()
	t.Cleanup(func() { owner.fenced.Store(true); owner.close(); <-done })
	bound := owner.worker.cfg.CheckpointEnvelope.OpenHoldBound()
	require.Greater(t, bound, owner.worker.cfg.CheckpointEnvelope.MaxResumableAge())
	require.Less(t, bound, time.Second)

	store.fail.Store(true) // the outage starts before the first packet
	caller, receiver := echoContexts(t, owner)
	started := time.Now()
	for seq := range uint16(3) {
		owner.handleRTP(callerPacket(t, caller, 111, 100+seq))
	}
	require.Empty(t, wire.packets, "held while the mark may still become durable")
	initial := snap.State.Audio.InitialSeq
	for i := range uint16(3) {
		require.Equal(t, initial+i, echoSequence(t, receiver, wire), "released in arrival order")
	}
	require.GreaterOrEqual(t, time.Since(started), bound)
	owner.handleRTP(callerPacket(t, caller, 111, 103))
	require.Equal(t, initial+3, echoSequence(t, receiver, wire), "later packets follow the released ones")
	owner.mu.Lock()
	require.Empty(t, owner.held)
	owner.mu.Unlock()
	require.False(t, storedTracks(t, store, snap.State.ID).Audio.Opened, "the outage kept the mark out of the store")

	store.fail.Store(false)
	require.NoError(t, owner.unit.checkpoint.persist(owner.ctx, checkpointRequired))
	stored := storedTracks(t, store, snap.State.ID)
	require.True(t, stored.Audio.Opened)
	require.EqualValues(t, 4, stored.Audio.Packets)
	require.Zero(t, owner.worker.metrics.heldSendDrops.Load())
}

// The hold bound is past the age at which takeover refuses a snapshot, for
// every rate the snapshot may record and any base margin, so an unmarked
// snapshot can never be resumed after its track sent without the mark.
func TestOpenHoldBoundExceedsResumableAge(t *testing.T) {
	for _, envelope := range []CheckpointEnvelope{{}, {MaxRTPPacketRate: 1000}, {MaxRTPPacketRate: 10000}, {SafetyFactor: 2}, {RTPBacklogAllowance: 500}} {
		e := envelope.Defaults()
		age := e.MaxResumableAge()
		require.Greater(t, age, time.Millisecond, "%+v", e)
		_, _, _, err := e.CheckpointMargins(age-time.Millisecond, CheckpointState{}, 8192, 128)
		require.NoError(t, err, "the bound is tight at the configured rate: %+v", e)
		bound := envelope.OpenHoldBound()
		// chrony's default maxslewrate (83,333 ppm) on both hosts: the worker
		// clock runs fast and the store clock slow during the hold.
		const slew = 83333e-6
		storeElapsed := time.Duration(float64(bound) / (1 + slew) * (1 - slew))
		require.Greater(t, storeElapsed, age, "%+v", e)
		for _, rate := range []float64{0, e.MaxRTPPacketRate, 2 * e.MaxRTPPacketRate} {
			for _, base := range []uint16{0, 8192} {
				for _, at := range []time.Duration{age + time.Nanosecond, bound} {
					_, _, _, err := e.CheckpointMargins(at, CheckpointState{RTPPacketRate: rate}, base, 128)
					require.ErrorIs(t, err, ErrSequenceBudgetExhausted, "%+v rate=%g base=%d age=%s", e, rate, base, at)
				}
			}
		}
	}
	require.Equal(t, 3621920*time.Microsecond, CheckpointEnvelope{}.MaxResumableAge(), "(22702-65)/6250 s at default rates")
	require.Equal(t, 4346304*time.Microsecond, CheckpointEnvelope{}.OpenHoldBound(), "1.2 times the age")
}
