package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/relaishq/relais/internal/relaylease"
	"github.com/relaishq/relais/internal/relayruntime"
	"github.com/relaishq/relais/pkg/sessionstore"
)

var (
	errRuntimeStop = errors.New("runtime stopped forwarder")
	errLaunchGate  = errors.New("launch gate closed")
	errRelaunch    = errors.New("runtime relaunches a withdrawn stop target")
)

type runtimeStore interface {
	sessionstore.RelayIdleMember
	sessionstore.RelayRejoin
}

// Superseded joined members exit within this interval so the runtime can relaunch them.
const supersededPoll = 250 * time.Millisecond

// A withdrawn target that never accepted its stop exits within this interval.
// It fences new calls meanwhile, so the interval is part of the next call's setup.
const withdrawnPoll = time.Second

// One runtime socket per process. Requests are serialized. The relay's shutdown path
// publishes joined after its packet sockets and lease work have stopped.
type runtimeMember struct {
	store         runtimeStore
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
	rejoined      chan struct{}
}

// newRuntimeMember takes the socket lock before reading a launch gate. A
// managed member reads the deployment generation after its predecessor exits.
func newRuntimeMember(parent context.Context, path, slot, instance, generation string, gate func(context.Context) (string, error), store runtimeStore) (*runtimeMember, error) {
	if path == "" && generation == "" && gate == nil {
		return nil, nil
	}
	if (generation == "") == (gate == nil) || !filepath.IsAbs(path) {
		return nil, errors.New("runtime member requires one generation source and an absolute socket path")
	}
	l, predecessors, err := listenRuntimeSocket(path, instance)
	if err != nil {
		return nil, err
	}
	if gate != nil {
		if generation, err = gate(parent); err == nil && generation == "" {
			err = errLaunchGate
		}
		if err != nil {
			if owners, ok := l.(interface{ withdraw([]string) error }); ok {
				err = errors.Join(err, owners.withdraw(predecessors))
			}
			_ = l.Close()
			return nil, err
		}
	}
	run, cancel := context.WithCancelCause(parent)
	m := &runtimeMember{
		store: store, parent: parent, run: run, cancel: cancel,
		id:            relayruntime.Identity{Slot: slot, Instance: instance, Generation: generation},
		stopObserving: make(chan struct{}), joined: make(chan struct{}),
		listener: l, done: make(chan struct{}), rejoined: make(chan struct{}),
	}
	go m.serve()
	go m.recordRejoin(predecessors)
	go m.watchWithdrawn()
	return m, nil
}

// watchWithdrawn ends a member whose stop was recorded but never accepted
// before its proposal was withdrawn: the command was refused, or its sender
// died. The record fences every dispatch from before the withdrawal until a
// fresh process at this socket replaces this one, so no call can be here, also
// if this member has since taken over the slot. Only an exit clears the fence.
func (m *runtimeMember) watchWithdrawn() {
	tick := time.NewTicker(withdrawnPoll)
	defer tick.Stop()
	for {
		select {
		case <-m.run.Done():
			return
		case <-tick.C:
		}
		// An unknown result keeps the member running until the next read.
		if withdrawn, err := m.store.RelayStopWithdrawn(m.run, m.id.Slot, m.id.Instance); err == nil && withdrawn {
			log.Printf("relay runtime stop withdrawn before it was accepted; exiting for relaunch")
			m.cancel(errRelaunch)
			return
		}
	}
}

// recordRejoin attests that a stopped target at this socket was replaced.
// The store ignores a predecessor that was never a stop target. The lock file
// keeps every name without a settled record for the next start.
func (m *runtimeMember) recordRejoin(predecessors []string) {
	defer close(m.rejoined)
	var unresolved []string
	for _, predecessor := range predecessors {
		for {
			ctx, cancel := context.WithTimeout(m.run, 2*time.Second)
			err := m.store.RecordRelayRejoin(ctx, m.id.Slot, m.id.Generation, predecessor, m.id.Instance)
			cancel()
			if err == nil {
				break
			}
			if errors.Is(err, sessionstore.ErrWakeConflict) || m.run.Err() != nil {
				unresolved = append(unresolved, predecessor)
				break
			}
			select {
			case <-m.run.Done():
			case <-time.After(supersededPoll):
			}
		}
	}
	if len(unresolved) == len(predecessors) {
		return
	}
	if owners, ok := m.listener.(interface{ settle([]string) error }); ok {
		if err := owners.settle(unresolved); err != nil {
			log.Printf("relay runtime owner record not updated: %v", err)
		}
	}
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
		// The owner record changes only while this process holds the lock.
		<-m.rejoined
		_ = m.listener.Close()
		<-m.done
	}()
	if errors.Is(context.Cause(m.run), errRelaunch) {
		return nil
	}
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
		// Keep only this local receipt endpoint alive for exact retries while the
		// proposal is current. Once a request withdraws it, exit so the runtime
		// can relaunch this socket with a fresh instance.
		m.awaitSuperseded(cmd)
		return nil
	}
	return err
}

func (m *runtimeMember) awaitSuperseded(cmd relayruntime.Stop) {
	tick := time.NewTicker(supersededPoll)
	defer tick.Stop()
	for {
		select {
		case <-m.parent.Done():
			return
		case <-tick.C:
		}
		ctx, cancel := context.WithTimeout(m.parent, 2*time.Second)
		err := m.store.CheckRelayIdleMember(ctx, cmd.StoreReceipt())
		cancel()
		if errors.Is(err, sessionstore.ErrWakeConflict) {
			log.Printf("relay runtime stop superseded; exiting for relaunch")
			return
		}
	}
}
