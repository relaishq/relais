package activation

import (
	"context"
	"log"
	"sync/atomic"
	"time"

	"github.com/relaishq/relais/pkg/sessionstore"
)

const (
	hostAttempt = 2 * time.Second
	// A little longer than relais-poweroff.service waits for its request.
	poweroffAttempt = 35 * time.Second
	hostPoll        = time.Second
	poweroffUnit    = "relais-poweroff.service"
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
			err := StartUnits(ctx, d.unit)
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
// A call can reserve a generation after the poweroff request and before the
// shutdown. Members started then would admit that call and die with it. The
// poweroff unit stays active from its successful request until the shutdown
// begins, and this host does nothing in that time. systemd keeps that state when
// this program restarts, and it refuses every start once the shutdown began.
// After a refused request the unit is failed, and the host serves again.
//
// Activation's supervisor sleeps without a generation because a local request
// wakes it. No request reaches this host, so this one polls until it is off.
func SuperviseHost(ctx context.Context, store gateReader, driver LocalDriver, linger time.Duration) {
	var idleSince time.Time
	var last string
	for {
		attempt, cancel := context.WithTimeout(ctx, hostAttempt)
		var gate sessionstore.IdleObservation
		var err error
		var read time.Time
		failure := ""
		poweroff, stateErr := systemctl(attempt, "show", "--property=ActiveState", "--value", "--", poweroffUnit)
		serving := stateErr == nil && (poweroff == "inactive" || poweroff == "failed")
		if serving {
			read = time.Now()
			gate, err = store.IdleGate(attempt)
		}
		switch {
		case stateErr != nil:
			failure = "poweroff state"
			if failure != last && ctx.Err() == nil {
				logDriverFailure("media host poweroff state", stateErr)
			}
		case !serving:
			failure, idleSince = "poweroff", time.Time{}
			if failure != last {
				log.Printf("%s is %q; this host starts nothing in that state", poweroffUnit, poweroff)
			}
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
			// This returns after the request. Whatever its outcome, the state of
			// the unit decides what happens next, and only another linger time
			// can lead to another request.
			request, done := context.WithTimeout(ctx, poweroffAttempt)
			if _, err := systemctl(request, "start", "--no-ask-password", "--", poweroffUnit); err != nil && ctx.Err() == nil {
				logDriverFailure("media host poweroff", err)
			}
			done()
			idleSince = time.Time{}
		}
		cancel()
		if failure == "" && last != "" && ctx.Err() == nil {
			log.Print("media host supervisor recovered")
		}
		last = failure
		select {
		case <-ctx.Done():
			return
		case <-time.After(hostPoll):
		}
	}
}
