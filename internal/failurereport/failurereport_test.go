package failurereport

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// documented reads a table from the Failure reporting section of the install
// guide: first-column names mapped to the second column.
func documented(t *testing.T, header string) map[string]string {
	t.Helper()
	body, err := os.ReadFile("../../docs/install.md")
	require.NoError(t, err)
	_, section, ok := strings.Cut(string(body), "\n## Failure reporting\n")
	require.True(t, ok, "install guide has no Failure reporting section")
	section, _, _ = strings.Cut(section, "\n## ")
	rows := map[string]string{}
	in := false
	for _, line := range strings.Split(section, "\n") {
		switch {
		case strings.HasPrefix(line, "| "+header+" |"):
			in = true
		case !strings.HasPrefix(line, "|"):
			in = false
		case in && strings.HasPrefix(line, "| `"):
			cells := strings.Split(line, "|")
			rows[strings.Trim(strings.TrimSpace(cells[1]), "`")] = strings.TrimSpace(cells[2])
		}
	}
	require.NotEmpty(t, rows, "no %s table", header)
	return rows
}

// TestReportFieldsMatchDocumentedAllowlist compares every Event field, with
// its JSON name and type, against the documented table. A field of any other
// type (a map, slice or struct that could carry free-form data) fails.
func TestReportFieldsMatchDocumentedAllowlist(t *testing.T) {
	var e Event
	v := reflect.ValueOf(&e).Elem()
	fields := map[string]string{}
	for i := range v.NumField() {
		f, field := v.Field(i), v.Type().Field(i)
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		require.NotEmpty(t, name, "field %s needs a JSON name", field.Name)
		// Set every field so the encoding check below sees omitempty fields.
		if f.Kind() == reflect.Pointer {
			f.Set(reflect.New(f.Type().Elem())) // an optional field, present here
			f = f.Elem()
		}
		switch {
		case f.Type() == reflect.TypeFor[time.Time]():
			f.Set(reflect.ValueOf(time.Unix(1, 0)))
			fields[name] = "time"
		case f.Kind() == reflect.String:
			f.SetString("x")
			fields[name] = "string"
		case f.CanInt():
			f.SetInt(1)
			fields[name] = "integer"
		case f.CanUint():
			f.SetUint(1)
			fields[name] = "integer"
		default:
			t.Fatalf("field %s has type %s; reports carry only strings, integers and times", field.Name, f.Type())
		}
	}
	require.Equal(t, documented(t, "Field"), fields, "report fields and docs/install.md#report-fields differ")
	data, err := json.Marshal(e)
	require.NoError(t, err)
	var sent map[string]any
	require.NoError(t, json.Unmarshal(data, &sent))
	require.ElementsMatch(t, slices.Collect(maps.Keys(fields)), slices.Collect(maps.Keys(sent)))
}

func TestClassesMatchDocumentedTable(t *testing.T) {
	var want []string
	for name := range documented(t, "Class") {
		want = append(want, name)
	}
	var got []string
	for _, class := range Classes {
		got = append(got, string(class))
	}
	slices.Sort(want)
	slices.Sort(got)
	require.Equal(t, want, got, "classes and docs/install.md#failure-classes differ")
	for cause, class := range lossClasses {
		require.Equal(t, "call_lost_"+cause, string(class))
		require.Equal(t, class, CallLost(cause))
	}
	require.Equal(t, CallLostOther, CallLost("a future cause"))
}

type lines struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lines) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// within fails the test when done is not closed in time.
func within(t *testing.T, done <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal(what)
	}
}

func lastEvent(t *testing.T, out string) Event {
	t.Helper()
	logged := strings.Split(strings.TrimSpace(out), "\n")
	payload, ok := strings.CutPrefix(logged[len(logged)-1], "failure-report ")
	require.True(t, ok, out)
	var e Event
	require.NoError(t, json.Unmarshal([]byte(payload), &e))
	return e
}

