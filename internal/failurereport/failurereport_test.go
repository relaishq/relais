package failurereport

import (
	"bytes"
	"encoding/json"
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

// TestReportNeverWaitsAndCountsDrops calls Report with no sender running:
// every call must return at once, and the overflow is counted in the next
// delivered event.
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
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Report waited for a full queue")
	}
	require.Equal(t, uint64(996), r.dropped.Load())

	go r.Run(t.Context())
	require.Eventually(t, func() bool { return strings.Count(out.String(), "\n") == 4 }, 5*time.Second, 10*time.Millisecond)
	first, _, _ := strings.Cut(out.String(), "\n")
	payload, ok := strings.CutPrefix(first, "failure-report ")
	require.True(t, ok, first)
	var e Event
	require.NoError(t, json.Unmarshal([]byte(payload), &e))
	require.Equal(t, Event{Schema: 1, Class: MoveFailed, At: e.At, Dropped: 996}, e)
	require.NotContains(t, payload, "duration_ms", "a class without a timing has no duration field")
}

// TestSlowEndpointFailsOpen: a hanging endpoint costs the sender one timeout
// per event, never the reporting caller; later events are still delivered.
func TestSlowEndpointFailsOpen(t *testing.T) {
	release := make(chan struct{})
	var mu sync.Mutex
	var bodies []Event
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var e Event
		require.NoError(t, json.NewDecoder(r.Body).Decode(&e))
		require.Equal(t, "application/json", r.Header.Get("Content-Type"))
		if e.Class == TakeoverFailed {
			select {
			case <-release:
			case <-r.Context().Done():
			}
			return
		}
		mu.Lock()
		bodies = append(bodies, e)
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(func() { close(release); server.Close() })
	out := &lines{}
	r := New(Config{Endpoint: server.URL + "/reports", Timeout: 200 * time.Millisecond, Log: log.New(out, "", 0)})
	go r.Run(t.Context())

	start := time.Now()
	r.ReportTimed(TakeoverFailed, 1500*time.Millisecond)
	r.ReportTimed(TakeoverCompleted, 412*time.Millisecond)
	require.Less(t, time.Since(start), 100*time.Millisecond, "Report waited for the endpoint")
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(bodies) == 1
	}, 5*time.Second, 10*time.Millisecond)
	require.Equal(t, TakeoverCompleted, bodies[0].Class)
	require.Equal(t, int64(412), *bodies[0].DurationMS)
	require.Contains(t, out.String(), "failure report not delivered")
	require.NotContains(t, out.String(), server.URL, "the endpoint URL stays out of logs")
}

func TestFailingEndpointIsLoggedAndSkipped(t *testing.T) {
	var calls sync.WaitGroup
	calls.Add(2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		defer calls.Done()
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)
	out := &lines{}
	r := New(Config{Endpoint: server.URL, Log: log.New(out, "", 0)})
	go r.Run(t.Context())
	r.Report(RelayLost)
	r.Report(RelayLost)
	calls.Wait()
	require.Eventually(t, func() bool { return strings.Count(out.String(), "endpoint returned HTTP 500") == 2 }, 5*time.Second, 10*time.Millisecond)
}

// TestOffFileStopsReportsWithoutRestart flips the switch for one reporter:
// it is read before every delivery.
func TestOffFileStopsReportsWithoutRestart(t *testing.T) {
	out := &lines{}
	off := filepath.Join(t.TempDir(), "failure-report-off")
	r := New(Config{OffFile: off, Log: log.New(out, "", 0)})
	event := func(class Class) Event { return Event{Schema: schema, Class: class} }
	r.deliver(t.Context(), event(WorkerDeclaredDead))
	require.Equal(t, 1, strings.Count(out.String(), "failure-report "))

	require.NoError(t, os.WriteFile(off, nil, 0o600))
	r.deliver(t.Context(), event(ControlLeaseLost))
	require.Equal(t, 1, strings.Count(out.String(), "failure-report "), "reported while the off file existed")

	require.NoError(t, os.Remove(off))
	r.deliver(t.Context(), event(ControlStoreRecovered))
	require.Equal(t, 2, strings.Count(out.String(), "failure-report "))
	require.NotContains(t, out.String(), string(ControlLeaseLost))
	require.Contains(t, out.String(), string(ControlStoreRecovered))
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
	r.deliver(t.Context(), Event{Class: MoveFailed})
	require.Empty(t, out.String())
}

func TestNilReporterIsOff(t *testing.T) {
	var r *Reporter
	r.Report(MoveFailed)
	r.ReportTimed(TakeoverCompleted, time.Second)
}
