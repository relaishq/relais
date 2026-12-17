package mediaworker

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/srtp/v3"
	"github.com/relaishq/relais/internal/agenthost"
	"github.com/relaishq/relais/internal/iceufrag"
	legacy "github.com/relaishq/relais/pkg/agent"
	agent "github.com/relaishq/relais/pkg/agent/v2"
	"github.com/stretchr/testify/require"
)

// establishedCaller establishes a call on w and returns its session with a
// sender of authenticated caller audio over the real UDP path.
func establishedCaller(t *testing.T, w *Worker) (*session, func(seq uint16)) {
	t.Helper()
	call, client, endpoint := handshakeDTLSCaller(t, w)
	s := w.session(call.id)
	require.NotNil(t, s)
	require.Eventually(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.srtpIn != nil
	}, 5*time.Second, 10*time.Millisecond, "worker established the session")
	state, ok := client.ConnectionState()
	require.True(t, ok)
	cfg := srtp.Config{Profile: srtp.ProtectionProfileAeadAes128Gcm}
	require.NoError(t, cfg.ExtractSessionKeysFromDTLS(&state, true))
	caller := testContext(t, cfg.Keys.LocalMasterKey, cfg.Keys.LocalMasterSalt, cfg.Profile)
	return s, func(seq uint16) {
		_, err := endpoint.conn.WriteToUDPAddrPort(testEncrypt(t, caller, 456, seq), w.MediaAddr())
		require.NoError(t, err)
	}
}

// beginRelayRestart marks a relay restart pending on s.
func beginRelayRestart(s *session) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pendingICE := s.state.ICE
	pendingICE.LocalUfrag = iceufrag.Format(s.id, 2)
	s.pendingRestart = &pendingRestart{ice: pendingICE, switched: make(chan struct{}), aborted: make(chan struct{})}
}

// commitRelayRestart ends the pending restart, as its store commit does.
// These calls have no relay leg, so caller packets must not meet the pending
// switch.
func commitRelayRestart(s *session) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pendingRestart = nil
}

// refusedExportCaller establishes a call on w and refuses one planned-move
// export because a relay restart is pending (#770). The refusal precedes the
// flush: it pauses nothing and holds no move memory. The restart then commits.
func refusedExportCaller(t *testing.T, w *Worker) (*session, func(seq uint16)) {
	t.Helper()
	s, send := establishedCaller(t, w)
	beginRelayRestart(s)
	moveBytes := w.moveBytes.Load()
	data, err := w.ExportSession(s.id)
	require.Nil(t, data)
	require.ErrorIs(t, err, ErrExportIncompatible)
	require.False(t, s.fenced.Load())
	require.NoError(t, s.ctx.Err(), "a definitive refusal keeps the call on the source")
	require.Equal(t, moveBytes, w.moveBytes.Load(), "the refusal releases its export scratch")
	commitRelayRestart(s)
	return s, send
}

func sentAudioPackets(s *session) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state.Audio.Packets
}

// A move refused for a pending relay restart must leave a custom agent
// serving the call: it hears the caller and its output reaches the caller.
func TestPendingRestartRefusalKeepsLegacyAgentServing(t *testing.T) {
	a := &countingAgent{}
	w, err := New(Config{Agent: AgentConfig{Factory: func(string) legacy.Agent { return a }, CallbackTimeout: 5 * time.Second}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, w.Close()) })
	s, send := refusedExportCaller(t, w)

	for seq := uint16(1); seq <= 3; seq++ {
		send(seq)
	}
	require.Eventually(t, func() bool {
		_, p, err := w.SessionAgent(s.id)
		return err == nil && p.Consumed == 3
	}, 5*time.Second, 10*time.Millisecond, "the agent hears the caller after the refused move")
	require.Eventually(t, func() bool { return sentAudioPackets(s) == 3 }, 5*time.Second, 10*time.Millisecond,
		"the agent's output reaches the caller after the refused move")
	require.Zero(t, w.AgentStats().InputDrops)
}