// TestReportNeverWaitsAndCountsDrops calls Report with no sender running:
// every call must return, and the overflow is counted in the next delivered
// event.
func TestReportNeverWaitsAndCountsDrops(t *testing.T) {
	out := &lines{}
	r := New(Config{Queue: 4, Log: log.New(out, "", 0)})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 1000 {
			r.Report(MoveFailed)
		}
	}()
	within(t, done, "Report waited for a full queue")
	require.Equal(t, uint64(996), r.dropped.Load())

	require.Regexp(t, "^[0-9a-f]{16}$", r.run)
	require.NotEqual(t, r.run, New(Config{}).run, "every control start has its own number")

	go r.Run(t.Context())
	require.Eventually(t, func() bool { return strings.Count(out.String(), "\n") == 4 }, 10*time.Second, 10*time.Millisecond)
	first, _, _ := strings.Cut(out.String(), "\n")
	e := lastEvent(t, first)
	require.Equal(t, Event{Schema: 2, Run: r.run, Class: MoveFailed, At: e.At, Dropped: 996}, e)
	require.NotContains(t, first, "duration_ms", "a class without a timing has no duration field")
	require.Zero(t, lastEvent(t, out.String()).Dropped, "a delivered count is not reported twice")
}

// TestReportDoesNotAllocate: control calls Report under its own locks.
func TestReportDoesNotAllocate(t *testing.T) {
	r := New(Config{Queue: 1, Log: log.New(&lines{}, "", 0)})
	require.Zero(t, testing.AllocsPerRun(100, func() {
		r.Report(MoveFailed)                          // the first fills the queue
		r.ReportTimed(TakeoverCompleted, time.Second) // the rest are dropped
	}))
	<-r.queue
	require.Zero(t, testing.AllocsPerRun(100, func() {
		r.ReportTimed(TakeoverCompleted, time.Second)
		<-r.queue
	}))
}

// receive fails the test when nothing arrives in time.
func receive[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatal(what)
		panic("unreachable")
	}
}

// TestSlowEndpointFailsOpen: Report returns while the endpoint still holds
// the first request (the send timeout is longer than the test's bound, so a
// sender that waited inside Report fails), and later events are delivered.
func TestSlowEndpointFailsOpen(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	delivered := make(chan Event, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var e Event
		if err := json.NewDecoder(r.Body).Decode(&e); err != nil || r.Header.Get("Content-Type") != "application/json" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if e.Class == TakeoverFailed {
			entered <- struct{}{}
			select {
			case <-release:
			case <-r.Context().Done():
			}
			return
		}
		w.WriteHeader(http.StatusNoContent)
		delivered <- e
	}))
	released := false
	t.Cleanup(func() {
		if !released {
			close(release)
		}
		server.Close()
	})
	r := New(Config{Endpoint: server.URL + "/reports", Timeout: time.Minute, Log: log.New(&lines{}, "", 0)})
	go r.Run(t.Context())

	first := make(chan struct{})
	go func() { defer close(first); r.ReportTimed(TakeoverFailed, 1500*time.Millisecond) }()
	within(t, first, "Report waited for the endpoint")
	receive(t, entered, "the first report did not reach the endpoint")
	second := make(chan struct{})
	go func() { defer close(second); r.ReportTimed(TakeoverCompleted, 412*time.Millisecond) }()
	within(t, second, "Report waited while the endpoint held a request")
	close(release)
	released = true
	e := receive(t, delivered, "the event after a held send was not delivered")
	require.Equal(t, TakeoverCompleted, e.Class)
	require.Equal(t, int64(412), *e.DurationMS)
}

// holdUntilClientLeaves reads the body first: the server notices a closed
// connection, and cancels the request context, only after that.
func holdUntilClientLeaves(_ http.ResponseWriter, r *http.Request) {
	_, _ = io.Copy(io.Discard, r.Body)
	<-r.Context().Done()
}

