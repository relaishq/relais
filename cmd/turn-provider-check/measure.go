//go:build turnspike

package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/relaishq/relais/pkg/callharness"
)

const runs = 10
const chromeOK = "provider STUN srflx, selected carrier and returned audio"

type trial struct {
	Probe  string             `json:"probe"`
	Stages map[string]float64 `json:"stages_ms"`
	Error  string             `json:"error,omitempty"`
}
type lifecycle struct {
	TTL        int          `json:"ttl_seconds"`
	HTTP       int          `json:"revoke_http,omitempty"`
	AgeMS      float64      `json:"observation_age_ms,omitempty"`
	Audio      *audioWindow `json:"post_event_live_audio,omitempty"`
	Permission string       `json:"existing_allocate_create_permission,omitempty"`
	Fresh      string       `json:"fresh_allocate,omitempty"`
	Error      string       `json:"error,omitempty"`
}
type addressProbe struct {
	Status  string `json:"status,omitempty"`
	Control string `json:"control_family,omitempty"`
	Relayed string `json:"relayed_family,omitempty"`
	Error   string `json:"error,omitempty"`
}
type summary struct {
	N   int     `json:"n"`
	P50 float64 `json:"p50_ms"`
	Max float64 `json:"max_ms"`
}
type report struct {
	Selected    []string           `json:"selected"`
	Diagnostics *diagnostics       `json:"diagnostics"`
	Source      string             `json:"source"`
	Started     time.Time          `json:"started_utc"`
	Trials      []trial            `json:"trials"`
	Timings     map[string]summary `json:"timings"`
	Change      string             `json:"carrier_to_r1,omitempty"`
	Expiry      lifecycle          `json:"expiry,omitzero"`
	Revoke      lifecycle          `json:"revoke,omitzero"`
	IPv6        addressProbe       `json:"ipv6,omitzero"`
	Chrome      string             `json:"chrome,omitempty"`
}

func ms(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

func summarize(trials []trial) map[string]summary {
	values := map[string][]float64{}
	for _, t := range trials {
		for k, v := range t.Stages {
			values[k] = append(values[k], v)
		}
	}
	result := map[string]summary{}
	for k, v := range values {
		slices.Sort(v)
		result[k] = summary{len(v), v[(len(v)-1)/2], v[len(v)-1]}
	}
	return result
}

type audioWitness struct {
	mu         sync.Mutex
	first      time.Time
	ready      chan struct{}
	armed      bool
	minOrdinal uint32
	window     audioWindow
	start      time.Time
}

func (a *audioWitness) observe(r callharness.AudioReceipt) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if r.Boundary == callharness.AudioPacketized && a.armed && a.minOrdinal == 0 {
		a.minOrdinal = r.Ordinal
	}
	if r.Boundary != callharness.AudioMatched {
		return
	}
	if a.first.IsZero() {
		a.first = time.Now()
		close(a.ready)
	}
	if a.armed && a.minOrdinal > 0 && r.Ordinal >= a.minOrdinal {
		a.window.Matched++
		a.window.LastMS = ms(time.Since(a.start))
	}
}

type audioWindow struct {
	Matched    int     `json:"matched_frames"`
	LastMS     float64 `json:"last_match_ms,omitempty"`
	DurationMS float64 `json:"duration_ms"`
}

