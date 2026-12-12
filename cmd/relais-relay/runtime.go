package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/relaishq/relais/internal/relaylease"
	"github.com/relaishq/relais/internal/relayruntime"
	"github.com/relaishq/relais/pkg/sessionstore"
)

var errRuntimeStop = errors.New("runtime stopped forwarder")

// One runtime socket per process. Requests are serialized. The relay's shutdown path
// publishes joined after its packet sockets and lease work have stopped.
type runtimeMember struct {
	store         sessionstore.RelayIdleMember
	parent, run   context.Context
	cancel        context.CancelCauseFunc
	id            relayruntime.Identity
	epoch         atomic.Uint64
	accepted      relayruntime.Stop // Published before signaling the role to stop.
	stopObserving chan struct{}
	joined        chan struct{}
	receiptErr    error // Published by closing joined.
	listener      net.Listener
	done          chan struct{}
}

func newRuntimeMember(parent context.Context, path, slot, instance, generation string, store sessionstore.RelayIdleMember) (*runtimeMember, error) {
	if path == "" && generation == "" {
		return nil, nil
	}
	if generation == "" || !filepath.IsAbs(path) {
		return nil, errors.New("runtime member requires a generation and an absolute socket path")
	}
	l, err := listenRuntimeSocket(path)
	if err != nil {
		return nil, err
	}
	run, cancel := context.WithCancelCause(parent)
	m := &runtimeMember{
		store: store, parent: parent, run: run, cancel: cancel,
		id:            relayruntime.Identity{Slot: slot, Instance: instance, Generation: generation},
		stopObserving: make(chan struct{}), joined: make(chan struct{}),
		listener: l, done: make(chan struct{}),
	}
	go m.serve()
	return m, nil
}

func (m *runtimeMember) serve() {
	defer close(m.done)
	for {
		conn, err := m.listener.Accept()
		if err != nil {
			return
		}
		m.handle(conn)
		_ = conn.Close()
	}
}

func (m *runtimeMember) handle(conn net.Conn) {
	deadline := time.Now().Add(5 * time.Second)
	enc := json.NewEncoder(conn)
	if conn.SetDeadline(deadline) != nil || enc.Encode(m.id) != nil {
		return
	}
	var cmd relayruntime.Stop
	if json.NewDecoder(io.LimitReader(conn, 4096)).Decode(&cmd) != nil {
		return
	}
	if reason := m.refusal(cmd); reason != "" {
		_ = enc.Encode(relayruntime.Receipt{Refused: reason})
		return
	}
	first := m.accepted != cmd
	if first {
		// A delayed socket command cannot stop a member for a withdrawn proposal.
		ctx, cancel := context.WithDeadline(m.parent, deadline)
		err := m.store.CheckRelayIdleMember(ctx, cmd.StoreReceipt())
		cancel()
		if err != nil {
			if errors.Is(err, sessionstore.ErrWakeConflict) {
				_ = enc.Encode(relayruntime.Receipt{Refused: relayruntime.Superseded})
			}
			return
		}
		// A candidate can win an in-flight claim after an observer stop.
		// Its new role then needs its own epoch-bound forwarder command.
		m.accepted = cmd
		if cmd.Epoch == 0 {
			close(m.stopObserving)
		} else {
			m.cancel(errRuntimeStop)
		}
	}
	select {
	case <-m.joined:
		if cmd.Epoch != m.epoch.Load() {
			_ = enc.Encode(relayruntime.Receipt{Refused: relayruntime.Superseded})
			return
		}
		err := m.receiptErr
		if !first {
			// Re-establish the exact receipt under the current gate, including
			// after an unknown store outcome or a lost socket reply.
			ctx, cancel := context.WithDeadline(m.parent, deadline)
			defer cancel()
			err = m.store.RecordRelayIdleReceipt(ctx, cmd.StoreReceipt())
		}
		if err == nil {
			_ = enc.Encode(relayruntime.Receipt{Stopped: cmd})
		} else if errors.Is(err, sessionstore.ErrWakeConflict) {
			_ = enc.Encode(relayruntime.Receipt{Refused: relayruntime.Superseded})
		}
	case <-m.parent.Done():
	case <-time.After(time.Until(deadline)):
	}
}

func (m *runtimeMember) refusal(cmd relayruntime.Stop) relayruntime.Refusal {
	switch {
	case cmd.Identity != m.id:
		return relayruntime.WrongIdentity
	case cmd.Epoch != m.epoch.Load():
		return relayruntime.WrongEpoch
	case cmd.Sequence == 0:
		return relayruntime.WrongSequence
	case m.accepted.Sequence != 0 && m.accepted.Epoch == cmd.Epoch && m.accepted.Sequence != cmd.Sequence:
		return relayruntime.Superseded
	default:
		return ""
	}
}

func (m *runtimeMember) finish(err error) error {
	defer func() {
		m.cancel(context.Canceled)
		_ = m.listener.Close()
		<-m.done
	}()
	if errors.Is(err, relaylease.ErrObservationStopped) || err == nil && errors.Is(context.Cause(m.run), errRuntimeStop) {
		// The actual role has joined. Publish even if the socket already timed out.
		// The accepted command happens-before this join via stopObserving or cancel.
		cmd := m.accepted
		if cmd.Epoch != m.epoch.Load() {
			return relayruntime.Superseded
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		m.receiptErr = m.store.RecordRelayIdleReceipt(ctx, cmd.StoreReceipt())
		cancel()
		close(m.joined)
		// Keep only this local receipt endpoint alive until the runtime retires
		// the process. A lost reply is recoverable without any store polling.
		<-m.parent.Done()
		return nil
	}
	return err
}
