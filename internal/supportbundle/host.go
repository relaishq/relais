package supportbundle

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/relaishq/relais/pkg/buildinfo"
)

// The files start.sh generates in its secrets directory.
var localSecretFiles = []string{"sessionstore.key", "worker.credential", "signal.token"}

// kv is one KEY=VALUE line of a deployment settings file, in file order.
type kv struct{ key, value string }

// host is one machine's layout: the local topology or the systemd template.
type host struct {
	c          Config
	layout     string // local or systemd
	now, since time.Time
	settings   []kv
	nodeJSON   map[string]any // systemd only
	components []string
	control    string // control base URL; empty when control is not on this host
	offFile    string // failure-report off file, from control's arguments when seen
	scrub      *scrubber
	notes      []string
}

func (h *host) value(key string) string {
	for _, s := range h.settings {
		if s.key == key {
			return s.value
		}
	}
	return ""
}

func (h *host) path(p string) string { return filepath.Join(h.c.Root, p) }

func load(c Config, now time.Time) (*host, error) {
	h := &host{c: c, now: now, since: now.Add(-c.Since)}
	secrets := envValues(c.Environ())
	var err error
	if c.State != "" {
		secrets, err = h.loadLocal(secrets)
	} else {
		secrets, err = h.loadSystemd(secrets)
	}
	if err != nil {
		return nil, err
	}
	h.scrub = newScrubber(secrets)
	return h, nil
}

func (h *host) loadLocal(secrets []string) ([]string, error) {
	h.layout = "local"
	data, err := os.ReadFile(filepath.Join(h.c.State, "config"))
	if err != nil {
		return nil, fmt.Errorf("read the state directory's config (written by start.sh): %w", err)
	}
	h.settings = parseSettings(string(data), true)
	base := 25700
	if v, err := strconv.Atoi(h.value("port_base")); err == nil {
		base = v
	}
	h.control = h.c.Control
	if h.control == "" {
		h.control = fmt.Sprintf("http://127.0.0.1:%d", base+10)
	}
	// Fail closed: without a secret's value its logs cannot be scrubbed exactly.
	for _, name := range localSecretFiles {
		data, err := os.ReadFile(filepath.Join(h.c.State, "secrets", name))
		if err == nil && blank(string(data)) {
			err = errors.New("the file is empty")
		}
		if err != nil {
			return nil, fmt.Errorf("no bundle written: secrets/%s is needed to remove its value from the logs: %w", name, err)
		}
		secrets = append(secrets, string(data))
	}
	for _, record := range h.pidRecords() {
		if !slices.Contains(h.components, record[0]) {
			h.components = append(h.components, record[0])
		}
	}
	return secrets, nil
}

