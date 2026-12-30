package controlplane

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"net/http"
	"net/netip"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/internal/workerlink"
	"github.com/relaishq/relais/pkg/buildinfo"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/relay"
)

// DialOut runs the reconnect loop until ctx ends. Heartbeats use a separate
// HTTP connection and survive every link reset. Ready closes on first admission.
type DialOut struct {
	Credential WorkerCredential
	URL, Name  string
	Worker     *mediaworker.Worker
	Handler    http.Handler
	Ready      chan struct{}
	cycle      atomic.Uint64
	sequence   uint64
	started    bool
	connected  bool
}

func (d *DialOut) Run(ctx context.Context) error {
	if !d.Credential.Set() {
		return errors.New("worker credential required")
	}
	if d.Worker == nil || d.Worker.OwnerID().Name != d.Name {
		return errors.New("worker link name differs from lease owner")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-d.Worker.IdleExit():
			cancel()
		case <-ctx.Done():
		}
	}()
	transport := workerlink.Transport()
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	delay := time.Duration(0)
	for ctx.Err() == nil {
		if delay > 0 {
			timer := time.NewTimer(time.Duration(rand.Int64N(int64(delay))))
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil
			case <-timer.C:
			}
		}
		d.connected = false
		if err := d.connect(ctx, client); errors.Is(err, errFunctionGone) {
			return nil
		}
		if d.connected {
			delay = 0
		} else if delay == 0 {
			delay = 50 * time.Millisecond
		} else {
			delay = min(delay*2, time.Second)
		}
	}

	return nil
}

var errFunctionGone = errors.New("workerlink: function invocation no longer needed")

