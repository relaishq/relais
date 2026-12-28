package supportbundle

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/relaishq/relais/internal/failurereport"
	"github.com/relaishq/relais/pkg/sessionstore"
)

const notChecked = "durability/eviction: NOT-CHECKED. Control did not report both, and the bundle never runs CONFIG GET. " +
	"Check the store with make qualify-store (source checkout, dedicated standalone Redis) " +
	"or python3 deploy/aws/boot/ready.py --store-policy STACK REGION (AWS template)."

const defaultOffFile = "/etc/relais-failure-report-off"

// statusView is the allowlist of control GET /status fields the bundle
// keeps. Fields outside these types are dropped when the reply is decoded.
type statusView struct {
	Ready     bool          `json:"ready"`
	LostCount uint64        `json:"lost_count"`
	Error     string        `json:"error,omitempty"`
	Workers   []workerView  `json:"workers"`
	Relays    []relayView   `json:"relays,omitempty"`
	Calls     []callView    `json:"calls"`
	Takeovers []eventView   `json:"takeovers"`
	Pool      *poolView     `json:"pool,omitempty"`
	Rebuild   *rebuildView  `json:"rebuild,omitempty"`
	Keys      *keyStoreView `json:"session_store_keys,omitempty"`
	// Store is control's startup check of the store requirements.
	Store *sessionstore.Requirements `json:"store_requirements,omitempty"`
}
type workerView struct {
	Name            string    `json:"name"`
	Address         string    `json:"address"`
	Draining        bool      `json:"draining"`
	Recovering      bool      `json:"recovering"`
	Dead            bool      `json:"dead"`
	LivenessUnknown bool      `json:"liveness_unknown,omitempty"`
	LastHeartbeat   time.Time `json:"last_heartbeat"`
	Calls           int       `json:"call_count"`
}
type relayView struct {
	Name     string `json:"name"`
	Draining bool   `json:"draining"`
	Lost     bool   `json:"lost"`
	Pending  bool   `json:"pending"`
	Error    string `json:"error,omitempty"`
	Calls    int    `json:"call_count"`
}
type callView struct {
	ID            string     `json:"id"`
	Owner         string     `json:"owner"`
	Address       string     `json:"owner_address"`
	Epoch         uint64     `json:"lease_epoch"`
	LastMove      *time.Time `json:"last_move"`
	MoveCount     uint64     `json:"move_count"`
	TakeoverCount uint64     `json:"takeover_count"`
	LastMoveKind  string     `json:"last_move_kind"`
	Relay         *struct {
		Slot         string `json:"slot"`
		Pending      string `json:"pending,omitempty"`
		Generation   uint64 `json:"generation"`
		Confirmation string `json:"confirmation"`
		NotMovable   string `json:"not_movable,omitempty"`
	} `json:"relay,omitempty"`
}
type eventView struct {
	ID         string    `json:"id"`
	Kind       string    `json:"kind"`
	From       string    `json:"from"`
	To         string    `json:"to"`
	Start      time.Time `json:"start"`
	End        time.Time `json:"end"`
	DetectedAt time.Time `json:"detected_at,omitzero"`
	Lost       bool      `json:"lost,omitempty"`
	LossCause  string    `json:"loss_cause,omitempty"`
	Error      string    `json:"error,omitempty"`
	Code       string    `json:"code,omitempty"`
}
type poolView struct {
	Demand        *int              `json:"demand"`
	Cap           int               `json:"worker_call_cap"`
	Ready         int               `json:"ready_workers"`
	Draining      int               `json:"draining_workers"`
	Unreachable   int               `json:"unreachable_workers"`
	NeverAnswered int               `json:"never_answered_workers"`
	Pending       int               `json:"pending_workers"`
	Refusals      map[string]uint64 `json:"refusals"`
	SampledAt     time.Time         `json:"sampled_at"`
	AgeSeconds    float64           `json:"age_seconds"`
	Stale         bool              `json:"stale"`
}
type rebuildView struct {
	Phase          string    `json:"phase"`
	Started        time.Time `json:"started"`
	ReadyAt        time.Time `json:"ready_at,omitzero"`
	PendingCleanup int       `json:"pending_cleanups"`
	StuckCleanup   int       `json:"stuck_cleanups"`
	CleanupError   string    `json:"cleanup_error,omitempty"`
	Error          string    `json:"error,omitempty"`
}
type keyStoreView struct {
	State        string    `json:"state"`
	Unverifiable uint64    `json:"unverifiable"`
	ObservedAt   time.Time `json:"observed_at"`
	Error        string    `json:"error,omitempty"`
}

