package mediaworker

import (
	"net"
	"testing"
	"time"

	"github.com/pion/rtcp"
	"github.com/pion/srtp/v3"
	"github.com/relaishq/relais/internal/realtime"
	"github.com/stretchr/testify/require"
)

func (k *keyframeTraces) sent() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return append([]string{}, k.triggers...)
}

// relayedCodecCall is a call on a relayed worker with test SRTP keys, whose
// keyframe requests are recorded. nil caps is a call without a model bridge.
func relayedCodecCall(t *testing.T, caps *realtime.Capabilities, offer string) (*session, *srtp.Context, *keyframeTraces) {
	t.Helper()
	traces := &keyframeTraces{}
	w := codecWorker(t, caps)
	w.cfg.PacketTrace = traces.record
	id, _, err := w.CreateSession(t.Context(), offer)
	require.NoError(t, err)
	s := w.session(id)
	profile := srtp.ProtectionProfileAeadAes128Gcm
	keys := testSessionKeys(t, profile)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.srtpIn = testContext(t, keys.RemoteMasterKey, keys.RemoteMasterSalt, profile)
	s.srtpOut = testContext(t, keys.LocalMasterKey, keys.LocalMasterSalt, profile)
	s.state.ICE.RemoteAddr = listenTestUDP(t).LocalAddr().(*net.UDPAddr).AddrPort()
	return s, testContext(t, keys.RemoteMasterKey, keys.RemoteMasterSalt, profile), traces
}

// The keyframe request path that ADR 0021 slice 4 builds on, recorded on the
// code before it. A request sends one PLI or is refused; the path itself
// keeps nothing pending and coalesces nothing.
func TestKeyframeRequestCharacterization(t *testing.T) {
	callerPLI := func(t *testing.T, s *session, caller *srtp.Context) {
		t.Helper()
		s.mu.Lock()
		ssrc := s.state.Video.SSRC
		s.mu.Unlock()
		pli, err := (&rtcp.PictureLossIndication{SenderSSRC: 5, MediaSSRC: ssrc}).Marshal()
		require.NoError(t, err)
		encrypted, err := caller.EncryptRTCP(nil, pli, nil)
		require.NoError(t, err)
		s.handleRTCP(encrypted)
	}
	t.Run("unanchored request is refused and lost", func(t *testing.T) {
		traces := &keyframeTraces{}
		_, s, caller := packetSession(t, nil, traces.record)
		callerPLI(t, s, caller)
		s.handleRTP(callerVP8(t, caller, 789, 1, 3000, true, []byte{0x10, 0}))
		require.Empty(t, traces.sent())
	})
	t.Run("each request sends one PLI", func(t *testing.T) {
		traces := &keyframeTraces{}
		_, s, caller := packetSession(t, nil, traces.record)
		s.handleRTP(callerVP8(t, caller, 789, 1, 3000, true, []byte{0x10, 0}))
		for range 3 {
			callerPLI(t, s, caller)
		}
		require.Equal(t, []string{"PLI", "PLI", "PLI"}, traces.sent())
	})
	t.Run("a resumed call retries once, inside echo", func(t *testing.T) {
		traces := &keyframeTraces{}
		_, s, caller := packetSession(t, nil, traces.record)
		require.NoError(t, s.worker.RequestKeyframe(t.Context(), s.id))
		require.Empty(t, traces.sent())
		for seq := range uint16(3) {
			s.handleRTP(callerVP8(t, caller, 789, 1+seq, 3000*uint32(seq), true, []byte{0x10, 0}))
		}
		require.Equal(t, []string{"resume-first-video"}, traces.sent())
	})
	t.Run("rate envelope and fence", func(t *testing.T) {
		caps := h264ModelCaps()
		s, caller, traces := relayedCodecCall(t, &caps, chromeVideoOffer())
		s.handleRTP(keyframePacket(t, caller, 109, 7))
		require.Empty(t, traces.sent(), "H.264 without a live model session asks for nothing")
		callerPLI(t, s, caller)
		require.Equal(t, []string{"PLI"}, traces.sent(), "the caller's own PLI is still answered")
		s.mu.Lock()
		defer s.mu.Unlock()
		s.needsKeyframe = true
		start, sent := time.Now(), 1
		for s.requestKeyframe("test") {
			sent++
			s.needsKeyframe = true
		}
		// The bucket refills at 100 per second while the loop runs.
		require.InDelta(t, checkpointSRTCPBurst, sent, 1+100*time.Since(start).Seconds())
		require.True(t, s.needsKeyframe, "a refused request leaves the resume request pending")
		index := s.state.Video.SRTCPIndex
		time.Sleep(20 * time.Millisecond)
		s.fenced.Store(true)
		require.False(t, s.requestKeyframe("test"), "a fenced session asks for nothing")
		s.fenced.Store(false)
		require.True(t, s.requestKeyframe("test"))
		require.Equal(t, index+1, s.state.Video.SRTCPIndex, "each sent PLI spends one SRTCP index")
		require.False(t, s.needsKeyframe)
	})
}
