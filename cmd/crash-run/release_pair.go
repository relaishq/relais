//go:build !windows

package main

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/relaishq/relais/internal/clusterprocess"
	"github.com/relaishq/relais/internal/httpidle"
	"github.com/relaishq/relais/internal/redisendpoint"
	"github.com/relaishq/relais/internal/releasecompat"
	"github.com/relaishq/relais/pkg/callharness"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/relay"
)

type pairProc struct {
	Name, Role string
	Release    *pairRelease
	Child      *clusterprocess.Child
	Ready      clusterprocess.Ready
	// Injected marks a process launched with pairInjectedStartFailure.
	Injected bool
}

// pairTopology is the lean process shape on loopback: relay plus same-host
// standby, two legacy echo workers, control and signaling on one Redis.
type pairTopology struct {
	manager                                                  *clusterprocess.Manager
	dir, token                                               string
	env                                                      []string
	callCap                                                  int
	settle                                                   time.Duration
	relayMedia, relayLeg, relayHTTP, controlAddr, signalAddr string
	workerHTTP, workerMedia                                  [2]string
	workers                                                  [2]*pairProc
	relay, standby, control, signal                          *pairProc
	launches, relays, checks                                 int
	calls                                                    []*callharness.Call
	relayWindows                                             []pairWindow
	observations                                             []pairObservation
	detail                                                   string
	client                                                   *http.Client
	// fault is the one injected failure of faultRelease, consumed when it fires.
	fault        string
	faultRelease *pairRelease
}

// pairInjectedStartFailure is an argument no Relais binary accepts.
const pairInjectedStartFailure = "-release-pair-injected-start-failure"

// pairFaults are the -pair-fail-start drills. The worker-1, control and
// standby processes exit before readiness: they receive an unknown flag. The
// other two start and work, and the drill rejects them as never ready: a
// worker that already registered, and a standby that already took over.
var pairFaults = []string{"worker-1", "worker-1-registered", "standby", "relay-takeover", "control"}

// consumeFault reports, once, whether fault is injected into release r.
func (t *pairTopology) consumeFault(fault string, r *pairRelease) bool {
	if t.fault != fault || r != t.faultRelease {
		return false
	}
	t.fault = ""
	return true
}

// pairFaultMatches reports whether failed is the injected fault's failure.
func pairFaultMatches(fault string, failed *pairStartFailure) bool {
	switch fault {
	case "worker-1", "worker-1-registered":
		return failed.Participant == "worker-1"
	case "standby":
		return failed.Role == "relay" && !failed.Active
	case "relay-takeover":
		return failed.Role == "relay" && failed.Active
	case "control":
		return failed.Role == "control"
	}
	return false
}

func startFailure(p *pairProc, err error) *pairStartFailure {
	return &pairStartFailure{Participant: p.Name, Role: p.Role, Stop: p.Child.Stop, Injected: p.Injected, Err: err}
}

func pairWorkerName(i int) string { return "worker-" + strconv.Itoa(i) }

func newPairTopology(manager *clusterprocess.Manager, dir string, env []string, token string, callCap int, settle time.Duration) (*pairTopology, error) {
	t := &pairTopology{manager: manager, dir: dir, env: env, token: token, callCap: callCap, settle: settle, client: &http.Client{Timeout: 5 * time.Second}}
	var err error
	// Fixed addresses let every replacement rejoin the same endpoint.
	for _, target := range []*string{&t.relayHTTP, &t.controlAddr, &t.signalAddr, &t.workerHTTP[0], &t.workerHTTP[1]} {
		if *target, err = clusterprocess.FreeTCP(); err != nil {
			return nil, err
		}
	}
	for _, target := range []*string{&t.relayMedia, &t.relayLeg, &t.workerMedia[0], &t.workerMedia[1]} {
		if *target, err = clusterprocess.FreeUDP(); err != nil {
			return nil, err
		}
	}
	return t, nil
}

func (t *pairTopology) launch(name, role string, release *pairRelease, env []string, args ...string) (*pairProc, error) {
	t.launches++
	if t.consumeFault(name, release) {
		args = append(args, pairInjectedStartFailure)
	}
	c, err := t.manager.Start(t.dir, fmt.Sprintf("%02d-%s-%s", t.launches, name, release.Version), env, args...)
	if err != nil {
		return nil, &pairStartFailure{Participant: name, Role: role, Err: fmt.Errorf("%s launch: %w", name, err)}
	}
	return &pairProc{Name: name, Role: role, Release: release, Child: c, Injected: slices.Contains(args, pairInjectedStartFailure)}, nil
}

func (t *pairTopology) ready(ctx context.Context, p *pairProc, timeout time.Duration) error {
	wait, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	r, err := p.Child.Ready(wait)
	if err != nil {
		return fmt.Errorf("%s readiness: %w", p.Name, err)
	}
	p.Ready = r
	return nil
}

// stop sends SIGTERM and waits; it never escalates, so an unclean exit is evidence.
func (t *pairTopology) stop(ctx context.Context, p *pairProc, timeout time.Duration) error {
	if err := p.Child.SignalGroup(syscall.SIGTERM); err != nil {
		return fmt.Errorf("%s stop: %w", p.Name, err)
	}
	select {
	case <-p.Child.Done():
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(timeout):
		return fmt.Errorf("%s did not exit within %s of SIGTERM", p.Name, timeout)
	}
}

