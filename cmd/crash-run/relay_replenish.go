//go:build !windows

package main

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/relaishq/relais/internal/clusterprocess"
	"github.com/relaishq/relais/internal/relaylease"
	"github.com/relaishq/relais/pkg/callharness"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/relay"
)

// errSecondFaultUnsurvived documents Restart=no: after one takeover nothing
// waits, so a second relay fault leaves the public address unserved.
var errSecondFaultUnsurvived = errors.New("second relay fault: no standby took over")

// relayUnitPolicy is the restart policy shared by both relay units.
type relayUnitPolicy struct {
	Restart bool
	Delay   time.Duration
}

// readRelayUnitPolicy reads Restart= and RestartSec= from the deployed relay
// units, so reverting the units also reverts the drill's supervision.
func readRelayUnitPolicy(dir string) (relayUnitPolicy, error) {
	var policies []relayUnitPolicy
	for _, name := range []string{"relais-relay.service", "relais-relay-standby.service"} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return relayUnitPolicy{}, err
		}
		var restart, delay string
		section := ""
		for _, line := range strings.Split(string(data), "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "[") {
				section = line
				continue
			}
			if key, value, ok := strings.Cut(line, "="); ok && section == "[Service]" {
				switch key {
				case "Restart":
					restart = value
				case "RestartSec":
					delay = value
				}
			}
		}
		var policy relayUnitPolicy
		switch restart {
		case "", "no":
		case "on-failure":
			policy.Restart = true
			// systemd reads a bare number as seconds; its default is 100 ms.
			policy.Delay = 100 * time.Millisecond
			if delay != "" {
				if _, err := strconv.ParseFloat(delay, 64); err == nil {
					delay += "s"
				}
				if policy.Delay, err = time.ParseDuration(delay); err != nil {
					return relayUnitPolicy{}, fmt.Errorf("%s RestartSec: %w", name, err)
				}
			}
		default:
			return relayUnitPolicy{}, fmt.Errorf("%s: unsupported Restart=%s", name, restart)
		}
		policies = append(policies, policy)
	}
	if policies[0] != policies[1] {
		return relayUnitPolicy{}, errors.New("relay and standby units use different restart policies")
	}
	return policies[0], nil
}

func relayReplenishDrill(ctx context.Context, manager *clusterprocess.Manager, bin, dir, key, addr, units string, runs int, after time.Duration, verbose bool) error {
	policy, err := readRelayUnitPolicy(units)
	if err != nil {
		return err
	}
	fmt.Printf("RELAY_UNIT_POLICY restart=%t delay=%s units=%s\n", policy.Restart, policy.Delay, units)
	var results []result
	for i := 1; i <= runs; i++ {
		fmt.Printf("TRIAL %d MODE two-fault\n", i)
		trialDir := filepath.Join(dir, fmt.Sprintf("two-fault-%02d", i))
		if err := os.Mkdir(trialDir, 0700); err != nil {
			return err
		}
		env := processEnv(key, addr, fmt.Sprintf("relais:replenish:%s:%d:", filepath.Base(dir), i))
		trialCtx, stop := context.WithTimeout(ctx, after+60*time.Second)
		warmup := 2250*time.Millisecond + time.Duration(i%10)*7*time.Millisecond
		r, err := relayReplenishTrial(trialCtx, manager, bin, trialDir, env, after, warmup, policy, verbose)
		stop()
		if err != nil {
			return trialFailure(i, "two-fault", trialDir, err)
		}
		results = append(results, r)
		printRelayStandbyTable("two-fault", results)
		if !r.Pass {
			return trialFailure(i, "two-fault", trialDir, errors.New("caller-observed two-fault relay threshold failed"))
		}
	}
	fmt.Printf("PASS: %d/%d real-process two-fault relay trials; unit restart replenished the standby\n", len(results), runs)
	return nil
}

