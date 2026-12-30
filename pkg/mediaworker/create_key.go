package mediaworker

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/relaishq/relais/internal/loglimit"
	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/pkg/sessionstore"
)

// CreateRetryWindow is measured from key issuance, including time spent in admission.
const CreateRetryWindow = time.Minute

// maxCreateResults bounds retained answers and in-flight commands per worker.
const maxCreateResults = 1024

const scopedCreatePrefix = "create:k1."

// IsScopedCreateKey distinguishes keyed commands from legacy placement markers.
func IsScopedCreateKey(key string) bool { return strings.HasPrefix(key, scopedCreatePrefix) }

var (
	ErrControlAdmission = errors.New("mediaworker: store profile requires a reserved create from control")
	ErrCreateConflict   = errors.New("mediaworker: create key does not match request")
	ErrCreateExpired    = errors.New("mediaworker: create key expired")
	ErrCreatePending    = errors.New("mediaworker: create result pending")
	ErrCreateAbsent     = errors.New("mediaworker: original instance refuses this expired, unknown create")
	ErrCreateFailed     = errors.New("mediaworker: create completed without a session")
	ErrCreateRecovered  = errors.New("mediaworker: create settled by recovery; original answer unavailable")
	ErrCreateCapacity   = errors.New("mediaworker: create result cache full")
	// ErrCarrierUnavailable proves that a carrier create claimed no session.
	ErrCarrierUnavailable = errors.New("mediaworker: no usable TURN allocation")
)

// NewCreateKey issues an opaque reservation. Its immutable timestamp lets a
// worker reject a delayed command even after discarding the retained answer.
func NewCreateKey() string {
	var nonce [16]byte
	_, _ = rand.Read(nonce[:])
	return scopedCreatePrefix + strconv.FormatInt(time.Now().UnixMilli(), 16) + "-" + hex.EncodeToString(nonce[:])
}

func CreateKeyExpiry(key string) (time.Time, error) {
	expiry, err := parseCreateExpiry(key)
	if err == nil && expiry.After(time.Now().Add(CreateRetryWindow+time.Second)) {
		return time.Time{}, ErrCreateConflict
	}
	return expiry, err
}

func parseCreateExpiry(key string) (time.Time, error) {
	stamp, nonce, ok := strings.Cut(strings.TrimPrefix(key, scopedCreatePrefix), "-")
	ms, err := strconv.ParseInt(stamp, 16, 64)
	if !ok || !IsScopedCreateKey(key) || len(stamp) > 12 || err != nil || ms <= 0 || len(nonce) != 32 {
		return time.Time{}, ErrCreateConflict
	}
	if _, err := hex.DecodeString(nonce); err != nil {
		return time.Time{}, ErrCreateConflict
	}
	return time.UnixMilli(ms).Add(CreateRetryWindow), nil
}

type CreateLookup struct {
	// RecoverTenure requests ownership evidence after the signaling answer expires.
	RecoverTenure bool   `json:"recover_tenure,omitempty"`
	Instance      string `json:"instance"`
	Reservation   string `json:"reservation"`
	Binding       string `json:"binding"`
}

type workerCreate struct {
	lookup  CreateLookup
	offer   [sha256.Size]byte
	carrier bool
	slot    string
	expires time.Time
	done    bool
	reply   CreateReply
	err     error
}

type createResults struct {
	latest   time.Time
	mu       sync.Mutex
	entries  map[string]*workerCreate
	failures loglimit.Lines
}

// The worker must continue refusing expired commands after a backward clock
// step, including keys whose entries have already been pruned. Caller holds mu.
func (c *createResults) now() time.Time {
	if now := time.Now().Round(0); now.After(c.latest) {
		c.latest = now
	}
	return c.latest
}

func (q CreateLookup) deadline() (time.Time, error) {
	if len(q.Binding) != 2*sha256.Size {
		return time.Time{}, ErrCreateConflict
	}
	return parseCreateExpiry(q.Reservation)
}

