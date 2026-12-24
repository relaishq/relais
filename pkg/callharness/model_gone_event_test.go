package callharness

// #858: the application hears once per event stream that its realtime model
// is gone for good, and decides what happens to the call.

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
	"github.com/relaishq/relais/internal/realtime"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/stretchr/testify/require"
)

// failingModel authorizes each create, then fails it with one class.
type failingModel struct {
	realtime.Adapter
	class string
	opens atomic.Int32
}

func (a *failingModel) Open(_ context.Context, req realtime.OpenRequest, _ realtime.Sink) (realtime.Session, error) {
	if err := req.Authorize(); err != nil {
		return nil, realtime.NewFailure(realtime.ReasonNetwork, "refused")
	}
	a.opens.Add(1)
	return nil, realtime.NewFailure(a.class, "private_code")
}

type streamEvent struct{ name, data string }

// applicationEvents opens the call's event stream as an application does. The
// channel closes with the stream.
func applicationEvents(t *testing.T, ctx context.Context, call *Call) (events <-chan streamEvent, closeStream func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(ctx)
	var resp *http.Response
	waitFor(t, 5*time.Second, "the event stream opens", func() bool { // the previous stream may still be closing
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, call.resourceURL+"/events", nil)
		require.NoError(t, err)
		r, err := http.DefaultClient.Do(req) //nolint:bodyclose // closed by the reader below
		require.NoError(t, err)
		if r.StatusCode != http.StatusOK {
			_, _ = io.Copy(io.Discard, r.Body)
			_ = r.Body.Close()
			return false
		}
		resp = r
		return true
	})
	out := make(chan streamEvent, 16)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer close(out)
		defer func() { _ = resp.Body.Close() }()
		var event streamEvent
		for scan := bufio.NewScanner(resp.Body); scan.Scan(); {
			line := scan.Text()
			switch {
			case line == "" && event.name != "":
				out <- event
				event = streamEvent{}
			case strings.HasPrefix(line, "event: "):
				event.name = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				event.data = strings.TrimPrefix(line, "data: ")
			}
		}
	}()
	stop := func() { cancel(); <-done }
	t.Cleanup(stop)
	return out, stop
}

func nextEvent(t *testing.T, events <-chan streamEvent) streamEvent {
	t.Helper()
	select {
	case event, ok := <-events:
		require.True(t, ok, "the event stream ended")
		return event
	case <-time.After(20 * time.Second): // a new owner waits out the crashed owner's permit first
		t.Fatal("the application heard nothing")
		return streamEvent{}
	}
}

func noEvent(t *testing.T, events <-chan streamEvent, during time.Duration, why string) {
	t.Helper()
	select {
	case event, ok := <-events:
		t.Fatalf("%s: event %+v, open=%v", why, event, ok)
	case <-time.After(during):
	}
}

func goneEvent(class string) streamEvent {
	return streamEvent{"model_unavailable", `{"failure_class":"` + class + `"}`}
}

// Every failure class: one that is not retried ends the model with its own
// name, and one that is retried ends it when the spend budget is used.
func TestModelGoneEventClasses(t *testing.T) {
	for _, class := range realtime.Reasons() {
		t.Run(class, func(t *testing.T) {
			want := "spend_budget"
			if !realtime.NewFailure(class, "x").Retryable {
				want = class
			}
			r := startModelRig(t, &failingModel{Adapter: opusAdapter(t, "http://127.0.0.1:9"), class: class}, modelRigConfig{renew: 100 * time.Millisecond,
				budget: mediaworker.ModelBridgeConfig{CreatesPerWindow: 2, Backoff: []time.Duration{10 * time.Millisecond}, OpenTimeout: time.Second}})
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			events, _ := applicationEvents(t, ctx, r.dial(t, ctx, 0))
			require.Equal(t, goneEvent(want), nextEvent(t, events))
		})
	}
}

