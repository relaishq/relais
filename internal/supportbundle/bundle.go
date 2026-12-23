// Package supportbundle writes one redacted text file that an operator can
// read before sending it for support. Secrets and keys are removed.
// Addresses, host and worker names, call IDs and error text are kept.
//
// The bundle runs on one host. On a local topology (start.sh) that host runs
// every process. On the AWS template, run it on each host.
package supportbundle

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/relaishq/relais/internal/httpidle"
)

// Schema is the bundle format version in every section header.
const Schema = 1

// Sections lists every section name in output order. The Support bundle
// section of docs/install.md documents the same names; a test compares them.
var Sections = []string{"summary", "versions", "config", "processes", "status", "failures", "store", "log"}

const (
	logLines = 5000    // newest lines kept per log
	logBytes = 1 << 20 // newest bytes kept per log
	// Kept says what the bundle does not remove; the summary and docs repeat it.
	kept    = "addresses, hostnames, worker names, call IDs and error text"
	removed = "secrets and keys: store passwords, session-store keys, worker credentials, signaling tokens, TURN and API secrets, Authorization header values, URL passwords and private keys"
)

// NotCollected is what the bundle never reads into the file.
var NotCollected = []string{
	"secret files (.relais-local/secrets, /run/relais)",
	"process environments (/proc/*/environ)",
	"node.json secret ARNs and the custom worker URL",
	"store contents (sessions, snapshots, frames)",
	"media, transcripts and caller reports",
}

// Config selects the host layout and output. The zero values of the test
// seams select the real system.
type Config struct {
	Role    string        // control, relay or worker: names the output file
	State   string        // local topology state directory; empty selects the systemd host layout
	Control string        // control base URL; empty derives it from the deployment
	Since   time.Duration // journal and failure-event window
	Output  string        // output path; empty selects relais-support-<role>-<UTC>.txt

	Root    string                                                                        // filesystem root for the systemd layout and off file
	Now     func() time.Time                                                              // clock
	Run     func(ctx context.Context, name string, args ...string) ([]byte, error)        // external commands (ps, systemctl, journalctl, -version)
	Stream  func(ctx context.Context, name string, args ...string) (io.ReadCloser, error) // streamed journal reads; Close returns the exit error
	Environ func() []string                                                               // this process's environment, read only to remove its secret values
	Client  *http.Client                                                                  // control /status and /metrics
}

// Main parses the support-bundle subcommand flags, writes the bundle and
// prints its path. Canceling ctx stops collection and writes nothing.
func Main(ctx context.Context, args []string, role string, stdout io.Writer) error {
	flags := flag.NewFlagSet("relais-"+role+" support-bundle", flag.ContinueOnError)
	c := Config{Role: role}
	flags.StringVar(&c.State, "state", "", "local topology state directory from start.sh (the archive's .relais-local); omit on a systemd host")
	flags.StringVar(&c.Control, "control", "", "control HTTP URL (default: from the state directory or /etc/relais/node.env when control runs on this host)")
	flags.DurationVar(&c.Since, "since", 24*time.Hour, "include journal lines and failure events from this long ago")
	flags.StringVar(&c.Output, "o", "", "output file (default relais-support-<role>-<UTC>.txt in the current directory); never overwritten")
	if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
		return nil // usage is already printed
	} else if err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("support-bundle does not accept positional arguments")
	}
	path, err := Write(ctx, c)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "wrote %s\nRead it before you send it. Secrets and keys are removed; %s are kept.\n", path, kept)
	return err
}

// Write collects the bundle and writes it with mode 0600 to a new file.
func Write(ctx context.Context, c Config) (string, error) {
	if c.Since <= 0 {
		return "", errors.New("-since must be positive")
	}
	if c.Root == "" {
		c.Root = "/"
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.Run == nil {
		c.Run = runCommand
	}
	if c.Stream == nil {
		c.Stream = streamCommand
	}
	if c.Environ == nil {
		c.Environ = os.Environ
	}
	if c.Client == nil {
		// Never send private status through an environment proxy.
		c.Client = &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{Proxy: nil, IdleConnTimeout: httpidle.ClientTimeout}}
	}
	now := c.Now().UTC()
	h, err := load(c, now)
	if err != nil {
		return "", err
	}
	text := h.document(ctx)
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("no bundle written: %w", err)
	}
	path := c.Output
	if path == "" {
		path = fmt.Sprintf("relais-support-%s-%s.txt", c.Role, now.Format("20060102T150405Z"))
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	if _, err := io.WriteString(f, text); err != nil {
		_ = f.Close()
		return "", err
	}
	return path, f.Close()
}

