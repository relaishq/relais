//go:build turnspike

package nettopology

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"net/netip"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/relaishq/relais/examples/voice-agent/voice"
	"github.com/relaishq/relais/internal/agenthost"
	"github.com/relaishq/relais/internal/componentcodec"
	"github.com/relaishq/relais/internal/redistestenv"
	"github.com/relaishq/relais/pkg/agent/opusio"
	agent "github.com/relaishq/relais/pkg/agent/v2"
	"github.com/relaishq/relais/pkg/callharness"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/relaishq/relais/pkg/storage"
	"github.com/stretchr/testify/require"
)

// Observe the actual Opus passed to transcription and the conversation read by
// the reply task. The two workers use separate providers and the real PTT agent.
type scriptedVoice struct {
	speech  []byte
	input   chan [][]byte
	history chan []voice.Exchange
}

func (*scriptedVoice) Available() bool { return true }
func (p *scriptedVoice) Transcribe(ctx context.Context, _ string, ogg []byte) (string, error) {
	packets, err := opusPackets(ctx, ogg)
	if err == nil {
		p.input <- packets
	}
	return fmt.Sprintf("heard %d packets", len(packets)), err
}
func (p *scriptedVoice) Reply(_ context.Context, _, text string, history []voice.Exchange) (string, error) {
	p.history <- slices.Clone(history)
	return "reply to " + text, nil
}
func (p *scriptedVoice) Speech(context.Context, string, string) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(p.speech)), nil
}
func opusPackets(ctx context.Context, data []byte) ([][]byte, error) {
	reader, err := opusio.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	var packets [][]byte
	for {
		audio, err := reader.Next(ctx)
		if err == io.EOF {
			return packets, nil
		}
		if err != nil {
			return nil, err
		}
		packets = append(packets, audio.Packets...)
	}
}

func TestVoiceAgentCarrierHandover(t *testing.T) {
	for _, backend := range []string{"memory", "redis"} {
		for _, scenario := range []string{"move", "silent-move", "rollback", "split-move", "split-rollback"} {
			t.Run(backend+"/"+scenario, func(t *testing.T) {
				var store carrierBackend = sessionstore.NewMemory()
				if backend == "redis" {
					addr := redistestenv.Address(t)
					if addr == "" {
						if os.Getenv("RELAIS_TEST_REDIS_REQUIRE") == "1" {
							t.Fatal("dedicated Redis required")
						}
						t.Skip("no dedicated Redis")
					}
					r, err := sessionstore.NewRedis(t.Context(), storage.RedisConfig{Addr: addr, Prefix: "voice-carrier:" + rand.Text() + ":"}, make([]byte, 32))
					require.NoError(t, err)
					t.Cleanup(func() { _ = r.Close() })
					store = r
				}
				voiceCarrier(t, store, strings.HasPrefix(scenario, "split"), strings.HasSuffix(scenario, "rollback"), scenario == "silent-move")
			})
		}
	}
}

