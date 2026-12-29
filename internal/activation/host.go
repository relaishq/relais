package activation

import (
	"context"
	"log"
	"sync/atomic"
	"time"

	"github.com/relaishq/relais/pkg/sessionstore"
)

const (
	hostAttempt  = 2 * time.Second
	hostPoll     = time.Second
	poweroffTime = time.Minute
	poweroffUnit = "relais-poweroff.service"
)

// hostDriver asks for the media host beside control. The local host unit runs the
// operator's start command. Its outcome never reaches the launch: a slow,
// refused or lost start changes neither control nor the caller's reservation.
type hostDriver struct {
	Driver
	unit   string
	busy   atomic.Bool
	failed bool // Owned by the start that holds busy.
}

// WithHost starts relais-host@NAME.service after driver has started control, on
// every request for a generation.
func WithHost(driver Driver, name string) (Driver, error) {
	if err := checkUnitNames("host", []string{name}); err != nil {
		return nil, err
	}
	return &hostDriver{Driver: driver, unit: "relais-host@" + name + ".service"}, nil
}

func (d *hostDriver) EnsureRunning(ctx context.Context, generation string) error {
	// Without control, a started host would run for nothing.
	if err := d.Driver.EnsureRunning(ctx, generation); err != nil {
		return err
	}
	if d.busy.CompareAndSwap(false, true) {
		go func() {
			defer d.busy.Store(false)
			// The answer to a caller must not end this start.
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), hostAttempt)
			defer cancel()
			err := startUnits(ctx, d.unit)
			switch {
			case err != nil && !d.failed:
				logDriverFailure("media host start", err)
			case err == nil && d.failed:
				log.Print("media host start recovered")
			}
			d.failed = err != nil
		}()
	}
	return nil
}

type gateReader interface {
	IdleGate(context.Context) (sessionstore.IdleObservation, error)
}

// SuperviseHost runs on a media host. It starts the host's members while the
// store has a generation and the poweroff unit once the store has had none for
// linger. Only a committed idle stop removes a generation.
//
// The poweroff request is only queued, so a call can reserve a generation before
// the shutdown begins. Members started then would admit that call and die with
// it. After a request this host therefore starts nothing for poweroffTime. If it
// is still on after that, the poweroff failed and supervision begins again. A
// program that restarts inside that time does not know about the request.
//
// Activation's supervisor sleeps without a generation because a local request
// wakes it. No request reaches this host, so this one polls until it is off.
func SuperviseHost(ctx context.Context, store gateReader, driver LocalDriver, linger time.Duration) {
	var idleSince time.Time
	var last string
	for {
		wait := hostPoll
		attempt, cancel := context.WithTimeout(ctx, hostAttempt)
		read := time.Now()
		gate, err := store.IdleGate(attempt)
		failure := ""
		switch {
		case err != nil:
			// An unknown state starts nothing. It does not end the wait, and
			// only a successful read can follow the wait with a poweroff.
			failure = "store:" + storeErrorKind(err)
			if failure != last && ctx.Err() == nil {
				log.Printf("media host store read failed: kind=%s", storeErrorKind(err))
			}
		case gate.Generation != "":
			idleSince = time.Time{}
			if err := driver.EnsureMembers(attempt, gate.Proposed); err != nil {
				failure = "driver"
				if failure != last && ctx.Err() == nil {
					logDriverFailure("media host", err)
				}
			}
		case idleSince.IsZero():
			idleSince = time.Now()
			log.Printf("no desired generation; this host powers off in %v", linger)
		case read.Sub(idleSince) >= linger:
			log.Print("no desired generation; powering off")
			// A failed request can still have queued the poweroff.
			if err := startUnits(attempt, poweroffUnit); err != nil && ctx.Err() == nil {
				logDriverFailure("media host poweroff", err)
			}
			idleSince, wait = time.Time{}, poweroffTime
		}
		cancel()
		if failure == "" && last != "" && ctx.Err() == nil {
			log.Print("media host supervisor recovered")
		}
		last = failure
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		if wait == poweroffTime {
			log.Printf("this host is still on %v after the poweroff request; supervising again", poweroffTime)
		}
	}
}
