package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
)

var errProducerCoverage = errors.New("controlplane: scale-to-zero store profile")

// EnableStoreProfile checks the embedded configuration before serving. The
// returned channel opens the listener gate after RunManaged checks the saved
// registrations under its control lease. A failed check returns from RunManaged.
func (p *Plane) EnableStoreProfile(ctx context.Context) (<-chan struct{}, error) {
	if p.restart == nil {
		return nil, fmt.Errorf("%w requires managed restart", errProducerCoverage)
	}
	if _, ok := p.store.(sessionstore.MembershipJournal); !ok || !p.canJournalObservedCleanupLocked() {
		return nil, fmt.Errorf("%w requires deployment membership and exact-tenure cleanup on the store, relays and frame cache", errProducerCoverage)
	}
	if _, ok := p.store.(sessionstore.PublicCreateStore); !ok {
		return nil, fmt.Errorf("%w requires the public create journal", errProducerCoverage)
	}
	if p.config.IdleQuietInterval < 0 {
		return nil, fmt.Errorf("%w requires a nonnegative idle quiet interval", errProducerCoverage)
	}
	if p.config.IdleQuietInterval > 0 {
		if _, ok := p.store.(sessionstore.RetirementReadiness); !ok {
			return nil, fmt.Errorf("%w requires dispatch fence reads", errProducerCoverage)
		}
		if _, ok := p.store.(sessionstore.WorkerIdleStore); !ok {
			return nil, fmt.Errorf("%w requires worker retirement records", errProducerCoverage)
		}
		if _, ok := p.store.(sessionstore.IdleStore); !ok {
			return nil, fmt.Errorf("%w requires the idle admission gate", errProducerCoverage)
		}
		if _, ok := p.store.(sessionstore.Routes); !ok {
			return nil, fmt.Errorf("%w requires route inventory for idle proposals", errProducerCoverage)
		}
	}
	for _, w := range p.workers {
		if err := checkWorkerProducer(ctx, w.name, w.worker); err != nil {
			return nil, err
		}
	}
	journal, ok := p.store.(sessionstore.UsageJournal)
	if !ok {
		return nil, fmt.Errorf("%w requires the usage journal", errProducerCoverage)
	}
	if err := journal.ConfigureUsage(p.config.UsageWindow); err != nil {
		return nil, err
	}
	if p.producerCoverage == nil {
		p.producerCoverage = make(chan struct{})
	}
	return p.producerCoverage, nil
}

func checkWorkerProducer(ctx context.Context, name string, w Worker) error {
	if _, ok := w.(keyedWorker); !ok {
		return fmt.Errorf("%w: worker %q requires keyed create and lookup", errProducerCoverage, name)
	}
	var status mediaworker.WorkerStatus
	if local, ok := w.(interface {
		StatusSnapshot() mediaworker.WorkerStatus
	}); ok {
		status = local.StatusSnapshot()
	} else {
		var err error
		bounded, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		status, err = recoveryInventoryReader(w)(bounded)
		if err != nil {
			return fmt.Errorf("%w: cannot verify worker %q: %w", errProducerCoverage, name, err)
		}
	}
	return coveredWorkerStatus(name, status)
}

func coveredWorkerStatus(name string, s mediaworker.WorkerStatus) error {
	if !s.StoreProfile || s.Instance == "" {
		return fmt.Errorf("%w: worker %q must disable direct admission with -scale-to-zero-store", errProducerCoverage, name)
	}
	return nil
}

// An earlier deployment can leave a live session or a delayed unkeyed
// dispatch. Refuse an uncovered namespace before serving.
// A managed transfer is covered by its exact source or candidate.
func (p *Plane) checkRecoveredCoverage(ctx context.Context, guard sessionstore.ControlLease, records map[string]json.RawMessage, intents []sessionstore.ControlIntent) error {
	select {
	case <-p.producerCoverage:
		return nil
	default:
	}
	journal := p.store.(sessionstore.MembershipJournal)
	pending := make(map[string]sessionstore.OwnerID)
	for key, data := range records {
		if !strings.HasPrefix(key, "create:") {
			continue
		}
		var intent createIntent
		if err := json.Unmarshal(data, &intent); err != nil {
			return err
		}
		if intent.Disposition != "" {
			continue
		}
		ok, err := journal.HasPendingCreate(ctx, guard, key)
		if err != nil {
			return err
		}
		// A carrier's worker has no relay address before it takes its call.
		if !ok || !mediaworker.IsScopedCreateKey(key) || intent.Binding == "" || intent.Instance == "" || !intent.Address.IsValid() && !intent.Carrier {
			return fmt.Errorf("%w: uncovered create %q (profile activation requires a fresh namespace)", errProducerCoverage, key)
		}
		pending[key] = intent.ownerID()
	}
	members, err := journal.LiveTenures(ctx, guard)
	if err != nil {
		return err
	}
	// ID reuse can leave multiple epochs of the same session awaiting rebuild.
	type tenure struct {
		id    string
		owner sessionstore.OwnerID
		epoch uint64
	}
	identity := func(l sessionstore.Lease) tenure { return tenure{l.SessionID, l.Worker, l.Epoch} }
	covered := make(map[tenure]bool, len(members))
	for _, member := range members {
		covered[identity(member)] = true
	}
	for _, intent := range intents {
		source := committedIntentSource(intent)
		if intent.Candidate != nil && (covered[identity(source)] || source.Worker.IsValid() && pending[intent.CreateReservation] == source.Worker) {
			covered[identity(*intent.Candidate)] = true
		}
	}
	p.mu.Lock()
	ids := slices.Collect(maps.Keys(p.calls))
	p.mu.Unlock()
	for _, id := range ids {
		current, err := p.store.Get(ctx, id)
		if errors.Is(err, sessionstore.ErrEnded) || errors.Is(err, sessionstore.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if covered[identity(current)] || pending[current.CreateReservation] == current.Worker {
			continue
		}
		return fmt.Errorf("%w: session %q epoch %d has no deployment reservation or membership (profile activation requires a fresh namespace)", errProducerCoverage, id, current.Epoch)
	}
	close(p.producerCoverage)
	return nil
}