// The event comes once per stream, also on a stream opened later. The caller
// stays connected until the application ends the call.
func TestModelGoneEventApplicationDecides(t *testing.T) {
	r := startModelRig(t, &failingModel{Adapter: opusAdapter(t, "http://127.0.0.1:9"), class: realtime.ReasonAuth}, modelRigConfig{renew: 100 * time.Millisecond})
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	call := r.dial(t, ctx, 0)
	events, closeStream := applicationEvents(t, ctx, call)
	require.Equal(t, goneEvent(realtime.ReasonAuth), nextEvent(t, events))
	noEvent(t, events, 1500*time.Millisecond, "one event per stream") // more than one read of the worker
	require.Equal(t, webrtc.PeerConnectionStateConnected, call.pc.ConnectionState(), "the caller stays connected")
	require.Equal(t, 1, r.h.workers.list[0].SessionCount(), "Relais does not end the call")

	closeStream()
	events, _ = applicationEvents(t, ctx, call)
	require.Equal(t, goneEvent(realtime.ReasonAuth), nextEvent(t, events))
	require.NoError(t, r.h.deleteCall(ctx, call.resourceURL))
	require.Equal(t, streamEvent{"ended", `{"reason":"ended"}`}, nextEvent(t, events), "the application ended the call")
}

// A planned move around the event: the open stream does not repeat it, and a
// later stream gets it from the new owner, which contacts no model.
func TestModelGoneEventPlannedMove(t *testing.T) {
	adapter := &failingModel{Adapter: opusAdapter(t, "http://127.0.0.1:9"), class: realtime.ReasonAuth}
	r := startModelRig(t, adapter, modelRigConfig{workers: 2, renew: 100 * time.Millisecond})
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	call := r.dial(t, ctx, 0)
	events, closeStream := applicationEvents(t, ctx, call)
	require.Equal(t, goneEvent(realtime.ReasonAuth), nextEvent(t, events))
	require.NoError(t, call.Handover(HandoverOptions{To: 1}))
	require.Equal(t, 1, r.h.workers.list[1].SessionCount())
	noEvent(t, events, 1500*time.Millisecond, "the move repeats no event")
	closeStream()
	events, _ = applicationEvents(t, ctx, call)
	require.Equal(t, goneEvent(realtime.ReasonAuth), nextEvent(t, events))
	require.EqualValues(t, 1, adapter.opens.Load(), "the new owner tries no model")
}

// A crash around the event, before and after a checkpoint holds the class.
// Before: the application hears nothing from the old owner, because the new
// one tries the model again and the call can still get a model. After: the
// new owner reports the old owner's class and contacts no model.
func TestModelGoneEventTakeover(t *testing.T) {
	for name, stored := range map[string]bool{"before the class is stored": false, "after the class is stored": true} {
		t.Run(name, func(t *testing.T) {
			adapter := &failingModel{Adapter: opusAdapter(t, "http://127.0.0.1:9"), class: realtime.ReasonContent}
			r := startModelRig(t, adapter, modelRigConfig{workers: 2, renew: 100 * time.Millisecond, budget: mediaworker.ModelBridgeConfig{OpenTimeout: time.Second}})
			gone := func(h storedHost) bool { return h.Model != nil && h.Model.Unavailable != "" }
			if !stored {
				r.store.set(func(s *modelGateStore) { s.refuse = gone })
			}
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			call := r.dial(t, ctx, 0)
			events, closeStream := applicationEvents(t, ctx, call)
			want := int32(1)
			if stored {
				require.Equal(t, goneEvent(realtime.ReasonContent), nextEvent(t, events))
			} else {
				want = 2
				waitFor(t, 10*time.Second, "a refused checkpoint with the class", func() bool { return r.store.refused() > 0 })
				noEvent(t, events, 2500*time.Millisecond, "the class is not stored")
			}
			require.NoError(t, r.h.Kill(0))
			r.store.set(func(s *modelGateStore) { s.refuse = nil })
			waitFor(t, 20*time.Second, "the takeover", func() bool { return r.h.workers.list[1].SessionCount() == 1 })
			if stored {
				noEvent(t, events, 1500*time.Millisecond, "the takeover repeats no event")
				closeStream()
				events, _ = applicationEvents(t, ctx, call)
			}
			require.Equal(t, goneEvent(realtime.ReasonContent), nextEvent(t, events))
			require.Equal(t, want, adapter.opens.Load())
		})
	}
}

// A dial-out worker reports the class over its command link.
func TestModelGoneEventDialOutWorker(t *testing.T) {
	adapter := &failingModel{Adapter: opusAdapter(t, "http://127.0.0.1:9"), class: realtime.ReasonRejected}
	r := startModelRig(t, adapter, modelRigConfig{renew: 100 * time.Millisecond, dialOut: []int{0}})
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	events, _ := applicationEvents(t, ctx, r.dial(t, ctx, 0))
	require.Equal(t, goneEvent(realtime.ReasonRejected), nextEvent(t, events))
}