func (h *host) loadSystemd(secrets []string) ([]string, error) {
	h.layout = "systemd"
	data, err := os.ReadFile(h.path("/etc/relais/node.env"))
	if err != nil {
		return nil, fmt.Errorf("no /etc/relais/node.env; for a local topology pass -state DIR: %w", err)
	}
	h.settings = parseSettings(string(data), false)
	if data, err := os.ReadFile(h.path("/etc/relais/node.json")); err != nil {
		h.notes = append(h.notes, "node.json not read: "+err.Error())
	} else if err := json.Unmarshal(data, &h.nodeJSON); err != nil {
		h.notes = append(h.notes, "node.json is not valid JSON")
	}
	if list, ok := h.nodeJSON["components"].([]any); ok {
		for _, item := range list {
			if name, ok := item.(string); ok {
				h.components = append(h.components, name)
			}
		}
	}
	if len(h.components) == 0 {
		h.components = []string{h.c.Role}
	}
	h.control = h.c.Control
	if h.control == "" && slices.Contains(h.components, "control") && h.value("CONTROL_PRIVATE") != "" {
		port := h.value("CONTROL_HTTP_PORT")
		if port == "" {
			port = "24710"
		}
		h.control = "http://" + h.value("CONTROL_PRIVATE") + ":" + port
	}
	// Read the secret files only to remove their values from the bundle. Fail
	// closed: prepare.py deletes them before a refresh, and the journal can
	// still hold the old values.
	dir := h.path("/run/relais")
	refuse := func(err error) error {
		return fmt.Errorf("no bundle written: run with sudo after relais-prepare succeeds; the bundle reads /run/relais only to remove those secret values: %w", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, refuse(err)
	}
	// Every regular file is a secret source: a custom unit may add its own.
	files := map[string]string{}
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		f, _, err := openRegular(filepath.Join(dir, entry.Name()))
		if err != nil {
			return nil, refuse(err)
		}
		data, err := io.ReadAll(f)
		_ = f.Close()
		if err != nil {
			return nil, refuse(err)
		}
		files[entry.Name()] = string(data)
		if strings.HasSuffix(entry.Name(), ".env") {
			secrets = append(secrets, envValues(strings.Split(string(data), "\n"))...)
		} else {
			secrets = append(secrets, string(data))
		}
	}
	// prepare.py creates each file before it writes the values, so a file
	// can exist and still be empty: require every value it writes.
	for name, keys := range h.secretFiles() {
		data, ok := files[name]
		if !ok {
			return nil, refuse(fmt.Errorf("%s is missing", name))
		}
		values := map[string]string{}
		for _, line := range strings.Split(data, "\n") {
			if key, value, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
				values[key] = value
			}
		}
		if keys == nil && blank(data) {
			return nil, refuse(fmt.Errorf("%s is empty", name))
		}
		for _, key := range keys {
			if blank(values[key]) {
				return nil, refuse(fmt.Errorf("%s has no %s value", name, key))
			}
		}
	}
	return secrets, nil
}

// blank reports a secret with no value once surrounding white space and
// quotes are removed, as envValues removes them.
func blank(value string) bool { return strings.Trim(value, "\"' \t\r\n") == "" }

// secretFiles maps each file prepare.py writes for this host's roles to the
// keys it always sets; signal.token is one bare value.
func (h *host) secretFiles() map[string][]string {
	files := map[string][]string{}
	for _, c := range h.components {
		switch c {
		case "signal":
			files["signal.token"] = nil
		case "worker", "control":
			files[c+".env"] = []string{"RELAIS_REDIS_USERNAME", "RELAIS_REDIS_PASSWORD", "RELAIS_WORKER_CREDENTIAL", "RELAIS_SESSIONSTORE_KEY"}
		default:
			files[c+".env"] = []string{"RELAIS_REDIS_USERNAME", "RELAIS_REDIS_PASSWORD"}
		}
	}
	return files
}

// parseSettings reads KEY=VALUE lines. start.sh writes its config values
// with printf %q, so local values drop shell backslash escapes.
func parseSettings(text string, shell bool) []kv {
	var out []kv
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		key, value, ok := strings.Cut(line, "=")
		if !ok || line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if shell {
			if value == "''" {
				value = ""
			}
			var b strings.Builder
			for i := 0; i < len(value); i++ {
				if value[i] == '\\' && i+1 < len(value) {
					i++
				}
				b.WriteByte(value[i])
			}
			value = b.String()
		}
		out = append(out, kv{key, value})
	}
	return out
}

// binaries lists the programs to ask for -version. Locally these are the
// recorded bin directory and worker_bin exactly as start.sh recorded them: the
// same executables start.sh itself runs from this state directory.
func (h *host) binaries() []string {
	var dir string
	var paths []string
	if h.layout == "local" {
		dir = h.value("bin")
	} else if dir = h.value("RELAIS_BIN_DIR"); dir == "" {
		dir = h.path("/opt/relais/bin")
	}
	for _, name := range []string{"relais-relay", "relais-worker", "relais-control", "relais-signal"} {
		if !filepath.IsAbs(dir) {
			break // never a program found through PATH or the working directory
		}
		path := filepath.Join(dir, name)
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
			paths = append(paths, path)
		}
	}
	if worker := h.value("worker_bin"); filepath.IsAbs(worker) && !slices.Contains(paths, worker) {
		paths = append(paths, worker)
	}
	return paths
}

