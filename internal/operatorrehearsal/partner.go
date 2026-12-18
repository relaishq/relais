package operatorrehearsal

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/pkg/callharness"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/sessionstore"
)

// The partner lane (#665) installs a custom Go worker through the template's
// WorkerArtifactURL, WorkerArtifactSHA256 and WorkerAgent parameters, then
// proves the caller experience from the public signaling address.
//
// Its media bounds are those of TestLocalCustomAgentCall (cmd/relais-load):
// the delayed-loopback agent returns the caller's own Opus no earlier than its
// two-second recording window plus the 300 ms task delay, and at least five
// returned packets must arrive within ten seconds. Waits for control to settle
// are operational limits, not product bounds.
const (
	partnerAnswerDelay     = 2300 * time.Millisecond
	partnerProgressPackets = 5
	partnerProgressWindow  = 10 * time.Second
	partnerSettleWait      = time.Minute
	partnerMediaLimit      = 8 * time.Minute
)

// PartnerSteps are the caller procedures, in the order they run.
var PartnerSteps = []string{"answer", "move", "worker-crash", "drain"}

// Release sources. Only ReleasePublished, the downloaded release archive
// checked against its checksums.txt, qualifies a deployed run.
const (
	ReleasePublished   = "published"
	ReleaseBuiltCommit = "archive built from the tested commit"
)

// StoreLocal is the free lane's store: one local Valkey container standing in
// for the deployed store. A remote driver records its own store source.
const StoreLocal = "local single-node container"

// PartnerEvidence is the lane's single evidence record. It holds digests,
// local worker names and counts; never a secret, token or account detail.
type PartnerEvidence struct {
	SchemaVersion int               `json:"schemaVersion"`
	Commit        string            `json:"commit"`
	Template      PartnerTemplate   `json:"template"`
	Release       PartnerRelease    `json:"release"`
	Agent         PartnerAgent      `json:"agent"`
	Store         PartnerStore      `json:"store"`
	Topology      PartnerTopology   `json:"topology"`
	Steps         []PartnerStep     `json:"steps"`
	Transport     *PartnerTransport `json:"transport,omitempty"`
	Cleanup       bool              `json:"cleanupConfirmed"`
	// Stage is the last phase entered: boot, then caller.
	Stage  string `json:"stage"`
	Passed bool   `json:"passed"`
	Cause  string `json:"cause,omitempty"`
}
type PartnerTemplate struct {
	Path            string `json:"path"`
	SHA256          string `json:"sha256"`
	BootFilesSHA256 string `json:"bootFilesSha256"`
}
type PartnerRelease struct {
	Version string `json:"version"`
	// Source says where the archive came from: ReleasePublished or
	// ReleaseBuiltCommit.
	Source        string            `json:"source"`
	Architecture  string            `json:"architecture"`
	ArchiveSHA256 string            `json:"archiveSha256"`
	Binaries      map[string]string `json:"binaries"`
}
type PartnerAgent struct {
	Name   string `json:"name"`
	URL    string `json:"artifactUrl"`
	SHA256 string `json:"artifactSha256"`
	Build  string `json:"build"`
}
type PartnerStore struct {
	// Source says what served the store, such as StoreLocal.
	Source            string   `json:"source"`
	Engine            string   `json:"engine"`
	EngineVersion     string   `json:"engineVersion"`
	LocalImage        string   `json:"localImage,omitempty"`
	ClusterMode       string   `json:"clusterMode"`
	TransitEncryption string   `json:"transitEncryption"`
	Users             []string `json:"aclUsers"`
}
type PartnerTopology struct {
	Profile string   `json:"profile"`
	Relays  int      `json:"relays"`
	Workers []string `json:"workers,omitempty"`
}

