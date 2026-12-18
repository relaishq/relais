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
	"os"
	"strconv"
	"sync"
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

// Classes is the class allowlist: the sender refuses any other class, and the
// docs test compares this list with the documented class table.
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
	Log      *log.Logger   // nil selects a logger of its own on stderr
	Timeout  time.Duration // per HTTPS send; zero selects 5 s
	Queue    int           // zero selects 64 events
}

// switchPoll bounds how long after the off file appears an event can still be
// queued or a request still run; delivery also checks the file. A file created
// and removed within one poll may go unseen.
const switchPoll = time.Second

// queued is what Report copies into the channel: no pointers, no allocation.
type queued struct {
	class    Class
	at       time.Time
	duration time.Duration
	timed    bool
}

// Reporter queues events for one sender goroutine. A nil Reporter is off.
type Reporter struct {
	config  Config
	queue   chan queued
	off     atomic.Bool
	dropped atomic.Uint64 // not sent since the last delivered event
	client  *http.Client
	known   map[Class]bool

	// switchMu orders every observation of the off file with its publication
	// and with registering a request, so a stale observation never wins.
	switchMu   sync.Mutex
	cancelSend context.CancelFunc                // the request in flight, if any
	stat       func(string) (os.FileInfo, error) // os.Stat; a test seam
}

func New(config Config) *Reporter {
	if config.Log == nil {
		// Its own logger: a report line never waits on the standard logger's lock.
		// The stderr file itself is shared, as for all of control's logging.
		config.Log = log.New(os.Stderr, "", log.LstdFlags)
	}
	if config.Timeout <= 0 {
		config.Timeout = defaultTimeout
	}
	if config.Queue <= 0 {
		config.Queue = defaultQueue
	}
	r := &Reporter{
		config: config,
		queue:  make(chan queued, config.Queue),
		client: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		known:  make(map[Class]bool, len(Classes)),
		stat:   os.Stat,
	}
	for _, class := range Classes {
		r.known[class] = true
	}
	r.checkSwitch()
	return r
}

// Off reports whether the off file was present at the last check.
func (r *Reporter) Off() bool { return r.off.Load() }

// Report queues a class without a timing. It never blocks and never
// allocates: when the queue is full the event is dropped and counted in the
// next delivered event. While the off file exists, events are discarded.
func (r *Reporter) Report(class Class) { r.enqueue(queued{class: class}) }

// ReportTimed queues a class with its timing, like Report.
func (r *Reporter) ReportTimed(class Class, duration time.Duration) {
	r.enqueue(queued{class: class, duration: duration, timed: true})
}

func (r *Reporter) enqueue(q queued) {
	if r == nil || r.off.Load() {
		return
	}
	q.at = time.Now()
	select {
	case r.queue <- q:
	default:
		r.dropped.Add(1)
	}
}

// checkSwitch reads the off file. A switch it cannot read also counts as off.
// Turning off discards what is queued: those events may not be sent later.
func (r *Reporter) checkSwitch() bool {
	r.switchMu.Lock()
	_, err := r.stat(r.config.OffFile)
	off := !errors.Is(err, fs.ErrNotExist)
	r.off.Store(off)
	if off && r.cancelSend != nil {
		r.cancelSend() // nothing goes out after an observed opt-out
	}
	r.switchMu.Unlock()
	for off {
		select {
		case <-r.queue:
		default:
			return off
		}
	}
	return off
}

// Run sends queued events until ctx ends. Events still queued then are dropped.
func (r *Reporter) Run(ctx context.Context) {
	polled := make(chan struct{})
	go func() {
		defer close(polled)
		ticker := time.NewTicker(switchPoll)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				r.checkSwitch()
			}
		}
	}()
	defer func() { <-polled }()
	for {
		select {
		case <-ctx.Done():
			return
		case q := <-r.queue:
			if ctx.Err() != nil {
				return // select may pick a queued event over cancellation
			}
			r.deliver(ctx, q)
		}
	}
}

// deliver checks the off file again, so no event is sent while it exists.
// The dropped count is cleared only by a delivery that succeeded.
func (r *Reporter) deliver(ctx context.Context, q queued) {
	if r.checkSwitch() {
		return
	}
	if !r.known[q.class] {
		r.dropped.Add(1) // outside the documented allowlist: never sent
		return
	}
	dropped := r.dropped.Load()
	e := Event{Schema: schema, Version: buildinfo.Version, Commit: buildinfo.Commit, Class: q.class,
		At: q.at.UTC().Truncate(time.Second), Dropped: dropped}
	if q.timed {
		ms := q.duration.Milliseconds()
		e.DurationMS = &ms
	}
	data, _ := json.Marshal(e) // Event has only plain fields
	if r.send(ctx, data) {
		r.dropped.Add(^(dropped - 1)) // subtract what this event reported
	}
}

// send logs only fixed failure categories: transport errors can carry the
// endpoint's address or a redirect location.
func (r *Reporter) send(ctx context.Context, data []byte) bool {
	if r.config.Endpoint == "" {
		return r.config.Log.Output(2, "failure-report "+string(data)) == nil
	}
	ctx, cancel := context.WithTimeout(ctx, r.config.Timeout)
	defer cancel()
	r.switchMu.Lock()
	off := r.off.Load()
	if !off {
		r.cancelSend = cancel
	}
	r.switchMu.Unlock()
	if off {
		return false // either a later observation cancels this request, or this sees it
	}
	defer func() {
		r.switchMu.Lock()
		r.cancelSend = nil
		r.switchMu.Unlock()
	}()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.config.Endpoint, bytes.NewReader(data))
	if err != nil {
		_ = r.config.Log.Output(2, "failure report not delivered: invalid endpoint")
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := r.client.Do(req)
	if err != nil {
		category := "connection failed"
		if errors.Is(err, context.DeadlineExceeded) {
			category = "timeout"
		} else if errors.Is(err, context.Canceled) {
			category = "canceled"
		}
		_ = r.config.Log.Output(2, "failure report not delivered: "+category)
		return false
	}
	_ = resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		_ = r.config.Log.Output(2, "failure report not delivered: endpoint returned HTTP "+strconv.Itoa(resp.StatusCode))
		return false
	}
	return true
}
