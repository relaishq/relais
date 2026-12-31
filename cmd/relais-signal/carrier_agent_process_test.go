package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/relaishq/relais/examples/voice-agent/voice"
	"github.com/relaishq/relais/internal/clusterprocess"
	"github.com/relaishq/relais/internal/componentcodec"
	agent "github.com/relaishq/relais/pkg/agent/v2"
	"github.com/relaishq/relais/pkg/callharness"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/stretchr/testify/assert"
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
	mu    sync.Mutex
	heard []callharness.AudioReceipt // of the present call
	// The packets heard before the kill and when the takeover was seen.
	killed, takenOver int
}

// speech is one answer, with packets that no other answer has.
func speech(answer int) (packets [][]byte) {
	for i := range byte(5) {
		packets = append(packets, []byte{0xf8, 0x10, byte(answer), i}) // no silence, which is f8 ff fe
	}
	return packets
}

// startVoiceHosts takes the agent settings of the media host's worker and of the
// function worker.
func startVoiceHosts(t *testing.T, host, function []string) *voiceHosts {
	t.Helper()
	return startVoiceHostsOn(t, startCarrierHosts(t), host, function)
}

func startVoiceHostsOn(t *testing.T, hosts *carrierHosts, host, function []string) *voiceHosts {
	t.Helper()
	h := &voiceHosts{carrierHosts: hosts, key: "canary-" + rand.Text(), turns: make(chan voiceTurn, 8)}
	h.stopFunctions(t)
	build := exec.CommandContext(h.ctx, "go", "build", "-o", filepath.Join(h.dir, "relais-worker"), "../../examples/voice-agent/testdata/voice-worker")
	out, err := build.CombinedOutput()
	require.NoError(t, err, "%s", out)
	h.options.RecordAudioHashes = true
	h.options.AudioTrace = func(r callharness.AudioReceipt) {
		if r.Boundary == callharness.AudioTrackRead {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.heard = append(h.heard, r)
		}
	}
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
			var text string
			var answer int
			err := json.NewDecoder(r.Body).Decode(&text)
			if err == nil {
				_, err = fmt.Sscanf(text, "answer %d", &answer)
			}
			audio := []byte{1} // the format of a recording
			for _, packet := range speech(answer) {
				audio = append(binary.BigEndian.AppendUint16(audio, uint16(len(packet))), packet...)
			}
			ogg, e := voice.RecordingOgg(audio)
			if err := errors.Join(err, e); err != nil {
				t.Error(err)
			}
			_, _ = w.Write(ogg)
		}
	}))
	t.Cleanup(model.Close)
	env := []string{"OPENAI_API_KEY=" + h.key, "TEST_MODEL_URL=" + model.URL}
	const unit = "relais-worker@0.service"
	h.memberEnv[unit] = append(h.memberEnv[unit], env...)
	h.units[unit].args = append(h.units[unit].args, host...)
	h.controlEnv = append(h.controlEnv, env...)
	h.controlArgs = append(h.controlArgs, "-cold-carrier-env=OPENAI_API_KEY", "-cold-carrier-env=TEST_MODEL_URL")
	for _, arg := range function {
		h.controlArgs = append(h.controlArgs, "-cold-carrier-arg="+arg)
	}
	return h
}

// addWorker gives the media host a second worker with the settings of the first.
func (h *voiceHosts) addWorker(t *testing.T) {
	t.Helper()
	http, err := clusterprocess.FreeTCP()
	require.NoError(t, err)
	media, err := clusterprocess.FreeUDP()
	require.NoError(t, err)
	const first, second = "relais-worker@0.service", "relais-worker@1.service"
	h.units[second] = &idleUnit{args: append(slices.Clone(h.units[first].args), "-name=1", "-http="+http, "-media="+media)}
	h.memberEnv[second] = h.memberEnv[first]
	h.hostWorkers = append(h.hostWorkers, "1")
	h.controlArgs = append(h.controlArgs, "-worker=1=http://"+http)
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
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			r, err := http.NewRequestWithContext(h.ctx, http.MethodPost, h.harness.SignalingURL()+"/"+c.SessionID()+"/agent/control", bytes.NewReader(body))
			require.NoError(t, err)
			r.Header.Set("Content-Type", "application/json")
			resp, err := h.caller.RoundTrip(r)
			if err != nil {
				last = err.Error()
				continue
			}
			reply, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
			last = resp.Status + " " + string(reply)
		}
		require.Fail(t, "the agent did not accept the control message", "%s: %s", name, last)
	}
	press(2*turn-1, "ptt.start")
	require.NoError(t, c.SendMedia(h.ctx, 300*time.Millisecond))
	press(2*turn, "ptt.stop")
	asked := receive(t, h.turns)
	require.Eventually(t, func() bool { return h.heardAnswers(c, int(turn)) }, 10*time.Second, 20*time.Millisecond, "the caller did not hear each answer once and in order")
	return asked
}