// PartnerStep is one caller procedure. ReturnedPackets counts audio packets
// returned within partnerProgressWindow after the step completed.
type PartnerStep struct {
	Name      string `json:"name"`
	From      string `json:"from,omitempty"`
	To        string `json:"to,omitempty"`
	ControlMS int64  `json:"controlMs,omitempty"`
	// ControlTakeovers counts control's takeover entries for this call
	// when the crash step saw the new owner.
	ControlTakeovers int    `json:"controlTakeovers"`
	FirstReturnMS    int64  `json:"firstReturnMs,omitempty"`
	AnsweringAgent   string `json:"answeringAgent,omitempty"`
	ReturnedPackets  int    `json:"returnedPackets"`
	Passed           bool   `json:"passed"`
	Cause            string `json:"cause,omitempty"`
}

// PartnerTransport is the caller's final report, reduced to the integrity and
// continuity counts the existing custom-agent rules read.
type PartnerTransport struct {
	OfferAnswerExchanges          int  `json:"offerAnswerExchanges"`
	ConnectedThroughout           bool `json:"connectedThroughout"`
	Renegotiations                int  `json:"renegotiations"`
	ICERestarts                   int  `json:"iceRestarts"`
	DecryptionFailures            int  `json:"decryptionFailures"`
	DecryptionFailuresAfterResume int  `json:"decryptionFailuresAfterResume"`
	UnmatchedPayloads             int  `json:"unmatchedPayloads"`
	ReturnedAudioPackets          int  `json:"returnedAudioPackets"`
	PlannedMoves                  int  `json:"plannedMoves"`
	Takeovers                     int  `json:"takeovers"`
	FailedMoves                   int  `json:"failedMoves"`
	// Moves lists each handover the caller counted, so a count that breaks
	// a rule can be traced to its entries.
	Moves []PartnerMove `json:"moves"`
}

// PartnerMove is one handover in the caller's report, as offsets from dialing.
type PartnerMove struct {
	Kind    string `json:"kind"`
	StartMS int64  `json:"startMs"`
	EndMS   int64  `json:"endMs"`
	// Failed and LossCause carry no error text: errors can name private
	// addresses, and this record is public.
	Failed    bool   `json:"failed,omitempty"`
	LossCause string `json:"lossCause,omitempty"`
}

// NewPartnerEvidence records what is installed before anything boots. The
// store fields describe the local lane; a remote driver replaces them.
func NewPartnerEvidence(t *Topology, archive, source, commit, build string) (PartnerEvidence, error) {
	c := t.Config
	if c.WorkerArtifactURL == "" || c.WorkerAgent == "" || c.RelayTwo {
		return PartnerEvidence{}, errors.New("partner-needs-custom-worker")
	}
	if source != ReleasePublished && source != ReleaseBuiltCommit {
		return PartnerEvidence{}, errors.New("unknown-release-source")
	}
	digest, err := fileHash(archive)
	if err != nil {
		return PartnerEvidence{}, err
	}
	if digest != c.ArchiveSHA256 {
		return PartnerEvidence{}, errors.New("archive-digest-mismatch")
	}
	binaries, err := archiveDigests(archive)
	if err != nil {
		return PartnerEvidence{}, err
	}
	boot, err := json.Marshal(t.Common)
	if err != nil {
		return PartnerEvidence{}, err
	}
	e := PartnerEvidence{SchemaVersion: 1, Commit: commit, Steps: []PartnerStep{},
		Template: PartnerTemplate{Path: "deploy/aws/preview.yaml", SHA256: t.TemplateSHA256, BootFilesSHA256: hash(boot)},
		Release:  PartnerRelease{Version: c.Version, Source: source, Architecture: c.Architecture, ArchiveSHA256: c.ArchiveSHA256, Binaries: binaries},
		Agent:    PartnerAgent{Name: c.WorkerAgent, URL: c.WorkerArtifactURL, SHA256: strings.ToLower(c.WorkerArtifactSHA256), Build: build},
		Store:    PartnerStore{Source: StoreLocal, Engine: "valkey", EngineVersion: t.EngineVersion, LocalImage: storeImage, ClusterMode: "enabled", TransitEncryption: "required"},
		Topology: PartnerTopology{Profile: "lean"},
	}
	for _, u := range t.Users {
		e.Store.Users = append(e.Store.Users, u.Name)
	}
	for _, slot := range t.Slots() {
		if strings.HasPrefix(slot, "relay") {
			e.Topology.Relays++
		}
	}
	return e, nil
}

