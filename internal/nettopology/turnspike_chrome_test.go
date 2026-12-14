//go:build linux && turnspike

package nettopology

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

//go:embed testdata/turnspike/caller.js
var carrierPage string

//go:embed testdata/turnspike/change.js
var changePage string

type coldAttempt struct {
	began   time.Time
	elapsed time.Duration
	err     error
}

func TestTurnSpikeChromeCarrier(t *testing.T) {
	scenario := os.Getenv("RELAIS_TURN_CASE")
	if scenario == "" {
		t.Skip("run through scripts/ci/chrome-turn-netns.sh")
	}
	require.NotEmpty(t, os.Getenv("RELAIS_DEMO_WEB"), "use the demo assets selected by chrome-turn-netns.sh")
	if strings.HasPrefix(scenario, "demo-") {
		runDemoCarrier(t, scenario)
		return
	}
	change := slices.Contains([]string{"healthy", "drop-checks", "drop-return"}, scenario)
	require.True(t, change || slices.Contains([]string{"port-change", "different-ip", "udp-blocked"}, scenario))
	prefix := os.Getenv("RELAIS_TURN_NS")
	require.NotEmpty(t, prefix)
	stunAddr := netip.MustParseAddrPort("192.0.2.10:3478")
	peer := netip.MustParseAddrPort("192.0.2.2:40001")
	if scenario == "different-ip" {
		peer = netip.MustParseAddrPort("192.0.2.4:40001")
	}
	var late *lateRelay
	var bindings []controlplane.RelayBinding
	if change {
		peer = netip.AddrPortFrom(peer.Addr(), 0)
		late = newLateRelay(t)
		bindings = append(bindings, late.binding())
	}
	f := startCarrier(t, prefix+"-inet", stunAddr, netip.MustParseAddrPort("192.0.2.11:0"), netip.MustParseAddrPort("10.89.2.2:0"), peer, homeIP, bindings...)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, "<!doctype html><body><script src='/cold-caller.js'></script><script src='/caller.js'></script></body>")
	})
	mux.HandleFunc("GET /caller.js", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/javascript")
		fmt.Fprint(w, changePage, "\n", carrierPage)
	})
	mux.Handle("GET /cold-caller.js", http.FileServer(http.Dir(os.Getenv("RELAIS_DEMO_WEB"))))
	var stateMu sync.Mutex
	var id string
	var progress bool
	var lastOK time.Time
	attempt := make(chan coldAttempt, 1)
	refused := make(chan error, 1)
	handler := f.handler()
	if change {
		noCheck := trialDuration(t, "RELAIS_TURN_NO_CHECK", 3*time.Second)
		outer := trialDuration(t, "RELAIS_TURN_OUTER", 5*time.Second)
		require.NoError(t, f.plane.SpikeTurnBounds(noCheck, outer, f.worker.SpikePendingCheck))
		t.Logf("TURN-origin bounds no-check=%s outer=%s", noCheck, outer)
		mux.Handle("/calls/", handler)
		mux.HandleFunc("GET /committed/{id}", func(w http.ResponseWriter, r *http.Request) {
			_, assignment, err := f.store.RelayOwner(r.Context(), r.PathValue("id"))
			if err != nil {
				http.Error(w, err.Error(), 409)
				return
			}
			fmt.Fprint(w, assignment.Generation, " ", assignment.Slot)
		})
		mux.HandleFunc("POST /change", func(w http.ResponseWriter, r *http.Request) {
			stateMu.Lock()
			call, ready := id, progress
			stateMu.Unlock()
			if !ready {
				http.Error(w, "cold A missing", 409)
				return
			}
			if err := late.start(r.Context(), f, "10.89.2.2:45486", netip.MustParseAddrPort("192.0.2.12:45486")); err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			generation, err := f.change(r.Context(), call, scenario, t.Logf)
			if err == nil && scenario == "drop-return" {
				// Remove the worker-namespace fault only after proving generation 2.
				// The named packet counter survives the flush for the shell gate.
				if output, e := exec.CommandContext(r.Context(), "nft", "flush", "chain", "ip", "trial", "egress").CombinedOutput(); e != nil {
					err = fmt.Errorf("restore R1 return path: %w: %s", e, output)
				} else {
					generation, err = f.retryCarrier(r.Context(), call)
				}
			}
			if err != nil {
				http.Error(w, err.Error(), 409)
				return
			}
			fmt.Fprint(w, generation)
		})
	}
	mux.HandleFunc("POST /calls", func(w http.ResponseWriter, r *http.Request) {
		b, e := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
		if e != nil {
			http.Error(w, e.Error(), 400)
			return
		}
		f.wire.mu.Lock()
		requests, replies, mapped := f.wire.stunRequests, f.wire.stunReplies, f.wire.stunMapped
		f.wire.mu.Unlock()
		t.Logf("at offer: STUN binding requests=%d replies=%d mapped=%v; eligible caller=192.0.2.2", requests, replies, mapped)
		if scenario == "udp-blocked" {
			assert.Zero(t, requests, "home NAT must drop caller UDP before it reaches STUN")
			assert.Zero(t, replies, "blocked caller received a STUN reply")
		} else {
			assert.Positive(t, replies, "STUN must answer discovery before offer admission")
		}
		peers, e := mediaworker.SpikeOfferPeers(string(b), homeIP)
		if e != nil {
			refused <- e
			http.Error(w, e.Error(), 422)
			return
		}
		if len(peers) != 1 || !change && udpTuple(peers[0]).String() != "192.0.2.2:40000" ||
			change && (udpTuple(peers[0]).Port() < 40010 || udpTuple(peers[0]).Port() > 40019) {
			http.Error(w, fmt.Sprintf("unexpected STUN-mapped candidate %v", peers), 400)
			return
		}
		t.Logf("permission peer=%s", peers[0])
		r.Body = io.NopCloser(bytes.NewReader(b))
		answer := httptest.NewRecorder()
		handler.ServeHTTP(answer, r)
		call := strings.TrimPrefix(answer.Header().Get("Location"), "/calls/")
		stateMu.Lock()
		id = call
		stateMu.Unlock()
		for k, v := range answer.Header() {
			w.Header()[k] = v
		}
		began := time.Now() // Control committed the answer, ready for signaling.
		if answer.Code == 201 {
			result, e := f.worker.CommitCarrierAnswer(call)
			if e != nil {
				http.Error(w, e.Error(), 500)
				return
			}
			go func() {
				err := result.Wait(t.Context())
				attempt <- coldAttempt{began, time.Since(began), err}
			}()
		}
		w.WriteHeader(answer.Code)
		_, _ = w.Write(answer.Body.Bytes())
	})
	mux.HandleFunc("POST /observe/calls/{id}/media-progress", func(w http.ResponseWriter, r *http.Request) {
		var a struct {
			Generation *int
			MIDs       []string `json:"decoded_mids"`
		}
		err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&a)
		stateMu.Lock()
		defer stateMu.Unlock()
		if err != nil || a.Generation == nil || *a.Generation != 0 || id == "" || r.PathValue("id") != id {
			http.Error(w, "invalid initial A report", 400)
			return
		}
		tracks, err := f.worker.RelayDelivery(r.Context(), id, 0)
		slices.Sort(a.MIDs)
		if err != nil || len(tracks.Required) != 2 || !slices.Equal(a.MIDs, tracks.Required) {
			http.Error(w, "decoded MIDs differ from worker tracks", 409)
			return
		}
		progress = true
		w.WriteHeader(204)
	})
	mux.HandleFunc("POST /cut", func(w http.ResponseWriter, r *http.Request) {
		stateMu.Lock()
		defer stateMu.Unlock()
		if !progress {
			http.Error(w, "no A report", 409)
			return
		}
		f.cut.mu.Lock()
		f.cut.active = true
		f.cut.mu.Unlock()
		// Let any response already forwarded to the worker finish on its ordered reader.
		time.Sleep(100 * time.Millisecond)
		selected, clock := f.worker.SpikeConsent(id)
		if selected != peer || clock.IsZero() {
			http.Error(w, "unexpected selected worker peer or consent clock", 409)
			return
		}
		lastOK = clock
		w.WriteHeader(204)
	})

	mux.HandleFunc("GET /stopped", func(w http.ResponseWriter, r *http.Request) {
		if f.worker.SessionCount() != 0 {
			http.Error(w, "worker has a live session", 409)
			return
		}
		w.WriteHeader(204)
	})

	query := url.Values{"allocation": {f.public.String()}, "scenario": {scenario}, "stun": {stunAddr.String()}}
	err := runCarrierPage(t, prefix, mux, query)
	f.wire.mu.Lock()
	trace := f.wire.trace
	peerChecks, lastMedia, deleted := f.wire.peerChecks, f.wire.lastMedia, f.wire.deleted
	f.wire.mu.Unlock()
	f.cut.mu.Lock()
	bridgePeer, drops, answers, lastAnswer := f.cut.bridgePeer, f.cut.dropped, f.cut.answered, f.cut.lastAnswered
	f.cut.mu.Unlock()
	if change {
		t.Logf("TURN caller IP=%s checks=%d last bridge peer=%s", peer.Addr(), peerChecks, bridgePeer)
	} else {
		t.Logf("TURN peer=%s checks=%d trace=%+v bridgePeer=%s dropped-worker-success=%d answered-Chrome=%d", peer, peerChecks, trace, bridgePeer, drops, answers)
	}
	require.NoError(t, err)
	if scenario == "udp-blocked" {
		select {
		case err := <-refused:
			require.ErrorIs(t, err, mediaworker.ErrSpikeNoPeer)
		default:
			t.Fatal("missing admission refusal")
		}
		require.Zero(t, f.worker.SessionCount())
		return
	}
	var result coldAttempt
	select {
	case result = <-attempt:
	case <-time.After(time.Second):
		t.Fatal("no nomination outcome")
	}
	t.Logf("nomination elapsed=%v outcome=%v", result.elapsed, result.err)
	require.Positive(t, peerChecks, "checks must arrive from the translated caller on the allocation socket")
	if scenario == "different-ip" {
		const releaseLimit = 4*time.Second + 500*time.Millisecond
		releaseAt := deleted.Sub(result.began)
		t.Logf("TURN server deletion after answer=%v, attempt finished=%v, limit=%v", releaseAt, result.elapsed, releaseLimit)
		var abandon *mediaworker.CarrierAbandon
		require.ErrorAs(t, result.err, &abandon)
		require.Equal(t, id, abandon.CallID)
		require.GreaterOrEqual(t, result.elapsed, 4*time.Second)
		require.Less(t, result.elapsed, releaseLimit, "4s deadline plus scheduling/release margin")
		require.False(t, bridgePeer.IsValid(), "TURN must deny the other source IP")
		require.Zero(t, f.worker.SessionCount())
		require.Zero(t, f.server.AllocationCount(), "TURN server still owns the allocation")
		require.GreaterOrEqual(t, releaseAt, 4*time.Second)
		require.Less(t, releaseAt, releaseLimit)
		return
	}
	require.NoError(t, result.err)
	if change {
		f.requireRelease(t, id)
		return
	}
	trace.requireTransition(t)
	require.Equal(t, peer, bridgePeer)
	stateMu.Lock()
	clock, gotA := lastOK, progress
	stateMu.Unlock()
	require.True(t, gotA)
	require.False(t, clock.IsZero())
	require.GreaterOrEqual(t, drops, 3)
	require.GreaterOrEqual(t, answers, 2)
	require.Greater(t, lastAnswer.Sub(clock), 20*time.Second)
	require.Greater(t, lastMedia.Sub(clock), 27*time.Second, "media must continue during the unilateral loss")
	require.LessOrEqual(t, lastMedia.Sub(clock), 31*time.Second)
	require.Zero(t, f.worker.SessionCount())
	t.Logf("last TURN RTP %+v after authenticated worker consent, last Chrome check answered at %+v", lastMedia.Sub(clock), lastAnswer.Sub(clock))
}

