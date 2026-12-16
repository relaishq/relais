package mediaworker

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/srtp/v3"
	"github.com/relaishq/relais/internal/agenthost"
	legacy "github.com/relaishq/relais/pkg/agent"
	agent "github.com/relaishq/relais/pkg/agent/v2"
	"github.com/stretchr/testify/require"
)

// echoTraces records the origins of sent packets.
type echoTraces struct {
	mu      sync.Mutex
	origins []string
}

func (e *echoTraces) record(p PacketTrace) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.origins = append(e.origins, p.Origin)
}

func (e *echoTraces) count(origin string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := 0
	for _, o := range e.origins {
		if o == origin {
			n++
		}
	}
	return n
}

type quietV2Agent struct{}

func (quietV2Agent) Handle(context.Context, agent.Event) (agent.Effects, error) {
	return agent.Effects{}, nil
}
func (quietV2Agent) Save(context.Context) (agent.State, error)  { return agent.State{Version: 1}, nil }
func (quietV2Agent) Restore(context.Context, agent.State) error { return nil }

// packetSession starts a session with one audio and one video track whose
// caller SRTP context is returned. factory nil uses the default echo agent.
func packetSession(t *testing.T, factory legacy.Factory, trace func(PacketTrace), video ...VideoConfig) (*Worker, *session, *srtp.Context) {
	t.Helper()
	cfg := Config{Agent: AgentConfig{Factory: factory}, PacketTrace: trace}
	if len(video) > 0 {
		cfg.Agent.Video = video[0]
	}
	w, err := New(cfg)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, w.Close()) })
	s := sessionFromState(w, sessionState{ID: "video-unit", ICE: iceState{RemoteAddr: w.LocalAddr()}, SRTP: srtpState{Inbound: make(map[uint32]uint64)},
		Audio: trackState{MID: "0", SSRC: 123, PayloadType: 111, InitialSeq: 1200}, Video: trackState{MID: "1", SSRC: 124, PayloadType: 96, InitialSeq: 1200}})
	require.NoError(t, s.initAgent(false, ResumeOptions{}))
	profile := srtp.ProtectionProfileAeadAes128Gcm
	keys := testSessionKeys(t, profile)
	s.srtpIn = testContext(t, keys.RemoteMasterKey, keys.RemoteMasterSalt, profile)
	s.srtpOut = testContext(t, keys.LocalMasterKey, keys.LocalMasterSalt, profile)
	caller := testContext(t, keys.RemoteMasterKey, keys.RemoteMasterSalt, profile)
	w.mu.Lock()
	w.sessions[s.id] = s
	w.running.Add(1)
	w.mu.Unlock()
	go func() { defer w.running.Done(); s.agentLoop() }()
	if s.unit.agent.v2 != nil {
		close(s.unit.agent.v2.ready) // DTLS would mark the session ready
	}
	t.Cleanup(s.close)
	return w, s, caller
}

func callerVP8(t *testing.T, caller *srtp.Context, ssrc uint32, seq uint16, ts uint32, marker bool, payload []byte) []byte {
	t.Helper()
	raw, err := (&rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: 96, SequenceNumber: seq, Timestamp: ts, SSRC: ssrc, Marker: marker}, Payload: payload}).Marshal()
	require.NoError(t, err)
	encrypted, err := caller.EncryptRTP(nil, raw, nil)
	require.NoError(t, err)
	return encrypted
}

// TestVideoEchoAndPLICharacterization pins the echo and keyframe-request
// behaviour that ADR 0019's video tap must leave unchanged: every caller
// video packet is echoed, and the worker sends exactly one PLI per caller
// PLI, for the default echo agent and for a v2 agent without video input.
func TestVideoEchoAndPLICharacterization(t *testing.T) {
	for name, factory := range map[string]legacy.Factory{
		"echo":     nil,
		"v2-audio": agenthost.Factory(agenthost.Registration{Name: "quiet/v1", Factory: func(agent.FactoryArgs) agent.Agent { return quietV2Agent{} }}),
	} {
		t.Run(name, func(t *testing.T) {
			traces := &echoTraces{}
			_, s, caller := packetSession(t, factory, traces.record)
			for seq := range uint16(6) {
				// Three two-packet frames; the first is a keyframe.
				first := seq%2 == 0
				payload := []byte{0x00, 0x01, 0x02}
				if first {
					payload = []byte{0x10, byte(seq / 2 & 1), 0x02} // S=1; frame 0 is a keyframe
				}
				s.handleRTP(callerVP8(t, caller, 789, 100+seq, 3000*uint32(seq/2), !first, payload))
			}
			pli, err := (&rtcp.PictureLossIndication{SenderSSRC: 5, MediaSSRC: 124}).Marshal()
			require.NoError(t, err)
			encrypted, err := caller.EncryptRTCP(nil, pli, nil)
			require.NoError(t, err)
			s.handleRTCP(encrypted)
			s.mu.Lock()
			packets := s.state.Video.Packets
			s.mu.Unlock()
			require.EqualValues(t, 6, packets, "every caller video packet is echoed")
			require.Equal(t, 6, traces.count("echo"), "echo traces")
			require.Eventually(t, func() bool { return traces.count("keyframe-request") == 1 }, time.Second, time.Millisecond)
		})
	}
}