func (e *workerCreate) result(q CreateLookup) (CreateReply, error) {
	if e == nil {
		return CreateReply{}, ErrCreatePending
	}
	if e.lookup != q {
		return CreateReply{}, ErrCreateConflict
	}
	if !e.done {
		return CreateReply{}, ErrCreatePending
	}
	return e.reply, e.err
}

// LookupCreate is read-only, including when a delayed create has not arrived yet.
func (w *Worker) LookupCreate(_ context.Context, q CreateLookup) (CreateReply, error) {
	w.creates.mu.Lock()
	defer w.creates.mu.Unlock()
	// Only the original process can attest to commands it never received.
	if q.Instance != w.instance {
		return CreateReply{}, ErrCreatePending
	}
	recoverTenure := q.RecoverTenure
	q.RecoverTenure = false // observation mode is not part of the create binding
	expiry, err := q.deadline()
	if err != nil {
		return CreateReply{}, err
	}
	e := w.creates.entries[q.Reservation]
	if w.creates.now().Before(expiry) {
		reply, err := e.result(q)
		if recoverTenure {
			reply.Answer = ""
		}
		return reply, err
	}
	if e == nil {
		return CreateReply{}, ErrCreateAbsent
	}
	if e.lookup != q {
		return CreateReply{}, ErrCreateConflict
	}
	if !e.done {
		return CreateReply{}, ErrCreatePending
	}
	if e.err != nil {
		return CreateReply{}, e.err
	}
	if recoverTenure {
		return CreateReply{ID: e.reply.ID, Lease: e.reply.Lease}, nil
	}
	return CreateReply{}, ErrCreateExpired
}

type createReservationReader interface {
	HasPendingCreate(context.Context, sessionstore.ControlLease, string) (bool, error)
	CreateRecord(context.Context, sessionstore.ControlLease, string, string, bool) (json.RawMessage, *sessionstore.WakeReservation, error)
}

// A caller-supplied key alone grants no authority. The deployment record binds
// the reservation to this installation before any session-slot effect.
func (w *Worker) checkReservedCreate(ctx context.Context, req CreateRequest, offer [sha256.Size]byte) error {
	store, supported := w.cfg.Relay.Owners.(createReservationReader)
	if !supported {
		return ErrControlAdmission
	}
	raw, _, err := store.CreateRecord(ctx, req.Authority, req.Reservation, req.Binding, false)
	if err != nil {
		return err
	}
	var row struct {
		OfferDigest                          string `json:"offer_digest"`
		Address                              netip.AddrPort
		Carrier                              bool
		Instance, Binding, Slot, Disposition string
	}
	if len(raw) == 0 || json.Unmarshal(raw, &row) != nil || row.Disposition != "" ||
		row.OfferDigest != hex.EncodeToString(offer[:]) || row.Instance != req.Instance || row.Address != req.Target || row.Binding != req.Binding || row.Slot != req.RelaySlot || row.Carrier != (req.Carrier != nil) {
		return ErrControlAdmission
	}
	ok, err := store.HasPendingCreate(ctx, req.Authority, req.Reservation)
	if err == nil && !ok {
		return ErrControlAdmission
	}
	return err
}

// createStepError names the create step that failed, for the log line only.
type createStepError struct {
	err  error
	step string
}

func (e *createStepError) Error() string { return e.err.Error() }
func (e *createStepError) Unwrap() error { return e.err }

// createFailureReason returns a fixed word: the error text can hold session
// IDs and addresses. deploy/aws/README.md explains each word.
func createFailureReason(err error) string {
	switch {
	case errors.Is(err, ErrClosed):
		return "closed"
	case errors.Is(err, ErrNotEstablished):
		return "not_ready"
	case errors.Is(err, ErrRelayUnsupported):
		return "relay_unsupported"
	case errors.Is(err, ErrNoCarrierCandidate):
		return "no_carrier_candidate"
	case errors.Is(err, ErrTooManyCarrierPeers):
		return "too_many_carrier_peers"
	}
	var failed *createStepError
	if errors.As(err, &failed) {
		return failed.step
	}
	return "internal"
}