// A restart that begins while the flush has paused the agent is refused at
// capture. The capture still unpauses the agent. A restart already pending
// is refused before the flush, so the refusal never waits for a callback.
func TestPendingRestartDuringFlushUnpausesAgent(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var first atomic.Bool
	a := &countingAgent{process: func(context.Context, legacy.Input) error {
		if first.CompareAndSwap(false, true) {
			close(entered)
			<-release
		}
		return nil
	}}
	w, err := New(Config{Agent: AgentConfig{Factory: func(string) legacy.Agent { return a }, CallbackTimeout: 5 * time.Second}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, w.Close()) })
	s, send := establishedCaller(t, w)
	send(1)
	<-entered
	beginRelayRestart(s)
	_, err = w.ExportSession(s.id)
	require.ErrorIs(t, err, ErrExportIncompatible, "refused while the callback still runs")
	s.mu.Lock()
	paused := s.unit.agent.paused
	s.mu.Unlock()
	require.False(t, paused)
	commitRelayRestart(s)

	exported := make(chan error, 1)
	go func() { _, err := w.ExportSession(s.id); exported <- err }()
	require.Eventually(t, func() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.unit.agent.paused }, 5*time.Second, time.Millisecond)
	beginRelayRestart(s)
	close(release)
	require.ErrorIs(t, <-exported, ErrExportIncompatible)
	require.False(t, s.fenced.Load())
	commitRelayRestart(s)

	send(2)
	require.Eventually(t, func() bool {
		_, p, err := w.SessionAgent(s.id)
		return err == nil && p.Consumed == 2
	}, 5*time.Second, 10*time.Millisecond, "the agent hears the caller after the refused move")
}

// refusalSpeechAgent starts one speech task on the first caller audio and
// plays every audio chunk the task emits.
type refusalSpeechAgent struct {
	inputs atomic.Int64
}

func (a *refusalSpeechAgent) Handle(_ context.Context, e agent.Event) (agent.Effects, error) {
	switch {
	case e.Kind == agent.AudioInput:
		if a.inputs.Add(1) == 1 {
			return agent.Effects{StartTasks: []agent.TaskSpec{{Step: "reply", Kind: "speech/v1", Turn: 1, Class: agent.ReadOnly, Resume: agent.Retry}}}, nil
		}
	case e.Kind == agent.TaskMessage && e.Result.Chunk.Audio != nil:
		effects := agent.Effects{}
		for i := range e.Result.Chunk.Audio.Packets {
			effects.Audio = append(effects.Audio, agent.Audio{Turn: e.Result.Turn, Source: agent.AudioRef{TaskID: e.Result.TaskID, Sequence: e.Result.Sequence, PacketOffset: uint32(i)}})
		}
		return effects, nil
	}
	return agent.Effects{}, nil
}
func (*refusalSpeechAgent) Save(context.Context) (agent.State, error) {
	return agent.State{Version: 1}, nil
}
func (*refusalSpeechAgent) Restore(context.Context, agent.State) error { return nil }

// The v2 agent must also hear the caller, launch tasks and play their audio
// after the refusal. A later refusal, made while the task runs, precedes the
// pause: it does not interrupt the task.
func TestPendingRestartRefusalKeepsV2AgentServing(t *testing.T) {
	a := &refusalSpeechAgent{}
	launched := make(chan context.Context, 1)
	speech := func(ctx context.Context, run *agent.TaskRun) error {
		launched <- ctx
		silence := []byte{0xf8, 0xff, 0xfe} // RFC Opus silence, 20 ms
		if err := run.Emit(ctx, 1, agent.Chunk{Audio: &agent.EncodedAudio{Format: "audio/opus", Packets: [][]byte{silence, silence, silence}}}); err != nil {
			return err
		}
		<-ctx.Done()
		return ctx.Err()
	}
	// A generous callback deadline keeps a loaded race run from quarantining
	// the agent, which would end the call instead of refusing the move.
	w, err := New(Config{Agent: AgentConfig{CallbackTimeout: 5 * time.Second, Factory: agenthost.Factory(agenthost.Registration{
		Name: "refusal/v1", Factory: func(agent.FactoryArgs) agent.Agent { return a }, Tasks: map[string]agent.TaskHandler{"speech/v1": speech},
	})}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, w.Close()) })
	s, send := refusedExportCaller(t, w)

	send(1)
	require.Eventually(t, func() bool { return a.inputs.Load() == 1 }, 5*time.Second, 10*time.Millisecond,
		"the agent hears the caller after the refused move")
	var task context.Context
	select {
	case task = <-launched:
	case <-time.After(5 * time.Second):
		t.Fatal("the agent's task did not launch after the refused move")
	}
	require.Eventually(t, func() bool { return sentAudioPackets(s) == 3 }, 5*time.Second, 10*time.Millisecond,
		"the agent's playback reaches the caller after the refused move")

	beginRelayRestart(s)
	_, err = w.ExportSession(s.id)
	require.ErrorIs(t, err, ErrExportIncompatible)
	require.NoError(t, task.Err(), "a definitive refusal must not interrupt the running task")
	commitRelayRestart(s)
	send(2)
	require.Eventually(t, func() bool { return a.inputs.Load() == 2 }, 5*time.Second, 10*time.Millisecond,
		"the agent hears the caller after the second refused move")
}
