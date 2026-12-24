package controlplane

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"sync/atomic"
	"time"

	"github.com/relaishq/relais/internal/movediag"
	"github.com/relaishq/relais/internal/privateapi"
	agentv2 "github.com/relaishq/relais/pkg/agent/v2"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/relay"
	"github.com/relaishq/relais/pkg/sessionstore"
)

// RemoteWorker implements Worker with bounded HTTP requests. No mutation is
// automatically retried. Supply Client to override the two-second default.
type RemoteWorker struct {
	URL               string
	Client            *http.Client
	diagnosticContext context.Context
}

// ErrCreateNotSent proves the worker could not have accepted this request.
var ErrCreateNotSent = errors.New("controlplane: create request not sent")

// RemoteRelay implements Relay and exposes registry operations to bootstrap.
type RemoteRelay struct {
	fromOwner, toOwner sessionstore.OwnerID // roles stay distinct at a reused address
	routeFence         *relay.RouteFence
	URL                string
	Client             *http.Client
	diagnosticContext  context.Context
}

func remoteClient(client *http.Client) *http.Client {
	if client != nil {
		return client
	}
	return &http.Client{Timeout: privateapi.Timeout}
}

func (w *RemoteWorker) CreateSession(ctx context.Context, offer string) (string, string, error) {
	id, answer, _, err := w.CreateSessionWithLease(ctx, offer)
	return id, answer, err
}
func (w *RemoteWorker) CreateSessionWithLease(ctx context.Context, offer string) (string, string, sessionstore.Lease, error) {
	reply, err := w.dispatchCreate(ctx, mediaworker.CreateRequest{Offer: offer, Reservation: sessionstore.CreateReservation(ctx)})
	return reply.ID, reply.Answer, reply.Lease, err
}
func (w *RemoteWorker) CreateKeyed(ctx context.Context, req mediaworker.CreateRequest) (mediaworker.CreateReply, error) {
	return w.dispatchCreate(ctx, req)
}
func (w *RemoteWorker) dispatchCreate(ctx context.Context, req mediaworker.CreateRequest) (mediaworker.CreateReply, error) {
	if err := ctx.Err(); err != nil {
		return mediaworker.CreateReply{}, errors.Join(ErrCreateNotSent, err)
	}
	var reply mediaworker.CreateReply
	err := privateapi.Do(ctx, remoteClient(w.Client), w.URL, http.MethodPost, "/sessions", req, &reply, mediaworker.RemoteErrors)
	var dial *net.OpError
	if errors.As(err, &dial) && dial.Op == "dial" {
		err = errors.Join(ErrCreateNotSent, dial)
	}
	return reply, err
}
func (w *RemoteWorker) LookupCreate(ctx context.Context, q mediaworker.CreateLookup) (mediaworker.CreateReply, error) {
	var reply mediaworker.CreateReply
	err := privateapi.Do(ctx, remoteClient(w.Client), w.URL, http.MethodPost, "/create-result", q, &reply, mediaworker.RemoteErrors)
	return reply, err
}
func (w *RemoteWorker) EndSession(id string) error {
	return privateapi.Do(context.Background(), remoteClient(w.Client), w.URL, http.MethodDelete, "/sessions/"+url.PathEscape(id), nil, nil, mediaworker.RemoteErrors)
}
func (w *RemoteWorker) ExportSession(id string) ([]byte, error) {
	var reply mediaworker.ExportReply
	err := privateapi.Do(movediag.Copy(context.Background(), w.diagnosticContext), remoteClient(w.Client), w.URL, http.MethodPost, "/sessions/"+url.PathEscape(id)+"/export", nil, &reply, mediaworker.RemoteErrors)
	return reply.State, err
}
func (w *RemoteWorker) ResumeSession(state []byte, opts mediaworker.ResumeOptions) (string, error) {
	ctx := opts.Context
	if ctx == nil {
		ctx = context.Background()
	}
	var reply mediaworker.ResumeReply
	err := privateapi.Do(ctx, remoteClient(w.Client), w.URL, http.MethodPost, "/resume", mediaworker.ResumeRequest{Kind: opts.Kind, InputMayBeDuplicated: opts.InputMayBeDuplicated, DuplicateWindows: opts.DuplicateWindows, CallerSequenceReserve: opts.CallerSequenceReserve, CheckpointAge: opts.CheckpointAge, SnapshotAge: opts.SnapshotAge, CheckpointStoredAt: opts.CheckpointStoredAt, State: state, Lease: opts.Lease, SequenceMargin: opts.SequenceMargin, SRTCPIndexMargin: opts.SRTCPIndexMargin, RelayReplay: opts.RelayReplay, RelayInputReplay: opts.RelayInputReplay}, &reply, mediaworker.RemoteErrors)
	return reply.ID, err
}
func (w *RemoteWorker) RequestKeyframe(ctx context.Context, id string) error {
	return privateapi.Do(ctx, remoteClient(w.Client), w.URL, http.MethodPost, "/sessions/"+url.PathEscape(id)+"/keyframe", nil, nil, mediaworker.RemoteErrors)
}
func (w *RemoteWorker) Status(ctx context.Context) (mediaworker.WorkerStatus, error) {
	var reply mediaworker.WorkerStatus
	err := privateapi.Do(ctx, remoteClient(w.Client), w.URL, http.MethodGet, "/status", nil, &reply, mediaworker.RemoteErrors)
	return reply, err
}