// TestTransportErrorsLogOnlyACategory: dial errors name the address, and a
// malformed redirect names its location; neither reaches the log. Only the
// hanging endpoint has a short deadline, so slow CI cannot change a category.
func TestTransportErrorsLogOnlyACategory(t *testing.T) {
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "http://[secret-location")
		w.WriteHeader(http.StatusFound)
	}))
	hang := httptest.NewServer(http.HandlerFunc(holdUntilClientLeaves))
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close() // nothing listens on its address now
	t.Cleanup(func() { redirect.Close(); hang.Close() })
	for _, tc := range []struct {
		endpoint, category string
		timeout            time.Duration
	}{
		{redirect.URL, "connection failed", time.Minute},
		{closed.URL, "connection failed", time.Minute},
		{hang.URL, "timeout", 100 * time.Millisecond},
	} {
		endpoint, category := tc.endpoint, tc.category
		out := &lines{}
		r := New(Config{Endpoint: endpoint, Timeout: tc.timeout, Log: log.New(out, "", 0)})
		require.False(t, r.send(t.Context(), 0, []byte("{}")))
		require.Equal(t, "failure report not delivered: "+category+"\n", out.String())
	}
}

// TestOffSwitchCancelsRequestInFlight: once control sees the off file, a
// request still in flight is canceled rather than completed.
func TestOffSwitchCancelsRequestInFlight(t *testing.T) {
	entered := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		holdUntilClientLeaves(w, r)
	}))
	t.Cleanup(server.Close)
	off := filepath.Join(t.TempDir(), "failure-report-off")
	out := &lines{}
	r := New(Config{Endpoint: server.URL, OffFile: off, Timeout: time.Minute, Log: log.New(out, "", 0)})
	sent := make(chan struct{})
	go func() { defer close(sent); r.deliver(t.Context(), queued{class: MoveFailed, at: time.Now()}) }()
	receive(t, entered, "the request did not reach the endpoint")
	require.NoError(t, os.WriteFile(off, nil, 0o600))
	require.True(t, r.checkSwitch())
	within(t, sent, "the request in flight was not canceled")
	require.Equal(t, "failure report not delivered: canceled\n", out.String())
}

// TestStaleSwitchObservationNeverWins: the sender reads "no file" and pauses
// before publishing it; the operator then creates the file and the poller
// sees it. The sender's stale observation must not reopen sending.
func TestStaleSwitchObservationNeverWins(t *testing.T) {
	arrived := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		arrived <- struct{}{}
		holdUntilClientLeaves(w, r)
	}))
	t.Cleanup(server.Close)
	off := filepath.Join(t.TempDir(), "failure-report-off")
	r := New(Config{Endpoint: server.URL, OffFile: off, Timeout: time.Minute, Log: log.New(&lines{}, "", 0)})
	paused, resume := make(chan struct{}), make(chan struct{})
	var pause atomic.Bool
	pause.Store(true)
	r.stat = func(name string) (os.FileInfo, error) {
		info, err := os.Stat(name)
		if pause.CompareAndSwap(true, false) {
			close(paused) // the sender has observed "no file"
			<-resume
		}
		return info, err
	}
	sent := make(chan struct{})
	go func() { defer close(sent); r.deliver(t.Context(), queued{class: MoveFailed, at: time.Now()}) }()
	within(t, paused, "the sender did not read the switch")
	require.NoError(t, os.WriteFile(off, nil, 0o600))
	polled := make(chan struct{})
	go func() { defer close(polled); r.checkSwitch() }()
	// Serialized observation keeps the poller waiting for the sender. Give an
	// unserialized one time to publish "off" before the sender resumes.
	select {
	case <-polled:
	case <-time.After(200 * time.Millisecond):
	}
	close(resume)
	within(t, polled, "the poller did not finish")
	within(t, sent, "a request started after the observed opt-out and was not canceled")
	require.True(t, r.Off(), "a stale observation overwrote a newer one")
}