func (t *pairTopology) pause(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

func (t *pairTopology) relayArgs(r *pairRelease, standby bool) []string {
	args := []string{r.binary("relais-relay"), "-media", t.relayMedia, "-leg", t.relayLeg, "-http", t.relayHTTP, "-relay-lease", "preview"}
	if standby {
		args = append(args, "-standby")
	}
	return args
}

func (t *pairTopology) workerArgs(r *pairRelease, i int) []string {
	return []string{r.binary("relais-worker"), "-name", strconv.Itoa(i), "-media", t.workerMedia[i], "-http", t.workerHTTP[i], "-relay-leg", t.relayLeg, "-relay-media", t.relayMedia, "-control", "http://" + t.controlAddr, "-agent", "echo"}
}

func (t *pairTopology) controlArgs(r *pairRelease) []string {
	args := []string{r.binary("relais-control"), "-http", t.controlAddr, "-relay", "http://" + t.relayHTTP, "-worker-call-cap", strconv.Itoa(t.callCap)}
	for i, addr := range t.workerHTTP {
		args = append(args, "-worker", strconv.Itoa(i)+"=http://"+addr)
	}
	return args
}

func (t *pairTopology) startRelay(ctx context.Context, r *pairRelease) error {
	t.relays++
	p, err := t.launch("relay-"+strconv.Itoa(t.relays), "relay", r, withoutKey(t.env), t.relayArgs(r, false)...)
	if err != nil {
		return err
	}
	if err := t.ready(ctx, p, 10*time.Second); err != nil {
		return err
	}
	if p.Ready.Media != t.relayMedia || p.Ready.Leg != t.relayLeg {
		return errors.New("relay bound different socket addresses")
	}
	t.relay = p
	return nil
}

func (t *pairTopology) startStandby(ctx context.Context, r *pairRelease) error {
	t.relays++
	args := t.relayArgs(r, true)
	if t.consumeFault("standby", r) {
		args = append(args, pairInjectedStartFailure)
	}
	p, err := t.launch("relay-"+strconv.Itoa(t.relays), "relay", r, withoutKey(t.env), args...)
	if err != nil {
		return err
	}
	wait, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := p.Child.WaitLog(wait, "STANDBY_WAIT"); err != nil {
		return startFailure(p, fmt.Errorf("%s standby wait: %w", p.Name, err))
	}
	t.standby = p
	return nil
}

func (t *pairTopology) startWorker(ctx context.Context, r *pairRelease, i int) (*pairProc, error) {
	p, err := t.launch(pairWorkerName(i), "worker", r, t.env, t.workerArgs(r, i)...)
	if err != nil {
		return nil, err
	}
	if err := t.ready(ctx, p, 10*time.Second); err != nil {
		return nil, startFailure(p, err)
	}
	if p.Ready.HTTP != "http://"+t.workerHTTP[i] {
		return nil, startFailure(p, fmt.Errorf("%s bound %s, not its fixed endpoint", p.Name, p.Ready.HTTP))
	}
	return p, nil
}

func (t *pairTopology) startControl(ctx context.Context, r *pairRelease) (time.Duration, error) {
	started := time.Now()
	p, err := t.launch("control", "control", r, t.env, t.controlArgs(r)...)
	if err != nil {
		return 0, err
	}
	if err := t.ready(ctx, p, 10*time.Second); err != nil {
		return 0, startFailure(p, err)
	}
	// The listener line is not readiness; wait for the lease and rebuild.
	if _, err := t.waitControl(ctx, 20*time.Second, "mutation readiness", func(s controlplane.Status) bool { return s.Ready }); err != nil {
		return 0, startFailure(p, err)
	}
	t.control = p
	return time.Since(started), nil
}

func (t *pairTopology) startSignal(ctx context.Context, r *pairRelease) error {
	cert := filepath.Join(t.dir, fmt.Sprintf("signal-%02d.pem", t.launches+1))
	env := append(withoutKey(t.env), "RELAIS_SIGNAL_TOKEN="+t.token)
	p, err := t.launch("signal", "signal", r, env, r.binary("relais-signal"), "-listen", t.signalAddr, "-control", "http://"+t.controlAddr, "-advertise-ips", "127.0.0.1", "-cert-out", cert)
	if err != nil {
		return err
	}
	wait, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := p.Child.WaitLog(wait, "https="); err != nil {
		return startFailure(p, fmt.Errorf("signal readiness: %w", err))
	}
	if err := t.probeSignal(ctx, cert); err != nil {
		return startFailure(p, err)
	}
	t.signal = p
	return nil
}

// probeSignal proves the authenticated HTTPS frontend reaches this control.
func (t *pairTopology) probeSignal(ctx context.Context, cert string) error {
	pem, err := os.ReadFile(cert)
	if err != nil {
		return err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		return errors.New("signal certificate unreadable")
	}
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{IdleConnTimeout: httpidle.ClientTimeout, TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}}
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+t.signalAddr+"/status", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+t.token)
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("signal status probe: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var body map[string]any
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&body) != nil {
		return fmt.Errorf("signal status probe: %s", resp.Status)
	}
	return nil
}