func (w *RemoteWorker) ModelBridgeStatus(id string) (mediaworker.ModelBridgeStatus, error) {
	var reply mediaworker.WorkerStatus
	if err := privateapi.Do(context.Background(), remoteClient(w.Client), w.URL, http.MethodGet, "/status?agent-session="+url.QueryEscape(id), nil, &reply, mediaworker.RemoteErrors); err != nil {
		return mediaworker.ModelBridgeStatus{}, err
	}
	if reply.AgentSession == nil || reply.AgentSession.Model == nil {
		return mediaworker.ModelBridgeStatus{}, mediaworker.ErrNoModelBridge
	}
	return *reply.AgentSession.Model, nil
}

// Capture the source and recipient from the operation's lease and worker
// registration. Each relay resolves them to its own enrolled UDP endpoints.
func handoffOwners(r Relay, from, to sessionstore.OwnerID) Relay {
	if remote, ok := r.(*RemoteRelay); ok {
		pinned := *remote
		pinned.fromOwner, pinned.toOwner = from, to
		return &pinned
	}
	return r
}

func (r *RemoteRelay) routeRequest(from, to netip.AddrPort, epoch uint64) relay.RouteRequest {
	req := relay.RouteRequest{From: from, To: to, Epoch: epoch}
	if from.IsValid() {
		req.FromOwner = r.fromOwner
	}
	if to.IsValid() {
		req.ToOwner = r.toOwner
	}
	return req
}
func (r *RemoteRelay) route(ctx context.Context, id, action string, from, to netip.AddrPort, output any) error {
	req := r.routeRequest(from, to, 0)
	req.Repair = action == "move" && !from.IsValid()
	return privateapi.Do(movediag.Copy(ctx, r.diagnosticContext), remoteClient(r.Client), r.URL, http.MethodPost, "/sessions/"+url.PathEscape(id)+"/"+action, req, output, relay.RemoteErrors)
}
func (r *RemoteRelay) HoldSession(ctx context.Context, id string, from netip.AddrPort) error {
	return r.route(ctx, id, "hold", from, netip.AddrPort{}, nil)
}
func (r *RemoteRelay) MoveSession(id string, from, to netip.AddrPort) error {
	return r.route(context.Background(), id, "move", from, to, nil)
}
func (r *RemoteRelay) MoveSessionAtEpoch(id string, from, to netip.AddrPort, epoch uint64) error {
	req := r.routeRequest(from, to, epoch)
	req.Repair = !from.IsValid()
	return privateapi.Do(context.Background(), remoteClient(r.Client), r.URL, http.MethodPost, "/sessions/"+url.PathEscape(id)+"/move", req, nil, relay.RemoteErrors)
}
func (r *RemoteRelay) ReleaseSession(id string, to netip.AddrPort) (int, error) {
	var reply relay.ReleaseReply
	err := r.route(context.Background(), id, "release", netip.AddrPort{}, to, &reply)
	return reply.Packets, err
}

// MoveSessionAfterExport uses the ADR 0009 route endpoint, falling back to
// the existing /move only when an older relay's mux answers 404 or 405.
func (r *RemoteRelay) MoveSessionAfterExport(id string, from, to netip.AddrPort, epoch uint64) error {
	if !from.IsValid() {
		// The ADR 0009 route needs a source to drain; this is a route repair.
		return r.MoveSessionAtEpoch(id, from, to, epoch)
	}
	err := privateapi.Do(movediag.Copy(context.Background(), r.diagnosticContext), remoteClient(r.Client), r.URL, http.MethodPost, "/sessions/"+url.PathEscape(id)+"/move-after-export", r.routeRequest(from, to, epoch), nil, relay.RemoteErrors)
	if olderRelay(err) {
		return r.MoveSessionAtEpoch(id, from, to, epoch)
	}
	return err
}