// archiveDigests hashes each regular member of the release archive by name.
func archiveDigests(archive string) (map[string]string, error) {
	f, err := os.Open(archive)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	r := tar.NewReader(gz)
	for {
		h, err := r.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		var b bytes.Buffer
		if _, err = io.Copy(&b, io.LimitReader(r, 1<<30)); err != nil {
			return nil, err
		}
		out[path.Base(h.Name)] = hash(b.Bytes())
	}
	if len(out) == 0 {
		return nil, errors.New("empty-release-archive")
	}
	return out, nil
}

// Evaluate sets the verdict: every procedure ran in order and passed, cleanup
// was confirmed and the call kept the existing custom-agent transport rules.
// Echo audio gap and freshness gates do not apply to a custom agent.
func (e *PartnerEvidence) Evaluate(runErr error) {
	e.Passed, e.Cause = false, ""
	names := make([]string, len(e.Steps))
	for i, s := range e.Steps {
		names[i] = s.Name
		if !s.Passed && e.Cause == "" {
			e.Cause = s.Name + ":" + s.Cause
		}
	}
	t := e.Transport
	switch {
	case e.Cause != "":
	case runErr != nil:
		e.Cause = publicCode(runErr.Error())
	case !slices.Equal(names, PartnerSteps):
		e.Cause = "procedures-incomplete"
	case t == nil:
		e.Cause = "caller-report-missing"
	case t.OfferAnswerExchanges != 1 || !t.ConnectedThroughout || t.Renegotiations != 0 || t.ICERestarts != 0:
		e.Cause = "caller-reconnected"
	case t.DecryptionFailures != 0 || t.DecryptionFailuresAfterResume != 0:
		e.Cause = "decryption-failures"
	case t.UnmatchedPayloads != 0:
		e.Cause = "unmatched-audio"
	case t.PlannedMoves != 2 || t.Takeovers != 1 || t.FailedMoves != 0:
		e.Cause = "moves-unaccounted"
	case !e.Cleanup:
		e.Cause = "cleanup-unconfirmed"
	default:
		e.Passed = true
	}
}

// Save refuses a record that contains any deployment secret.
func (e PartnerEvidence) Save(file string, secrets map[string]string) error {
	raw, err := json.MarshalIndent(e, "", "  ")
	if err != nil {
		return err
	}
	for _, value := range secrets {
		if value != "" && bytes.Contains(raw, []byte(value)) {
			return errors.New("private-partner-evidence")
		}
	}
	return os.WriteFile(file, append(raw, '\n'), 0600)
}

func partnerTransport(r *callharness.Report) *PartnerTransport {
	t := &PartnerTransport{OfferAnswerExchanges: r.OfferAnswerExchanges, ConnectedThroughout: r.ConnectedThroughout(), Renegotiations: r.Renegotiations, ICERestarts: r.ICERestarts, DecryptionFailures: r.DecryptionFailures.Total()}
	for _, track := range r.Tracks {
		t.UnmatchedPayloads += track.UnmatchedPayloads
	}
	if audio := r.Track("audio"); audio != nil {
		t.ReturnedAudioPackets = audio.Packets
	}
	t.Moves = []PartnerMove{}
	for _, m := range r.Moves {
		t.Moves = append(t.Moves, PartnerMove{Kind: m.Kind, StartMS: m.Start.Milliseconds(), EndMS: m.End.Milliseconds(), Failed: m.Error != "" || m.Lost, LossCause: m.LossCause})
		if m.Kind == "takeover" {
			t.Takeovers++
		} else {
			t.PlannedMoves++
		}
		if m.Error != "" || m.Lost {
			t.FailedMoves++
		}
		t.DecryptionFailuresAfterResume += m.DecryptionFailuresAfterResume
	}
	return t
}