func (w *Worker) CreateKeyed(ctx context.Context, req CreateRequest) (CreateReply, error) {
	q := CreateLookup{Instance: req.Instance, Reservation: req.Reservation, Binding: req.Binding}
	offer := sha256.Sum256([]byte(req.Offer))
	c := &w.creates
	var dispatchErr error
	if req.Carrier != nil && (w.cfg.Relay == nil || !w.cfg.Relay.DialOut || !w.linkReady.Load() || req.Authority.Holder == "") {
		return CreateReply{}, ErrControlAdmission
	}
	if w.cfg.StoreProfile || req.Carrier != nil {
		if req.Authority.Holder == "" {
			return CreateReply{}, ErrControlAdmission
		}
		c.mu.Lock()
		cached := c.entries[q.Reservation] != nil
		c.mu.Unlock()
		if !cached {
			dispatchErr = w.checkReservedCreate(ctx, req, offer)
		}
	}
	c.mu.Lock()
	expiry, err := q.deadline()
	if err != nil {
		c.mu.Unlock()
		return CreateReply{}, err
	}
	now := c.now()
	if !now.Before(expiry) {
		c.mu.Unlock()
		return CreateReply{}, ErrCreateExpired
	}
	if expiry.After(now.Add(CreateRetryWindow+time.Second)) || req.Instance != w.instance || (req.Carrier == nil || req.Target.IsValid()) && (!req.Target.IsValid() || req.Target != w.LocalAddr()) {
		c.mu.Unlock()
		return CreateReply{}, ErrCreateConflict
	}
	if e := c.entries[q.Reservation]; e != nil {
		defer c.mu.Unlock()
		if e.offer != offer || e.slot != req.RelaySlot || e.carrier != (req.Carrier != nil) {
			return CreateReply{}, ErrCreateConflict
		}
		return e.result(q)
	}
	// Another request can finish and promote this reservation during the
	// store read. Its exact cached receipt above also settles that race.
	if dispatchErr != nil {
		c.mu.Unlock()
		return CreateReply{}, dispatchErr
	}
	if c.entries == nil {
		c.entries = make(map[string]*workerCreate)
	}
	for k, e := range c.entries {
		if e.done && !now.Before(e.expires) {
			delete(c.entries, k)
		}
	}
	if len(c.entries) >= maxCreateResults {
		c.mu.Unlock()
		return CreateReply{}, ErrCreateCapacity
	}
	e := &workerCreate{lookup: q, offer: offer, slot: req.RelaySlot, carrier: req.Carrier != nil, expires: expiry}
	c.entries[q.Reservation] = e
	c.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ownershipTimeout)
	defer cancel()
	ctx = sessionstore.WithCreateReservation(ctx, req.Reservation)
	var lease sessionstore.Lease
	var id, answer string
	if req.Carrier != nil {
		id, answer, lease, err = w.createAuthorizedCarrier(ctx, req.Offer, *req.Carrier, publicCarrierIPv4, carrierLoopback, req.Authority)
	} else {
		id, answer, err = w.admitSession(ctx, req.Offer, req.RelaySlot, func(l sessionstore.Lease) { lease = l })
	}
	// The worker has returned and can no longer install a session for this
	// command. Give stored failures their own wire code, distinct from a
	// lost HTTP reply or a transport deadline.
	refused := errors.Is(err, ErrDraining) || errors.Is(err, ErrUnsupportedOffer)
	if err != nil && (errors.Is(err, privateapi.ErrUncertain) || !refused) {
		// Control learns only create_failed, so the cause is named here.
		cause := createFailureReason(err)
		defer func() { c.failures.Print("warning: session create failed reason=" + cause) }() // after the reply is stored
		result := ErrCreateFailed
		if errors.Is(err, ErrCarrierUnavailable) {
			result = ErrCarrierUnavailable
		}
		err = fmt.Errorf("%w: %v", result, err)
	}
	reply := CreateReply{ID: id, Answer: answer, Lease: lease}
	c.mu.Lock()
	e.done, e.reply, e.err = true, reply, err
	c.mu.Unlock()
	return reply, err
}
