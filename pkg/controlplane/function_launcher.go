package controlplane

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/relaishq/relais/pkg/sessionstore"
)

// FunctionInvocation identifies one cold worker across ambiguous invoke replies.
// Name is stable across retries. Each worker process still generates its own
// instance nonce. The lifetime starts before the first invoke.
type FunctionInvocation struct {
	Name      string
	StartedAt time.Time
	Lifetime  time.Duration
}

// FunctionInvoker starts a runtime and returns as soon as startup is accepted.
// Invoke honors ctx. The running worker outlives ctx. An ambiguous reply permits
// one identical retry within the original attempt deadline.
type FunctionInvoker interface {
	Invoke(context.Context, FunctionInvocation) error
}

// ErrFunctionInvokeUnknown means that the runtime may have accepted the request.
var ErrFunctionInvokeUnknown = errors.New("function invocation outcome unknown")

type functionLaunch struct {
	started time.Time
	failed  bool
}

type functionLauncher struct {
	plane    *Plane
	invoker  FunctionInvoker
	prefix   string
	mu       sync.Mutex
	attempts map[string]*functionLaunch
}

// ConfigureFunctionLauncher installs the reservation-keyed launcher before serving.
// The signed link retains the winning instance across control restart.
func (p *Plane) ConfigureFunctionLauncher(invoker FunctionInvoker) error {
	prefix := p.config.CarrierWorker + "-"
	if invoker == nil || !p.credential.Set() || p.config.CarrierCredentials == nil || !validRegistrationName(p.config.CarrierWorker) || len(prefix)+32 > 64 {
		return errors.New("function launcher requires a cold carrier provider, a worker credential and a worker prefix of at most 31 characters")
	}
	p.launcher = &functionLauncher{plane: p, invoker: invoker, prefix: prefix, attempts: make(map[string]*functionLaunch)}
	return nil
}

// Function names use the dynamic worker lifecycle even in a fixed pool. New
// links must also match a pending invocation or a previously saved instance.
func (p *Plane) dynamicWorkerName(name string) bool {
	return !p.fixedWorkers[name] && (p.dynamicWorkers || p.launcher != nil && p.launcher.ownsName(name))
}

func (l *functionLauncher) name(r sessionstore.WakeReservation) string {
	digest := sha256.Sum256([]byte(r.Generation + "\x00" + r.RequestID + "\x00" + r.Attempt))
	return l.prefix + hex.EncodeToString(digest[:16])
}

func (l *functionLauncher) ownsName(name string) bool {
	suffix, ok := strings.CutPrefix(name, l.prefix)
	if !ok || len(suffix) != 32 {
		return false
	}
	for _, c := range suffix {
		if !strings.ContainsRune("0123456789abcdef", c) {
			return false
		}
	}
	return true
}

func (l *functionLauncher) expected(name string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	a := l.attempts[name]
	return a != nil && !a.failed && time.Since(a.started) < carrierFirstCallBudget
}

func (l *functionLauncher) attempt(name string) (*functionLaunch, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	for key, a := range l.attempts {
		if now.Sub(a.started) >= carrierFirstCallBudget {
			delete(l.attempts, key)
		}
	}
	if a := l.attempts[name]; a != nil {
		if a.failed {
			return nil, false
		}
		return a, false
	}
	if len(l.attempts) >= sessionstore.MaxWakeReservations {
		return nil, false
	}
	a := &functionLaunch{started: now}
	l.attempts[name] = a
	return a, true
}

func (l *functionLauncher) EnsureWorker(ctx context.Context, r sessionstore.WakeReservation) (sessionstore.OwnerID, error) {
	if r.Attempt == "" || r.Generation == "" || r.RequestID == "" || r.Dispatched {
		return sessionstore.OwnerID{}, ErrNoTarget
	}
	name := l.name(r)
	p := l.plane
	a, first := l.attempt(name)
	if a == nil {
		return sessionstore.OwnerID{}, ErrNoTarget
	}
	ctx, cancel := context.WithDeadline(ctx, a.started.Add(carrierFirstCallBudget))
	defer cancel()
	// A surviving worker can reconnect to a fresh control before a repeated invoke.
	p.mu.Lock()
	w := p.workers[name]
	p.mu.Unlock()
	if first && w == nil {
		in := FunctionInvocation{Name: name, StartedAt: a.started, Lifetime: p.config.CarrierMaxLifetime}
		err := l.invoker.Invoke(ctx, in)
		if errors.Is(err, ErrFunctionInvokeUnknown) {
			// The first invocation may already be running even if the retry fails.
			if ctx.Err() == nil {
				_ = l.invoker.Invoke(ctx, in)
			}
		} else if err != nil {
			l.mu.Lock()
			a.failed = true
			l.mu.Unlock()
			return sessionstore.OwnerID{}, ErrNoTarget
		}
	}
	// Wait for the exact link while the host boots. A newly ready host can
	// win on the next signal submission. Relay changes need not wake workerChanged.
	recheckHost := time.NewTicker(250 * time.Millisecond)
	defer recheckHost.Stop()
	for {
		p.mu.Lock()
		w := p.workers[name]
		if w != nil && w.coldReady() {
			id := w.ownerIDLocked()
			p.mu.Unlock()
			return id, nil
		}
		if p.readyLocked() || !p.mutationReady() {
			p.mu.Unlock()
			return sessionstore.OwnerID{}, ErrNoTarget
		}
		changed := p.workerChanged
		p.mu.Unlock()
		select {
		case <-ctx.Done():
			return sessionstore.OwnerID{}, ErrNoTarget
		case <-changed:
		case <-recheckHost.C:
		}
	}
}
