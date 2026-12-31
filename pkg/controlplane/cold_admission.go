package controlplane

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"net/netip"
	"time"

	"github.com/pion/turn/v5"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
)

// CarrierCredentials mints an in-memory worker credential for one reservation.
type CarrierCredentials interface {
	Mint(context.Context, sessionstore.WakeReservation) (mediaworker.CarrierConfig, error)
}

const (
	carrierCredentialLifetime = 30 * time.Minute
	carrierFunctionMargin     = time.Minute
	carrierFirstCallBudget    = 10 * time.Second // ADR 0017 first-call request deadline
	// CarrierLifetimeFloor is the function time that every cold call needs. A
	// worker with this lifetime or less can never admit one.
	CarrierLifetimeFloor = carrierFunctionMargin + carrierFirstCallBudget
)

// StaticCarrierCredentials uses a locally configured TURN REST shared secret.
// Only the derived 30-minute credential crosses the worker command link.
type StaticCarrierCredentials struct {
	Server netip.AddrPort
	Secret []byte
}

func (p StaticCarrierCredentials) Mint(ctx context.Context, _ sessionstore.WakeReservation) (mediaworker.CarrierConfig, error) {
	if err := ctx.Err(); err != nil {
		return mediaworker.CarrierConfig{}, err
	}
	if !p.Server.Addr().Is4() || p.Server.Port() == 0 || len(p.Secret) == 0 {
		return mediaworker.CarrierConfig{}, errors.New("invalid static TURN configuration")
	}
	name, password, err := turn.GenerateLongTermTURNRESTCredentials(string(p.Secret), rand.Text(), carrierCredentialLifetime)
	return mediaworker.CarrierConfig{Server: p.Server, Username: name, Password: password}, err
}

func (p *Plane) carrierEligible(in CreateInput) bool {
	return in.Wake != nil && in.Wake.Generation != "" && p.carrierOffered(in)
}

// carrierOffered reports a request that can use the carrier once the store
// confirms its cold reservation.
func (p *Plane) carrierOffered(in CreateInput) bool {
	cs, supported := p.store.(sessionstore.CarrierStore)
	return p.config.CarrierCredentials != nil && supported && cs.SupportsCarriers() && p.restart != nil && p.mutationReady() && !in.ColdCarrierOff && in.RelayChange && in.MediaProgress && mediaworker.CarrierOfferEligible(in.Offer)
}

// Caller holds p.mu. A carrier needs the authenticated command path but may
// precede the first relay-leg registration.
func (w *registration) coldReady() bool {
	o := &w.observation
	return w.carrierCapable && w.linkInstance != "" && o.linkSeen && !o.linkDown && !o.dead && !o.recovering && !o.draining && !o.livenessUnknown && o.idle == nil && o.rejoinedIdle == nil && !w.retiring
}

// A function remains reserved for its cold call after its R1 pair joins.
func (p *Plane) carrierWorkerName(name string) bool {
	if p.launcher != nil {
		return p.launcher.ownsName(name)
	}
	return name == p.config.CarrierWorker
}

func (p *Plane) hostPlacementLocked(w *registration) bool {
	return p.config.CarrierCredentials == nil || !p.carrierWorkerName(w.name)
}

// carrierOutOfTime reports a worker that is up but too old for a cold call. A
// launcher starts a new worker instead.
func (p *Plane) carrierOutOfTime(name string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	w := p.workers[name]
	return w != nil && w.coldReady() && !w.carrierAdmitUntil.IsZero() && !time.Now().Before(w.carrierAdmitUntil)
}

// Preserve the wake while its media host boots or frees a slot.
var errCarrierHostWait = errors.New("controlplane: carrier launch unavailable, await host")

func (p *Plane) coldPlacement(ctx context.Context, in CreateInput) (*registration, *mediaworker.CarrierConfig, error) {
	if in.failed != nil {
		return nil, nil, errCarrierHostWait
	}
	if !p.carrierEligible(in) {
		return nil, nil, ErrNoTarget
	}
	name := p.config.CarrierWorker
	if p.launcher == nil && p.carrierOutOfTime(name) {
		slog.Warn("cold call refused: the carrier worker has too little function time left; restart it", "worker", name)
		return nil, nil, ErrNoTarget
	}
	// Signaling repeats a waiting call every 100 ms. Mint only for one that can launch.
	if p.launcher != nil && !p.launcher.available(p.launcher.name(*in.Wake)) {
		return nil, nil, errCarrierHostWait
	}
	var expected sessionstore.OwnerID
	var credential mediaworker.CarrierConfig
	var mintErr error
	// Start both operations against the same wake. Join the mint before returning.
	minted := make(chan struct{})
	go func() { defer close(minted); credential, mintErr = p.config.CarrierCredentials.Mint(ctx, *in.Wake) }()
	if launch := p.launcher; launch != nil {
		var err error
		expected, err = launch.EnsureWorker(ctx, *in.Wake)
		if err != nil || !expected.DialOut() || !expected.IsValid() {
			<-minted
			return nil, nil, errCarrierHostWait
		}
		name = expected.Name
	}
	<-minted
	if mintErr != nil {
		// Mint errors are fixed strings without provider details; log them so a
		// bad provider setup does not silently send every cold call to host-wait.
		slog.Warn("cold carrier credential mint failed", "error", mintErr)
		if p.launcher != nil {
			p.launcher.mintFailed(name)
		}
		return nil, nil, ErrNoTarget
	}
	if name == "" || in.Worker != "" && in.Worker != name {
		return nil, nil, ErrNoTarget
	}
	p.mu.Lock()
	w := p.workers[name]
	ready := w != nil && w.coldReady() && time.Now().Before(w.carrierAdmitUntil) && (!expected.IsValid() || w.linkInstance == expected.Instance)
	version := p.loadVersion
	agent := ""
	if ready {
		agent = w.agent
	}
	p.mu.Unlock()
	if !ready {
		return nil, nil, ErrNoTarget
	}
	if same, err := p.hostTakesAgent(ctx, name, agent); err != nil {
		return nil, nil, err
	} else if !same {
		if p.launcher != nil {
			p.launcher.fail(name)
		}
		return nil, nil, errCarrierHostWait
	}
	load, err := p.readWorkerLoad(ctx, w, "")
	if err != nil {
		return nil, nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if version != p.loadVersion {
		return nil, nil, errCarrierHostWait // the compared host can have changed
	}
	if p.workers[name] != w || expected.IsValid() && w.linkInstance != expected.Instance || !w.coldReady() || !time.Now().Before(w.carrierAdmitUntil) || !p.mutationReady() || load.leases != 0 || w.reserved != 0 {
		return nil, nil, ErrNoTarget
	}
	w.reserved++
	p.loadVersion++
	return w, &credential, nil
}