func runCarrierPage(t *testing.T, prefix string, mux http.Handler, query url.Values) error {
	t.Helper()
	var page *httptest.Server
	require.NoError(t, withNamespace(prefix+"-chrome", func() error {
		page = httptest.NewUnstartedServer(mux)
		return nil
	}))
	page.StartTLS()
	defer page.Close()
	binary, err := os.Executable()
	require.NoError(t, err)
	// The browser driver also runs in the caller namespace, with its own
	// ephemeral DevTools port and profile. The page's TLS listener lives there.
	cmd := exec.CommandContext(t.Context(), "ip", "netns", "exec", prefix+"-chrome", binary, "-test.run=^TestTurnSpikeBrowserProcess$", "-test.v", "-test.timeout=135s")
	// This test binary runs one scenario and launches no other subprocesses.
	// Adopt orphaned Chrome helpers so their exit can be proven after cmd.Wait.
	require.NoError(t, unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0))
	profile, err := os.MkdirTemp("", "relais-turn-chrome-")
	require.NoError(t, err)
	cmd.SysProcAttr = &unix.SysProcAttr{Setpgid: true}
	cmd.Env = append(os.Environ(), "RELAIS_TURN_PROFILE="+profile, "RELAIS_TURN_PAGE="+page.URL+"?"+query.Encode())
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err = cmd.Start(); err != nil {
		t.Fatal(errors.Join(err, os.RemoveAll(profile))) // no browser was started
	}
	group := cmd.Process.Pid
	err = cmd.Wait()
	exitCtx, stop := context.WithTimeout(context.Background(), 8*time.Second)
	defer stop()
	err = errors.Join(err, removeBrowserProfile(exitCtx, group, profile, t.Logf))
	return err
}