// childEnv is this process's environment without its secret-named entries,
// in the C locale and with no pager. The bundle's commands need no secret,
// and a -version run is another program that might print its environment.
func childEnv() []string {
	var env []string
	for _, entry := range os.Environ() {
		if name, _, _ := strings.Cut(entry, "="); !secretNamePattern.MatchString(name) {
			env = append(env, entry)
		}
	}
	return append(env, "LC_ALL=C", "SYSTEMD_PAGER=")
}

// commandOutput waits for its command when closed and returns its exit error.
type commandOutput struct {
	io.ReadCloser
	cmd *exec.Cmd
}

func (o commandOutput) Close() error {
	_ = o.ReadCloser.Close()
	return o.cmd.Wait()
}

func streamCommand(ctx context.Context, name string, args ...string) (io.ReadCloser, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = childEnv()
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return commandOutput{out, cmd}, nil
}

// commandTimeout bounds every external command and journal scan.
const commandTimeout = 20 * time.Second

func runCommand(ctx context.Context, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = childEnv()
	return cmd.Output()
}

// section is one tagged part of the bundle.
type section struct {
	Name      string `json:"section"`
	Component string `json:"component"`
	Source    string `json:"source"`
	Redaction string `json:"redaction"` // allowlist (structured) or scrubbed (free text); both are scrubbed again
	Truncated bool   `json:"truncated"`
	body      string
}

func (s section) header() string {
	return fmt.Sprintf("=== relais-support-bundle schema=%d section=%s component=%s source=%s redaction=%s truncated=%t",
		Schema, s.Name, s.Component, s.Source, s.Redaction, s.Truncated)
}

type summary struct {
	Bundle       string    `json:"bundle"`
	Schema       int       `json:"schema"`
	Role         string    `json:"role"`
	Layout       string    `json:"layout"`
	CreatedAt    time.Time `json:"created_at"`
	Since        time.Time `json:"since"`
	Components   []string  `json:"components"`
	Removed      string    `json:"removed"`
	Kept         string    `json:"kept"`
	NotCollected []string  `json:"not_collected"`
	SecretValues int       `json:"exact_values_removed"`
	Store        string    `json:"store"`
	Notes        []string  `json:"notes,omitempty"`
	Sections     []section `json:"sections"`
}

func (h *host) document(ctx context.Context) string {
	var sections []section
	sections = append(sections, h.versions(ctx))
	sections = append(sections, h.config(ctx)...)
	sections = append(sections, h.processes(ctx))
	status, observed := h.status(ctx)
	failures, ev := h.failures(ctx)
	sections = append(sections, status, failures, h.store(observed, ev))
	sections = append(sections, h.logs(ctx)...)

	s := summary{Bundle: "relais-support-bundle", Schema: Schema, Role: h.c.Role, Layout: h.layout,
		CreatedAt: h.now, Since: h.since, Components: append([]string{}, h.components...), Removed: removed, Kept: kept,
		NotCollected: NotCollected, SecretValues: len(h.scrub.values), Store: notChecked, Notes: h.notes, Sections: sections}
	for i, note := range s.Notes {
		s.Notes[i] = h.scrub.text(note)
	}
	data := encodeJSON(s, "  ")
	var b strings.Builder
	write := func(s section) {
		b.WriteString(s.header())
		b.WriteString("\n")
		b.WriteString(strings.TrimRight(s.body, "\n"))
		b.WriteString("\n\n")
	}
	write(section{Name: "summary", Component: "all", Source: "generated", Redaction: "none", body: data})
	for _, s := range sections {
		write(s)
	}
	// Every byte passes the scrubber, including allowlisted sections.
	return h.scrub.text(b.String())
}