// relayReplenishTrial runs two relay faults in a row on one live call. Each
// relay unit runs under a supervisor with the given unit policy. With
// Restart=on-failure, after the first takeover the fenced relay restarts,
// waits behind the healthy successor, and then takes over the second fault.
// With Restart=no nothing restarts; the trial keeps the same fault spacing and
// returns errSecondFaultUnsurvived once the second fault leaves no relay.
func relayReplenishTrial(ctx context.Context, manager *clusterprocess.Manager, bin, dir string, env []string, after, warmup time.Duration, policy relayUnitPolicy, verbose bool) (result, error) {
	var processes []*clusterprocess.Child
	var units []<-chan unitAttempt
	supervisors, stopSupervisors := context.WithCancel(ctx)
	defer func() {
		stopSupervisors()
		for _, attempts := range units {
			for range attempts {
			}
		}
		for i := len(processes) - 1; i >= 0; i-- {
			processes[i].Stop()
		}
	}()
	start := func(name string, args ...string) (*clusterprocess.Child, clusterprocess.Ready, error) {
		c, err := manager.Start(dir, name, env, args...)
		if err != nil {
			return nil, clusterprocess.Ready{}, err
		}
		processes = append(processes, c)
		startup, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		ready, err := c.Ready(startup)
		return c, ready, err
	}
	media, err := clusterprocess.FreeUDP()
	if err != nil {
		return result{}, err
	}
	leg, err := clusterprocess.FreeUDP()
	if err != nil {
		return result{}, err
	}
	httpAddr, err := clusterprocess.FreeTCP()
	if err != nil {
		return result{}, err
	}
	delay := policy.Delay
	if !policy.Restart {
		delay = time.Hour // Restart=no for the life of the trial.
	}
	unit := func(name string, args ...string) <-chan unitAttempt {
		relayArgs := append([]string{filepath.Join(bin, "relais-relay"), "-buffer-off", "-media", media, "-leg", leg, "-http", httpAddr}, args...)
		attempts := superviseUnit(supervisors, manager, dir, name, withoutKey(env), delay, relayArgs...)
		units = append(units, attempts)
		return attempts
	}
	startup, cancelStartup := context.WithTimeout(ctx, 10*time.Second)
	defer cancelStartup()
	primaryUnit := unit("relay")
	active, err := nextUnitAttempt(startup, primaryUnit)
	if err != nil {
		return result{}, err
	}
	ready, err := active.Ready(startup)
	if err != nil {
		return result{}, err
	}
	standbyUnit := unit("relay-standby", "-standby")
	standby, err := nextUnitAttempt(startup, standbyUnit)
	if err != nil {
		return result{}, err
	}
	if err := standby.WaitLog(startup, leaseWaitLine(standby, active)); err != nil {
		return result{}, err
	}
	controlURL, err := startRelayClients(ctx, bin, ready, start)
	if err != nil {
		return result{}, err
	}
	h, err := callharness.Start(callharness.Options{External: &callharness.ExternalTopology{SignalingURL: controlURL + "/calls", RelayAddr: netip.MustParseAddrPort(ready.Media)}})
	if err != nil {
		return result{}, err
	}
	defer func() { _ = h.Close() }()
	call, err := h.Dial(ctx, callharness.CallOptions{Video: true, Worker: -1})
	if err != nil {
		return result{}, err
	}
	mediaCtx, stopMedia := context.WithCancel(ctx)
	defer stopMedia()
	sent := make(chan error, 1)
	go func() { sent <- call.SendMedia(mediaCtx, warmup+3*unitRestartDelay+after+30*time.Second) }()
	joined := false
	defer func() {
		stopMedia()
		if !joined {
			<-sent
		}
	}()
	select {
	case <-ctx.Done():
		return result{}, ctx.Err()
	case err := <-sent:
		joined = true
		return result{}, fmt.Errorf("media ended before the first relay fault: %v", err)
	case <-time.After(warmup):
	}

	remote := &controlplane.RemoteRelay{URL: ready.HTTP}
	oldStatus, err := remote.Status(ctx)
	if err != nil {
		return result{}, err
	}
	killed := time.Now()
	if err := active.SignalGroup(syscall.SIGKILL); err != nil {
		return result{}, err
	}
	if err := takeOver(ctx, standby, active, ready); err != nil {
		return result{}, fmt.Errorf("first fault: %w", err)
	}
	midStatus, err := waitRelayWorkers(ctx, remote)
	if err != nil {
		return result{}, err
	}
	if midStatus.Continuity == nil {
		return result{}, errors.New("relay status lacks lease evidence")
	}
	fmt.Printf("RELAY_FAULT 1 old_pid=%d new_pid=%d epoch=%d ready_ms=%.1f\n", active.PID(), standby.PID(), midStatus.Continuity.Epoch, ms(time.Since(killed)))

	var replenished *clusterprocess.Child
	if policy.Restart {
		// The fenced primary's unit restarts it as a plain relay after the delay.
		if replenished, err = awaitWaitingRelay(ctx, primaryUnit, standby, remote, midStatus, policy.Delay); err != nil {
			return result{}, fmt.Errorf("first replenishment: %w", err)
		}
	} else {
		// Same spacing as a replenished run: the restart delay plus the waiting
		// observation. No unit may restart in that time.
		wait, stop := context.WithTimeout(ctx, unitRestartDelay+3*relaylease.DefaultTTL)
		_, err := nextUnitAttempt(wait, primaryUnit)
		stop()
		if !errors.Is(err, context.DeadlineExceeded) {
			return result{}, fmt.Errorf("unit with Restart=no restarted: %v", err)
		}
	}
	secondKilled := time.Now()
	if err := standby.SignalGroup(syscall.SIGKILL); err != nil {
		return result{}, err
	}
	if replenished == nil {
		// Nothing waits: the addresses stay unbound for the whole takeover
		// budget a replenished run gets, so the caller's gap exceeds 1 s.
		select {
		case <-ctx.Done():
			return result{}, ctx.Err()
		case <-time.After(takeoverBudget):
		}
		if _, err := remote.Status(ctx); err == nil {
			return result{}, errors.New("a relay served after the second fault without a standby")
		}
		return result{}, errSecondFaultUnsurvived
	}
	if err := takeOver(ctx, replenished, standby, ready); err != nil {
		return result{}, fmt.Errorf("second fault: %w", err)
	}
	readyAfter := time.Since(secondKilled)
	status, err := waitRelayWorkers(ctx, remote)
	if err != nil {
		return result{}, err
	}
	registeredAfter := time.Since(secondKilled)
	if status.Continuity == nil {
		return result{}, errors.New("relay status lacks lease evidence")
	}
	fmt.Printf("RELAY_FAULT 2 old_pid=%d new_pid=%d epoch=%d ready_ms=%.1f registered_ms=%.1f\n", standby.PID(), replenished.PID(), status.Continuity.Epoch, ms(readyAfter), ms(registeredAfter))
	// The killed standby's unit restarts it too: redundancy returns again.
	if _, err := awaitWaitingRelay(ctx, standbyUnit, replenished, remote, status, policy.Delay); err != nil {
		return result{}, fmt.Errorf("second replenishment: %w", err)
	}
	select {
	case <-ctx.Done():
		return result{}, ctx.Err()
	case err := <-sent:
		joined = true
		return result{}, fmt.Errorf("media ended before the observation finished: %v", err)
	case <-time.After(after):
	}
	until := time.Now()
	stopMedia()
	mediaErr := <-sent
	joined = true
	if mediaErr != nil && !errors.Is(mediaErr, context.Canceled) {
		return result{}, mediaErr
	}
	if status, err = remote.Status(ctx); err != nil {
		return result{}, err
	}
	report, err := call.Hangup(ctx)
	if err != nil {
		return result{}, err
	}
	if verbose {
		fmt.Println(report.Summary())
	}
	// One gap measurement spans both faults, from the first SIGKILL. Claim,
	// ready and registration times are for the second fault.
	r := measureRelayStandby(report, ready.Media, killed, until, oldStatus, status, readyAfter, registeredAfter)
	r.ClaimAfter = status.Continuity.ClaimAt.Sub(secondKilled)
	r.Pass = r.Pass && r.ClaimAfter >= 0 && midStatus.Instance != oldStatus.Instance && status.Instance != midStatus.Instance && status.Continuity.Epoch > midStatus.Continuity.Epoch
	return r, nil
}