func (t *pairTopology) boot(ctx context.Context, r *pairRelease) error {
	if err := t.startRelay(ctx, r); err != nil {
		return err
	}
	if err := t.startStandby(ctx, r); err != nil {
		return err
	}
	for i := range t.workers {
		p, err := t.startWorker(ctx, r, i)
		if err != nil {
			return err
		}
		t.workers[i] = p
	}
	if _, err := t.startControl(ctx, r); err != nil {
		return err
	}
	if err := t.startSignal(ctx, r); err != nil {
		return err
	}
	_, err := t.waitControl(ctx, 15*time.Second, "both workers live", func(s controlplane.Status) bool {
		return pairWorkerLive(s, "0", time.Time{}) && pairWorkerLive(s, "1", time.Time{})
	})
	return err
}

func (t *pairTopology) processes() []*pairProc {
	// Standby precedes the active relay: the checker keeps inventory order
	// within a role, so a compatible successor is staged before the switch.
	out := []*pairProc{t.workers[0], t.workers[1]}
	if t.standby != nil {
		out = append(out, t.standby)
	}
	return append(out, t.relay, t.control, t.signal)
}

// unexpectedExits lists current processes, and the store, that have ended.
// It is read only between rollouts, when every listed process should run.
func (t *pairTopology) unexpectedExits(store *clusterprocess.Child) []string {
	var out []string
	for _, p := range t.processes() {
		if p == nil {
			continue
		}
		select {
		case <-p.Child.Done():
			out = append(out, fmt.Sprintf("%s (%s, %v)", p.Name, p.Release.Version, p.Child.Err()))
		default:
		}
	}
	select {
	case <-store.Done():
		out = append(out, fmt.Sprintf("redis (%v)", store.Err()))
	default:
	}
	return out
}

func (t *pairTopology) close() {
	for _, p := range t.processes() {
		if p != nil {
			p.Child.Stop()
		}
	}
}

func (t *pairTopology) get(ctx context.Context, url string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := t.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("%s: %s %s", url, resp.Status, strings.TrimSpace(string(data)))
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func (t *pairTopology) post(ctx context.Context, url string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, nil)
	if err != nil {
		return err
	}
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return &pairHTTPError{Code: resp.StatusCode, Text: fmt.Sprintf("%s: %s %s", url, resp.Status, strings.TrimSpace(string(data)))}
	}
	if out == nil || len(data) == 0 {
		return nil
	}
	return json.Unmarshal(data, out)
}

type pairHTTPError struct {
	Code int
	Text string
}

func (e *pairHTTPError) Error() string { return e.Text }

// replaceSlot clears a dead worker's draining mark. Control answers 409 until
// its recovery of that worker has finished, and a store error leaves recovery
// to a later pass while status already shows it settled, so 409 is retried
// until within has passed.
func (t *pairTopology) replaceSlot(ctx context.Context, name string, within time.Duration) error {
	deadline := time.Now().Add(within)
	for {
		err := t.post(ctx, "http://"+t.controlAddr+"/private/workers/"+name+"/replace", nil)
		var status *pairHTTPError
		if err == nil || !errors.As(err, &status) || status.Code != http.StatusConflict || time.Now().After(deadline) {
			return err
		}
		if err := t.pause(ctx, 100*time.Millisecond); err != nil {
			return err
		}
	}
}

func (t *pairTopology) controlStatus(ctx context.Context) (controlplane.Status, error) {
	var s controlplane.Status
	err := t.get(ctx, "http://"+t.controlAddr+"/status", &s)
	return s, err
}

func (t *pairTopology) relayStatus(ctx context.Context) (relay.RelayStatus, error) {
	return (&controlplane.RemoteRelay{URL: "http://" + t.relayHTTP}).Status(ctx)
}

func (t *pairTopology) waitControl(ctx context.Context, timeout time.Duration, what string, done func(controlplane.Status) bool) (controlplane.Status, error) {
	deadline := time.Now().Add(timeout)
	var last error
	for {
		s, err := t.controlStatus(ctx)
		if err == nil && done(s) {
			return s, nil
		}
		last = err
		if time.Now().After(deadline) {
			return s, fmt.Errorf("control did not report %s within %s (last error %v)", what, timeout, last)
		}
		if err := t.pause(ctx, 50*time.Millisecond); err != nil {
			return s, err
		}
	}
}

func pairWorker(s controlplane.Status, name string) *controlplane.WorkerStatus {
	for i := range s.Workers {
		if s.Workers[i].Name == name {
			return &s.Workers[i]
		}
	}
	return nil
}

func pairWorkerLive(s controlplane.Status, name string, after time.Time) bool {
	w := pairWorker(s, name)
	return w != nil && !w.Dead && !w.Draining && !w.Recovering && !w.LivenessUnknown && w.LastHeartbeat.After(after)
}

func pairCallsOn(s controlplane.Status, name string) int {
	n := 0
	for _, c := range s.Calls {
		if c.Owner == name {
			n++
		}
	}
	return n
}

func (t *pairTopology) observe(ctx context.Context, label string) {
	s, err := t.controlStatus(ctx)
	o := pairObservation{Label: label}
	if err != nil {
		o.Err = err.Error()
	} else {
		o.LostCount, o.CrashTakeovers, o.Calls = s.LostCount, len(crashTakeovers(s.Takeovers)), len(s.Calls)
	}
	t.observations = append(t.observations, o)
	fmt.Printf("RELEASE_PAIR_OWNERSHIP at=%q calls=%d lost=%d crash_takeovers=%d error=%q\n", label, o.Calls, o.LostCount, o.CrashTakeovers, o.Err)
}