// Sample the full window, including the time after the first echo. A frame
// packetized before the event cannot establish that the live channel survived.
func (a *audioWitness) afterEvent(ctx context.Context) (*audioWindow, error) {
	a.mu.Lock()
	a.armed = true
	a.start = time.Now()
	a.mu.Unlock()
	select {
	case <-time.After(2 * time.Second):
	case <-ctx.Done():
		return nil, errors.New("live observation interrupted")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.armed = false
	if a.minOrdinal == 0 {
		return nil, errors.New("no new audio sent during live probe")
	}
	a.window.DurationMS = ms(time.Since(a.start))
	result := a.window
	return &result, nil
}

// A fresh five-tuple tests credential reuse independently of a live channel.
// Only an explicit TURN response can establish rejection.
func probeLife(ctx context.Context, p provider, c credentials, expire bool, a *audioWitness, result *lifecycle, live *allocation, peer netip.AddrPort) error {
	var revokeErr error
	if expire {
		a.mu.Lock()
		baseline := a.first
		a.mu.Unlock()
		if !baseline.Before(c.requested.Add(time.Duration(result.TTL) * time.Second)) {
			return errors.New("missing live audio before credential expiry")
		}
		wait := time.Until(c.received.Add(time.Duration(result.TTL)*time.Second + time.Second))
		select {
		case <-ctx.Done():
			return errors.New("expiry wait timed out")
		case <-time.After(wait):
		}
	} else {
		code, err := p.revoke(ctx, c)
		result.HTTP = code
		if err != nil {
			return err
		}
		if code != http.StatusNoContent {
			revokeErr = fmt.Errorf("revoke HTTP %d", code)
		}
	}
	result.AgeMS = ms(time.Since(c.received))
	var audioErr error
	result.Audio, audioErr = a.afterEvent(ctx)
	if audioErr != nil {
		return audioErr
	}
	probe, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	c.label += "-fresh"
	fresh, _, err := allocate(probe, c, "udp4")
	var freshErr error
	if err != nil {
		result.Fresh = err.Error()
		var response *turnFailure
		if !errors.As(err, &response) || response.stage != "authenticated_allocate" || response.code == 0 {
			freshErr = errors.New("fresh allocation inconclusive")
		}
	} else {
		fresh.close()
		result.Fresh = "accepted"
	}
	result.Permission = "accepted"
	if err := live.permission(ctx, net.UDPAddrFromAddrPort(peer)); err != nil {
		result.Permission = err.Error()
		var response *turnFailure
		if !errors.As(err, &response) || response.code == 0 {
			return errors.New("live permission probe inconclusive")
		}
	}
	return errors.Join(revokeErr, freshErr)
}

func runCall(ctx context.Context, p provider, c credentials, t *trial, change *string, life *lifecycle, expire bool) error {
	a, elapsed, err := allocate(ctx, c, "udp4")
	if err != nil {
		return err
	}
	defer a.close()
	t.Stages["allocate"] = ms(elapsed)
	a.control.mu.Lock()
	if a.control.challenge > 0 {
		t.Stages["allocate_challenge_rtt"] = ms(a.control.challenge)
	}
	t.Stages["allocate_authenticated_rtt"] = ms(a.control.authenticated)
	a.control.mu.Unlock()
	sock, mapped, err := callerSocket(ctx, c.stun)
	if err != nil {
		return err
	}
	defer sock.Close()
	if !p.eligible(mapped.Addr()) {
		return errors.New("caller STUN returned ineligible IPv4")
	}
	var bind netip.Addr
	if change != nil {
		bind = tuple(sock.LocalAddr()).Addr()
	}
	f, err := startCarrier(ctx, a, p.eligible, bind)
	if err != nil {
		return err
	}
	defer f.close()
	server := httptest.NewServer(f.handler(ctx, p.eligible, mapped))
	defer server.Close()
	h, err := callharness.Start(callharness.Options{External: &callharness.ExternalTopology{SignalingURL: server.URL + "/calls", RelayAddr: tuple(a.LocalAddr()), CallerSocket: func() (net.PacketConn, error) { return sock, nil }}})
	if err != nil {
		return errors.New("caller setup failed")
	}
	defer h.Close()
	audio := &audioWitness{ready: make(chan struct{})}
	defer func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.permission > 0 {
			t.Stages["create_permission"] = ms(f.permission)
		}
		if !f.check.IsZero() {
			t.Stages["answer_to_first_check"] = ms(f.check.Sub(f.answer))
		}
		if !f.nomination.IsZero() {
			t.Stages["answer_to_nomination"] = ms(f.nomination.Sub(f.answer))
		}
		audio.mu.Lock()
		defer audio.mu.Unlock()
		if !audio.first.IsZero() {
			t.Stages["answer_to_returned_audio"] = ms(audio.first.Sub(f.answer))
		}
	}()
	call, err := h.SpikeDialCold(ctx, callharness.CallOptions{
		Worker: -1, Video: true, AudioTrace: audio.observe,
		RelayChange: true, MediaProgress: true,
	})
	if err != nil {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.failure != "" {
			return errors.New(f.failure)
		}
		return errors.New("caller connection failed")
	}
	select {
	case <-ctx.Done():
		return errors.New("nomination observation timed out")
	case <-f.nominated:
	}
	media, stop := context.WithCancel(ctx)
	end, _ := ctx.Deadline()
	done := make(chan struct{})
	go func() { defer close(done); _ = call.SendMedia(media, time.Until(end)) }()
	defer func() { stop(); <-done }()
	// Wait for the exact matched frame, then check the worker's selected path.
	select {
	case <-audio.ready:
	case <-ctx.Done():
		return errors.New("returned audio timed out")
	case <-done:
		return errors.New("media sender stopped before returned audio")
	}
	same, err := f.worker.SpikeSameAssociation(call.SessionID())
	if err != nil || !same(true) {
		return errors.New("cold association missing")
	}
	f.mu.Lock()
	checksOK := !f.nomination.IsZero() && !f.check.IsZero()
	f.mu.Unlock()
	if !checksOK {
		return errors.New("missing nomination or incoming authenticated check")
	}
	if change != nil {
		if err = f.change(ctx, call.SessionID()); err != nil {
			*change = err.Error()
			return err
		}
		if err := a.Close(); err != nil {
			return errors.New("carrier release failed")
		}
		observation, err := audio.afterEvent(ctx)
		if err != nil || observation.Matched == 0 {
			return errors.New("no fresh R1 audio after carrier release")
		}
		*change = "confirmed R1 generation 1, both MIDs decoded, same DTLS, fresh audio after carrier release"
	}
	if life != nil {
		if err = probeLife(ctx, p, c, expire, audio, life, a, mapped); err != nil {
			life.Error = err.Error()
			return err
		}
	}
	return nil
}

