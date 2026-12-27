package activation

import (
	"context"
	"log"
	"net/http"
	"time"
)

type generationReader interface {
	DesiredGeneration(context.Context) (string, error)
}

// SupervisedHandler owns the startup read and the local wake notification.
// Stop joins the supervisor before the caller closes its store.
func SupervisedHandler(ctx context.Context, store interface {
	Reserver
	generationReader
}, driver Driver) (http.Handler, func()) {
	ctx, cancel := context.WithCancel(ctx)
	launches := &launchRecord{Driver: driver}
	wake := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		supervise(ctx, store, launches, wake)
	}()
	return handler(store, launches, wake), func() { cancel(); <-done }
}

func supervise(ctx context.Context, store generationReader, driver Driver, wake <-chan struct{}) {
	var lastFailure string
	for ctx.Err() == nil {
		// This read covers every reservation completed before it. Keep a
		// notification that races the read so an empty reply cannot lose a wake.
		select {
		case <-wake:
		default:
		}
		attempt, cancel := context.WithTimeout(ctx, 2*time.Second)
		generation, err := store.DesiredGeneration(attempt)
		idle := err == nil && generation == ""
		var failure string
		switch {
		case err != nil:
			kind := storeErrorKind(err)
			failure = "store:" + kind
			if failure != lastFailure && ctx.Err() == nil {
				log.Printf("activation supervisor store read failed: kind=%s", kind)
			}
		case !idle:
			if err := driver.EnsureRunning(attempt, generation); err != nil {
				failure = "driver"
				if failure != lastFailure && ctx.Err() == nil {
					logDriverFailure("activation supervisor", err)
				}
			}
		}
		cancel()
		if failure == "" && lastFailure != "" && ctx.Err() == nil {
			log.Print("activation supervisor recovered")
		}
		lastFailure = failure
		if idle {
			select {
			case <-wake:
			case <-ctx.Done():
				return
			}
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}