func (t *pairTopology) Inventory(ctx context.Context) (pairPool, error) {
	pool := pairPool{Schema: 1, Complete: true, TargetWorkerProfile: "legacy"}
	for _, p := range t.processes() {
		if p == nil {
			return pool, errors.New("inventory incomplete: a role has no process")
		}
		select {
		case <-p.Child.Done():
			return pool, fmt.Errorf("inventory incomplete: %s exited: %v", p.Name, p.Child.Err())
		default:
		}
		version, commit, err := readBinaryIdentity(ctx, p.Release.binary("relais-"+p.Role))
		if err != nil {
			return pool, err
		}
		pool.Participants = append(pool.Participants, newPairParticipant(p.Name, p.Role, version, commit, p.Release))
	}
	return pool, nil
}

func (t *pairTopology) Preflight(ctx context.Context, target *pairRelease, pool pairPool, operation string) (releasecompat.Verdict, error) {
	t.checks++
	base := filepath.Join(t.dir, fmt.Sprintf("preflight-%02d-%s-%s", t.checks, operation, target.Version))
	if err := writePairPool(base+"-pool.json", pool); err != nil {
		return releasecompat.Verdict{}, err
	}
	verdict, raw, err := runPairPreflight(ctx, target.binary("relais-compat"), target.binary("compatibility.json"), base+"-pool.json", operation)
	return verdict, errors.Join(err, os.WriteFile(base+"-verdict.json", raw, 0600))
}

// CapacityShortfall applies the lean rollout rule before any mutation:
// replacing one worker needs the other live and able to hold every call alone.
func (t *pairTopology) CapacityShortfall(ctx context.Context) (string, error) {
	s, err := t.controlStatus(ctx)
	if err != nil {
		return "", err
	}
	calls := 0
	for i := range t.workers {
		name := strconv.Itoa(i)
		if !pairWorkerLive(s, name, time.Time{}) {
			return "worker " + name + " is not live, so no survivor can absorb a drained worker's calls", nil
		}
		calls += pairCallsOn(s, name)
	}
	if calls > t.callCap {
		return fmt.Sprintf("%d live calls exceed the %d-call cap of the one worker left during a replacement", calls, t.callCap), nil
	}
	return "", nil
}

// Restore stops the failed process and restarts its slot on previous, then
// observes media for the settle time like every replacement step. The slot is
// empty: a worker was drained and marked for replacement, control, signaling
// or the standby had exited, or the active relay had stopped.
func (t *pairTopology) Restore(ctx context.Context, failed *pairStartFailure, previous *pairRelease) error {
	// A relay restore's media pause includes the failed process's exit.
	opened := time.Now()
	if failed.Stop != nil {
		failed.Stop()
	}
	var err error
	switch {
	case failed.Role == "worker":
		err = t.restoreWorker(ctx, failed.Participant, previous)
	case failed.Role == "relay" && failed.Active:
		err = t.restoreActiveRelay(ctx, previous, opened)
	case failed.Role == "relay":
		t.standby = nil
		err = t.startStandby(ctx, previous)
	case failed.Role == "control":
		_, err = t.startControl(ctx, previous)
		t.observe(ctx, "after automatic return of control to "+previous.Version)
	case failed.Role == "signal":
		err = t.startSignal(ctx, previous)
	default:
		err = fmt.Errorf("no automatic return for %s %s", failed.Role, failed.Participant)
	}
	if err != nil {
		return err
	}
	return t.pause(ctx, t.settle)
}

func (t *pairTopology) restoreWorker(ctx context.Context, participant string, previous *pairRelease) error {
	for i := range t.workers {
		if participant == pairWorkerName(i) {
			_, err := t.rejoinWorker(ctx, i, previous)
			return err
		}
	}
	return fmt.Errorf("unknown worker %s", participant)
}

// restoreActiveRelay starts previous as the active relay on the same
// addresses after the successor failed, and waits until both workers have
// registered again. The media pause is judged like a handover and opens
// before the failed successor was stopped, since its exit can be slow. Standby
// replenishment follows from the rollback's own preflight.
func (t *pairTopology) restoreActiveRelay(ctx context.Context, previous *pairRelease, opened time.Time) error {
	t.standby = nil
	// The relay addresses are free only once the last active process exited.
	select {
	case <-t.relay.Child.Done():
	case <-time.After(10 * time.Second):
		return fmt.Errorf("%s still holds the relay addresses", t.relay.Name)
	}
	if err := t.startRelay(ctx, previous); err != nil {
		return err
	}
	if err := t.waitRelayWorkers(ctx); err != nil {
		return err
	}
	t.relayWindows = append(t.relayWindows, pairWindow{Kind: "relay", Participant: t.relay.Name, Start: opened, End: time.Now()})
	return nil
}

func (t *pairTopology) waitRelayWorkers(ctx context.Context) error {
	for deadline := time.Now().Add(10 * time.Second); ; {
		after, err := t.relayStatus(ctx)
		if err == nil && after.Stats.Workers == 2 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("workers did not re-register with the relay (last error %v)", err)
		}
		if err := t.pause(ctx, 20*time.Millisecond); err != nil {
			return err
		}
	}
}

