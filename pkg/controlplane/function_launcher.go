package controlplane

import (
	"cmp"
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

// functionLaunch may link first until end: the end of its 10 s budget, or the
// deadline of the request that launched it, if that is earlier. Control does not
// know when the wake reservation ends. If an earlier request made it, that can be
// before end.
type functionLaunch struct {
	started   time.Time
	end       time.Time
	mintAfter time.Time
	failed    bool
}

// mintRetryPause limits a refused mint to one a second for each waiting call,
// which signaling repeats every 100 ms.
const mintRetryPause = time.Second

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
	return a != nil && !a.failed && time.Now().Before(a.end)
}

// failed reports a launch whose request is done with it.
func (l *functionLauncher) failed(name string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	a := l.attempts[name]
	return a != nil && a.failed
}

func (l *functionLauncher) mintFailed(name string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if a := l.attempts[name]; a != nil {
		a.mintAfter = time.Now().Add(mintRetryPause)
	}
}

func (l *functionLauncher) attempt(ctx context.Context, name string) (*functionLaunch, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.availableLocked(name) {
		return nil, false
	}
	if a := l.attempts[name]; a != nil {
		return a, false
	}
	now := time.Now()
	a := &functionLaunch{started: now, end: now.Add(carrierFirstCallBudget)}
	if deadline, ok := ctx.Deadline(); ok && deadline.Before(a.end) {
		a.end = deadline
	}
	l.attempts[name] = a
	return a, true
}

// available reports whether name may get a credential, for its function or for
// one that may start now.
func (l *functionLauncher) available(name string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	a := l.attempts[name]
	return l.availableLocked(name) && (a == nil || !time.Now().Before(a.mintAfter))
}

// linked lists the registered function workers. A rebuild restores them from the
// store before control places a call, so the limit holds after a restart.
func (l *functionLauncher) linked() map[string]bool {
	names := make(map[string]bool)
	if links := l.plane.links; links != nil {
		links.entriesMu.RLock()
		defer links.entriesMu.RUnlock()
		for name := range links.entries {
			if l.ownsName(name) {
				names[name] = true
			}
		}
	}
	return names
}

// Read linked under the lock. Only a launch before its end may link first
// (expected), so one that the loop skips after it is already linked, or
// its process has to exit.
func (l *functionLauncher) availableLocked(name string) bool {
	functions := l.linked()
	now := time.Now()
	for key, a := range l.attempts {
		if now.Sub(a.started) >= carrierFirstCallBudget {
			delete(l.attempts, key)
		} else if !a.failed && now.Before(a.end) {
			functions[key] = true
		}
	}
	if a := l.attempts[name]; a != nil {
		return !a.failed && (now.Before(a.end) || functions[name])
	}
	return functions[name] || len(functions) < cmp.Or(l.plane.config.CarrierMaxCalls, sessionstore.MaxWakeReservations)
}

// fail ends the launch budget of name. A process that links later has to exit.
func (l *functionLauncher) fail(name string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if a := l.attempts[name]; a != nil {
		a.failed = true
	}
}

func (l *functionLauncher) EnsureWorker(ctx context.Context, r sessionstore.WakeReservation) (sessionstore.OwnerID, error) {
	if r.Attempt == "" || r.Generation == "" || r.RequestID == "" || r.Dispatched {
		return sessionstore.OwnerID{}, ErrNoTarget
	}
	name := l.name(r)
	p := l.plane
	a, first := l.attempt(ctx, name)
	if a == nil {
		return sessionstore.OwnerID{}, ErrNoTarget
	}
	ctx, cancel := context.WithDeadline(ctx, a.end)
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
			l.fail(name)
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
