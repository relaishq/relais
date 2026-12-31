// Package activation owns the private, pre-lease reservation and local runtime start.
package activation

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
)

type Reserver interface {
	CreateRecorded(context.Context, string) (bool, error)
	AbandonWake(context.Context, sessionstore.WakeReservation) error
	ReserveWake(context.Context, sessionstore.WakeRequest, time.Duration) (sessionstore.WakeReservation, error)
	WakeState(context.Context) (generation string, committedIdle bool, err error)
}

type Driver interface {
	EnsureRunning(context.Context, string) error
}

// LocalDriver starts the same supervisor unit on every request for a generation.
// The service manager coalesces active and queued starts even across launcher restarts.
type LocalDriver struct {
	stopUnits        []string
	memberUnits      []string
	launchGeneration func(context.Context) (string, error)
}

// Worker, relay and relay stop unit instances have stable names across deployment generations.
// systemd coalesces starts with the old process until that unit finishes stopping.
// A stopped relay member exits once a request withdraws its proposal.
func NewLocalDriver(workers, relays, relayStops []string, generation func(context.Context) (string, error)) (LocalDriver, error) {
	driver := LocalDriver{launchGeneration: generation}
	for kind, names := range map[string][]string{"worker": workers, "relay": relays, "relay stop": relayStops} {
		if err := checkUnitNames(kind, names); err != nil {
			return LocalDriver{}, err
		}
	}
	for _, name := range relays {
		driver.memberUnits = append(driver.memberUnits, "relais-relay@"+name+".service")
	}
	for _, name := range relayStops {
		driver.stopUnits = append(driver.stopUnits, "relais-relay-stop@"+name+".service")
	}
	for _, name := range workers {
		driver.memberUnits = append(driver.memberUnits, "relais-worker@"+name+".service")
	}
	return driver, nil
}

var unitName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)

func checkUnitNames(kind string, names []string) error {
	for _, name := range names {
		if !unitName.MatchString(name) {
			return fmt.Errorf("invalid idle %s unit instance %q", kind, name)
		}
	}
	return nil
}

func (d LocalDriver) EnsureRunning(ctx context.Context, generation string) error {
	// A relay stop program works under an open proposal. Only this start brings
	// back one that exited there, so it does not wait for the launch generation.
	if err := StartUnits(ctx, append([]string{"relais-control@" + generation + ".service"}, d.stopUnits...)...); err != nil || len(d.memberUnits) == 0 {
		return err
	}
	current, err := d.launchGeneration(ctx)
	if err != nil || current != generation {
		return err
	}
	return StartUnits(ctx, d.memberUnits...)
}

// EnsureMembers starts the units on a host that does not run control. The
// caller has just read the gate. A stop program works under an open proposal,
// and the other members start only without one.
func (d LocalDriver) EnsureMembers(ctx context.Context, proposed bool) error {
	units := d.stopUnits
	if !proposed {
		units = slices.Concat(units, d.memberUnits)
	}
	if len(units) == 0 {
		return nil
	}
	return StartUnits(ctx, units...)
}

// StartUnits asks systemd to start units and does not wait for them.
func StartUnits(ctx context.Context, units ...string) error {
	_, err := systemctl(ctx, append([]string{"start", "--no-block", "--no-ask-password", "--"}, units...)...)
	return err
}

func systemctl(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "systemctl", args...)
	// The local system manager needs only the unit name. Keep the activation
	// process's store credentials out of the child and its diagnostics.
	cmd.Env = []string{"LC_ALL=C"}
	out, err := cmd.Output() // ExitError retains bounded stderr.
	return strings.TrimSpace(string(out)), err
}

type RecordQuery struct {
	Key string `json:"key"`
}
type RecordStatus struct {
	Recorded *bool `json:"recorded"`
}

// Health states that only activation has the evidence for.
const (
	IntentionallyIdle = "intentionally_idle"
	CannotActivate    = "cannot_activate"
	// Unknown makes no claim about why control is absent.
	Unknown = "unknown"
)

type Health struct {
	State string `json:"state"`
}

// launchRecord wraps the driver and keeps the last generation whose start the
// service manager refused. An unknown outcome changes nothing, and a launch that
// began before the last decided one cannot replace its outcome.
type launchRecord struct {
	Driver
	mu      sync.Mutex
	started uint64
	decided uint64
	refused string
}

func (d *launchRecord) EnsureRunning(ctx context.Context, generation string) error {
	d.mu.Lock()
	d.started++
	launch := d.started
	d.mu.Unlock()
	err := d.Driver.EnsureRunning(ctx, generation)
	refused := StartRefused(err)
	d.mu.Lock()
	defer d.mu.Unlock()
	if launch > d.decided && (err == nil || refused) {
		d.decided, d.refused = launch, ""
		if refused {
			d.refused = generation
		}
	}
	return err
}

func (d *launchRecord) refusedStart(generation string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return generation != "" && d.refused == generation
}