func (h *host) versions(ctx context.Context) section {
	var b strings.Builder
	b.WriteString("this command: ")
	_ = buildinfo.PrintVersion(&b, "relais-"+h.c.Role)
	for _, path := range h.binaries() {
		out, err := h.c.Run(ctx, path, "-version")
		if err != nil {
			fmt.Fprintf(&b, "%s: -version failed: %v\n", path, err)
			continue
		}
		b.WriteString(strings.TrimSpace(string(out)) + "\n")
	}
	if h.layout == "systemd" {
		dir := h.value("RELAIS_BIN_DIR")
		if dir == "" {
			dir = h.path("/opt/relais/bin")
		}
		var manifest struct{ Version, Commit, OS, Arch string }
		if data, err := os.ReadFile(filepath.Join(dir, "compatibility.json")); err == nil && json.Unmarshal(data, &manifest) == nil {
			fmt.Fprintf(&b, "compatibility.json version=%s commit=%s\n", manifest.Version, manifest.Commit)
		}
	}
	return section{Name: "versions", Component: "all", Source: "command", Redaction: "scrubbed", body: b.String()}
}

func (h *host) config(ctx context.Context) []section {
	var b strings.Builder
	source := "state/config"
	if h.layout == "systemd" {
		source = "/etc/relais/node.env"
	}
	fmt.Fprintf(&b, "# %s (values outside the allowlist are omitted)\n", source)
	for _, s := range h.settings {
		b.WriteString(setting(s.key, s.value) + "\n")
	}
	if h.layout == "local" {
		b.WriteString("# secrets directory: not read into the bundle\n")
		return []section{{Name: "config", Component: "all", Source: "file", Redaction: "allowlist", body: b.String()}}
	}
	b.WriteString("# /etc/relais/node.json (allowlisted fields; secret ARNs and the worker URL are omitted)\n")
	for _, key := range []string{"version", "architecture", "sha256", "components", "ssm", "alerts", "workerSHA256"} {
		if value, ok := h.nodeJSON[key]; ok {
			data, _ := json.Marshal(value)
			fmt.Fprintf(&b, "%s=%s\n", key, data)
		}
	}
	out := []section{{Name: "config", Component: "all", Source: "file", Redaction: "allowlist", body: b.String()}}
	for _, u := range h.units() {
		body := notInstalled
		if h.installed(u) {
			text, err := h.c.Run(ctx, "systemctl", "cat", "--no-pager", u.name)
			body = filterUnit(string(text))
			if err != nil {
				body = "not collected: systemctl cat failed: " + err.Error()
			}
		}
		out = append(out, section{Name: "config", Component: u.component, Source: "systemd", Redaction: "allowlist", body: body})
	}
	return out
}

// notInstalled stands for an optional unit that this host does not have.
const notInstalled = "not installed on this host (only a control host with alarms on has it)"

type unit struct {
	component, name string
	optional        bool
}

// installed reports whether the bundle can ask systemd about u. install.sh
// writes the alert probe's units only on a control host with alarms on.
func (h *host) installed(u unit) bool {
	if !u.optional {
		return true
	}
	_, err := os.Lstat(h.path("/etc/systemd/system/" + u.name))
	return !errors.Is(err, fs.ErrNotExist)
}