// takeoverBudget bounds readiness after each fault in both policies.
const takeoverBudget = 3 * time.Second

// takeOver waits for a waiting relay to become ready on the original
// addresses. Ready implies the killed relay is already dead (the same 100 ms
// reaping allowance as the standby trial).
func takeOver(ctx context.Context, next, old *clusterprocess.Child, original clusterprocess.Ready) error {
	startup, stop := context.WithTimeout(ctx, takeoverBudget)
	defer stop()
	ready, err := next.Ready(startup)
	if err != nil {
		return err
	}
	if ready.Media != original.Media || ready.Leg != original.Leg || ready.HTTP != original.HTTP {
		return errors.New("successor changed socket addresses")
	}
	select {
	case <-old.Done():
		return nil
	case <-time.After(100 * time.Millisecond):
		return errors.New("successor ready while the old relay still exists")
	}
}

// leaseWaitLine is the relay's own log evidence that it read the lease from the
// store and is waiting behind the named holder.
func leaseWaitLine(waiting, holder *clusterprocess.Child) string {
	return fmt.Sprintf("RELAY_LEASE_WAIT pid=%d lease=default holder_pid=%d ", waiting.PID(), holder.PID())
}

// awaitWaitingRelay takes the unit's next restart and requires positive
// evidence that it observes the lease behind the active relay. It then
// requires it to keep waiting for several lease TTLs: no readiness, no exit,
// and the active keeps its process, instance and epoch (a claim would have
// fenced it).
func awaitWaitingRelay(ctx context.Context, attempts <-chan unitAttempt, active *clusterprocess.Child, remote *controlplane.RemoteRelay, current relay.RelayStatus, delay time.Duration) (*clusterprocess.Child, error) {
	restart, stop := context.WithTimeout(ctx, delay+10*time.Second)
	defer stop()
	waiting, err := nextUnitAttempt(restart, attempts)
	if err != nil {
		return nil, err
	}
	if err := waiting.WaitLog(restart, leaseWaitLine(waiting, active)); err != nil {
		return nil, fmt.Errorf("restarted relay never observed the lease: %w", err)
	}
	started := time.Now()
	observe, stopObserve := context.WithTimeout(ctx, 3*relaylease.DefaultTTL)
	defer stopObserve()
	if _, err := waiting.Ready(observe); !errors.Is(err, context.DeadlineExceeded) {
		return nil, fmt.Errorf("restarted relay did not wait behind the live holder: %v", err)
	}
	select {
	case <-waiting.Done():
		return nil, fmt.Errorf("restarted relay exited instead of waiting: %v", waiting.Err())
	case <-active.Done():
		return nil, errors.New("restarted relay fenced the healthy active")
	default:
	}
	status, err := remote.Status(ctx)
	if err != nil {
		return nil, err
	}
	if status.Instance != current.Instance || status.Continuity == nil || status.Continuity.Epoch != current.Continuity.Epoch {
		return nil, errors.New("active relay changed while the restarted relay waited")
	}
	fmt.Printf("RELAY_REPLENISHED waiting_pid=%d active_pid=%d epoch=%d waited_ms=%.1f\n", waiting.PID(), active.PID(), status.Continuity.Epoch, ms(time.Since(started)))
	return waiting, nil
}

func ms(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }
