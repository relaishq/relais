package main

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/relaishq/relais/examples/voice-agent/voice"
	agent "github.com/relaishq/relais/pkg/agent/v2"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/stretchr/testify/require"
)

// voiceTurn is one question to the model, with the worker process that asked it.
type voiceTurn struct {
	worker  string
	Text    string
	History []voice.Exchange
}

// voiceHosts is a deployment whose media host runs the voice agent.
type voiceHosts struct {
	*carrierHosts
	key   string // for the model; it must not leave the environment
	turns chan voiceTurn
}

// startVoiceHosts gives the media host's worker split checkpoints. args are the
// settings of the function worker.
func startVoiceHosts(t *testing.T, args ...string) *voiceHosts {
	t.Helper()
	h := &voiceHosts{carrierHosts: startCarrierHosts(t), key: "canary-" + rand.Text(), turns: make(chan voiceTurn, 8)}
	h.stopFunctions(t)
	build := exec.CommandContext(h.ctx, "go", "build", "-o", filepath.Join(h.dir, "relais-worker"), "../../examples/voice-agent/testdata/voice-worker")
	out, err := build.CombinedOutput()
	require.NoError(t, err, "%s", out)
	audio := []byte{1} // the format of a recording, with five packets
	for range 5 {
		audio = append(binary.BigEndian.AppendUint16(audio, 3), 0xf8, 0xff, 0xfe)
	}
	speech, err := voice.RecordingOgg(audio)
	require.NoError(t, err)
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+h.key {
			http.Error(w, "wrong key", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/transcribe":
			_, _ = w.Write([]byte("question"))
		case "/reply":
			turn := voiceTurn{worker: r.Header.Get("Worker-Process")}
			if err := json.NewDecoder(r.Body).Decode(&turn); err != nil {
				t.Error(err)
			}
			h.turns <- turn
			_, _ = fmt.Fprintf(w, "answer %d", len(turn.History)+1)
		case "/speech":
			_, _ = w.Write(speech)
		}
	}))
	t.Cleanup(model.Close)
	env := []string{"OPENAI_API_KEY=" + h.key, "TEST_MODEL_URL=" + model.URL}
	const host = "relais-worker@0.service"
	h.memberEnv[host] = append(h.memberEnv[host], env...)
	h.units[host].args = append(h.units[host].args, "-agent-split-checkpoints")
	h.controlEnv = env
	h.controlArgs = []string{"-cold-carrier-env=OPENAI_API_KEY", "-cold-carrier-env=TEST_MODEL_URL"}
	for _, arg := range args {
		h.controlArgs = append(h.controlArgs, "-cold-carrier-arg="+arg)
	}
	return h
}

// ask speaks to the agent, hears its answer and returns what the model was asked.
// Its sequence numbers follow the turns.
func (h *voiceHosts) ask(t *testing.T, c *carrierCall, turn uint64) voiceTurn {
	t.Helper()
	press := func(sequence uint64, name string) {
		t.Helper()
		body, err := json.Marshal(agent.ControlMessage{ID: fmt.Sprint(sequence), Sequence: sequence, Name: name})
		require.NoError(t, err)
		var last string
		defer func() {
			if t.Failed() {
				t.Logf("last reply to %s: %s", name, last)
			}
		}()
		require.Eventually(t, func() bool {
			r, err := http.NewRequestWithContext(h.ctx, http.MethodPost, h.harness.SignalingURL()+"/"+c.SessionID()+"/agent/control", bytes.NewReader(body))
			require.NoError(t, err)
			r.Header.Set("Content-Type", "application/json")
			resp, err := h.caller.RoundTrip(r)
			if err != nil {
				return false
			}
			reply, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			last = resp.Status + " " + string(reply)
			return resp.StatusCode == http.StatusOK
		}, 10*time.Second, 50*time.Millisecond, name)
	}
	press(2*turn-1, "ptt.start")
	require.NoError(t, c.SendMedia(h.ctx, 300*time.Millisecond))
	// The agent has nothing to say until the button is released.
	before := audioPackets(c.Call)
	press(2*turn, "ptt.stop")
	asked := receive(t, h.turns)
	require.Eventually(t, func() bool { return audioPackets(c.Call) >= before+5 }, 10*time.Second, 20*time.Millisecond, "the caller did not hear the answer")
	return asked
}

// requireNoKey looks for the model key where other users can read.
func (h *voiceHosts) requireNoKey(t *testing.T) {
	t.Helper()
	commands, err := exec.Command("ps", "-axww", "-o", "command=").Output()
	require.NoError(t, err)
	require.NotContains(t, string(commands), h.key)
	logs, err := filepath.Glob(filepath.Join(h.dir, "*.log"))
	require.NoError(t, err)
	require.NotEmpty(t, logs)
	for _, name := range logs {
		text, err := os.ReadFile(name)
		require.NoError(t, err)
		require.NotContains(t, string(text), h.key, name)
	}
}

// hostCall is one call that only the media host answers. waiting is control's
// reason.
func (h *voiceHosts) hostCall(t *testing.T, waiting string) {
	t.Helper()
	answer := h.dialHost(t)
	require.Eventually(t, func() bool { return strings.Contains(h.controlLog(t), waiting) }, 20*time.Second, 20*time.Millisecond)
	require.Eventually(t, func() bool { return h.workers(t) == 0 }, 5*time.Second, 50*time.Millisecond, "the function worker outlived its work")
	require.Zero(t, h.turn.server.AllocationCount())
	h.boot(t)
	c := answer()
	require.Less(t, c.connected, mediaworker.CreateRetryWindow)
	require.Empty(t, h.ask(t, c, 1).History)
	_, err := c.Hangup(h.ctx)
	require.NoError(t, err)
	h.requireIdle(t, c, time.Now())
}

const noHostAgent = "no host has reported its agent yet"

// The first call of a deployment waits for the media host, which then reports
// its agent. The second call starts on the carrier, where the function runs the
// same agent. The agent is silent while the call changes to the relay and moves
// to the host, and knows the conversation there.
func TestCarrierGateVoiceAgent(t *testing.T) {
	requireCarrierGate(t)
	t.Parallel()
	h := startVoiceHosts(t, "-agent-split-checkpoints")
	h.hostCall(t, noHostAgent)

	c := h.connect(t)
	first := h.ask(t, c, 1)
	require.Empty(t, first.History)
	h.requireNoKey(t)
	h.boot(t)
	stop := h.send(t, c)
	h.requireMoved(t, c)
	h.requireFunctionGone(t)
	stop()
	second := h.ask(t, c, 2)
	require.NotEqual(t, first.worker, second.worker, "one process asked both questions")
	require.Equal(t, []voice.Exchange{{User: "question", Assistant: "answer 1"}}, second.History)
	_, err := c.Hangup(h.ctx)
	require.NoError(t, err)
	h.requireIdle(t, c, time.Now())
	h.requireNoKey(t)
}

// The function runs the agent without the host's checkpoint setting, so the host
// could not take the call over. Control knows it before the answer.
func TestCarrierGateDifferentAgent(t *testing.T) {
	requireCarrierGate(t)
	t.Parallel()
	h := startVoiceHosts(t, "-agent-max-snapshot-bytes=24576", "-agent-snapshot-bytes-per-second=270336", "-agent-snapshot-burst-bytes=98304")
	h.hostCall(t, noHostAgent)
	h.hostCall(t, "the carrier worker and the host run different agents or builds")
	require.Contains(t, h.controlLog(t), "host_agent=")
	require.Zero(t, h.turn.created.Load())
	h.requireNoKey(t)
}
