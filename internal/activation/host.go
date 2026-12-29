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
	poweroffUnit = "relais-poweroff.service"
)

// hostDriver asks for media hosts beside control. The local host unit runs the
// operator's start command. Its outcome never reaches the launch: a slow,
// refused or lost start changes neither control nor the caller's reservation.
type hostDriver struct {
	Driver
	units  []string
	busy   atomic.Bool
	failed bool // Owned by the start that holds busy.
}

// WithHosts starts relais-host@NAME.service for each host after driver has
// started control, on every request for a generation.
func WithHosts(driver Driver, hosts []string) (Driver, error) {
	if err := checkUnitNames("host", hosts); err != nil || len(hosts) == 0 {
		return driver, err
	}
	d := &hostDriver{Driver: driver}
	for _, name := range hosts {
		d.units = append(d.units, "relais-host@"+name+".service")
	}
	return d, nil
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
			err := startUnits(ctx, d.units...)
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
// Activation's supervisor sleeps without a generation because a local request
// wakes it. No request reaches this host, so this one polls until it is off.
func SuperviseHost(ctx context.Context, store gateReader, driver LocalDriver, linger time.Duration) {
	var idleSince time.Time
	var poweroff bool
	var last string
	for {
		attempt, cancel := context.WithTimeout(ctx, hostAttempt)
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
			idleSince, poweroff = time.Time{}, false
			if err := driver.EnsureMembers(attempt, gate.Proposed); err != nil {
				failure = "driver"
				if failure != last && ctx.Err() == nil {
					logDriverFailure("media host", err)
				}
			}
		case idleSince.IsZero():
			idleSince = time.Now()
			log.Printf("no desired generation; this host powers off in %v", linger)
		case time.Since(idleSince) >= linger:
			if !poweroff {
				log.Print("no desired generation; powering off")
			}
			poweroff = true
			if err := startUnits(attempt, poweroffUnit); err != nil {
				failure = "poweroff"
				if failure != last && ctx.Err() == nil {
					logDriverFailure("media host poweroff", err)
				}
			}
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