func voiceCarrier(t *testing.T, store carrierBackend, split, rollback, silent bool) {
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	source, err := os.ReadFile("../../pkg/callharness/testdata/caller-audio.ogg")
	require.NoError(t, err)
	frames, err := opusPackets(ctx, source)
	require.NoError(t, err)
	newWorker := func() (mediaworker.Config, *scriptedVoice) {
		provider := &scriptedVoice{source, make(chan [][]byte, 4), make(chan []voice.Exchange, 4)}
		r := voice.Registration(provider, split)
		cfg := mediaworker.Config{SplitCheckpoints: split, Agent: mediaworker.AgentConfig{CallbackTimeout: 2 * time.Second, Factory: agenthost.Factory(agenthost.Registration{
			Name: r.Name, Factory: r.Factory, Bounds: agenthost.Bounds(r.Limits), Tasks: r.Tasks, SkipDrainWait: r.SkipDrainWait,
		})}, SnapshotLimits: mediaworker.SnapshotLimits{MaxBytes: 24576, BytesPerSecond: 270336, BurstBytes: 98304}}
		return cfg, provider
	}
	cold, onCold := newWorker()
	loop := netip.MustParseAddrPort("127.0.0.1:0")
	caller, err := carrierUDP("", loop)
	require.NoError(t, err)
	defer caller.Close()
	late := newLateRelay(t)
	f := startCarrierWorker(t, store, cold, "", loop, loop, loop, udpTuple(caller.LocalAddr()), netip.Addr.IsLoopback, late.binding())
	require.NoError(t, f.plane.SpikeTurnBounds(3*time.Second, 10*time.Second, f.worker.SpikePendingCheck))
	server := httptest.NewServer(f.loopbackSignaling())
	defer server.Close()
	h, err := callharness.Start(callharness.Options{External: &callharness.ExternalTopology{SignalingURL: server.URL + "/calls", RelayAddr: f.public, CallerSocket: func() (net.PacketConn, error) { return caller, nil }}})
	require.NoError(t, err)
	defer h.Close()
	call, err := h.Dial(ctx, callharness.CallOptions{Worker: -1, RelayChange: true, MediaProgress: true, RecordAudioHashes: true})
	require.NoError(t, err)
	id := call.SessionID()
	worker, provider := f.worker, onCold
	var sequence uint64
	control := func(name string) {
		t.Helper()
		sequence++
		m := agent.ControlMessage{ID: fmt.Sprint(sequence), Sequence: sequence, Name: name}
		require.Eventually(t, func() bool { got, err := f.plane.AgentControl(ctx, id, m); return err == nil && got.Checkpointed }, 4*time.Second, 10*time.Millisecond, name)
	}
	record := func(duration time.Duration) [][]byte {
		t.Helper()
		before := call.RelaySnapshot().SentAudio.Frames
		require.NoError(t, call.SendMedia(ctx, duration))
		sent := call.RelaySnapshot().SentAudio.Frames
		require.Greater(t, sent, before)
		require.Eventually(t, func() bool {
			_, progress, err := worker.SessionAgent(id)
			return err == nil && progress.Consumed == uint64(sent)
		}, 3*time.Second, 5*time.Millisecond, "agent consumed all %d caller packets", sent)
		return frames[:sent-before]
	}
	silence := sha256.Sum256([]byte{0xf8, 0xff, 0xfe})
	var speech [][32]byte // the start of each reply
	for _, frame := range frames[:10] {
		speech = append(speech, sha256.Sum256(frame))
	}
	var lastID uint64
	var heard bool
	reply := func(want [][]byte, history []voice.Exchange) voice.Exchange {
		t.Helper()
		before := len(call.ReceivedAudio())
		control("ptt.stop")
		select {
		case got := <-provider.input:
			require.Len(t, got, len(want))
			for i, packet := range got {
				// The caller puts an incrementing 64-bit ID in Opus padding.
				require.Len(t, packet, len(want[i])+10)
				require.Equal(t, []byte{want[i][0] | 3, 0x41, 8}, packet[:3])
				require.Equal(t, want[i][1:], packet[3:len(packet)-8])
				id := binary.BigEndian.Uint64(packet[len(packet)-8:])
				if heard {
					require.Equal(t, lastID+1, id)
				}
				lastID = id
				heard = true
			}
		case <-ctx.Done():
			t.Fatal("no transcription")
		}
		select {
		case got := <-provider.history:
			require.Equal(t, history, got)
		case <-ctx.Done():
			t.Fatal("no reply")
		}
		spoken := func() [][32]byte {
			return slices.DeleteFunc(call.ReceivedAudio()[before:], func(packet [32]byte) bool { return packet == silence })
		}
		require.Eventually(t, func() bool { return len(spoken()) >= len(speech) }, 4*time.Second, 10*time.Millisecond, "caller heard this worker's reply")
		require.Equal(t, speech, spoken()[:len(speech)])
		text := fmt.Sprintf("heard %d packets", len(want))
		return voice.Exchange{User: text, Assistant: "reply to " + text}
	}

	control("ptt.start")
	first := record(140 * time.Millisecond)
	var setup []byte
	if split {
		tuple, err := store.(sessionstore.ComponentStore).ReadComponents(ctx, id)
		require.NoError(t, err)
		setup = tuple.Components.Setup
	}
	var public netip.AddrPort
	if rollback {
		sink, err := carrierUDP("", loop)
		require.NoError(t, err)
		defer sink.Close()
		public = udpTuple(sink.LocalAddr())
	}
	require.NoError(t, late.start(ctx, f, loop.String(), public))
	generation, slot := uint64(1), "r1"
	if rollback {
		generation, slot = 2, "turn:"+id
	}
	wait := func(ready func(sessionstore.CarrierRecord, sessionstore.RelayAssignment) bool) {
		t.Helper()
		require.Eventually(t, func() bool {
			require.NoError(t, f.plane.SpikeReconcileCarrier(ctx, id))
			rec, at, err := store.Carrier(ctx, id)
			require.NoError(t, err)
			require.Empty(t, rec.End)
			return ready(rec, at)
		}, 14*time.Second, 20*time.Millisecond)
	}
	wait(func(_ sessionstore.CarrierRecord, at sessionstore.RelayAssignment) bool {
		return at.Generation == generation && at.Slot == slot
	})
	candidate := late.target.Load().PublicAddr()
	if rollback {
		candidate = f.public
	}
	require.Eventually(t, func() bool { return call.SpikeSelectedRelay(generation, candidate.String()) }, 4*time.Second, 10*time.Millisecond)
	first = append(slices.Clone(first), record(80*time.Millisecond)...)
	confirmed := func() {
		t.Helper()
		wait(func(rec sessionstore.CarrierRecord, at sessionstore.RelayAssignment) bool {
			_, proof, err := store.RelayConfirmation(ctx, id)
			return err == nil && proof.Confirmed(at) && (rollback || rec.Release == sessionstore.CarrierReleased)
		})
	}
	if silent {
		confirmed() // the agent still listens, so only silence can prove the new path
	}
	exchange := reply(first, nil)
	confirmed()
	if rollback {
		require.Equal(t, 1, f.server.AllocationCount(), "rollback retained TURN")
	} else {
		require.Eventually(t, func() bool { return f.server.AllocationCount() == 0 }, 2*time.Second, 10*time.Millisecond, "TURN released before move")
	}
	control("ptt.start")
	second := record(180 * time.Millisecond)
	if !rollback {
		addHost := func(name string, cfg mediaworker.Config) *mediaworker.Worker {
			r := late.target.Load()
			cfg.Name, cfg.Relay = name, &mediaworker.RelayConfig{Addr: r.WorkerAddr(), PublicAddr: r.PublicAddr(), Owners: store}
			host, err := mediaworker.New(cfg)
			require.NoError(t, err)
			t.Cleanup(func() { _ = host.Close() })
			api := httptest.NewServer(host.PrivateHandler())
			t.Cleanup(api.Close)
			require.NoError(t, f.plane.Register(name, host.LocalAddr(), &controlplane.RemoteWorker{URL: api.URL, Client: api.Client()}))
			registry := controlplane.RelayWorkerRegistry{Slot: "r1"}
			require.NoError(t, registry.Sync(ctx, f.plane, late.api))
			return host
		}
		addHost("echo-host", mediaworker.Config{})
		require.ErrorContains(t, f.plane.SpikeMoveReleasedCarrier(ctx, id), "no media host runs the agent")
		cfg, onHost := newWorker()
		host := addHost("media-host", cfg)
		require.Eventually(t, func() bool {
			require.NoError(t, f.plane.SpikeMoveReleasedCarrier(ctx, id))
			lease, err := store.Get(ctx, id)
			return err == nil && lease.Worker != f.worker.OwnerID()
		}, 3*time.Second, 25*time.Millisecond)
		lease, err := store.Get(ctx, id)
		require.NoError(t, err)
		require.Equal(t, host.OwnerID(), lease.Worker)
		worker, provider = host, onHost
	}
	if split {
		tuple, err := store.(sessionstore.ComponentStore).ReadComponents(ctx, id)
		require.NoError(t, err)
		require.Equal(t, setup, tuple.Components.Setup)
		require.Equal(t, worker.OwnerID().String(), tuple.Metadata.Owner)
		var raw []byte
		require.NoError(t, componentcodec.Unmarshal(tuple.Components.History, componentcodec.History, &raw))
		var history []voice.Exchange
		require.NoError(t, json.Unmarshal(raw, &history))
		require.Equal(t, []voice.Exchange{exchange}, history)
	}
	second = append(slices.Clone(second), record(100*time.Millisecond)...)
	reply(second, []voice.Exchange{exchange})
	require.Empty(t, onCold.input)
	require.Empty(t, onCold.history)
	require.Empty(t, provider.input)
	require.Empty(t, provider.history)
}