// PartnerTarget is a booted partner deployment: the local container topology
// here, or a remote deployment whose driver builds this package at the pinned
// commit. Both run the same steps and the same Evaluate.
type PartnerTarget interface {
	// Agent is the WorkerAgent the template installed.
	Agent() string
	// Control is the private control base URL. Private reaches it and each
	// worker's status port (24701).
	Control() string
	Private() *http.Client
	// Dial places one call through the public signaling front and relay
	// address. status is the private control view the caller reports from.
	Dial(ctx context.Context, status func(context.Context) (controlplane.Status, error)) (PartnerCall, error)
	// KillWorker sends SIGKILL to the worker unit listening at addr, or
	// returns ErrCrashTargetUnknown when no worker host has that address.
	KillWorker(ctx context.Context, addr netip.Addr) error
}

// ErrCrashTargetUnknown is KillWorker's error for an address it cannot map.
var ErrCrashTargetUnknown = errors.New("crash-target-unknown")

// PartnerCall is the caller's side of one call; DialPartnerCall wraps the
// real caller harness.
type PartnerCall interface {
	SessionID() string
	SendMedia(ctx context.Context, d time.Duration) error
	RelaySnapshot() *callharness.Report
	RecordExternalMove(controlplane.MoveResult)
	RecordProcessKill(worker string, at time.Time)
	HangupWhileSending(ctx context.Context, stopSending func()) (*callharness.Report, error)
	// Close closes the caller harness.
	Close() error
}

type harnessCall struct {
	*callharness.Call
	h *callharness.Harness
}

func (c harnessCall) RecordProcessKill(worker string, at time.Time) {
	c.h.RecordProcessKill(worker, at)
}
func (c harnessCall) Close() error { return c.h.Close() }

// DialPartnerCall places one call on an external-topology caller harness.
// It owns h: a failed dial closes it.
func DialPartnerCall(ctx context.Context, h *callharness.Harness) (PartnerCall, error) {
	call, err := h.Dial(ctx, callharness.CallOptions{Worker: -1})
	if err != nil {
		return nil, errors.Join(err, h.Close())
	}
	return harnessCall{call, h}, nil
}

// localPartner is the container topology as a PartnerTarget.
type localPartner struct {
	d       *Deployment
	private *http.Client
}

func (l localPartner) Agent() string         { return l.d.Topology.Config.WorkerAgent }
func (l localPartner) Control() string       { return "http://" + l.d.Topology.Hosts["shared"].IP + ":24710" }
func (l localPartner) Private() *http.Client { return l.private }

func (l localPartner) Dial(ctx context.Context, status func(context.Context) (controlplane.Status, error)) (PartnerCall, error) {
	h, err := l.d.publicCaller(status)
	if err != nil {
		return nil, err
	}
	return DialPartnerCall(ctx, h)
}

func (l localPartner) KillWorker(ctx context.Context, addr netip.Addr) error {
	slot := ""
	for _, w := range []string{"w1", "w2"} {
		if l.d.Topology.Hosts[w].IP == addr.String() {
			slot = w
		}
	}
	// Signal only the main process (#783): the unit runs one process. With
	// the default kill-whom=all, systemd signals the main PID and then scans
	// the cgroup while that process exits; a racing scan can fail the command
	// with EIO ("auxiliary processes") although the kill was already sent.
	args, err := l.d.execArgs(slot, nil, "systemctl", "kill", "--kill-whom=main", "--signal=SIGKILL", "relais-worker.service")
	if err != nil {
		return ErrCrashTargetUnknown
	}
	_, err = l.d.command(ctx, "partner-kill-"+slot, args, nil)
	return err
}

