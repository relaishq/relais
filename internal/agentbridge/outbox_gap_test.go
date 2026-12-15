package agentbridge

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	legacy "github.com/relaishq/relais/pkg/agent"
	agent "github.com/relaishq/relais/pkg/agent/v2"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/websocket"
)

// #731: after an outbox overflow, steady 20 ms caller input must reach the
// bot again even though delivery acknowledgements trail the writer by the
// 100 ms task emission floor. Every lost input is reported in exactly one gap.
func TestOutboxGapResumesInputUnderSteadyInput(t *testing.T) {
	const (
		burst      = 40  // queued before the bot attaches; overflows 32 records
		steady     = 300 // 6 s of 20 ms input after attachment
		ackEvery   = 5   // one delivery acknowledgement per 100 ms
		ackLag     = 5   // the acknowledgement carries progress from 100 ms earlier
		resumeStep = 25  // input must flow again within 500 ms
	)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	b, err := New(Config{URL: "ws://127.0.0.1:9102/bridge", Token: "isolated-test-token"})
	require.NoError(t, err)
	a := b.Registration().Factory(agent.FactoryArgs{SessionID: "session", MaxStateBytes: 1024, MaxHistoryBytes: 8192}).(*adapter)
	index := uint64(0)
	input := func() {
		index++
		_, e := a.Handle(ctx, agent.Event{Kind: agent.AudioInput, Input: &legacy.Input{Payload: transportOpus, Progress: legacy.Progress{Index: index}}})
		require.NoError(t, e)
		a.Accepted()
	}
	for range burst {
		input()
	}

	var mu sync.Mutex
	delivered := map[uint64]int{}
	type gap struct{ first, last uint64 }
	var gaps []gap
	server := httptest.NewServer(websocket.Handler(func(conn *websocket.Conn) {
		_ = b.write(ctx, conn, a, mediaworker.BridgeOutputScope{}, make(chan any), nil)
	}))
	defer server.Close()
	conn, err := websocket.Dial("ws"+strings.TrimPrefix(server.URL, "http"), "", "http://localhost")
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	go func() {
		for {
			var raw []byte
			if websocket.Message.Receive(conn, &raw) != nil {
				return
			}
			mu.Lock()
			if len(raw) > 0 && raw[0] == 1 {
				delivered[binary.BigEndian.Uint64(raw[5:13])]++
			} else {
				var m struct {
					Type  string `json:"type"`
					First uint64 `json:"first_seq"`
					Last  uint64 `json:"last_seq"`
				}
				if json.Unmarshal(raw, &m) == nil && m.Type == "input_gap" {
					gaps = append(gaps, gap{m.First, m.Last})
				}
			}
			mu.Unlock()
		}
	}()
	// The socket writer is fast; only the acknowledgement path is slow.
	drained := func() {
		require.Eventually(t, func() bool {
			_, pending := a.nextOutbox(a.delivered.Load(), mediaworker.BridgeOutputScope{})
			return !pending
		}, 5*time.Second, time.Millisecond)
	}
	a.Accepted()
	drained()
	var acks []uint64
	for step := range steady {
		if step%ackEvery == 0 {
			acks = append(acks, a.delivered.Load())
		}
		if step >= ackLag && (step-ackLag)%ackEvery == 0 {
			ack := acks[0]
			acks = acks[1:]
			_, e := a.Handle(ctx, agent.Event{Kind: agent.TaskMessage, Result: &agent.TaskResult{Chunk: agent.Chunk{Data: mustJSON(t, adapterUpdate{Delivered: ack})}}})
			require.NoError(t, e)
			a.Accepted()
		}
		input()
		drained()
	}
	// Wait for the client to read everything the writer sent.
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		lost := uint64(0)
		for _, g := range gaps {
			lost += g.last - g.first + 1
		}
		return uint64(len(delivered))+lost >= index
	}, 5*time.Second, 10*time.Millisecond, "every input is either delivered or reported lost")
	mu.Lock()
	defer mu.Unlock()
	reported := map[uint64]int{}
	for _, g := range gaps {
		require.LessOrEqual(t, g.first, g.last)
		for i := g.first; i <= g.last; i++ {
			reported[i]++
		}
	}
	resumedAt := -1
	for step := range steady {
		if delivered[burst+1+uint64(step)] > 0 {
			resumedAt = step
			break
		}
	}
	t.Logf("inputs=%d delivered=%d lost=%d gap_messages=%d resumed_after_steps=%d", index, len(delivered), len(reported), len(gaps), resumedAt)
	for i := uint64(1); i <= index; i++ {
		require.Equalf(t, 1, delivered[i]+reported[i], "input %d: delivered %d times, reported lost %d times", i, delivered[i], reported[i])
	}
	require.GreaterOrEqual(t, resumedAt, 0, "input never reached the bot again after the overflow")
	require.LessOrEqual(t, resumedAt, resumeStep, "input resumed too late after the overflow")
	for i := index - steady/2; i <= index; i++ {
		require.Equalf(t, 1, delivered[i], "steady input %d after recovery must be delivered", i)
	}
}