// rejoinWorker waits until control reports slot i dead and settled, clears
// its draining mark and starts r on the same endpoint. A process that does
// not start, or starts and does not rejoin, is a start failure.
func (t *pairTopology) rejoinWorker(ctx context.Context, i int, r *pairRelease) (dead time.Duration, err error) {
	name := strconv.Itoa(i)
	started := time.Now()
	if _, err := t.waitControl(ctx, 20*time.Second, "worker "+name+" dead and settled", func(s controlplane.Status) bool {
		w := pairWorker(s, name)
		return w != nil && w.Dead && !w.Recovering && w.Calls == 0 && pairCallsOn(s, name) == 0
	}); err != nil {
		return 0, err
	}
	dead = time.Since(started)
	if err := t.replaceSlot(ctx, name, 20*time.Second); err != nil {
		return dead, err
	}
	launched := time.Now()
	next, err := t.startWorker(ctx, r, i)
	if err != nil {
		return dead, err
	}
	_, err = t.waitControl(ctx, 20*time.Second, "worker "+name+" rejoined", func(s controlplane.Status) bool { return pairWorkerLive(s, name, launched) })
	injected := err == nil && t.consumeFault(pairWorkerName(i)+"-registered", r)
	if injected {
		err = errors.New("injected: readiness rejected after the worker registered")
	}
	if err != nil {
		f := startFailure(next, err)
		f.Injected = f.Injected || injected
		return dead, f
	}
	t.workers[i] = next
	return dead, nil
}

func (t *pairTopology) StandbyMissing() bool { return t.standby == nil }

func (t *pairTopology) ReplenishStandby(ctx context.Context, target *pairRelease) error {
	started := time.Now()
	err := t.startStandby(ctx, target)
	t.detail = fmt.Sprintf("standby_wait_ms=%.1f", pairMillis(time.Since(started)))
	return err
}

func (t *pairTopology) Apply(ctx context.Context, step releasecompat.Step, target *pairRelease) error {
	t.detail = ""
	var err error
	switch {
	case step.Role == "worker":
		i := -1
		for n := range t.workers {
			if step.Participant == pairWorkerName(n) {
				i = n
			}
		}
		if i < 0 {
			return fmt.Errorf("unknown worker %s", step.Participant)
		}
		err = t.replaceWorker(ctx, i, target)
	case step.Role == "relay" && t.standby != nil && step.Participant == t.standby.Name:
		err = t.replaceStandby(ctx, target)
	case step.Role == "relay" && step.Participant == t.relay.Name:
		err = t.handoverRelay(ctx, target)
	case step.Role == "control":
		err = t.replaceControl(ctx, target)
	case step.Role == "signal":
		err = t.replaceSignal(ctx, target)
	default:
		return fmt.Errorf("no procedure for %s %s", step.Role, step.Participant)
	}
	if err != nil {
		return err
	}
	return t.pause(ctx, t.settle)
}

// replaceWorker drains a running worker, proves it empty, stops it, waits for
// settled death, clears the sticky mark and rejoins the same endpoint.
func (t *pairTopology) replaceWorker(ctx context.Context, i int, target *pairRelease) error {
	name := strconv.Itoa(i)
	status, err := t.controlStatus(ctx)
	if err != nil {
		return err
	}
	own := pairCallsOn(status, name)
	started := time.Now()
	var drained controlplane.DrainResult
	err = t.post(ctx, "http://"+t.controlAddr+"/workers/"+name+"/drain", &drained)
	for _, res := range drained.Moves {
		for _, c := range t.calls {
			if c.SessionID() == res.ID {
				c.RecordExternalMove(res)
			}
		}
		if res.Error != "" || res.Lost {
			err = errors.Join(err, fmt.Errorf("drain move %s lost=%t: %s", res.ID, res.Lost, res.Error))
		}
	}
	if err != nil || drained.Error != "" {
		return errors.Join(err, errors.New(drained.Error))
	}
	if len(drained.Moves) != own {
		return fmt.Errorf("drain reported %d moves for %d calls", len(drained.Moves), own)
	}
	drainedAt := time.Now()
	var local mediaworker.WorkerStatus
	if err := t.get(ctx, t.workers[i].Ready.HTTP+"/status", &local); err != nil {
		return err
	}
	if local.Sessions != 0 || !local.InventoryKnown || local.Truncated || len(local.Inventory) != 0 {
		return fmt.Errorf("drained worker not empty: sessions=%d inventory=%d known=%t", local.Sessions, len(local.Inventory), local.InventoryKnown)
	}
	status, err = t.controlStatus(ctx)
	if err != nil {
		return err
	}
	if pairCallsOn(status, name) != 0 || status.Pool.Reservations != 0 {
		return fmt.Errorf("control still owns %d calls on %s with %d reservations", pairCallsOn(status, name), name, status.Pool.Reservations)
	}
	if err := t.stop(ctx, t.workers[i], 15*time.Second); err != nil {
		return err
	}
	if err := t.workers[i].Child.Err(); err != nil {
		return fmt.Errorf("drained worker exit: %w", err)
	}
	stoppedAt := time.Now()
	dead, err := t.rejoinWorker(ctx, i, target)
	if err != nil {
		return err
	}
	t.detail = fmt.Sprintf("moved=%d drain_ms=%.1f stop_ms=%.1f dead_ms=%.1f rejoin_ms=%.1f", own, pairMillis(drainedAt.Sub(started)), pairMillis(stoppedAt.Sub(drainedAt)), pairMillis(dead), pairMillis(time.Since(stoppedAt)-dead))
	return nil
}