// StartRefused reports a typed refusal from the service manager: systemctl
// exits 3 to 6 for a job type, permission, missing unit or unit file error.
// Exit 1 also covers a lost reply to an accepted start, so it proves nothing.
func StartRefused(err error) bool {
	var exit *exec.ExitError
	return errors.As(err, &exit) && exit.ExitCode() >= 3 && exit.ExitCode() <= 6
}

type Request struct {
	Request  sessionstore.WakeRequest `json:"request"`
	Deadline time.Time                `json:"deadline"`
}

func Handler(store Reserver, driver Driver) http.Handler {
	return handler(store, &launchRecord{Driver: driver}, nil)
}

func handler(store Reserver, driver *launchRecord, wake chan<- struct{}) http.Handler {
	mux := http.NewServeMux()
	slots := make(chan struct{}, sessionstore.MaxWakeReservations)
	// A saturated launch queue must still distinguish an existing worker effect
	// from the first use of a prepared key. This read cannot reserve or launch.
	reads := make(chan struct{}, sessionstore.MaxWakeReservations)
	mux.HandleFunc("POST /private/wake-status", func(w http.ResponseWriter, r *http.Request) {
		var in RecordQuery
		if !privateapi.Read(w, r, &in) {
			return
		}
		if _, err := mediaworker.CreateKeyExpiry(in.Key); err != nil {
			privateapi.Error(w, err, mediaworker.RemoteErrors)
			return
		}
		select {
		case reads <- struct{}{}:
			defer func() { <-reads }()
		default:
			writeQuota(w)
			return
		}
		recorded, err := store.CreateRecorded(r.Context(), in.Key)
		if err != nil {
			http.Error(w, "create status unavailable", http.StatusServiceUnavailable)
			return
		}
		privateapi.Write(w, RecordStatus{Recorded: &recorded})
	})
	mux.HandleFunc("GET /private/wake-health", func(w http.ResponseWriter, r *http.Request) {
		generation, idle, err := store.WakeState(r.Context())
		if err != nil {
			http.Error(w, "wake state unavailable", http.StatusServiceUnavailable)
			return
		}
		state := Unknown
		switch {
		case idle:
			state = IntentionallyIdle
		case driver.refusedStart(generation):
			state = CannotActivate
		}
		privateapi.Write(w, Health{State: state})
	})
	mux.HandleFunc("POST /private/wake", func(w http.ResponseWriter, r *http.Request) {
		var in Request
		if !privateapi.Read(w, r, &in) {
			return
		}
		expiry, err := mediaworker.CreateKeyExpiry(in.Request.ID)
		if err != nil {
			privateapi.Error(w, err, mediaworker.RemoteErrors)
			return
		}
		if !time.Now().Before(expiry) {
			privateapi.Error(w, mediaworker.ErrCreateExpired, mediaworker.RemoteErrors)
			return
		}
		ttl := min(10*time.Second, time.Until(in.Deadline), time.Until(expiry))
		if ttl < time.Millisecond {
			http.Error(w, "deadline", http.StatusServiceUnavailable)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), ttl)
		defer cancel()
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			writeQuota(w)
			return
		}
		res, err := store.ReserveWake(ctx, in.Request, ttl)
		// Even a failed reply can follow a committed reservation. Notify only
		// after the store call, independently of this HTTP request's lifetime.
		select {
		case wake <- struct{}{}:
		default:
		}
		if err != nil {
			switch {
			case errors.Is(err, sessionstore.ErrWakeConflict):
				err = mediaworker.ErrCreateConflict
			case errors.Is(err, sessionstore.ErrWakeCapacity):
				writeQuota(w)
				return
			default:
				log.Printf("activation wake store reservation failed: kind=%s", storeErrorKind(err))
			}
			privateapi.Error(w, err, mediaworker.RemoteErrors)
			return
		}
		if err := driver.EnsureRunning(ctx, res.Generation); err != nil {
			logDriverFailure("activation", err)
			if err := store.AbandonWake(ctx, res); err != nil {
				privateapi.Error(w, mediaworker.ErrCreatePending, mediaworker.RemoteErrors)
				return
			}
			http.Error(w, "runtime unavailable", http.StatusServiceUnavailable)
			return
		}
		privateapi.Write(w, res)
	})
	return mux
}

// A refused reservation has no retained worker outcome.
func writeQuota(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusTooManyRequests)
	privateapi.Write(w, privateapi.Failure{Code: "at_capacity", Message: "wake admission quota reached"})
}

func logDriverFailure(source string, err error) {
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		log.Printf("%s driver failed: exit_status=%d stderr=%q", source, exit.ExitCode(), exit.Stderr[:min(len(exit.Stderr), 1024)])
	} else {
		// The local driver also reads the launch generation from the store.
		log.Printf("%s driver failed without an exit status: kind=%s", source, storeErrorKind(err))
	}
}

func storeErrorKind(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, sessionstore.ErrTransient):
		return "transient"
	default:
		return "other"
	}
}
