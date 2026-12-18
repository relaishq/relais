// Package failurereport reports the failure classes and timings that control
// detects. A report holds only the fields of Event: never media, transcripts,
// agent state, addresses, names, call or worker identifiers, keys or error
// text. Reporting never waits: a full queue drops the event and counts it.
package failurereport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"sync/atomic"
	"time"

	"github.com/relaishq/relais/pkg/buildinfo"
)

// DefaultOffFile pauses reporting while it exists. It sits directly in /etc
// because /etc/relais is readable only by root on the AWS preview hosts.
const DefaultOffFile = "/etc/relais-failure-report-off"

const (
	defaultQueue   = 64
	defaultTimeout = 5 * time.Second
	schema         = 1
)

// Class is a closed set of failure classes. Each one is documented in
// docs/install.md#failure-reporting with the metric it accompanies.
type Class string

const (
	WorkerDeclaredDead        Class = "worker_declared_dead"
	TakeoverCompleted         Class = "takeover_completed"
	TakeoverFailed            Class = "takeover_failed"
	MoveFailed                Class = "move_failed"
	DrainFailed               Class = "drain_failed"
	CallRefusedAtCapacity     Class = "call_refused_at_capacity"
	CallRefusedNoTarget       Class = "call_refused_no_target"
	CallLostOwnershipExpired  Class = "call_lost_ownership_expired"
	CallLostCheckpointUnsafe  Class = "call_lost_checkpoint_unsafe"
	CallLostCheckpointMissing Class = "call_lost_checkpoint_missing"
	CallLostRecoveryFailed    Class = "call_lost_recovery_failed"
	CallLostMoveBudget        Class = "call_lost_move_budget_exhausted"
	CallLostRelayLost         Class = "call_lost_relay_lost"
	CallLostRelayChangeFailed Class = "call_lost_relay_change_failed"
	CallLostOther             Class = "call_lost_other"
	RelayLost                 Class = "relay_lost"
	ControlLeaseLost          Class = "control_lease_lost"
	ControlStoreUnavailable   Class = "control_store_unavailable"
	ControlStoreRecovered     Class = "control_store_recovered"
)

// Classes lists every Class; the docs test compares it with the class table.
var Classes = []Class{
	WorkerDeclaredDead, TakeoverCompleted, TakeoverFailed, MoveFailed, DrainFailed,
	CallRefusedAtCapacity, CallRefusedNoTarget,
	CallLostOwnershipExpired, CallLostCheckpointUnsafe, CallLostCheckpointMissing, CallLostRecoveryFailed,
	CallLostMoveBudget, CallLostRelayLost, CallLostRelayChangeFailed, CallLostOther,
	RelayLost, ControlLeaseLost, ControlStoreUnavailable, ControlStoreRecovered,
}

// CallLost maps control's terminal loss cause to its class. A cause added
// later reports as call_lost_other until it gets its own class.
func CallLost(cause string) Class {
	if class, ok := lossClasses[cause]; ok {
		return class
	}
	return CallLostOther
}

var lossClasses = map[string]Class{
	"ownership_expired": CallLostOwnershipExpired, "checkpoint_unsafe": CallLostCheckpointUnsafe,
	"checkpoint_missing": CallLostCheckpointMissing, "recovery_failed": CallLostRecoveryFailed,
	"move_budget_exhausted": CallLostMoveBudget, "relay_lost": CallLostRelayLost,
	"relay_change_failed": CallLostRelayChangeFailed,
}

// Event is the whole report. Its JSON fields are the allowlist documented in
// docs/install.md#failure-reporting; a test fails when they differ.
type Event struct {
	Schema     int       `json:"schema"`
	Version    string    `json:"version"`
	Commit     string    `json:"commit"`
	Class      Class     `json:"class"`
	At         time.Time `json:"at"`
	DurationMS *int64    `json:"duration_ms,omitempty"` // only for a timed class
	Dropped    uint64    `json:"dropped"`
}

// Config selects where reports go. The caller validates Endpoint.
type Config struct {
	Endpoint string        // HTTPS URL; empty writes one log line per event
	OffFile  string        // reporting pauses while this file exists
	Log      *log.Logger   // nil selects the standard logger
	Timeout  time.Duration // per HTTPS send; zero selects 5 s
	Queue    int           // zero selects 64 events
}

// Reporter queues events for one sender goroutine. A nil Reporter is off.
type Reporter struct {
	config  Config
	queue   chan Event
	dropped atomic.Uint64
	client  *http.Client
}

func New(config Config) *Reporter {
	if config.Log == nil {
		config.Log = log.Default()
	}
	if config.Timeout <= 0 {
		config.Timeout = defaultTimeout
	}
	if config.Queue <= 0 {
		config.Queue = defaultQueue
	}
	return &Reporter{
		config: config,
		queue:  make(chan Event, config.Queue),
		client: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}
}

// Report queues a class without a timing. It never blocks: when the queue
// is full the event is dropped and counted in the next delivered event.
func (r *Reporter) Report(class Class) { r.enqueue(class, nil) }

// ReportTimed queues a class with its timing, like Report.
func (r *Reporter) ReportTimed(class Class, duration time.Duration) {
	ms := duration.Milliseconds()
	r.enqueue(class, &ms)
}

func (r *Reporter) enqueue(class Class, durationMS *int64) {
	if r == nil {
		return
	}
	e := Event{Schema: schema, Version: buildinfo.Version, Commit: buildinfo.Commit, Class: class,
		At: time.Now().UTC().Truncate(time.Second), DurationMS: durationMS}
	select {
	case r.queue <- e:
	default:
		r.dropped.Add(1)
	}
}

// Run sends queued events until ctx ends. Events still queued then are dropped.
func (r *Reporter) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case e := <-r.queue:
			r.deliver(ctx, e)
		}
	}
}

// deliver reads the off switch for every event, so creating the file stops
// reporting without a restart. A switch it cannot read also stops it.
func (r *Reporter) deliver(ctx context.Context, e Event) {
	if _, err := os.Stat(r.config.OffFile); !errors.Is(err, fs.ErrNotExist) {
		return
	}
	e.Dropped = r.dropped.Swap(0)
	data, _ := json.Marshal(e) // Event has only plain fields
	if r.config.Endpoint == "" {
		r.config.Log.Printf("failure-report %s", data)
		return
	}
	ctx, cancel := context.WithTimeout(ctx, r.config.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.config.Endpoint, bytes.NewReader(data))
	if err != nil {
		r.config.Log.Printf("failure report not delivered: %v", err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := r.client.Do(req)
	if err != nil {
		var transportErr *url.Error
		if errors.As(err, &transportErr) {
			err = transportErr.Err // keep the endpoint URL out of logs
		}
		r.config.Log.Printf("failure report not delivered: %v", err)
		return
	}
	_ = resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		r.config.Log.Printf("failure report not delivered: endpoint returned HTTP %d", resp.StatusCode)
	}
}