// partnerCall drives one public call through the four procedures.
type partnerCall struct {
	t       PartnerTarget
	agent   string
	control string
	private *http.Client
	call    PartnerCall
	began   time.Time
	killed  time.Time
}

// RehearsePartner runs the caller procedures on the booted local deployment.
func (d *Deployment) RehearsePartner(ctx context.Context) ([]PartnerStep, *PartnerTransport, error) {
	return RunPartner(ctx, localPartner{d, &http.Client{Timeout: 10 * time.Second}})
}

// RunPartner runs the caller procedures against a booted partner target.
// A failed step ends the sequence; the caller still hangs up for its report.
func RunPartner(ctx context.Context, t PartnerTarget) (steps []PartnerStep, transport *PartnerTransport, err error) {
	p := &partnerCall{t: t, agent: t.Agent(), control: t.Control(), private: t.Private()}
	if p.call, err = t.Dial(ctx, p.status); err != nil {
		return nil, nil, err
	}
	defer func() { err = errors.Join(err, p.call.Close()) }()
	media, stop := context.WithTimeout(context.WithoutCancel(ctx), partnerMediaLimit)
	sent := make(chan error, 1)
	p.began = time.Now()
	go func() { sent <- p.call.SendMedia(media, partnerMediaLimit) }()
	var once sync.Once
	stopMedia := func() { once.Do(func() { stop(); <-sent }) }
	defer stopMedia()
	for _, step := range []func(context.Context) PartnerStep{p.answer, p.move, p.crash, p.drain} {
		s := step(ctx)
		steps = append(steps, s)
		if !s.Passed {
			break
		}
	}
	report, err := p.call.HangupWhileSending(ctx, stopMedia)
	if err != nil {
		return steps, nil, err
	}
	return steps, partnerTransport(report), nil
}

func (p *partnerCall) status(ctx context.Context) (controlplane.Status, error) {
	var s controlplane.Status
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.control+"/status", nil)
	if err != nil {
		return s, err
	}
	resp, err := p.private.Do(req)
	if err != nil {
		return s, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return s, errors.New("status-unavailable")
	}
	return s, json.NewDecoder(resp.Body).Decode(&s)
}

// owned waits until control reports an owner accepted by ready.
func (p *partnerCall) owned(ctx context.Context, ready func(controlplane.Status, controlplane.CallStatus) bool) (controlplane.Status, controlplane.CallStatus, error) {
	ctx, cancel := context.WithTimeout(ctx, partnerSettleWait)
	defer cancel()
	var s controlplane.Status
	var c controlplane.CallStatus
	err := pollWorker(ctx, 250*time.Millisecond, func() (bool, error) {
		var e error
		if s, e = p.status(ctx); e != nil {
			return false, nil
		}
		for _, call := range s.Calls {
			if call.ID == p.call.SessionID() && call.Epoch > 0 && call.Owner != "" && call.Address.IsValid() {
				c = call
				return ready(s, c), nil
			}
		}
		return false, nil
	})
	return s, c, err
}

func (p *partnerCall) audioPackets() int {
	if audio := p.call.RelaySnapshot().Track("audio"); audio != nil {
		return audio.Packets
	}
	return 0
}

// progress counts packets returned within the window after a step completes.
func (p *partnerCall) progress(ctx context.Context, s *PartnerStep) {
	base := p.audioPackets()
	end := time.Now().Add(partnerProgressWindow)
	for time.Now().Before(end) && ctx.Err() == nil {
		if s.ReturnedPackets = p.audioPackets() - base; s.ReturnedPackets >= partnerProgressPackets {
			s.Passed = true
			return
		}
		_ = pause(ctx, 50*time.Millisecond)
	}
	s.ReturnedPackets = p.audioPackets() - base
	s.Cause = "returned-audio-stalled"
}

