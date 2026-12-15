//go:build !linux && !darwin

package main

import (
	"context"
	"net"

	"github.com/relaishq/relais/internal/processidentity"
	"github.com/relaishq/relais/internal/relaylease"
	"github.com/relaishq/relais/pkg/sessionstore"
)

// Unsupported platforms retain plain relay operation without process fencing.
func acquireLease(ctx context.Context, standby bool, _ string, _ relaylease.Config) (commandGuard, error) {
	if standby {
		return nil, processidentity.ErrUnsupported
	}
	return unfencedGuard{ctx}, nil
}

type unfencedGuard struct{ ctx context.Context }

func (g unfencedGuard) Context() context.Context     { return g.ctx }
func (g unfencedGuard) Allowed() bool                { return g.ctx.Err() == nil }
func (unfencedGuard) Lease() sessionstore.RelayLease { return sessionstore.RelayLease{} }
func (unfencedGuard) Timing() relaylease.Timing      { return relaylease.Timing{} }
func (unfencedGuard) Close()                         {}
func (unfencedGuard) Release(context.Context) error  { return nil }
func (unfencedGuard) Err() error                     { return nil }
func (unfencedGuard) OnLost(func())                  {}

func validatePlatform(standby bool) error {
	if standby {
		return processidentity.ErrUnsupported
	}
	return nil
}

func listenRuntimeSocket(string, string) (net.Listener, []string, error) {
	return nil, nil, processidentity.ErrUnsupported
}