// replaceStandby swaps a waiting standby, which holds no sockets or calls.
func (t *pairTopology) replaceStandby(ctx context.Context, target *pairRelease) error {
	started := time.Now()
	if err := t.stop(ctx, t.standby, 10*time.Second); err != nil {
		return err
	}
	t.standby = nil
	if err := t.startStandby(ctx, target); err != nil {
		return err
	}
	t.detail = fmt.Sprintf("standby_swap_ms=%.1f", pairMillis(time.Since(started)))
	return nil
}

// handoverRelay stops the active relay so the staged standby fences it and
// takes over the same addresses; replenishment follows a fresh preflight.
func (t *pairTopology) handoverRelay(ctx context.Context, target *pairRelease) error {
	old, successor := t.relay, t.standby
	if successor == nil || successor.Release != target {
		return errors.New("no standby of the target release is staged")
	}
	before, err := t.relayStatus(ctx)
	if err != nil {
		return err
	}
	stopped := time.Now()
	if err := old.Child.SignalGroup(syscall.SIGTERM); err != nil {
		return err
	}
	// From here the old relay is going: a successor failure is a start
	// failure of the active relay, restored on the previous release.
	active := func(err error) *pairStartFailure {
		f := startFailure(successor, err)
		f.Active = true
		return f
	}
	if err := t.ready(ctx, successor, 10*time.Second); err != nil {
		return active(err)
	}
	readyAfter := time.Since(stopped)
	if successor.Ready.Media != t.relayMedia || successor.Ready.Leg != t.relayLeg || successor.Ready.HTTP != "http://"+t.relayHTTP {
		return active(errors.New("standby changed relay addresses"))
	}
	select {
	case <-old.Child.Done():
	case <-time.After(5 * time.Second):
		return errors.New("old relay still running after the standby took over")
	}
	if err := t.waitRelayWorkers(ctx); err != nil {
		return active(err)
	}
	registered := time.Now()
	after, err := t.relayStatus(ctx)
	if err != nil {
		return active(err)
	}
	if after.Instance == before.Instance || after.Continuity == nil || before.Continuity == nil || after.Continuity.Epoch <= before.Continuity.Epoch || after.Stats.SelfFences != 0 {
		return active(errors.New("successor relay did not take a newer fenced tenure"))
	}
	t.relayWindows = append(t.relayWindows, pairWindow{Kind: "relay", Participant: old.Name, Start: stopped, End: registered})
	t.relay, t.standby = successor, nil
	if t.consumeFault("relay-takeover", target) {
		f := active(errors.New("injected: takeover rejected after the successor served"))
		f.Injected = true
		return f
	}
	t.detail = fmt.Sprintf("ready_ms=%.1f registered_ms=%.1f routes_restored=%d epoch=%d old_exit=%v", pairMillis(readyAfter), pairMillis(registered.Sub(stopped)), after.Stats.RoutesRestored, after.Continuity.Epoch, old.Child.Err())
	return nil
}

// replaceControl starts the successor only after the predecessor has exited.
func (t *pairTopology) replaceControl(ctx context.Context, target *pairRelease) error {
	t.observe(ctx, "before control "+t.control.Name+" "+t.control.Release.Version)
	started := time.Now()
	if err := t.stop(ctx, t.control, 20*time.Second); err != nil {
		return err
	}
	if err := t.control.Child.Err(); err != nil {
		return fmt.Errorf("control exit: %w", err)
	}
	exited := time.Since(started)
	readyAfter, err := t.startControl(ctx, target)
	if err != nil {
		return err
	}
	t.observe(ctx, "after control "+target.Version)
	t.detail = fmt.Sprintf("exit_ms=%.1f ready_ms=%.1f", pairMillis(exited), pairMillis(readyAfter))
	return nil
}

func (t *pairTopology) replaceSignal(ctx context.Context, target *pairRelease) error {
	started := time.Now()
	if err := t.stop(ctx, t.signal, 10*time.Second); err != nil {
		return err
	}
	if err := t.signal.Child.Err(); err != nil {
		return fmt.Errorf("signal exit: %w", err)
	}
	if err := t.startSignal(ctx, target); err != nil {
		return err
	}
	t.detail = fmt.Sprintf("swap_ms=%.1f", pairMillis(time.Since(started)))
	return nil
}

func writePairVerdict(dir string, v any) error {
	encoded, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "release-pair-verdict.json"), encoded, 0600)
}

type pairProcessIdentity struct {
	Name, Version string
	PID           int
}

func (t *pairTopology) identities() []pairProcessIdentity {
	var out []pairProcessIdentity
	for _, p := range t.processes() {
		out = append(out, pairProcessIdentity{Name: p.Name, Version: p.Release.Version, PID: p.Child.PID()})
	}
	return out
}