// units lists this host's Relais systemd units in the template.
func (h *host) units() []unit {
	out := []unit{{component: "prepare", name: "relais-prepare.service"}}
	for _, c := range h.components {
		out = append(out, unit{component: c, name: "relais-" + c + ".service"})
		if c == "relay" {
			out = append(out, unit{component: "relay-standby", name: "relais-relay-standby.service"})
		}
	}
	return append(out, unit{"alerts-timer", "relais-alerts.timer", true}, unit{"alerts", "relais-alerts.service", true})
}

// pidRecords reads start.sh's name|pid|start|command lines.
func (h *host) pidRecords() [][]string {
	data, err := os.ReadFile(filepath.Join(h.c.State, "pids"))
	if err != nil {
		return nil
	}
	var out [][]string
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if fields := strings.Split(line, "|"); len(fields) >= 3 {
			out = append(out, fields)
		}
	}
	return out
}

func (h *host) processes(ctx context.Context) section {
	var b strings.Builder
	if h.layout == "local" {
		records := h.pidRecords()
		if len(records) == 0 {
			b.WriteString("no running topology recorded in the state directory's pids file\n")
		}
		for _, r := range records {
			name, pid, stamp := r[0], r[1], r[2]
			// Read arguments only from the same process start.sh recorded.
			started, err := h.c.Run(ctx, "ps", "-p", pid, "-o", "lstart=")
			if err != nil {
				fmt.Fprintf(&b, "%s pid=%s: not running\n", name, pid)
				continue
			}
			if strings.TrimSpace(string(started)) != strings.TrimSpace(stamp) {
				fmt.Fprintf(&b, "%s pid=%s: process identity changed; arguments not read\n", name, pid)
				continue
			}
			args, err := h.c.Run(ctx, "ps", "-ww", "-p", pid, "-o", "args=")
			if err != nil {
				fmt.Fprintf(&b, "%s pid=%s: arguments not read: %v\n", name, pid, err)
				continue
			}
			fmt.Fprintf(&b, "%s pid=%s: %s\n", name, pid, h.argv(name, strings.Fields(string(args))))
		}
		return section{Name: "processes", Component: "all", Source: "ps", Redaction: "allowlist", body: b.String()}
	}
	for _, u := range h.units() {
		if !h.installed(u) {
			fmt.Fprintf(&b, "%s: %s\n", u.name, notInstalled)
			continue
		}
		// systemd leaves out a property that the unit's type does not have.
		out, err := h.c.Run(ctx, "systemctl", "show", u.name, "-p", "ActiveState", "-p", "SubState", "-p", "NRestarts",
			"-p", "ExecMainStatus", "-p", "ExecMainStartTimestamp", "-p", "MainPID",
			"-p", "UnitFileState", "-p", "Result", "-p", "LastTriggerUSec", "-p", "NextElapseUSecRealtime")
		if err != nil {
			fmt.Fprintf(&b, "%s: systemctl show failed: %v\n", u.name, err)
			continue
		}
		var pid string
		var fields []string
		for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			if v, ok := strings.CutPrefix(line, "MainPID="); ok {
				pid = v
			}
			fields = append(fields, line)
		}
		fmt.Fprintf(&b, "%s: %s\n", u.name, strings.Join(fields, " "))
		if pid == "" || pid == "0" {
			continue
		}
		data, err := os.ReadFile(h.path(filepath.Join("/proc", pid, "cmdline")))
		if err != nil {
			fmt.Fprintf(&b, "%s argv: not read: %v\n", u.name, err)
			continue
		}
		args := strings.Split(strings.TrimRight(string(data), "\x00"), "\x00")
		fmt.Fprintf(&b, "%s argv: %s\n", u.name, h.argv(u.component, args))
	}
	return section{Name: "processes", Component: "all", Source: "systemd", Redaction: "allowlist", body: b.String()}
}

// argv redacts a command line and remembers control's off-file setting.
func (h *host) argv(component string, args []string) string {
	if component == "control" {
		for i, arg := range args {
			name, value, ok := strings.Cut(strings.TrimLeft(arg, "-"), "=")
			if name == "failure-report-off-file" && strings.HasPrefix(arg, "-") {
				if !ok && i+1 < len(args) {
					value = args[i+1]
				}
				h.offFile = value
			}
		}
	}
	return redactArgv(args)
}