// heardAnswers reports that the call has the first answers, once and in order,
// and else only silence.
func (h *voiceHosts) heardAnswers(c *carrierCall, answers int) bool {
	var want [][32]byte
	for answer := range answers {
		for _, packet := range speech(answer + 1) {
			want = append(want, sha256.Sum256(packet))
		}
	}
	silence := sha256.Sum256([]byte{0xf8, 0xff, 0xfe})
	return slices.Equal(want, slices.DeleteFunc(c.ReceivedAudio(), func(packet [32]byte) bool { return packet == silence }))
}

// stored is the conversation and the phase of the agent in the call's last stored
// checkpoint.
func (h *voiceHosts) stored(c *carrierCall) ([]voice.Exchange, string, error) {
	var state voice.State
	if tuple, err := h.store.ReadComponents(h.ctx, c.id); err == nil {
		var work, history []byte
		if err := errors.Join(componentcodec.Unmarshal(tuple.Components.Work, componentcodec.Work, &work),
			componentcodec.Unmarshal(tuple.Components.History, componentcodec.History, &history)); err != nil {
			return nil, "", err
		}
		err := errors.Join(json.Unmarshal(work, &state), json.Unmarshal(history, &state.History))
		return state.History, state.Phase, err
	}
	raw, err := h.store.GetState(h.ctx, c.id) // one checkpoint has no components
	if err != nil {
		return nil, "", err
	}
	var snapshot struct {
		State struct{ Agent struct{ State agent.State } }
	}
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		return nil, "", err
	}
	err = json.Unmarshal(snapshot.State.Agent.State.Bytes, &state)
	return state.History, state.Phase, err
}

// killOwner kills the media host's worker that has the call, after the store has
// the conversation and the end of its last answer. The host's other worker must
// take the call over on the same relay, without an ICE restart.
func (h *voiceHosts) killOwner(t *testing.T, c *carrierCall, conversation []voice.Exchange) {
	t.Helper()
	waited := time.Now()
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		history, phase, err := h.stored(c)
		require.NoError(collect, err)
		require.Equal(collect, conversation, history)
		require.Equal(collect, "idle", phase)
	}, 5*time.Second, 10*time.Millisecond, "the store does not have the last turn")
	t.Logf("the store had the last turn after %v", time.Since(waited))
	_, relay, err := h.store.Carrier(h.ctx, c.id)
	require.NoError(t, err)
	before, err := h.store.Get(h.ctx, c.id)
	require.NoError(t, err)
	h.twoHosts.mu.Lock() // not h.mu, which guards the audio
	owner := h.units["relais-worker@"+before.Worker.Name+".service"].child
	h.twoHosts.mu.Unlock()
	h.mu.Lock()
	h.killed = len(h.heard)
	h.mu.Unlock()
	killed := time.Now()
	require.NoError(t, owner.Signal(syscall.SIGKILL))
	after := before
	require.Eventually(t, func() bool {
		after, err = h.store.Get(h.ctx, c.id)
		return err == nil && after.Epoch > before.Epoch
	}, 10*time.Second, 10*time.Millisecond, "no worker took the call over")
	h.mu.Lock()
	h.takenOver = len(h.heard)
	h.mu.Unlock()
	t.Logf("worker %s took the call over %v after the kill of worker %s", after.Worker.Name, time.Since(killed), before.Worker.Name)
	require.Contains(t, h.hostWorkers, after.Worker.Name)
	require.NotEqual(t, before.Worker.Name, after.Worker.Name)
	_, now, err := h.store.Carrier(h.ctx, c.id)
	require.NoError(t, err)
	require.Equal(t, relay, now)
}

// hangUp ends the call and checks all its audio: one stream with a clock that
// never repeats or goes back, and with every sequence number once. Only a takeover
// can skip sequence numbers, once and forward: its checkpoint can be older than
// the last packet of the killed worker.
func (h *voiceHosts) hangUp(t *testing.T, c *carrierCall, answers int) {
	t.Helper()
	report, err := c.Hangup(h.ctx)
	require.NoError(t, err)
	require.Zero(t, report.DecryptionFailures.Total())
	require.True(t, h.heardAnswers(c, answers), "the audio changed after the last answer")
	h.mu.Lock()
	heard, killed, takenOver := h.heard, h.killed, h.takenOver
	h.heard, h.killed, h.takenOver = nil, 0, 0
	h.mu.Unlock()
	require.Len(t, heard, len(c.ReceivedAudio()))
	var skips []int
	for i, r := range heard[1:] {
		before := heard[i]
		require.Equal(t, before.SSRC, r.SSRC)
		if r.Sequence != before.Sequence+1 {
			skips = append(skips, i+1)
			require.True(t, killed > 0 && killed <= i+1 && i+1 <= takenOver, "packet %d of the call has sequence number %d after %d; the takeover was between packets %d and %d", i+1, r.Sequence, before.Sequence, killed, takenOver)
			require.Positive(t, int16(r.Sequence-before.Sequence), "packet %d after %d", r.Sequence, before.Sequence)
		}
		require.GreaterOrEqual(t, int32(r.Timestamp-before.Timestamp), int32(960), "packet %d", r.Sequence)
	}
	require.LessOrEqual(t, len(skips), 1, "more than one skip at the takeover: %v", skips)
	t.Logf("%d packets, skips at %v, takeover between %d and %d", len(heard), skips, killed, takenOver)
	h.requireIdle(t, c, time.Now())
}

