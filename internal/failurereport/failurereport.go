// Package failurereport reports the failure classes and timings that control
// detects. A report holds only the fields of Event: never media, transcripts,
// agent state, addresses, names, call or worker identifiers, keys or error
// text. Reporting never waits: a full queue drops the event and counts it.
package failurereport

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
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

// Project is the project collector's address. Only a release build sets it
// (scripts/release/build-archives.sh), so other builds keep reports on the host.
var Project string

const (
	defaultQueue   = 64
	defaultTimeout = 5 * time.Second
	schema         = 2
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
	Run        string    `json:"run"` // random, new for every Reporter
	Class      Class     `json:"class"`
	At         time.Time `json:"at"`
	DurationMS *int64    `json:"duration_ms,omitempty"` // only for a timed class
	Dropped    uint64    `json:"dropped"`
}

// Config selects where reports go. Each event is one log line, and also one
// request when Endpoint is set. The caller validates Endpoint.
type Config struct {
	Endpoint string        // HTTPS URL; empty sends nothing
	OffFile  string        // reporting pauses while this file exists
	Log      *log.Logger   // nil selects a logger of its own on stderr
	Timeout  time.Duration // per HTTPS send; zero selects 5 s
	Queue    int           // events for the log, and again for the endpoint; zero selects 64
}

// switchPoll bounds how long after the off file appears an event can still be
// queued or a request still run; delivery also checks the file. A file created
// and removed within one poll may go unseen.
const switchPoll = time.Second

// queued is what Report copies into the channel: no pointers, no allocation.
type queued struct {
	class    Class
	epoch    uint64
	at       time.Time
	duration time.Duration
	timed    bool
}

// Reporter queues events for the log goroutine, which hands each logged event
// to the endpoint's goroutine: a slow endpoint never delays or drops a log
// line. A nil Reporter is off.
type Reporter struct {
	config  Config
	run     string
	queue   chan queued
	outbox  chan queued // logged events for the endpoint
	off     atomic.Bool
	epoch   atomic.Uint64 // advances while off, so an event from before never goes out after it
	dropped atomic.Uint64 // not logged since the last logged event
	unsent  atomic.Uint64 // never handed to the endpoint since its last delivered event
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
	var run [8]byte
	_, _ = rand.Read(run[:]) // never fails
	r := &Reporter{
		config: config,
		run:    hex.EncodeToString(run[:]),
		queue:  make(chan queued, config.Queue),
		outbox: make(chan queued, config.Queue),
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
	if r == nil {
		return
	}
	q.epoch = r.epoch.Load() // before off: checkSwitch stores them the other way round
	if r.off.Load() {
		return
	}
	q.at = time.Now()
	select {
	case r.queue <- q:
	default:
		r.drop()
	}
}

func (r *Reporter) drop() {
	r.dropped.Add(1)
	r.unsent.Add(1)
}

// checkSwitch reads the off file. A switch it cannot read also counts as off.
// Turning off makes every earlier event stale, wherever it is.
func (r *Reporter) checkSwitch() bool {
	r.switchMu.Lock()
	_, err := r.stat(r.config.OffFile)
	off := !errors.Is(err, fs.ErrNotExist)
	r.off.Store(off)
	if off {
		r.epoch.Add(1)
		if r.cancelSend != nil {
			r.cancelSend() // nothing goes out after an observed opt-out
		}
	}
	r.switchMu.Unlock()
	return off
}

// Run reports queued events until ctx ends. Events still queued then are dropped.
func (r *Reporter) Run(ctx context.Context) {
	var wg sync.WaitGroup
	defer wg.Wait()
	wg.Go(func() {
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
	})
	if r.config.Endpoint != "" {
		wg.Go(func() { drain(ctx, r.outbox, func(q queued) { r.deliver(ctx, q) }) })
	}
	drain(ctx, r.queue, r.record)
}

func drain(ctx context.Context, events <-chan queued, handle func(queued)) {
	for {
		select {
		case <-ctx.Done():
			return
		case q := <-events:
			if ctx.Err() != nil {
				return // select may pick a queued event over cancellation
			}
			handle(q)
		}
	}
}

// record writes one event to the log and hands it to the endpoint. Like
// deliver, it checks the off file again, so nothing is reported while that
// exists, and only a success clears the count of missed events.
func (r *Reporter) record(q queued) {
	if r.checkSwitch() || q.epoch != r.epoch.Load() {
		return
	}
	if !r.known[q.class] {
		r.drop() // outside the documented allowlist: never reported
		return
	}
	dropped := r.dropped.Load()
	if r.config.Log.Output(2, "failure-report "+string(r.encode(q, dropped))) == nil {
		r.dropped.Add(^(dropped - 1)) // subtract what this event reported
	}
	if r.config.Endpoint == "" {
		return
	}
	select {
	case r.outbox <- q:
	default:
		r.unsent.Add(1)
	}
}

func (r *Reporter) deliver(ctx context.Context, q queued) {
	if r.checkSwitch() {
		return
	}
	unsent := r.unsent.Load()
	if r.send(ctx, q.epoch, r.encode(q, unsent)) {
		r.unsent.Add(^(unsent - 1))
	}
}

func (r *Reporter) encode(q queued, dropped uint64) []byte {
	e := Event{Schema: schema, Version: buildinfo.Version, Commit: buildinfo.Commit, Run: r.run, Class: q.class,
		At: q.at.UTC().Truncate(time.Second), Dropped: dropped}
	if q.timed {
		ms := q.duration.Milliseconds()
		e.DurationMS = &ms
	}
	data, _ := json.Marshal(e) // Event has only plain fields
	return data
}

// send logs only fixed failure categories: transport errors can carry the
// endpoint's address or a redirect location.
func (r *Reporter) send(ctx context.Context, epoch uint64, data []byte) bool {
	ctx, cancel := context.WithTimeout(ctx, r.config.Timeout)
	defer cancel()
	r.switchMu.Lock()
	stale := r.off.Load() || epoch != r.epoch.Load()
	if !stale {
		r.cancelSend = cancel
	}
	r.switchMu.Unlock()
	if stale {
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