// capLines keeps the newest logLines lines and logBytes bytes.
func capLines(text string) (string, bool) {
	truncated := false
	if len(text) > logBytes {
		text = text[len(text)-logBytes:]
		if i := strings.IndexByte(text, '\n'); i >= 0 {
			text = text[i+1:]
		}
		truncated = true
	}
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	if len(lines) > logLines {
		lines = lines[len(lines)-logLines:]
		truncated = true
	}
	return strings.Join(lines, "\n"), truncated
}

// openRegular opens a regular file and never follows a symbolic link in its
// last path element, so a link cannot pull an unrelated file into the bundle.
func openRegular(path string) (*os.File, os.FileInfo, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = fmt.Errorf("%s is not a regular file", filepath.Base(path))
	}
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	return f, info, nil
}

// logsDir returns the state's logs directory. It refuses a symbolic link,
// so a link cannot pull another directory's files into the bundle.
func (h *host) logsDir() (string, error) {
	dir := filepath.Join(h.c.State, "logs")
	info, err := os.Lstat(dir)
	if err == nil && !info.IsDir() {
		err = fmt.Errorf("%s is not a directory; symbolic links are not followed", dir)
	}
	return dir, err
}

// tailFile reads at most the newest logBytes of a file.
func tailFile(path string) (string, bool, error) {
	f, info, err := openRegular(path)
	if err != nil {
		return "", false, err
	}
	defer func() { _ = f.Close() }()
	offset := max(0, info.Size()-logBytes)
	data := make([]byte, info.Size()-offset)
	n, err := f.ReadAt(data, offset)
	if err != nil && n < len(data) {
		return "", false, err
	}
	data = data[:n]
	if offset > 0 {
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			data = data[i+1:]
		}
	}
	text, truncated := capLines(string(data))
	return text, truncated || offset > 0, nil
}

func (h *host) logs(ctx context.Context) []section {
	var out []section
	if h.layout == "local" {
		// Only regular files directly in the logs directory; links are skipped.
		dir, err := h.logsDir()
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return []section{{Name: "log", Component: "all", Source: "file", Redaction: "scrubbed", body: "not collected: " + err.Error()}}
		}
		entries, _ := os.ReadDir(dir)
		for _, entry := range entries {
			if !entry.Type().IsRegular() || !strings.HasSuffix(entry.Name(), ".log") {
				continue
			}
			component := strings.TrimSuffix(entry.Name(), ".log")
			text, truncated, err := tailFile(filepath.Join(dir, entry.Name()))
			if err != nil {
				text = "not collected: " + err.Error()
			}
			out = append(out, section{Name: "log", Component: component, Source: "file", Redaction: "scrubbed", Truncated: truncated, body: text})
		}
		if len(out) == 0 {
			out = append(out, section{Name: "log", Component: "all", Source: "file", Redaction: "scrubbed", body: "no log files in the state directory"})
		}
		return out
	}
	for _, u := range h.units() {
		if !h.installed(u) {
			out = append(out, section{Name: "log", Component: u.component, Source: "journald", Redaction: "scrubbed", body: notInstalled})
			continue
		}
		data, err := h.c.Run(ctx, "journalctl", "--no-pager", "-o", "short-iso-precise", "-u", u.name,
			"--since", "@"+strconv.FormatInt(h.since.Unix(), 10), "-n", strconv.Itoa(logLines+1))
		text, truncated := capLines(string(data))
		if err != nil {
			text, truncated = "not collected: journalctl failed: "+err.Error(), false
		}
		out = append(out, section{Name: "log", Component: u.component, Source: "journald", Redaction: "scrubbed", Truncated: truncated, body: text})
	}
	return out
}
