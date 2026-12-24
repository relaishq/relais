package operatorrehearsal

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/pion/logging"
	"github.com/relaishq/relais/internal/httpidle"
	"github.com/relaishq/relais/internal/loadgen"
	j "github.com/relaishq/relais/internal/operatorevidence/workerjudge"
	"github.com/relaishq/relais/internal/operatorgates/workerloss"
	"github.com/relaishq/relais/pkg/callharness"
	"github.com/relaishq/relais/pkg/controlplane"
)

type localWorkerCall struct {
	call          *callharness.Call
	id            j.CallID
	placement     string
	stop          context.CancelFunc
	sendDone      chan error
	report        *callharness.Report
	ownedAtHangup bool
	hungUp        bool
	served        bool
}

type callerTrace interface {
	audio(string, int) func(callharness.AudioReceipt)
	delivered(string, int, callharness.ContentDelivery)
	recordPacing(string, []j.Sample)
}

type workerCaller struct {
	trace        callerTrace
	beforeHold   func(context.Context, j.Binding, []j.CallID) error
	group        *simulatedGroup
	harness      *callharness.Harness
	generation   string
	calls        []*localWorkerCall
	origin       time.Time
	meter        loadgen.Meter
	stopSampling context.CancelFunc
	sampleDone   chan struct{}
	samples      []j.Sample
	sampleErr    error
}

type signalAuth struct {
	token     string
	transport *http.Transport
}

func (a signalAuth) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" || req.URL.Host != SignalIP {
		return nil, errors.New("invalid-signaling-origin")
	}
	r := req.Clone(req.Context())
	r.Header.Set("Authorization", "Bearer "+a.token)
	return a.transport.RoundTrip(r)
}

// publicCaller starts the real caller against the public signaling front and
// relay address, as a client outside the deployment would see them. Status
// reads the private control view; the caller binds the bridge gateway.
func (d *Deployment) publicCaller(status func(context.Context) (controlplane.Status, error)) (*callharness.Harness, error) {
	ca, err := os.ReadFile(filepath.Join(d.Work, "tls/signal/ca.crt"))
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return nil, errors.New("invalid-caller-ca")
	}
	client := &http.Client{Timeout: 10 * time.Second, Transport: signalAuth{d.Topology.Secrets["SignalToken"], &http.Transport{IdleConnTimeout: httpidle.ClientTimeout, TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}}}
	return callharness.Start(callharness.Options{External: &callharness.ExternalTopology{
		SignalingURL: SignalingURL + "/calls", RelayAddr: netip.MustParseAddrPort(d.Topology.Hosts["relay"].IP + ":24780"),
		HTTPClient: client, Status: status, FinalStatus: status,
		CallerLoggerFactory: &logging.DefaultLoggerFactory{Writer: io.Discard, DefaultLogLevel: logging.LogLevelDisabled},
		CallerSocket: func() (net.PacketConn, error) {
			return net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("10.42.0.1")})
		},
	}})
}

func newWorkerCaller(g *simulatedGroup) (*workerCaller, error) {
	h, err := g.d.publicCaller(g.status)
	if err != nil {
		return nil, err
	}
	p := &workerCaller{group: g, harness: h}
	if g.d.trace != nil {
		p.trace = g.d.trace
		if g.d.trace.drop != nil {
			p.beforeHold = g.omitDuringService
		}
	}
	return p, err
}

func (p *workerCaller) startGeneration(ctx context.Context, b j.Binding) error {
	p.generation = b.Generation
	p.origin = time.Now()
	p.group.origin = p.origin
	p.calls = nil
	p.samples = nil
	p.sampleErr = nil
	var sampler loadgen.Sampler
	p.meter = loadgen.Meter{}
	if err := sampler.Reset(); err != nil {
		return err
	}
	// The procedure's Dial deadline ends at baseline; sampling and media run
	// throughout recovery and continue until the generation's explicit hangup.
	run, cancel := context.WithCancel(context.WithoutCancel(ctx))
	p.stopSampling = cancel
	p.sampleDone = make(chan struct{})
	go func() {
		defer close(p.sampleDone)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
			case <-run.Done():
			}
			s, err := sampler.Sample(&p.meter)
			if err != nil {
				p.sampleErr = err
				return
			}
			p.samples = append(p.samples, j.Sample{At: s.At.Sub(p.origin), Interval: s.Interval, CPU: &s.CPUPerGOMAXPROCS, P99: &s.IntervalLateness.P99, Max: &s.IntervalLateness.Max, Sent: s.IntervalPacing.SentFrames, Skipped: &s.IntervalPacing.SkippedFrames})
			if run.Err() != nil {
				return
			}
		}
	}()
	return nil
}