func (d *DialOut) connect(ctx context.Context, client *http.Client) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	reader, writer := io.Pipe()
	defer func() { _ = reader.Close(); _ = writer.Close() }()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.URL+"/private/workers/"+url.PathEscape(d.Name)+"/link", reader)
	if err != nil {
		return err
	}
	d.sequence++
	status := d.Worker.StatusSnapshot()
	hello := LinkHello{Instance: status.Instance, Sequence: d.sequence, Release: buildinfo.Version, Contract: workerlink.ContractVersion, DeathCycle: d.cycle.Load(), Status: status}
	var frame bytes.Buffer
	if err := workerlink.WriteValue(&frame, "hello", hello); err != nil {
		return err
	}
	d.Credential.Authorize(req, d.Name, frame.Bytes())
	req.Header.Set("Content-Type", "application/octet-stream")
	response := make(chan struct {
		resp *http.Response
		err  error
	}, 1)
	go func() {
		resp, err := client.Do(req)
		response <- struct {
			resp *http.Response
			err  error
		}{resp, err}
	}()
	// Bound the entire handshake, including an unreachable relay. Canceling the
	// timer after readiness leaves the long-lived stream with no command deadline.
	timer := time.AfterFunc(privateapi.Timeout, cancel)
	defer timer.Stop()
	if _, err := frame.WriteTo(writer); err != nil {
		return err
	}
	var resp *http.Response
	select {
	case result := <-response:
		if result.err != nil {
			return result.err
		}
		resp = result.resp
	case <-ctx.Done():
		return ctx.Err()
	}
	// HTTP/2 cancellation alone can leave a response read waiting for the
	// upload. This must cover the welcome/ready handshake too, before Peer exists.
	interrupt := sync.OnceFunc(func() {
		_ = reader.Close()
		_ = writer.Close()
		_ = resp.Body.Close()
	})
	stopInterrupt := context.AfterFunc(ctx, interrupt)
	defer func() { stopInterrupt(); interrupt() }()
	if resp.StatusCode != http.StatusOK || resp.ProtoMajor != 2 {
		return errors.New("workerlink: admission refused")
	}
	var welcome LinkWelcome
	if err := workerlink.ReadValue(resp.Body, "welcome", &welcome); err != nil {
		return err
	}
	if welcome.FunctionGone {
		if d.started && d.Worker.SessionCount() != 0 {
			// A reconnect can still own a live session. Only its lease and the
			// normal death/rejoin procedure can fence that session.
			return ErrWorkerLinkUnavailable
		}
		return errFunctionGone
	}
	d.cycle.Store(welcome.DeathCycle)
	var address netip.AddrPort
	if welcome.Token != "" {
		address, err = d.Worker.BindRelay(ctx, welcome.Token)
		if err != nil {
			return err
		}
	}
	if err := workerlink.WriteValue(writer, "address", LinkAddress{Address: address}); err != nil {
		return err
	}
	var ready LinkReady
	if err := workerlink.ReadValue(resp.Body, "ready", &ready); err != nil {
		return err
	}
	if ready.Address.IsValid() {
		if err := d.Worker.AdoptRelayAddress(ready.Address); err != nil {
			return err
		}
	}
	d.Worker.MarkLinkReady()
	timer.Stop()
	d.connected = true
	if !d.started {
		d.Worker.StartHeartbeats(&RemoteHeartbeats{URL: d.URL, Name: d.Name, Instance: status.Instance, ObserveCycle: d.Worker.ObserveControlCycle, Credential: d.Credential, cycle: &d.cycle})
		d.started = true
		if d.Ready != nil {
			close(d.Ready)
		}
	}
	handler := d.Handler
	if handler == nil {
		handler = d.Worker.PrivateHandler()
	}
	first := make(chan netip.AddrPort, 1)
	linkHandler := http.NewServeMux()
	linkHandler.Handle("/", d.Worker.LinkHandler(handler))
	if !address.IsValid() {
		var bindMu sync.Mutex
		var installed bool
		linkHandler.HandleFunc("POST /leg-bind", func(rw http.ResponseWriter, r *http.Request) {
			var request relay.WorkerRequest
			if !privateapi.Read(rw, r, &request) {
				return
			}
			bindMu.Lock()
			defer bindMu.Unlock()
			if installed || request.Token == "" || request.Owner != d.Worker.OwnerID() {
				http.Error(rw, "invalid leg enrollment", http.StatusConflict)
				return
			}
			bound, err := d.Worker.BindRelay(r.Context(), request.Token)
			if err != nil {
				privateapi.Error(rw, err, nil)
				return
			}
			installed = true
			first <- bound
			privateapi.Write(rw, LinkAddress{Address: bound})
		})
	}
	peer := workerlink.New(resp.Body, writer, func() {
		cancel()
		interrupt()
	}, linkHandler)
	monitorDone := make(chan struct{})
	go func() {
		defer close(monitorDone)
		if !address.IsValid() {
			select {
			case address = <-first:
				ready.Address = address
			case <-ctx.Done():
				return
			}
		}
		d.watchLeg(ctx, peer, address, ready)
	}()
	err = peer.Run(ctx)
	cancel()
	<-monitorDone
	return err
}

func (d *DialOut) watchLeg(ctx context.Context, peer *workerlink.Peer, bound netip.AddrPort, ready LinkReady) {
	client := &http.Client{Transport: peer, Timeout: privateapi.Timeout}
	reported := ready.Address
	if ready.Activate {
		if err := privateapi.Do(ctx, client, "http://control", http.MethodPost, "/leg-ready", LinkAddress{Address: ready.Address}, nil, nil); err != nil {
			d.connected = false
			peer.Close()
			return
		}
	}
	for {
		if bound != d.Worker.LocalAddr() || bound != reported {
			if err := privateapi.Do(ctx, client, "http://control", http.MethodPost, "/leg-address", LinkAddress{Address: bound}, nil, nil); err == nil {
				reported = bound
			}
		}
		var err error
		bound, err = d.Worker.WaitRelayObservation(ctx)
		if err != nil {
			return
		}
	}
}