func olderRelay(err error) bool {
	var response *privateapi.HTTPError
	return errors.As(err, &response) && (response.StatusCode == http.StatusNotFound || response.StatusCode == http.StatusMethodNotAllowed)
}

// ReleaseAfterExport uses the ADR 0009 endpoint. A relay without that route
// answers 404 or 405 from its mux (domain errors are 409), and only then is
// the hold released with the existing /release, which keeps the old limit.
// Uncertain and other errors are returned, never retried.
func (r *RemoteRelay) ReleaseAfterExport(id string, to netip.AddrPort, input map[uint32]relay.ConsumedInput) (relay.ReleaseReply, error) {
	var reply relay.ReleaseReply
	err := privateapi.Do(movediag.Copy(context.Background(), r.diagnosticContext), remoteClient(r.Client), r.URL, http.MethodPost, "/sessions/"+url.PathEscape(id)+"/release-after-export", relay.ExportReleaseRequest{ToOwner: r.toOwner, To: to, Input: input}, &reply, relay.RemoteErrors)
	if olderRelay(err) {
		held, err := r.ReleaseSession(id, to)
		return relay.ReleaseReply{Packets: held}, err
	}
	return reply, err
}

func (r *RemoteRelay) BeginReplay(ctx context.Context, id string, from netip.AddrPort, inbound map[uint32]uint64) (relay.ReplayPlan, error) {
	var reply relay.ReplayPlan
	err := privateapi.Do(ctx, remoteClient(r.Client), r.URL, http.MethodPost, "/sessions/"+url.PathEscape(id)+"/begin-replay", relay.ReplayRequest{FromOwner: r.fromOwner, From: from, Inbound: inbound}, &reply, relay.RemoteErrors)
	return reply, err
}

func (r *RemoteRelay) ReplaySession(ctx context.Context, id string, to netip.AddrPort) (relay.ReplayResult, error) {
	var reply relay.ReplayResult
	err := privateapi.Do(ctx, remoteClient(r.Client), r.URL, http.MethodPost, "/sessions/"+url.PathEscape(id)+"/replay", relay.ReplayRequest{ToOwner: r.toOwner, To: to}, &reply, relay.RemoteErrors)
	return reply, err
}

// ForgetSession cannot report errors through Relay's existing interface.
// Forget returns the transport result for applications that need it.
func (r *RemoteRelay) ForgetSession(id string) { _ = r.Forget(context.Background(), id) }
func (r *RemoteRelay) ForgetSessionTenure(ctx context.Context, lease sessionstore.Lease) error {
	err := privateapi.Do(ctx, remoteClient(r.Client), r.URL, http.MethodPost, "/sessions/"+url.PathEscape(lease.SessionID)+"/forget-tenure", lease, nil, relay.RemoteErrors)
	var response *privateapi.HTTPError
	if errors.As(err, &response) && (response.StatusCode == http.StatusNotFound || response.StatusCode == http.StatusMethodNotAllowed) {
		slog.Warn("relay tenure cleanup unavailable; skipping older relay", "status", response.StatusCode)
		return nil
	}
	return err
}
func (r *RemoteRelay) Forget(ctx context.Context, id string) error {
	return privateapi.Do(ctx, remoteClient(r.Client), r.URL, http.MethodDelete, "/sessions/"+url.PathEscape(id), nil, nil, relay.RemoteErrors)
}

// Pin the receiver before a multi-step enrollment. Every request in the
// exchange carries the same relay identity and authority that started it.
func (r *RemoteRelay) pinRoute(ctx context.Context, p *Plane, observed *relay.RelayStatus) (*RemoteRelay, error) {
	var epoch uint64
	if p != nil && p.restart != nil {
		lease, err := p.controlLease()
		if err != nil {
			return nil, err
		}
		epoch = lease.Epoch
	}
	if observed == nil {
		status, err := r.Status(ctx)
		if err != nil {
			return nil, err
		}
		observed = &status
	}
	fence := observed.RouteFence(epoch)
	if fence.RelayInstance == "" {
		return nil, ErrNotReady
	}
	pinned := *r
	pinned.routeFence = &fence
	return &pinned, nil
}