func (p *workerCaller) Dial(ctx context.Context, b j.Binding, n int, worker string, life time.Duration) (j.Placement, error) {
	if n == 1 {
		if err := p.startGeneration(ctx, b); err != nil {
			return j.Placement{}, err
		}
	}
	opts := callharness.CallOptions{Worker: -1, ExternalWorker: worker, Video: true, SendTiming: p.meter.Observe, SendPacing: p.meter.ObservePacing, Recording: callharness.RecordingOptions{History: life, DecodeEvery: 30}}
	if t := p.trace; t != nil {
		opts.AudioTrace = t.audio(b.Case, n)
	}
	c, err := p.harness.Dial(ctx, opts)
	if err != nil {
		return j.Placement{}, err
	}
	media, stop := context.WithTimeout(context.WithoutCancel(ctx), life)
	a := &localWorkerCall{call: c, id: j.CallID{Ordinal: n, Session: c.SessionID(), Peer: c.PeerID()}, placement: "pinned", stop: stop, sendDone: make(chan error, 1)}
	if worker == "" {
		a.placement = "ordinary"
	}
	p.calls = append(p.calls, a)
	go func() {
		defer close(a.sendDone)
		a.sendDone <- c.SendMedia(media, life)
	}()
	view, err := p.group.Read(ctx, b, p.group.name)
	if err == nil {
		for _, o := range view.Owners {
			if o.Session == a.id.Session && (worker == "" || o.Registration == worker) {
				return j.Placement{Binding: b, Control: view.Control, Call: a.id, Owner: o}, nil
			}
		}
	}
	return j.Placement{}, errors.New("initial-lease-unproven")
}

func pollWorker(ctx context.Context, interval time.Duration, f func() (bool, error)) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		ok, err := f()
		if err != nil || ok {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
}

func (p *workerCaller) Arm(ctx context.Context, b j.Binding, ids []j.CallID) error {
	return p.Hold(ctx, b, ids, 2*time.Second)
}
func (p *workerCaller) Mark(_ context.Context, b j.Binding) (workerloss.Marker, error) {
	return workerloss.Marker{Binding: b, At: time.Since(p.origin)}, nil
}
func (p *workerCaller) Hold(ctx context.Context, b j.Binding, ids []j.CallID, hold time.Duration) error {
	if p.beforeHold != nil {
		if err := p.beforeHold(ctx, b, ids); err != nil {
			return err
		}
	}
	start := time.Now()
	err := pollWorker(ctx, time.Second, func() (bool, error) {
		for _, id := range ids {
			if b.Generation != p.generation || id.Ordinal < 1 || id.Ordinal > len(p.calls) || p.calls[id.Ordinal-1].id != id {
				return false, errors.New("caller-generation-differs")
			}
			h := p.calls[id.Ordinal-1].call.MediaHistory()
			from := max(start.Sub(h.Start), h.FirstConsent)
			for _, track := range []callharness.ObservedTrack{h.Audio, h.Video} {
				if len(track.Returns) == 0 {
					return false, nil
				}
				from = max(from, track.Returns[0].Received)
			}
			if h.FirstConsent == 0 || h.LastConsent-from < hold || h.Audio.Returns[len(h.Audio.Returns)-1].Sent-from < hold || h.Video.Returns[len(h.Video.Returns)-1].Sent-from < hold {
				return false, nil
			}
		}
		return true, nil
	})
	if err == nil && b.Step == "service" {
		for _, id := range ids {
			p.calls[id.Ordinal-1].served = true
		}
	}
	return err
}

// Missing pre-hangup evidence withholds release credit; always attempt the deletes.
func (p *workerCaller) observeOwnersBeforeHangup(ctx context.Context) {
	s, err := p.group.status(ctx)
	for _, a := range p.calls {
		a.ownedAtHangup = err == nil && slices.ContainsFunc(s.Calls, func(c controlplane.CallStatus) bool {
			return c.ID == a.id.Session && c.Epoch > 0 && c.Owner != "" && c.Address.IsValid()
		})
	}
}

func (p *workerCaller) Hangup(ctx context.Context, _ j.Binding, ids []j.CallID) error {
	p.observeOwnersBeforeHangup(ctx)
	var wg sync.WaitGroup
	for _, id := range ids {
		a := p.calls[id.Ordinal-1]
		wg.Go(func() {
			var err error
			var sent error
			a.report, err = a.call.HangupWhileSending(ctx, func() {
				a.stop()
				sent = <-a.sendDone
			})
			a.hungUp = err == nil && (sent == nil || errors.Is(sent, context.Canceled))
		})
	}
	wg.Wait()
	p.endSamples()
	for _, a := range p.calls {
		if !a.hungUp {
			return errors.New("hangup-unconfirmed")
		}
	}
	return nil
}
func (p *workerCaller) endSamples() {
	if p.stopSampling != nil {
		p.stopSampling()
		<-p.sampleDone
		p.stopSampling = nil
	}
}
func (p *workerCaller) close() error {
	for _, a := range p.calls {
		a.stop()
	}
	p.endSamples()
	err := p.harness.Close()
	if p.trace != nil {
		for _, a := range p.calls {
			<-a.sendDone
		}
	}
	return err
}