// TestRunPrefersCancellation: events still queued at shutdown are dropped.
func TestRunPrefersCancellation(t *testing.T) {
	out := &lines{}
	r := New(Config{Log: log.New(out, "", 0)})
	for range defaultQueue {
		r.Report(MoveFailed)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	r.Run(ctx)
	require.Empty(t, out.String())
}

// TestDroppedCountSurvivesFailedDelivery: only a delivered event clears it.
func TestDroppedCountSurvivesFailedDelivery(t *testing.T) {
	var fail atomic.Bool
	fail.Store(true)
	bodies := make(chan Event, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		var e Event
		_ = json.NewDecoder(r.Body).Decode(&e)
		bodies <- e
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)
	out := &lines{}
	r := New(Config{Endpoint: server.URL, Log: log.New(out, "", 0)})
	r.unsent.Store(5)
	r.deliver(t.Context(), queued{class: RelayLost, at: time.Now()})
	require.Contains(t, out.String(), "endpoint returned HTTP 500")
	fail.Store(false)
	r.deliver(t.Context(), queued{class: RelayLost, at: time.Now()})
	r.deliver(t.Context(), queued{class: RelayLost, at: time.Now()})
	require.Equal(t, uint64(5), receive(t, bodies, "no delivery").Dropped)
	require.Equal(t, uint64(0), receive(t, bodies, "no delivery").Dropped)
}

// TestSlowEndpointNeverCostsALogLine: every event is in the log while the
// endpoint holds the first request, and what did not fit the endpoint's queue
// is counted in its next event only.
func TestSlowEndpointNeverCostsALogLine(t *testing.T) {
	release, entered := make(chan struct{}), make(chan struct{}, 1)
	delivered := make(chan Event, 16)
	unblock := sync.OnceFunc(func() { close(release) })
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var e Event
		_ = json.NewDecoder(r.Body).Decode(&e)
		if e.Class == RelayLost {
			entered <- struct{}{}
			<-release
			return
		}
		delivered <- e
	}))
	t.Cleanup(server.Close)
	t.Cleanup(unblock) // runs first: Close waits for the held request
	out := &lines{}
	r := New(Config{Endpoint: server.URL, Queue: 2, Timeout: time.Minute, Log: log.New(out, "", 0)})
	go r.Run(t.Context())
	logged := func(n int) func() bool {
		return func() bool { return strings.Count(out.String(), "failure-report ") == n }
	}
	r.Report(RelayLost)
	receive(t, entered, "the first event did not reach the endpoint")
	for n := range 5 {
		r.Report(MoveFailed)
		require.Eventually(t, logged(n+2), 10*time.Second, time.Millisecond, "a held request delayed the log")
	}
	require.Zero(t, lastEvent(t, out.String()).Dropped, "the log is complete")
	require.Eventually(t, func() bool { return r.unsent.Load() == 3 }, 10*time.Second, time.Millisecond)
	unblock()
	require.Equal(t, uint64(3), receive(t, delivered, "no delivery").Dropped, "three events did not fit the endpoint's queue")
	require.Zero(t, receive(t, delivered, "no delivery").Dropped)
}

// TestUnknownClassIsNeverSent: the class allowlist holds at run time too.
func TestUnknownClassIsNeverSent(t *testing.T) {
	out := &lines{}
	r := New(Config{Log: log.New(out, "", 0)})
	r.record(queued{class: Class("dial tcp 192.0.2.1:443: refused"), at: time.Now()})
	require.Empty(t, out.String())
	r.record(queued{class: MoveFailed, at: time.Now()})
	require.Equal(t, uint64(1), lastEvent(t, out.String()).Dropped)
}

