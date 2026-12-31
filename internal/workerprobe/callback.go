package workerprobe

import (
	"sync/atomic"
	"time"
)

var callbackTimeout atomic.Int64

// SetCallbackTimeout sets the agent callback deadline of workers that this
// process starts later through workerapp. A worker child of a race test calls
// it before workerapp.Run or workerapp.Main: on a loaded host, race builds
// measured callbacks up to 340 ms, over the 100 ms default (#548). It is an
// opt-in test seam only.
//
// Keep it under 0.75 s: a move reserves two callback deadlines of its 1.5 s
// budget, and with more it drops input that it should first process.
func SetCallbackTimeout(d time.Duration) { callbackTimeout.Store(int64(d)) }

// CallbackTimeout returns the test's callback deadline; zero keeps the default.
func CallbackTimeout() time.Duration { return time.Duration(callbackTimeout.Load()) }