func (h *host) get(ctx context.Context, path string) ([]byte, int, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(h.control, "/")+path, nil)
	if err != nil {
		return nil, 0, err
	}
	resp, err := h.c.Client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	return data, resp.StatusCode, err
}

func (h *host) status(ctx context.Context) (section, *statusView) {
	s := section{Name: "status", Component: "control", Source: "http", Redaction: "allowlist"}
	if h.control == "" {
		s.body = "not collected: control does not run on this host (pass -control URL to read it from here)"
		return s, nil
	}
	data, code, err := h.get(ctx, "/status")
	if err != nil {
		s.body = "not collected: GET /status failed: " + h.scrub.text(err.Error())
		return s, nil
	}
	var view statusView
	if err := json.Unmarshal(data, &view); err != nil {
		s.body = fmt.Sprintf("not collected: GET /status returned HTTP %d without a status object", code)
		return s, nil
	}
	h.scrub.scrubStrings(reflect.ValueOf(&view))
	s.body = fmt.Sprintf("# GET /status HTTP %d (allowlisted fields)\n%s", code, encodeJSON(view, "  "))
	return s, &view
}

// encodeJSON encodes values whose strings are already scrubbed, without the
// HTML escaping that would hide a secret from the final text pass.
func encodeJSON(v any, indent string) string {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	e.SetIndent("", indent)
	_ = e.Encode(v) // plain fields only
	return strings.TrimRight(b.String(), "\n")
}

// ReporterState reads control's startup line about failure reporting. It
// returns the mode and state (on, paused or off). Modes log, log+endpoint and
// log+project write failure-report lines; endpoint (up to 0.6.1) and off do not.
func ReporterState(line string) (mode, state string, ok bool) {
	switch {
	case strings.Contains(line, "failure reporting off"):
		return "off", "off", true
	case strings.Contains(line, "failure reporting paused: "):
		state = "paused"
	case strings.Contains(line, "failure reporting on: "):
		state = "on"
	default:
		return "", "", false
	}
	switch {
	case strings.Contains(line, "also sent to the Relais project"):
		mode = "log+project"
	case strings.Contains(line, "also sent to the -failure-report endpoint"):
		mode = "log+endpoint"
	case strings.Contains(line, "-failure-report endpoint"):
		mode = "endpoint"
	default:
		mode = "log"
	}
	return mode, state, true
}

// scanLines streams a reader line by line; visit returns false to stop.
func scanLines(r io.Reader, visit func(string) bool) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64<<10), 4<<20)
	for scanner.Scan() {
		if !visit(scanner.Text()) {
			return nil
		}
	}
	return scanner.Err()
}

// scanCommand streams a command's output within commandTimeout. After a
// complete read it waits for the command's own exit status; it cancels the
// command only when visit stops early or the read fails.
func (h *host) scanCommand(ctx context.Context, visit func(string) bool, name string, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	out, err := h.c.Stream(ctx, name, args...)
	if err != nil {
		return err
	}
	stopped := false
	err = scanLines(out, func(line string) bool {
		stopped = !visit(line)
		return !stopped
	})
	if stopped || err != nil {
		cancel()
		_ = out.Close()
		return err
	}
	return out.Close()
}