func runReleasePair(ctx context.Context, manager *clusterprocess.Manager, dir string, o releasePairOptions) (runErr error) {
	if o.Calls < 1 || o.Settle < 0 || o.Warmup < time.Second {
		return errors.New("release-pair needs at least one call, a non-negative settle and a warmup of at least 1s")
	}
	if o.WorkerCallCap == 0 {
		o.WorkerCallCap = o.Calls
	}
	if o.WorkerCallCap < 0 || (o.Calls+1)/2 > o.WorkerCallCap {
		return fmt.Errorf("release-pair places %d calls on two workers; a worker call cap of %d cannot admit them", o.Calls, o.WorkerCallCap)
	}
	// worker-0 is the first B process: its failure leaves nothing to roll back.
	if o.FailStart != "" && (!slices.Contains(pairFaults, o.FailStart) || o.ExpectRefusal != "") {
		return fmt.Errorf("release-pair -pair-fail-start accepts %s and does not combine with -pair-expect-refusal", strings.Join(pairFaults, ", "))
	}
	a, err := openPairRelease(ctx, "A", o.A, o.ASHA256, dir)
	if err != nil {
		return err
	}
	b, err := openPairRelease(ctx, "B", o.B, o.BSHA256, dir)
	if err != nil {
		return err
	}
	if c, err := releasecompat.Compare(b.Version, a.Version); err != nil || c <= 0 {
		return fmt.Errorf("release B %s must be newer than A %s (%v)", b.Version, a.Version, err)
	}
	for _, r := range []*pairRelease{a, b} {
		fmt.Printf("RELEASE_PAIR_ARCHIVE side=%s version=%s commit=%s sha256=%s archive=%s\n", r.Label, r.Version, r.Commit, r.SHA256, r.Archive)
	}
	addr, err := clusterprocess.FreeTCP()
	if err != nil {
		return err
	}
	_, port, _ := net.SplitHostPort(addr)
	args, removeConfig, err := redisCommand(nil, o.RedisBinary, port, dir, "")
	if err != nil {
		return err
	}
	defer removeConfig()
	store, err := manager.Start(dir, "redis", os.Environ(), args...)
	if err != nil {
		return fmt.Errorf("store launch: %w", err)
	}
	defer store.Stop()
	startup, stop := context.WithTimeout(ctx, 5*time.Second)
	err = clusterprocess.WaitTCP(startup, addr, store)
	stop()
	if err != nil {
		return fmt.Errorf("store readiness: %w", err)
	}
	if err := redisendpoint.ValidateDev(addr); err != nil {
		return err
	}
	var key, token [32]byte
	if _, err := rand.Read(key[:]); err != nil {
		return err
	}
	if _, err := rand.Read(token[:]); err != nil {
		return err
	}
	env := processEnv(hex.EncodeToString(key[:]), addr, "relais:pair:"+filepath.Base(dir)+":")
	t, err := newPairTopology(manager, dir, env, hex.EncodeToString(token[:]), o.WorkerCallCap, o.Settle)
	if err != nil {
		return err
	}
	t.fault, t.faultRelease = o.FailStart, b
	defer t.close()
	booted := time.Now()
	if err := t.boot(ctx, a); err != nil {
		return fmt.Errorf("boot on %s: %w", a, err)
	}
	fmt.Printf("RELEASE_PAIR_BOOT release=%s boot_ms=%.1f relay=%s control=%s signal=%s\n", a, pairMillis(time.Since(booted)), t.relayMedia, t.controlAddr, t.signalAddr)
	relayAddr, err := netip.ParseAddrPort(t.relayMedia)
	if err != nil {
		return err
	}
	h, err := callharness.Start(callharness.Options{External: &callharness.ExternalTopology{SignalingURL: "http://" + t.controlAddr + "/calls", RelayAddr: relayAddr}})
	if err != nil {
		return err
	}
	defer func() { _ = h.Close() }()
	for i := range o.Calls {
		call, err := h.Dial(ctx, callharness.CallOptions{Video: true, Worker: i % len(t.workers), Recording: callharness.RecordingOptions{DecodeEvery: 30}})
		if err != nil {
			return fmt.Errorf("dial call %d: %w", i+1, err)
		}
		t.calls = append(t.calls, call)
	}
	// Admissions stay frozen from here on: the driver is the only caller and
	// creates no call during the rollout.
	media, stopMedia := context.WithCancel(ctx)
	defer stopMedia()
	sent := make(chan error, len(t.calls))
	for _, call := range t.calls {
		go func() { sent <- call.SendMedia(media, 30*time.Minute) }()
	}
	joined := false
	defer func() {
		stopMedia()
		if !joined {
			for range t.calls {
				<-sent
			}
		}
	}()
	if err := t.pause(ctx, o.Warmup); err != nil {
		return err
	}
	t.observe(ctx, "boot "+a.Version)
	record := func(c pairCheck) {
		fmt.Printf("RELEASE_PAIR_STEP operation=%s check=%d action=%s role=%s participant=%s preflight_ms=%.1f step_ms=%.1f %s\n", c.Operation, c.Check, c.Action, c.Role, c.Participant, pairMillis(c.Preflight), pairMillis(c.Duration), t.detail)
		t.detail = ""
	}
	if o.ExpectRefusal != "" {
		before := t.identities()
		err := pairRollout(ctx, t, b, "upgrade", record)
		var refusal *pairRefusal
		errors.As(err, &refusal)
		after := t.identities()
		failure := func() error {
			if refusal == nil || refusal.Check != 1 || refusal.Refusal.Code != o.ExpectRefusal {
				return fmt.Errorf("expected %s at the first check, got %v", o.ExpectRefusal, err)
			}
			if fmt.Sprint(before) != fmt.Sprint(after) {
				return fmt.Errorf("processes changed after refusal: %v -> %v", before, after)
			}
			if exits := t.unexpectedExits(store); len(exits) > 0 {
				return fmt.Errorf("processes exited: %v", exits)
			}
			if _, err := t.Inventory(ctx); err != nil {
				return err
			}
			t.observe(ctx, "after refusal")
			if last := t.observations[len(t.observations)-1]; last.Err != "" || last.Calls != o.Calls || last.LostCount != 0 {
				return fmt.Errorf("ownership after refusal %+v", last)
			}
			return nil
		}()
		// The saved preflight can allow a pair that the capacity check refuses;
		// this verdict records the refusal that actually stopped the rollout.
		v := struct {
			A, B                            *pairRelease
			Outcome                         string
			Expected                        string
			Refusal                         *pairRefusal `json:",omitempty"`
			Failure                         string       `json:",omitempty"`
			ProcessesBefore, ProcessesAfter []pairProcessIdentity
			Ownership                       []pairObservation
		}{A: a, B: b, Outcome: "refused-before-change", Expected: o.ExpectRefusal, Refusal: refusal, ProcessesBefore: before, ProcessesAfter: after, Ownership: t.observations}
		if failure != nil {
			v.Outcome, v.Failure = "fail", failure.Error()
		}
		if err := writePairVerdict(dir, v); err != nil {
			return err
		}
		if failure != nil {
			return fmt.Errorf("NEGATIVE CONTROL FAILED: %w", failure)
		}
		fmt.Printf("NEGATIVE_CONTROL PASS code=%s reason=%q processes_replaced=0 processes=%v\n", refusal.Refusal.Code, refusal.Refusal.Reason, after)
		return nil
	}
	upgradeStart := time.Now()
	failed, rollbackStart, err := pairRoundTrip(ctx, t, a, b, record)
	if err != nil {
		return err
	}
	returnPhase := "rollback"
	if failed != nil {
		returnPhase = "automatic-rollback"
	}
	if o.FailStart != "" && (failed == nil || !failed.Injected || !pairFaultMatches(o.FailStart, failed)) {
		return fmt.Errorf("START FAILURE DRILL FAILED: expected the injected %s failure, got %v", o.FailStart, failed)
	}
	fmt.Printf("RELEASE_PAIR_PHASE operation=upgrade target=%s ms=%.1f\n", b, pairMillis(rollbackStart.Sub(upgradeStart)))
	fmt.Printf("RELEASE_PAIR_PHASE operation=%s target=%s ms=%.1f\n", returnPhase, a, pairMillis(time.Since(rollbackStart)))
	// The last worker rejoin settle is the consent and stability observation.
	if err := t.pause(ctx, max(o.Settle, callharness.FreshnessPolicy{}.EvaluationWindow())); err != nil {
		return err
	}
	t.observe(ctx, "final "+a.Version)
	until := time.Now()
	exits := t.unexpectedExits(store)
	phases := []pairWindow{{Kind: "upgrade", Start: upgradeStart, End: rollbackStart}, {Kind: returnPhase, Start: rollbackStart, End: until}}
	stopMedia()
	var mediaErr error
	for range t.calls {
		if err := <-sent; err != nil && !errors.Is(err, context.Canceled) {
			mediaErr = errors.Join(mediaErr, err)
		}
	}
	joined = true
	if mediaErr != nil {
		return fmt.Errorf("caller media ended early: %w", mediaErr)
	}
	var reports []*callharness.Report
	for i, call := range t.calls {
		report, err := call.Hangup(ctx)
		if err != nil {
			return fmt.Errorf("hang up call %d: %w", i+1, err)
		}
		reports = append(reports, report)
	}
	if encoded, err := json.Marshal(reports); err != nil {
		return err
	} else if err := os.WriteFile(filepath.Join(dir, "caller-reports.json"), encoded, 0600); err != nil {
		return err
	}
	evidence := pairEvidence{Reports: reports, ExpectedCalls: o.Calls, RelayMedia: t.relayMedia, RelayWindows: t.relayWindows, ExpectRelayHandover: true, Phases: phases, ObservedUntil: until, Observations: t.observations, UnexpectedExits: exits}
	if failed != nil {
		evidence.StartFailure, evidence.StartFailureInjected = failed.Error(), failed.Injected
		// Only an injected fault waives the handover, and only one that stops
		// the upgrade before the active relay changes.
		evidence.ExpectRelayHandover = !evidence.StartFailureInjected || o.FailStart == "control" || o.FailStart == "relay-takeover"
	}
	verdict := judgeReleasePair(evidence)
	fmt.Println(verdict.Summary())
	if err := writePairVerdict(dir, struct {
		A, B           *pairRelease
		RequestedFault string `json:",omitempty"`
		StartFailure   string `json:",omitempty"`
		Injected       bool   `json:",omitempty"`
		Verdict        pairJudgement
		RelayWindows   []pairWindow
		Ownership      []pairObservation
	}{a, b, o.FailStart, evidence.StartFailure, evidence.StartFailureInjected, verdict, t.relayWindows, t.observations}); err != nil {
		return err
	}
	if verdict.Outcome != "pass" {
		return fmt.Errorf("release pair %s -> %s -> %s: %s", a.Version, b.Version, a.Version, verdict.Outcome)
	}
	if failed != nil {
		fmt.Printf("RELEASE_PAIR_AUTOMATIC_ROLLBACK PASS %s -> %s (%s did not start) -> %s calls=%d\n", a.Version, b.Version, failed.Participant, a.Version, o.Calls)
		return nil
	}
	fmt.Printf("RELEASE_PAIR PASS %s -> %s -> %s calls=%d\n", a.Version, b.Version, a.Version, o.Calls)
	return nil
}
