package relayruntime

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"time"

	"github.com/relaishq/relais/pkg/sessionstore"
)

// retirePoll matches activation's supervision of a running generation. Between
// proposals each poll is one store command.
const retirePoll = time.Second

type retireStore interface {
	store
	IdleGate(context.Context) (sessionstore.IdleObservation, error)
	WorkersRetired(context.Context, sessionstore.IdleObservation) (sessionstore.ControlLease, bool, error)
	RelayIdleState(context.Context) (sessionstore.RelayIdleState, error)
}

// Retire stops the slot under each idle proposal until the deployment has no
// generation. It keeps no state of its own: every attempt reads the store and
// the runtime sockets again, so a restart continues an interrupted stop.
func Retire(ctx context.Context, s retireStore, slot string, sockets []string) {
	var last string
	for {
		gate, err := s.IdleGate(ctx)
		if err == nil && gate.Generation == "" {
			log.Printf("relay slot %s: no desired generation; exiting", slot)
			return
		}
		if err == nil && gate.Proposed {
			err = retireSlot(ctx, s, gate, slot, sockets)
		}
		if ctx.Err() != nil {
			return
		}
		failure := ""
		if err != nil {
			failure = err.Error()
		}
		if failure != "" && failure != last {
			log.Printf("relay slot %s not stopped; retrying: %s", slot, failure)
		}
		last = failure
		select {
		case <-ctx.Done():
			return
		case <-time.After(retirePoll):
		}
	}
}

// retireSlot makes one attempt under an open proposal. It changes nothing
// until every member has answered and every worker's stop is confirmed.
func retireSlot(ctx context.Context, s retireStore, gate sessionstore.IdleObservation, slot string, sockets []string) error {
	ctx, cancel := context.WithTimeout(ctx, StopLimit)
	defer cancel()
	state, err := s.RelayIdleState(ctx)
	if err != nil {
		return err
	}
	var frozen sessionstore.RelayIdleSlot
	if state.Generation == gate.Generation && state.Sequence == gate.Sequence {
		frozen = state.Slots[slot]
	}
	if frozen.Released {
		return nil
	}
	// Control confirms a worker's stop only after this relay removed its leg.
	// A relay that stops first leaves that stop unconfirmed.
	control, retired, err := s.WorkersRetired(ctx, gate)
	if err != nil || !retired {
		return err
	}
	plan := Slot{Slot: slot, Generation: gate.Generation, Sequence: gate.Sequence, Control: control, Forwarder: frozen.Forwarder()}
	if plan.Forwarder != "" {
		// A released tenure no longer names its forwarder; the roster does.
		plan.Epoch = frozen.Members[plan.Forwarder]
	} else {
		lease, err := s.GetRelay(ctx, slot)
		if err != nil {
			return err
		}
		plan.Forwarder, plan.Epoch = lease.Forwarder.Owner, lease.Epoch
	}
	for _, socket := range sockets {
		err := withMember(ctx, socket, func(id Identity, _ net.Conn, _ *json.Decoder) error {
			if id.Slot != slot || id.Generation != gate.Generation {
				return WrongIdentity
			}
			plan.Members = append(plan.Members, Member{Instance: id.Instance, Socket: socket})
			return nil
		})
		if err != nil {
			return fmt.Errorf("read member at %s: %w", socket, err)
		}
	}
	if _, err := StopSlot(ctx, s, plan); err != nil {
		return err
	}
	log.Printf("relay slot %s stopped: generation=%s sequence=%d", slot, gate.Generation, gate.Sequence)
	return nil
}