// controlLog streams control's log lines oldest first: the local log files,
// or the control unit's journal within the window.
func (h *host) controlLog(ctx context.Context, visit func(string)) (string, error) {
	each := func(line string) bool { visit(line); return true }
	if h.layout == "local" {
		dir, err := h.logsDir()
		if err != nil {
			return "file", err
		}
		for _, name := range []string{"control.previous.log", "control.log"} {
			f, _, err := openRegular(filepath.Join(dir, name))
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return "file", err
			}
			err = scanLines(f, each)
			_ = f.Close()
			if err != nil {
				return "file", err
			}
		}
		return "file", nil
	}
	return "journald", h.scanCommand(ctx, each, "journalctl", "--no-pager", "-o", "short-unix", "-u", "relais-control.service",
		"--since", "@"+strconv.FormatInt(h.since.Unix(), 10))
}

// lineTime reads the time of a control log line: Go's log prefix, in this
// host's local time, in the local files; journalctl's short-unix seconds on
// systemd. ok is false for a line without one.
func (h *host) lineTime(line string) (at time.Time, ok bool) {
	if h.layout == "local" {
		if len(line) < 19 {
			return at, false
		}
		at, err := time.ParseInLocation("2006/01/02 15:04:05", line[:19], time.Local)
		return at, err == nil
	}
	field, _, _ := strings.Cut(line, " ")
	seconds, err := strconv.ParseFloat(field, 64)
	return time.Unix(0, int64(seconds*1e9)), err == nil
}

// reporterAt is control's reporting setting from one startup line.
type reporterAt struct{ mode, state string }

func writesLines(mode string) bool { return strings.HasPrefix(mode, "log") }

// journalStartBefore reads the journal newest first from the window start
// and returns the startup line in effect then, if the journal still has one.
// --until takes whole seconds, so it reads up to the next second and skips
// lines at or after the window start itself.
func (h *host) journalStartBefore(ctx context.Context) (*reporterAt, error) {
	var found *reporterAt
	err := h.scanCommand(ctx, func(line string) bool {
		if mode, state, ok := ReporterState(line); ok {
			if at, ok := h.lineTime(line); !ok || at.Before(h.since) {
				found = &reporterAt{mode, state}
			}
		}
		return found == nil
	}, "journalctl", "--no-pager", "-o", "short-unix", "-r", "-u", "relais-control.service",
		"--until", "@"+strconv.FormatInt(h.since.Unix()+1, 10))
	return found, err
}

// evidence is what control's log says about failure events in the window.
// Counts mean something only when Available; otherwise Why says what is
// missing, and the bundle never reports a zero. Incomplete names a reason
// some events may be missing (the reporter paused or dropped events).
type evidence struct {
	Available  bool
	Why        string
	Incomplete []string
	Counts     map[string]int
	Last       map[string]time.Time
}

func (e evidence) count(class string) string {
	if !e.Available {
		return "unavailable (" + e.Why + ")"
	}
	text := strconv.Itoa(e.Counts[class])
	if e.Counts[class] > 0 {
		text += " last=" + e.Last[class].Format(time.RFC3339)
	}
	if len(e.Incomplete) > 0 {
		text += " incomplete (" + strings.Join(e.Incomplete, "; ") + ")"
	}
	return text
}

