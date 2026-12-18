package supportbundle

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

const notChecked = "durability/eviction: NOT-CHECKED. The bundle never runs CONFIG GET. " +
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
		s.body = "not collected: GET /status failed: " + err.Error()
		return s, nil
	}
	var view statusView
	if err := json.Unmarshal(data, &view); err != nil {
		s.body = fmt.Sprintf("not collected: GET /status returned HTTP %d without a status object", code)
		return s, nil
	}
	out, _ := json.MarshalIndent(view, "", "  ") // plain fields only
	s.body = fmt.Sprintf("# GET /status HTTP %d (allowlisted fields)\n%s", code, out)
	return s, &view
}

// ReporterState reads control's startup line about failure reporting. It
// returns the mode (log, endpoint or off) and state (on, paused or off).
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
	if strings.Contains(line, "-failure-report endpoint") {
		return "endpoint", state, true
	}
	return "log", state, true
}

type failureEvent struct {
	Class string    `json:"class"`
	At    time.Time `json:"at"`
}

// controlLog streams control's log lines: the local log files, oldest first,
// or the control unit's journal within the window.
func (h *host) controlLog(ctx context.Context, visit func(string)) (string, error) {
	if h.layout == "local" {
		for _, name := range []string{"control.previous.log", "control.log"} {
			f, err := os.Open(filepath.Join(h.c.State, "logs", name))
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return "file", err
			}
			scanner := bufio.NewScanner(f)
			scanner.Buffer(make([]byte, 64<<10), 4<<20)
			for scanner.Scan() {
				visit(scanner.Text())
			}
			err = scanner.Err()
			_ = f.Close()
			if err != nil {
				return "file", err
			}
		}
		return "file", nil
	}
	data, err := h.c.Run(ctx, "journalctl", "--no-pager", "-o", "cat", "-u", "relais-control.service",
		"--since", "@"+strconv.FormatInt(h.since.Unix(), 10))
	for _, line := range strings.Split(string(data), "\n") {
		visit(line)
	}
	return "journald", err
}

func (h *host) failures(ctx context.Context) (section, []failureEvent) {
	s := section{Name: "failures", Component: "control", Redaction: "scrubbed"}
	if !h.onHost("control") {
		s.Source = "none"
		s.body = "not collected: control does not run on this host; failure events are on the control host"
		return s, nil
	}
	mode, state := "unknown", "unknown"
	var lines []string
	var events []failureEvent
	source, err := h.controlLog(ctx, func(line string) {
		if m, st, ok := ReporterState(line); ok {
			mode, state = m, st
		}
		i := strings.Index(line, "failure-report {")
		if i < 0 {
			return
		}
		raw := line[i+len("failure-report "):]
		var e failureEvent
		if json.Unmarshal([]byte(raw), &e) != nil || e.At.Before(h.since) {
			return
		}
		lines = append(lines, raw)
		events = append(events, e)
	})
	s.Source = source
	if len(lines) > logLines {
		lines, events, s.Truncated = lines[len(lines)-logLines:], events[len(events)-logLines:], true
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
	var b strings.Builder
	fmt.Fprintf(&b, "reporter: mode=%s state=%s (latest control startup line) off_file=%s off_file_exists=%s\n", mode, state, offFile, exists)
	if err != nil {
		fmt.Fprintf(&b, "control log not fully read: %v\n", err)
	}
	fmt.Fprintf(&b, "# failure-report events since %s, oldest first (%d)\n", h.since.Format(time.RFC3339), len(lines))
	for _, line := range lines {
		b.WriteString(line + "\n")
	}
	b.WriteString("# relais_control_* and relais_store_* lines from GET /metrics\n")
	if h.control == "" {
		b.WriteString("not collected: no control URL\n")
	} else if data, code, err := h.get(ctx, "/metrics"); err != nil {
		fmt.Fprintf(&b, "not collected: GET /metrics failed: %v\n", err)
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
	return s, events
}

// onHost reports whether a component runs here. A local topology runs all.
func (h *host) onHost(component string) bool {
	return h.layout == "local" || slices.Contains(h.components, component)
}

func (h *host) store(view *statusView, events []failureEvent) section {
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
		if view.Pool != nil {
			fmt.Fprintf(&b, "pool.stale=%t pool.age_seconds=%.1f\n", view.Pool.Stale, view.Pool.AgeSeconds)
		}
	}
	b.WriteString("# store outage events in the window\n")
	counts := map[string]int{}
	last := map[string]time.Time{}
	for _, e := range events {
		if e.Class == "control_store_unavailable" || e.Class == "control_store_recovered" {
			counts[e.Class]++
			last[e.Class] = e.At
		}
	}
	for _, class := range []string{"control_store_unavailable", "control_store_recovered"} {
		fmt.Fprintf(&b, "%s=%d", class, counts[class])
		if counts[class] > 0 {
			fmt.Fprintf(&b, " last=%s", last[class].Format(time.RFC3339))
		}
		b.WriteString("\n")
	}
	b.WriteString(notChecked + "\n")
	return section{Name: "store", Component: "control", Source: "generated", Redaction: "allowlist", body: b.String()}
}