func trialDuration(t *testing.T, name string, fallback time.Duration) time.Duration {
	t.Helper()
	if value := os.Getenv(name); value != "" {
		duration, err := time.ParseDuration(value)
		require.NoError(t, err)
		return duration
	}
	return fallback
}

func TestTurnSpikeBrowserProcess(t *testing.T) {
	page := os.Getenv("RELAIS_TURN_PAGE")
	if page == "" {
		t.Skip("caller namespace subprocess")
	}
	// Match namespace inodes before starting an installed browser.
	current, err := os.Stat("/proc/self/ns/net")
	require.NoError(t, err)
	caller, err := os.Stat(filepath.Join("/run/netns", os.Getenv("RELAIS_TURN_NS")+"-chrome"))
	require.NoError(t, err)
	require.True(t, os.SameFile(current, caller), "Chrome must run in the caller namespace")
	binary := os.Getenv("RELAIS_CHROME")
	require.NotEmpty(t, binary)
	profile := os.Getenv("RELAIS_TURN_PROFILE")
	require.NotEmpty(t, profile, "the parent owns the Chrome profile")
	opts := append(chromedp.DefaultExecAllocatorOptions[:], chromedp.ExecPath(binary), chromedp.UserDataDir(profile), chromedp.NoSandbox,
		chromedp.Flag("use-fake-device-for-media-stream", true),
		chromedp.Flag("use-fake-ui-for-media-stream", true),
		chromedp.Flag("autoplay-policy", "no-user-gesture-required"),
		chromedp.Flag("ignore-certificate-errors", true),
		chromedp.Flag("remote-debugging-port", "0"),
	)
	ctx, cancel := chromedp.NewExecAllocator(t.Context(), opts...)
	defer cancel()
	ctx, closeBrowser := chromedp.NewContext(ctx)
	defer closeBrowser()
	defer func() {
		if chromedp.FromContext(ctx).Browser != nil {
			shutdown, done := context.WithTimeout(ctx, 3*time.Second)
			defer done()
			if err := chromedp.Cancel(shutdown); err != nil {
				t.Logf("Chrome graceful close: %v", err)
			}
		}
	}()
	require.NoError(t, chromedp.Run(ctx, chromedp.Navigate(page)))
	if strings.HasPrefix(os.Getenv("RELAIS_TURN_CASE"), "demo-") {
		require.NoError(t, chromedp.Run(ctx, chromedp.Evaluate(demoBrowserGate, nil)))
	}
	// Stream snapshots as they arrive so failed and interrupted cases retain evidence.
	dest := filepath.Join(os.Getenv("RELAIS_TURN_ARTIFACTS"), os.Getenv("RELAIS_TURN_CASE")+os.Getenv("RELAIS_TURN_TRIAL")+"-getStats.jsonl")
	log, err := os.Create(dest)
	require.NoError(t, err)
	defer log.Close()
	deadline := time.Now().Add(115 * time.Second)
	var lastSample json.RawMessage
	for time.Now().Before(deadline) {
		var g struct {
			Done    bool
			Error   string
			Samples []json.RawMessage
		}
		require.NoError(t, chromedp.Run(ctx, chromedp.Evaluate("({done:gate.done,error:gate.error,samples:gate.samples.splice(0)})", &g)))
		for _, sample := range g.Samples {
			require.NoError(t, json.NewEncoder(log).Encode(sample))
			var header struct{ Event string }
			require.NoError(t, json.Unmarshal(sample, &header))
			if header.Event != "" {
				t.Logf("Chrome: %s", sample)
			} else {
				lastSample = sample
			}
		}
		if g.Done {
			if g.Error != "" && lastSample != nil {
				t.Logf("last Chrome stats: %s", lastSample)
			}
			require.Empty(t, g.Error)
			return
		}
		time.Sleep(time.Second)
	}
	t.Fatal("browser page timed out")
}