func (h *host) failures(ctx context.Context) (section, evidence) {
	s := section{Name: "failures", Component: "control", Redaction: "scrubbed"}
	if !h.onHost("control") {
		s.Source = "none"
		s.body = "not collected: control does not run on this host; failure events are on the control host"
		return s, evidence{Why: "not collected: control does not run on this host"}
	}
	ev := evidence{Counts: map[string]int{}, Last: map[string]time.Time{}}
	var lines []string
	total, dropped := 0, uint64(0)
	// The setting in effect at the window start (the newest startup line
	// before it) and every startup line inside the window. Older lines do
	// not matter.
	var atStart *reporterAt
	var starts []reporterAt
	source, readErr := h.controlLog(ctx, func(line string) {
		if mode, state, ok := ReporterState(line); ok {
			if at, ok := h.lineTime(line); ok && at.Before(h.since) {
				atStart = &reporterAt{mode, state}
			} else {
				starts = append(starts, reporterAt{mode, state})
			}
		}
		i := strings.Index(line, "failure-report {")
		if i < 0 {
			return
		}
		var e failurereport.Event
		if json.Unmarshal([]byte(line[i+len("failure-report "):]), &e) != nil || e.At.Before(h.since) {
			return
		}
		// Count every event in the window before the listing is clipped.
		total++
		dropped += e.Dropped
		ev.Counts[string(e.Class)]++
		ev.Last[string(e.Class)] = e.At
		h.scrub.scrubStrings(reflect.ValueOf(&e))
		lines = append(lines, encodeJSON(e, ""))
		if len(lines) > 2*logLines {
			lines = append(lines[:0], lines[len(lines)-logLines:]...)
		}
	})
	s.Source = source
	if len(lines) > logLines {
		lines = lines[len(lines)-logLines:]
	}
	s.Truncated = total > len(lines)
	if h.layout == "systemd" && readErr == nil {
		atStart, readErr = h.journalStartBefore(ctx)
	}
	if atStart != nil {
		starts = append([]reporterAt{*atStart}, starts...)
	}
	mode, state := "unknown", "unknown"
	if len(starts) > 0 {
		mode, state = starts[len(starts)-1].mode, starts[len(starts)-1].state
	}
	switch {
	case readErr != nil:
		ev.Why = "control log not fully read: " + h.scrub.text(readErr.Error())
	case !writesLines(mode):
		ev.Why = fmt.Sprintf("reporter mode=%s writes no failure-report lines", mode)
	default:
		ev.Available = true
	}
	offFile := h.offFile
	if offFile == "" {
		offFile = h.value("RELAIS_FAILURE_REPORT_OFF_FILE")
	}
	if offFile == "" {
		offFile = defaultOffFile
	}
	exists := "false"
	if _, err := os.Stat(h.path(offFile)); err == nil {
		exists = "true"
	} else if !errors.Is(err, fs.ErrNotExist) {
		exists = "unknown"
	}
	if exists != "false" {
		ev.Incomplete = append(ev.Incomplete, "off file exists="+exists+" now")
	}
	seen := map[reporterAt]bool{}
	for _, r := range starts {
		if (!writesLines(r.mode) || r.state != "on") && !seen[r] {
			seen[r] = true
			ev.Incomplete = append(ev.Incomplete, fmt.Sprintf("control ran with reporting mode=%s state=%s during the window", r.mode, r.state))
		}
	}
	if dropped > 0 {
		ev.Incomplete = append(ev.Incomplete, fmt.Sprintf("the reporter dropped %d events", dropped))
	}
	var b strings.Builder
	fmt.Fprintf(&b, "reporter: mode=%s state=%s (latest control startup line) off_file=%s off_file_exists=%s\n", mode, state, offFile, exists)
	b.WriteString("# an off file created and deleted inside the window leaves no line: events while it existed are missing\n")
	if ev.Available {
		complete := "complete as far as the log shows"
		if len(ev.Incomplete) > 0 {
			complete = "incomplete (" + strings.Join(ev.Incomplete, "; ") + ")"
		}
		fmt.Fprintf(&b, "# failure-report events since %s: %d in the window, %s; newest %d listed, oldest first\n", h.since.Format(time.RFC3339), total, complete, len(lines))
	} else {
		fmt.Fprintf(&b, "# failure-report events since %s: unavailable (%s); %d lines read are listed\n", h.since.Format(time.RFC3339), ev.Why, len(lines))
	}
	for _, line := range lines {
		b.WriteString(line + "\n")
	}
	b.WriteString("# relais_control_* and relais_store_* lines from GET /metrics\n")
	if h.control == "" {
		b.WriteString("not collected: no control URL\n")
	} else if data, code, err := h.get(ctx, "/metrics"); err != nil {
		fmt.Fprintf(&b, "not collected: GET /metrics failed: %v\n", h.scrub.text(err.Error()))
	} else if code != http.StatusOK {
		fmt.Fprintf(&b, "not collected: GET /metrics returned HTTP %d\n", code)
	} else {
		for _, line := range strings.Split(string(data), "\n") {
			name := strings.TrimPrefix(strings.TrimPrefix(line, "# HELP "), "# TYPE ")
			if strings.HasPrefix(name, "relais_control_") || strings.HasPrefix(name, "relais_store_") {
				b.WriteString(line + "\n")
			}
		}
	}
	s.body = b.String()
	return s, ev
}

