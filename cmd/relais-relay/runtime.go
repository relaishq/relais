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
)

var errRuntimeStop = errors.New("runtime stopped forwarder")

// One runtime socket per process. Requests are serialized. Only the relay
// command's outermost defer can publish joined, after sockets and store close.
type runtimeMember struct {
	parent, run   context.Context
	cancel        context.CancelCauseFunc
	id            relayruntime.Identity
	epoch         atomic.Uint64
	accepted      relayruntime.Stop // Owned by the serial runtime listener.
	stopObserving chan struct{}
	joined        chan struct{}
	listener      net.Listener
	done          chan struct{}
}

func newRuntimeMember(parent context.Context, path, slot, instance, generation string) (*runtimeMember, error) {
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
		parent: parent, run: run, cancel: cancel,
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
	if m.accepted != cmd {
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
		// A poll in progress could win its claim while the observer command was
		// in flight. Only the role that actually joined may sign its receipt.
		if cmd.Epoch == m.epoch.Load() {
			_ = enc.Encode(relayruntime.Receipt{Stopped: cmd})
		} else {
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
		close(m.joined)
		// Keep only this local receipt endpoint alive until the runtime retires
		// the process. A lost reply is recoverable without any store polling.
		<-m.parent.Done()
		return nil
	}
	return err
}