// The judge excuses no unanswered request from an incomplete list.
func workerConsent(h callharness.MediaHistory, offset time.Duration) *j.Consent {
	c := &j.Consent{First: offset + h.FirstConsent, Last: offset + h.LastConsent, Requests: int(h.Requests), Answers: int(h.Answers), Incomplete: h.UnansweredIncomplete || len(h.Unanswered) > j.MaxUnanswered}
	for _, send := range h.Unanswered[:min(len(h.Unanswered), j.MaxUnanswered)] {
		c.Unanswered = append(c.Unanswered, j.ConsentSend{Start: offset + send.Start, End: offset + send.End})
	}
	return c
}

func workerTrack(h callharness.ObservedTrack, offset time.Duration, complete bool, written int, d *callharness.ContentDelivery) *j.Track {
	t := &j.Track{Complete: complete, Written: written, Arrivals: []time.Duration{}, Live: []j.Return{}}
	if d != nil {
		copy := *d
		copy.LostAt = nil
		for _, at := range d.LostAt {
			copy.LostAt = append(copy.LostAt, offset+at)
		}
		t.Delivery = &copy
	}
	if h.LastWrite > 0 {
		t.LastWrite = offset + h.LastWrite
	}
	for _, at := range h.Arrivals {
		t.Arrivals = append(t.Arrivals, offset+at)
	}
	for _, r := range h.Returns {
		t.Live = append(t.Live, j.Return{Sent: offset + r.Sent, Received: offset + r.Received})
	}
	return t
}

func (p *workerCaller) Collect(_ context.Context, b j.Binding) ([]j.Call, j.Generator, error) {
	p.endSamples()
	g := j.Generator{Binding: b, Samples: p.samples}
	b.Step = "caller"
	var calls []j.Call
	for _, a := range p.calls {
		if a.report == nil {
			continue
		}
		r, h := a.report, a.call.MediaHistory()
		offset := h.Start.Sub(p.origin)
		c := j.Call{Binding: b, ID: a.id, FinalPeer: a.call.PeerID(), Started: offset, Hangup: offset + r.HungUpAt, HungUp: a.hungUp, Placement: a.placement, PlannedHangup: a.hungUp && a.served}
		reconnects := 0
		if !r.ConnectedThroughout() {
			reconnects++
		}
		integrity := r.DecryptionFailures.Total() + h.IdentityErrors
		for _, t := range r.Tracks {
			integrity += t.UnmatchedPayloads
			if t.Video != nil {
				integrity += t.Video.UnmatchedFrames + t.Video.OnlineDecode.Errors
			}
		}
		c.Transport = &j.Transport{Complete: r.OfferAnswerExchanges == 1, Reconnects: &reconnects, Renegotiations: &r.Renegotiations, Restarts: &r.ICERestarts, IntegrityErrors: &integrity}
		if h.Answers > 0 {
			c.Consent = workerConsent(h, offset)
		}
		if d := r.Recording.Delivery; d != nil {
			if t := p.trace; t != nil {
				t.delivered(b.Case, a.id.Ordinal, d.Audio)
			}
			c.Audio = workerTrack(h.Audio, offset, h.Complete, r.SentAudio.Frames, &d.Audio)
			c.Video = workerTrack(h.Video, offset, h.Complete, r.SentVideo.Frames, &d.Video)
		}
		calls = append(calls, c)
	}
	// The delete and final decode can continue after all recorders close.
	// Keep every interval touching a measured call, even if it has zero sends.
	var last time.Duration
	for _, c := range calls {
		last = max(last, c.Hangup)
	}
	for i, sample := range g.Samples {
		if sample.At-sample.Interval >= last {
			g.Samples = g.Samples[:i]
			break
		}
	}
	if t := p.trace; t != nil {
		t.recordPacing(b.Case, g.Samples)
	}
	return calls, g, p.sampleErr
}

func (p *workerCaller) Closed(ctx context.Context, b j.Binding, ids []j.CallID) (j.Close, error) {
	v, err := p.group.Read(ctx, b, p.group.name)
	c := j.Close{Binding: b, Control: v.Control}
	if err != nil {
		return c, err
	}
	c.Idle = v.ControlReady && v.Settled && len(v.Owners) == 0
	if c.Idle {
		c.Unassisted = true
		for _, id := range ids {
			if slices.ContainsFunc(p.calls, func(a *localWorkerCall) bool { return a.id == id && a.ownedAtHangup && a.hungUp }) {
				c.Released = append(c.Released, id.Session)
			}
		}
	}
	return c, nil
}