// onHost reports whether a component runs here. A local topology runs all.
func (h *host) onHost(component string) bool {
	return h.layout == "local" || slices.Contains(h.components, component)
}

func (h *host) store(view *statusView, ev evidence) section {
	var b strings.Builder
	b.WriteString("# settings (no credentials)\n")
	if h.layout == "local" {
		fmt.Fprintf(&b, "address=127.0.0.1:%s cluster=0 tls=0 prefix=relais:local:%s:\n", h.value("redis_port"), h.value("redis_port"))
		b.WriteString("persistence: disabled by start.sh (--save '' --appendonly no); a disposable test store\n")
	} else {
		for _, key := range []string{"RELAIS_REDIS_ADDR", "RELAIS_REDIS_CLUSTER", "RELAIS_REDIS_TLS", "RELAIS_REDIS_PREFIX", "RELAIS_REDIS_TLS_SERVER_NAME"} {
			fmt.Fprintf(&b, "%s=%s\n", key, h.value(key))
		}
	}
	b.WriteString("# control's view (GET /status)\n")
	if view == nil {
		b.WriteString("not available\n")
	} else {
		fmt.Fprintf(&b, "ready=%t\n", view.Ready)
		if view.Rebuild != nil {
			fmt.Fprintf(&b, "rebuild.phase=%s rebuild.error=%q rebuild.cleanup_error=%q\n", view.Rebuild.Phase, view.Rebuild.Error, view.Rebuild.CleanupError)
		}
		if view.Keys != nil {
			fmt.Fprintf(&b, "session_store_keys.state=%s observed_at=%s error=%q\n", view.Keys.State, view.Keys.ObservedAt.Format(time.RFC3339), view.Keys.Error)
		}
		if s := view.Store; s != nil {
			fmt.Fprintf(&b, "store_requirements.level=%s checked_at=%s\n", s.Level, s.CheckedAt.Format(time.RFC3339))
			for _, r := range []struct {
				name string
				sessionstore.Requirement
			}{{"eviction", s.Eviction}, {"primary_role", s.PrimaryRole}, {"durability", s.Durability}} {
				fmt.Fprintf(&b, "store_requirements.%s=%s detail=%q\n", r.name, r.State, r.Detail)
			}
		}
		if view.Pool != nil {
			fmt.Fprintf(&b, "pool.stale=%t pool.age_seconds=%.1f\n", view.Pool.Stale, view.Pool.AgeSeconds)
		}
	}
	b.WriteString("# store outage events in the window\n")
	for _, class := range []string{"control_store_unavailable", "control_store_recovered"} {
		fmt.Fprintf(&b, "%s=%s\n", class, ev.count(class))
	}
	if view == nil || view.Store == nil || view.Store.Eviction.State == sessionstore.RequirementUnverified || view.Store.Durability.State == sessionstore.RequirementUnverified {
		b.WriteString(notChecked + "\n")
	}
	return section{Name: "store", Component: "control", Source: "generated", Redaction: "allowlist", body: b.String()}
}
