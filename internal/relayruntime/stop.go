// Package relayruntime coordinates a fixed same-host relay slot's retirement.
package relayruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"time"

	"github.com/relaishq/relais/pkg/sessionstore"
)

type Identity struct {
	Slot       string `json:"slot"`
	Instance   string `json:"instance"`
	Generation string `json:"generation"`
}

// Epoch is zero for an observer. Only an activated forwarder can attest a nonzero epoch.
type Stop struct {
	Identity
	Sequence uint64 `json:"sequence"`
	Epoch    uint64 `json:"epoch"`
}

// StoreReceipt binds the local stop to the same deployment proposal and role.
func (s Stop) StoreReceipt() sessionstore.RelayIdleReceipt {
	return sessionstore.RelayIdleReceipt{
		RelayIdleProposal: sessionstore.RelayIdleProposal{Slot: s.Slot, Generation: s.Generation, Sequence: s.Sequence},
		Instance:          s.Instance, Epoch: s.Epoch,
	}
}

// Refusal identifies a rejected stop. A transport failure leaves its outcome unknown.
type Refusal string

const (
	WrongIdentity Refusal = "wrong_identity"
	WrongEpoch    Refusal = "wrong_epoch"
	WrongSequence Refusal = "wrong_sequence"
	Superseded    Refusal = "superseded"
)

func (r Refusal) Error() string { return "relay stop refused: " + string(r) }

// A successful reply identifies the exact stop that joined.
type Receipt struct {
	Stopped Stop    `json:"stopped,omitzero"`
	Refused Refusal `json:"refused,omitempty"`
}

type Member struct {
	Instance string `json:"instance"`
	Socket   string `json:"socket"`
}

// Slot is the runtime's frozen inventory and the exact proposal to prepare.
// The runtime owns all launch paths for the slot and serializes starts against this operation.
type Slot struct {
	Slot       string                    `json:"slot"`
	Generation string                    `json:"generation"`
	Sequence   uint64                    `json:"sequence"`
	Control    sessionstore.ControlLease `json:"control"`
	Forwarder  string                    `json:"forwarder"`
	Epoch      uint64                    `json:"epoch"`
	Members    []Member                  `json:"-"`
}

// StopLimit bounds one attempt at a slot's stop stage.
const StopLimit = 30 * time.Second

type store interface {
	sessionstore.RelayIdleStore
	ObserveIdle(context.Context, sessionstore.ControlLease) (sessionstore.IdleObservation, error)
	GetRelay(context.Context, string) (sessionstore.RelayLease, error)
	ReleaseRelay(context.Context, sessionstore.RelayLease) error
}

// StopSlot returns one joined receipt per configured member after the matching
// tenure is released. It does not withdraw or commit the deployment proposal.
func StopSlot(ctx context.Context, s store, plan Slot) ([]Stop, error) {
	return stopSlot(ctx, s, plan, exchangeStop)
}

func stopSlot(ctx context.Context, s store, p Slot, exchange func(context.Context, string, Stop) (Stop, error)) ([]Stop, error) {
	if p.Slot == "" || p.Generation == "" || p.Sequence == 0 || p.Epoch == 0 || p.Forwarder == "" {
		return nil, errors.New("incomplete relay stop plan")
	}
	roster := sessionstore.RelayIdleRoster{
		RelayIdleProposal: sessionstore.RelayIdleProposal{Slot: p.Slot, Generation: p.Generation, Sequence: p.Sequence},
		Forwarder:         p.Forwarder, Epoch: p.Epoch,
	}
	var active Member
	var observers []Member
	instances, paths := map[string]bool{}, map[string]bool{}
	for _, m := range p.Members {
		if m.Instance == "" || !filepath.IsAbs(m.Socket) || instances[m.Instance] || paths[m.Socket] {
			return nil, errors.New("invalid or duplicate relay runtime member")
		}
		instances[m.Instance], paths[m.Socket] = true, true
		roster.Members = append(roster.Members, m.Instance)
		if m.Instance == p.Forwarder {
			active = m
		} else {
			observers = append(observers, m)
		}
	}
	if active.Instance == "" {
		return nil, errors.New("forwarder missing from runtime inventory")
	}
	check := func() (sessionstore.RelayLease, error) {
		obs, err := s.ObserveIdle(ctx, p.Control)
		if err != nil {
			return sessionstore.RelayLease{}, err
		}
		if !obs.Proposed || obs.Busy || obs.Sequence != p.Sequence || obs.Generation != p.Generation {
			return sessionstore.RelayLease{}, errors.New("relay stop proposal is no longer current")
		}
		l, err := s.GetRelay(ctx, p.Slot)
		if err != nil {
			return l, err
		}
		// An empty record at the original epoch settles a lost release reply.
		empty := sessionstore.RelayProcess{}
		if l.Epoch != p.Epoch || l.Holder != l.Forwarder || l.PreviousHolder != empty ||
			(l.Holder != empty && l.Holder.Owner != p.Forwarder) {
			return l, sessionstore.ErrLeaseLost
		}
		return l, nil
	}
	var receipts []Stop
	for i, m := range append(observers, active) {
		// A joined forwarder no longer renews, even if its receipt or release
		// failed. Match the tenure and collect its exact receipt on retry.
		if _, err := check(); err != nil {
			return nil, err
		}
		if i == 0 {
			if err := s.FreezeRelayIdle(ctx, p.Control, roster); err != nil {
				return nil, err
			}
		}
		cmd := Stop{Identity: Identity{Slot: p.Slot, Instance: m.Instance, Generation: p.Generation}, Sequence: p.Sequence}
		if m == active {
			cmd.Epoch = p.Epoch
		}
		if err := s.PrepareRelayIdleStop(ctx, p.Control, cmd.StoreReceipt()); err != nil {
			return nil, err
		}
		receipt, err := exchange(ctx, m.Socket, cmd)
		if err != nil {
			return nil, fmt.Errorf("stop member %s: %w", m.Instance, err)
		}
		if receipt != cmd {
			return nil, fmt.Errorf("mismatched stop receipt for %s", m.Instance)
		}
		receipts = append(receipts, receipt)
	}
	if err := s.CheckRelayIdleReceipts(ctx, p.Control, roster); err != nil {
		return nil, err
	}
	l, err := check()
	if err != nil {
		return nil, err
	}
	if l.Holder.Owner != "" {
		if err := s.ReleaseRelay(ctx, l); err != nil {
			return nil, err
		}
	}
	if err := s.CompleteRelayIdle(ctx, p.Control, roster); err != nil {
		return nil, err
	}
	return receipts, nil
}

// exchangeStop addresses the per-process runtime socket, including when a standby
// has no relay HTTP listener. The server sends its identity before receiving a command.
func exchangeStop(ctx context.Context, socket string, cmd Stop) (Stop, error) {
	var receipt Receipt
	err := withMember(ctx, socket, func(id Identity, conn net.Conn, dec *json.Decoder) error {
		if id != cmd.Identity {
			return WrongIdentity
		}
		if err := json.NewEncoder(conn).Encode(cmd); err != nil {
			return err
		}
		return dec.Decode(&receipt)
	})
	if err != nil {
		return Stop{}, err
	}
	if receipt.Refused != "" {
		return Stop{}, receipt.Refused
	}
	return receipt.Stopped, nil
}

func withMember(ctx context.Context, socket string, use func(Identity, net.Conn, *json.Decoder) error) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", socket)
	if err != nil {
		return err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	dec := json.NewDecoder(io.LimitReader(conn, 8192))
	var id Identity
	if err := dec.Decode(&id); err != nil {
		return err
	}
	return use(id, conn, dec)
}