// TestOffFileStopsReportsWithoutRestart flips the switch for one reporter.
// Events made or queued while it exists are never sent, even after removal.
func TestOffFileStopsReportsWithoutRestart(t *testing.T) {
	out := &lines{}
	off := filepath.Join(t.TempDir(), "failure-report-off")
	r := New(Config{OffFile: off, Log: log.New(out, "", 0)})
	require.False(t, r.Off())
	r.record(queued{class: WorkerDeclaredDead, at: time.Now()})
	require.Equal(t, 1, strings.Count(out.String(), "failure-report "))

	r.Report(ControlLeaseLost) // queued before the switch is seen
	require.NoError(t, os.WriteFile(off, nil, 0o600))
	require.True(t, r.checkSwitch())
	r.Report(ControlLeaseLost)
	require.Len(t, r.queue, 1, "events made while off are discarded")
	r.record(queued{class: ControlLeaseLost, at: time.Now()})
	require.Equal(t, 1, strings.Count(out.String(), "failure-report "), "reported while the off file existed")

	require.NoError(t, os.Remove(off))
	require.False(t, r.checkSwitch())
	r.Report(ControlStoreRecovered)
	go r.Run(t.Context())
	require.Eventually(t, func() bool { return strings.Count(out.String(), "failure-report ") == 2 }, 10*time.Second, 10*time.Millisecond)
	require.NotContains(t, out.String(), string(ControlLeaseLost))
	require.Equal(t, ControlStoreRecovered, lastEvent(t, out.String()).Class)
}

// held blocks its first write until release is closed.
type held struct {
	lines
	first            sync.Once
	entered, release chan struct{}
}

func (h *held) Write(p []byte) (int, error) {
	h.first.Do(func() {
		close(h.entered)
		<-h.release
	})
	return h.lines.Write(p)
}

// TestOptOutHoldsForAnEventAlreadyBeingLogged pauses and resumes while the log
// holds one event and the endpoint's queue another. Neither may be sent.
func TestOptOutHoldsForAnEventAlreadyBeingLogged(t *testing.T) {
	sent := make(chan Event, 4)
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var e Event
		_ = json.NewDecoder(r.Body).Decode(&e)
		sent <- e
	}))
	t.Cleanup(server.Close)
	out := &held{entered: make(chan struct{}), release: make(chan struct{})}
	off := filepath.Join(t.TempDir(), "failure-report-off")
	r := New(Config{Endpoint: server.URL, OffFile: off, Log: log.New(out, "", 0)})
	r.outbox <- queued{class: MoveFailed, at: time.Now()}
	logged := make(chan struct{})
	go func() {
		defer close(logged)
		r.record(queued{class: RelayLost, at: time.Now()})
	}()
	receive(t, out.entered, "the event did not reach the log")
	require.NoError(t, os.WriteFile(off, nil, 0o600))
	require.True(t, r.checkSwitch())
	require.NoError(t, os.Remove(off))
	require.False(t, r.checkSwitch())
	close(out.release)
	receive(t, logged, "the log write did not end")
	require.Len(t, r.outbox, 2)

	go r.Run(t.Context())
	r.Report(ControlStoreRecovered)
	require.Equal(t, ControlStoreRecovered, receive(t, sent, "no delivery").Class, "an event from before the opt-out was sent")
	require.Empty(t, sent)
}

// The switch is polled while running, without a restart.
func TestRunPollsOffFile(t *testing.T) {
	off := filepath.Join(t.TempDir(), "failure-report-off")
	r := New(Config{OffFile: off, Log: log.New(&lines{}, "", 0)})
	go r.Run(t.Context())
	require.NoError(t, os.WriteFile(off, nil, 0o600))
	require.Eventually(t, r.Off, 10*time.Second, 10*time.Millisecond)
	require.NoError(t, os.Remove(off))
	require.Eventually(t, func() bool { return !r.Off() }, 10*time.Second, 10*time.Millisecond)
}

// An unreadable switch keeps reports off rather than guessing.
func TestUnreadableOffFileStopsReports(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any directory")
	}
	dir := filepath.Join(t.TempDir(), "locked")
	require.NoError(t, os.Mkdir(dir, 0o700))
	require.NoError(t, os.Chmod(dir, 0))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	out := &lines{}
	r := New(Config{OffFile: filepath.Join(dir, "off"), Log: log.New(out, "", 0)})
	require.True(t, r.Off())
	r.record(queued{class: MoveFailed, at: time.Now()})
	require.Empty(t, out.String())
}

func TestNilReporterIsOff(t *testing.T) {
	var r *Reporter
	r.Report(MoveFailed)
	r.ReportTimed(TakeoverCompleted, time.Second)
}