func (p *partnerCall) answer(ctx context.Context) PartnerStep {
	s := PartnerStep{Name: "answer"}
	_, c, err := p.owned(ctx, func(controlplane.Status, controlplane.CallStatus) bool { return true })
	if err != nil {
		s.Cause = "owner-unknown"
		return s
	}
	s.To = c.Owner
	if p.progress(ctx, &s); !s.Passed {
		return s
	}
	s.Passed = false
	report := p.call.RelaySnapshot()
	audio := report.Track("audio")
	s.FirstReturnMS = report.StartedAt.Add(audio.FirstArrival).Sub(p.began).Milliseconds()
	s.AnsweringAgent, err = p.sessionAgent(ctx, c)
	switch {
	case err != nil:
		s.Cause = "agent-status-unavailable"
	case s.AnsweringAgent != p.agent:
		s.Cause = "other-agent-answered"
	case audio.UnmatchedPayloads != 0:
		s.Cause = "unmatched-audio"
	case time.Duration(s.FirstReturnMS)*time.Millisecond < partnerAnswerDelay:
		s.Cause = "answer-not-delayed"
	default:
		s.Passed = true
	}
	return s
}

// sessionAgent reads the agent the owning worker instantiated for this call,
// the same identity check as the template's boot smoke call.
func (p *partnerCall) sessionAgent(ctx context.Context, c controlplane.CallStatus) (string, error) {
	u := "http://" + c.Address.Addr().String() + ":24701/status?agent-session=" + url.QueryEscape(c.ID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	resp, err := p.private.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var status struct {
		Session struct{ ID, Name string } `json:"agent_session"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&status) != nil || status.Session.ID != c.ID {
		return "", errors.New("agent-session-unproven")
	}
	return status.Session.Name, nil
}

// target is the other live worker; with one relay and two workers it is unique.
func target(s controlplane.Status, owner string) string {
	for _, w := range s.Workers {
		if w.Name != owner && !w.Draining && !w.Dead && !w.Recovering && !w.LivenessUnknown {
			return w.Name
		}
	}
	return ""
}

func (p *partnerCall) move(ctx context.Context) PartnerStep {
	s := PartnerStep{Name: "move"}
	status, c, err := p.owned(ctx, func(s controlplane.Status, c controlplane.CallStatus) bool { return target(s, c.Owner) != "" })
	if err != nil {
		s.Cause = "no-move-target"
		return s
	}
	s.From, s.To = c.Owner, target(status, c.Owner)
	var result controlplane.MoveResult
	err = privateapi.DoResult(ctx, p.private, p.control, http.MethodPost, "/calls/"+url.PathEscape(c.ID)+"/move?to="+url.QueryEscape(s.To), nil, &result, controlplane.RemoteErrors)
	if !result.Start.IsZero() {
		p.call.RecordExternalMove(result)
		s.ControlMS = result.End.Sub(result.Start).Milliseconds()
	}
	if err != nil {
		s.Cause = "move-failed"
		return s
	}
	return p.settled(ctx, s)
}

// settled requires control to report the expected owner, then returned audio.
func (p *partnerCall) settled(ctx context.Context, s PartnerStep) PartnerStep {
	if _, _, err := p.owned(ctx, func(_ controlplane.Status, c controlplane.CallStatus) bool { return c.Owner == s.To }); err != nil {
		s.Cause = "owner-unchanged"
		return s
	}
	p.progress(ctx, &s)
	return s
}

func (p *partnerCall) crash(ctx context.Context) PartnerStep {
	s := PartnerStep{Name: "worker-crash"}
	status, c, err := p.owned(ctx, func(controlplane.Status, controlplane.CallStatus) bool { return true })
	if err != nil {
		s.Cause = "owner-unknown"
		return s
	}
	s.From, s.To = c.Owner, target(status, c.Owner)
	if s.To == "" {
		s.Cause = ErrCrashTargetUnknown.Error()
		return s
	}
	at := time.Now()
	if err = p.t.KillWorker(ctx, c.Address.Addr()); err != nil {
		s.Cause = "kill-failed"
		if errors.Is(err, ErrCrashTargetUnknown) {
			s.Cause = err.Error()
		}
		return s
	}
	// Record the kill only once it happened; at still brackets it from before.
	p.killed = at
	p.call.RecordProcessKill(s.From, at)
	status, _, err = p.owned(ctx, func(_ controlplane.Status, now controlplane.CallStatus) bool {
		return now.Owner == s.To && now.TakeoverCount > c.TakeoverCount
	})
	if err != nil {
		s.Cause = "takeover-unproven"
		return s
	}
	for _, t := range status.Takeovers {
		if t.ID == c.ID && t.Kind == "takeover" {
			s.ControlTakeovers++
		}
		if t.ID == c.ID && t.Kind == "takeover" && t.From == s.From && !t.End.IsZero() {
			s.ControlMS = t.End.Sub(at).Milliseconds()
		}
	}
	p.progress(ctx, &s)
	return s
}

// The template restarts a crashed worker; drain needs it back as a target.
func (p *partnerCall) drain(ctx context.Context) PartnerStep {
	s := PartnerStep{Name: "drain"}
	_, c, err := p.owned(ctx, func(st controlplane.Status, c controlplane.CallStatus) bool {
		var owner, other *controlplane.WorkerStatus
		for i, w := range st.Workers {
			if w.Name == c.Owner {
				owner = &st.Workers[i]
			} else {
				other = &st.Workers[i]
			}
		}
		// A returned worker's row looks live before control can place on it:
		// with one relay it waits for relay enrollment (#782). Only the pool
		// sample shows that, so every worker must count as ready there.
		return owner != nil && other != nil && target(st, c.Owner) == other.Name && other.LastHeartbeat.After(p.killed) &&
			(other.Link == nil || other.Link.Connected) && maps.Equal(other.RelayPairEpochs, owner.RelayPairEpochs) &&
			!st.Pool.Stale && st.Pool.Ready == len(st.Workers)
	})
	if err != nil {
		s.Cause = "restarted-worker-unready"
		return s
	}
	s.From = c.Owner
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.control+"/workers/"+url.PathEscape(s.From)+"/drain", nil)
	if err != nil {
		s.Cause = "drain-failed"
		return s
	}
	resp, err := p.private.Do(req)
	if err != nil {
		s.Cause = "drain-failed"
		return s
	}
	defer resp.Body.Close()
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, privateapi.MaxBody+1))
	var reply controlplane.DrainResult
	switch {
	case len(body) > privateapi.MaxBody:
		// A cut reply could still parse; never read moves from it.
		s.Cause = fmt.Sprintf("drain-failed-%d-too-large", resp.StatusCode)
	case json.Unmarshal(body, &reply) != nil || readErr != nil || resp.StatusCode != http.StatusOK || reply.Error != "":
		s.Cause = drainFailure(resp.StatusCode, string(body))
	}
	for _, m := range reply.Moves {
		if m.ID == c.ID && !m.Start.IsZero() {
			p.call.RecordExternalMove(m)
			s.To, s.ControlMS = m.To, m.End.Sub(m.Start).Milliseconds()
		}
	}
	if s.Cause != "" || s.To == "" {
		if s.Cause == "" {
			s.Cause = "drain-did-not-move-call"
		}
		return s
	}
	return p.settled(ctx, s)
}

// drainFailure names control's refusal with a fixed code, never its text.
func drainFailure(status int, reply string) string {
	cause := fmt.Sprintf("drain-failed-%d", status)
	for _, known := range []struct {
		err  error
		code string
	}{
		{controlplane.ErrMoveInProgress, "move-in-progress"},
		{controlplane.ErrNoTarget, "no-target"},
		{sessionstore.ErrLeaseLost, "lease-lost"},
	} {
		if strings.Contains(reply, known.err.Error()) {
			return cause + "-" + known.code
		}
	}
	return cause
}