// requireNoKey looks for the model key where other users can read.
func (h *voiceHosts) requireNoKey(t *testing.T) {
	t.Helper()
	require.Empty(t, published(t, h.dir, h.key), "the model key is public")
}

// published names the places where other users can read one of the secrets: a
// command line, or a program's log in dir.
func published(t *testing.T, dir string, secrets ...string) (places []string) {
	t.Helper()
	commands, err := exec.Command("ps", "-axww", "-o", "command=").Output()
	require.NoError(t, err)
	logs, err := filepath.Glob(filepath.Join(dir, "*.log"))
	require.NoError(t, err)
	require.NotEmpty(t, logs)
	texts := map[string]string{"a command line": string(commands)}
	for _, name := range logs {
		text, err := os.ReadFile(name)
		require.NoError(t, err)
		texts[filepath.Base(name)] = string(text)
	}
	for place, text := range texts {
		if slices.ContainsFunc(secrets, func(secret string) bool {
			return strings.Contains(text, secret) || strings.Contains(text, url.PathEscape(secret))
		}) {
			places = append(places, place)
		}
	}
	return places
}

// hostCall is one call that only the media host answers. waiting is control's
// reason.
func (h *voiceHosts) hostCall(t *testing.T, waiting string) {
	t.Helper()
	answer := h.dialHost(t)
	require.Eventually(t, func() bool { return strings.Contains(h.controlLog(t), waiting) }, 20*time.Second, 20*time.Millisecond)
	require.Eventually(t, func() bool { return h.workers(t) == 0 }, 5*time.Second, 50*time.Millisecond, "the function worker outlived its work")
	if !h.turn.provider {
		require.Zero(t, h.turn.server.AllocationCount())
	}
	h.boot(t)
	c := answer()
	require.Less(t, c.connected, mediaworker.CreateRetryWindow)
	require.Empty(t, h.ask(t, c, 1).History)
	h.hangUp(t, c, 1)
}

const noHostAgent = "no host has reported its agent yet"

// The agent settings of the two checkpoint profiles. The voice agent does not fit
// the default budgets of the single one.
var (
	splitCheckpoints = []string{"-agent-split-checkpoints"}
	oneCheckpoint    = []string{"-agent-max-snapshot-bytes=24576", "-agent-snapshot-bytes-per-second=270336", "-agent-snapshot-burst-bytes=98304"}
)

// The first call of a deployment waits for the media host, which then reports
// its agent. The second call starts on the carrier, where the function runs the
// same agent. The agent is silent while the call changes to the relay and moves
// to the host, and knows the conversation there. Then that worker of the host is
// killed. The other one takes the call over and answers the next question.
func TestCarrierGateVoiceAgent(t *testing.T) {
	requireCarrierGate(t)
	for name, settings := range map[string][]string{"split checkpoints": splitCheckpoints, "one checkpoint": oneCheckpoint} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := startVoiceHosts(t, settings, settings)
			h.addWorker(t)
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
			history := []voice.Exchange{{User: "question", Assistant: "answer 1"}}
			require.Equal(t, history, second.History)

			history = append(history, voice.Exchange{User: "question", Assistant: "answer 2"})
			h.killOwner(t, c, history)
			third := h.ask(t, c, 3)
			require.NotEqual(t, second.worker, third.worker, "the killed process asked again")
			require.Equal(t, history, third.History)
			h.hangUp(t, c, 3)
			h.requireNoKey(t)
		})
	}
}

// The function runs the agent without the host's checkpoint setting, so the host
// could not take the call over. Control knows it before the answer.
func TestCarrierGateDifferentAgent(t *testing.T) {
	requireCarrierGate(t)
	t.Parallel()
	h := startVoiceHosts(t, splitCheckpoints, oneCheckpoint)
	h.hostCall(t, noHostAgent)
	h.hostCall(t, "the carrier worker and the host run different agents or builds")
	require.Contains(t, h.controlLog(t), "host_agent=")
	require.Zero(t, h.turn.created.Load())
	h.requireNoKey(t)
}