const ipv6NoRoute = "not-run: host has no IPv6 route"

func hostMissingIPv6Route(ctx context.Context) bool {
	out, err := exec.CommandContext(ctx, "/sbin/route", "-n", "get", "-inet6", "default").CombinedOutput()
	var exit *exec.ExitError
	return (err == nil || errors.As(err, &exit)) && strings.Contains(strings.ToLower(string(out)), "not in table")
}

func probeFamilies(ctx context.Context, p provider, missingRoute bool) addressProbe {
	// A missing macOS default route is a local prerequisite. An unavailable
	// route command, DNS failure or TURN rejection remains a probe failure.
	if missingRoute {
		return addressProbe{Status: ipv6NoRoute}
	}
	c, err := p.mint(ctx, 120)
	if err != nil {
		return addressProbe{Error: err.Error()}
	}
	a, _, err := allocate(ctx, c, "udp6")
	if err != nil {
		var failure *turnFailure
		if errors.As(err, &failure) && failure.kind == "no_route" {
			return addressProbe{Status: ipv6NoRoute}
		}
		return addressProbe{Error: err.Error()}
	}
	defer a.close()
	family := func(addr netip.Addr) string {
		if addr.Is4() {
			return "IPv4"
		}
		return "IPv6"
	}
	r := addressProbe{Control: family(tuple(a.control.LocalAddr()).Addr()), Relayed: family(tuple(a.LocalAddr()).Addr())}
	if r.Control != "IPv6" || r.Relayed != "IPv4" {
		r.Error = "unexpected address families"
	}
	return r
}

func measure(ctx context.Context, p provider, stateDir, chrome string, parts []string, expiryTTL int) report {
	r := report{Started: time.Now().UTC(), Selected: parts}
	p.diag = &diagnostics{}
	r.Diagnostics = p.diag
	r.Source = "loopback_fixture"
	if p.base == cloudflare {
		r.Source = "cloudflare"
	}
	for i := range runs {
		t := trial{Stages: map[string]float64{}}
		ttl, limit := 120, 20*time.Second
		var life *lifecycle
		var change *string
		p.label = fmt.Sprintf("cold-%02d", i+1)
		switch {
		case i == 0 && slices.Contains(parts, "change"):
			p.label = "change"
			change = &r.Change
		case i == runs-2 && slices.Contains(parts, "revoke"):
			p.label = "revoke"
			r.Revoke.TTL = ttl
			life = &r.Revoke
		case i == runs-1 && slices.Contains(parts, "expiry"):
			p.label = "expiry"
			r.Expiry.TTL = expiryTTL
			life = &r.Expiry
			ttl = expiryTTL
			limit = time.Duration(ttl+20) * time.Second
		default:
			if !slices.Contains(parts, "cold") {
				continue
			}
		}
		t.Probe = p.label
		callCtx, cancel := context.WithTimeout(ctx, limit)
		c, err := p.mint(callCtx, ttl)
		if err == nil {
			err = runCall(callCtx, p, c, &t, change, life, i == runs-1)
		}
		cancel()
		if err != nil {
			t.Error = err.Error()
			if life != nil {
				life.Error = t.Error
			}
			if change != nil {
				*change = t.Error
			}
		}
		r.Trials = append(r.Trials, t)
		if ctx.Err() != nil {
			break
		}
	}
	r.Timings = summarize(r.Trials)
	if slices.Contains(parts, "ipv6") {
		p.label = "ipv6"
		probe, stop := context.WithTimeout(ctx, 8*time.Second)
		missingRoute := p.base == cloudflare && runtime.GOOS == "darwin" && hostMissingIPv6Route(probe)
		r.IPv6 = probeFamilies(probe, p, missingRoute)
		stop()
	}
	if slices.Contains(parts, "chrome") {
		p.label = "chrome"
		browser, stop := context.WithTimeout(ctx, 20*time.Second)
		defer stop()
		if err := chromeCall(browser, p, stateDir, chrome); err != nil {
			r.Chrome = err.Error()
		} else {
			r.Chrome = chromeOK
		}
	}
	return r
}