func (r *RemoteRelay) workerRoute(ctx context.Context, method, path string, req relay.WorkerRouteRequest) error {
	if r.routeFence == nil {
		pinned, err := r.pinRoute(ctx, nil, nil)
		if err != nil {
			return err
		}
		r = pinned
	}
	req.Fence = *r.routeFence
	return privateapi.Do(ctx, remoteClient(r.Client), r.URL, method, path, req, nil, relay.OwnerRouteErrors)
}
func (r *RemoteRelay) enrollInstance(ctx context.Context, addr netip.AddrPort, token string, owner sessionstore.OwnerID) error {
	return r.workerRoute(ctx, http.MethodPost, "/workers", relay.WorkerRouteRequest{Address: addr, Token: token, Owner: owner})
}
func (r *RemoteRelay) RegisterOwner(ctx context.Context, owner sessionstore.OwnerID, addr netip.AddrPort) error {
	return r.workerRoute(ctx, http.MethodPost, "/workers/inbound", relay.WorkerRouteRequest{Address: addr, Owner: owner})
}
func (r *RemoteRelay) RemoveOwner(ctx context.Context, owner sessionstore.OwnerID, addr netip.AddrPort) error {
	return r.workerRoute(ctx, http.MethodDelete, "/workers", relay.WorkerRouteRequest{Address: addr, Owner: owner})
}

func (r *RemoteRelay) Status(ctx context.Context) (relay.RelayStatus, error) {
	var reply relay.RelayStatus
	err := privateapi.Do(ctx, remoteClient(r.Client), r.URL, http.MethodGet, "/status", nil, &reply, relay.RemoteErrors)
	return reply, err
}

// RemoteHeartbeats adapts the existing worker fence/drop sequence to an
// explicit token acknowledgement. Only the call after ErrRejoinRequired sends
// the token, so receiving a challenge is never itself an acknowledgement.
// The worker serializes calls to Heartbeat.
type RemoteHeartbeats struct {
	Credential   WorkerCredential
	HTTPPort     uint16
	URL, Name    string
	Instance     string
	Client       *http.Client
	ObserveCycle func(uint64)
	cycle        *atomic.Uint64
	token        string
}

func (h *RemoteHeartbeats) Heartbeat(addr netip.AddrPort) error {
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	var reply HeartbeatReply
	client := h.Credential.WorkerClient(remoteClient(h.Client), h.Name)
	err := privateapi.Do(ctx, client, h.URL, http.MethodPost, "/private/workers/"+url.PathEscape(h.Name)+"/heartbeat", HeartbeatRequest{HTTPPort: h.HTTPPort, Address: addr, Token: h.token, Instance: h.Instance}, &reply, nil)
	if err != nil {
		return err
	}
	if h.ObserveCycle != nil {
		h.ObserveCycle(reply.DeathCycle)
	}
	if h.cycle != nil {
		h.cycle.Store(reply.DeathCycle)
	}
	if reply.Token != "" {
		h.token = reply.Token
		return mediaworker.ErrRejoinRequired
	}
	h.token = ""
	return nil
}

func diagnosticWorker(w Worker, ctx context.Context) Worker {
	if remote, ok := w.(*RemoteWorker); ok && movediag.ID(ctx) != "" {
		copy := *remote
		copy.diagnosticContext = ctx
		return &copy
	}
	return w
}
func diagnosticRelay(r Relay, ctx context.Context) Relay {
	if remote, ok := r.(*RemoteRelay); ok && movediag.ID(ctx) != "" {
		copy := *remote
		copy.diagnosticContext = ctx
		return &copy
	}
	return r
}

func (r *RemoteWorker) AgentControl(ctx context.Context, id string, message agentv2.ControlMessage) (agentv2.ControlReceipt, error) {
	var receipt agentv2.ControlReceipt
	err := privateapi.Do(ctx, remoteClient(r.Client), r.URL, http.MethodPost, "/sessions/"+url.PathEscape(id)+"/agent/control", message, &receipt, mediaworker.RemoteErrors)
	return receipt, err
}

// Refresh only the revision for a new command on this authenticated link.
func (r *RemoteRelay) refreshRoute(ctx context.Context, p *Plane) (*RemoteRelay, error) {
	next, err := r.pinRoute(ctx, p, nil)
	if err != nil {
		return nil, err
	}
	expected := *r.routeFence
	expected.Revision = next.routeFence.Revision
	if *next.routeFence != expected {
		return nil, ErrNotReady
	}
	return next, nil
}
