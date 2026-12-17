//go:build turnspike

package callharness

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/sdp/v3"
	"github.com/pion/stun/v4"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

type d1Gaps [2]time.Duration // audio, video

func d1Window(t *testing.T, r *Report, start, end time.Duration) (out d1Gaps) {
	t.Helper()
	for idx, kind := range []string{"audio", "video"} {
		tr := r.Track(kind)
		for i, at := range tr.Arrivals {
			if i > 0 && at >= start && at < end {
				out[idx] = max(out[idx], at-tr.Arrivals[i-1])
			}
		}
		require.Positive(t, out[idx], kind)
	}
	return
}

func d1Change(t *testing.T, fault string, impairments ...[4]*spikeImpair) (base, change d1Gaps) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 23*time.Second)
	defer cancel()
	success := fault == "success" || fault == "slow-nomination" || fault == "impaired"
	var filter spikeBridgeFilter
	if len(impairments) > 0 {
		filter = func(b []byte, p netip.AddrPort, out bool, deliver func([]byte, netip.AddrPort)) {
			idx := 0
			if out {
				idx = 1
			}
			impairments[0][idx].put(b, p, deliver)
		}
	}
	store, s, w, p, target, r1api, slot := spikeChangeFixture(t, ctx, true, filter)
	var mu sync.Mutex
	answers := map[string]string{}
	handler := p.Handler()
	var withheld atomic.Uint64
	h := spikeCaller(t, s, http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		// Sample the real worker's restart answers. Leave the caller's SSE stream untouched.
		if strings.HasSuffix(r.URL.Path, "/ice-restart") {
			g := r.URL.Query().Get("generation")
			if fault == "late-no-A" && g == "1" {
				time.Sleep(2350 * time.Millisecond)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, r)
			mu.Lock()
			answers[g] = rec.Body.String()
			mu.Unlock()
			for k, v := range rec.Header() {
				rw.Header()[k] = v
			}
			rw.WriteHeader(rec.Code)
			_, _ = rw.Write(rec.Body.Bytes())
			return
		}
		if fault == "late-no-A" && strings.HasSuffix(r.URL.Path, "/media-progress") {
			// Only withhold the generation-one acknowledgement.
			mu.Lock()
			recovering := answers["2"] != ""
			mu.Unlock()
			if !recovering {
				withheld.Add(1)
				rw.WriteHeader(http.StatusConflict)
				return
			}
		}
		handler.ServeHTTP(rw, r)
	}))
	call, e := h.Dial(ctx, CallOptions{Video: true, RelayChange: true, MediaProgress: true, SRTPDiagnostics: true})
	require.NoError(t, e)
	pc := call.pc
	spikePair(t, call, s.public, "relay")
	require.False(t, call.answer.ICELite)
	initial, initialAt, e := store.RelayOwner(ctx, call.SessionID())
	require.NoError(t, e)
	require.Equal(t, slot, initialAt.Slot)
	_, contract, e := store.RelayConfirmation(ctx, call.SessionID())
	require.NoError(t, e)
	require.Equal(t, sessionstore.RelayConfirmDecode, contract.Mode)
	media, stop := context.WithCancel(ctx)
	sent := make(chan error, 1)
	go func() { sent <- call.SendMedia(media, 22*time.Second) }()
	defer func() { stop(); <-sent }()
	require.Eventually(t, func() bool { r := call.rec.report(); return r.Track("audio") != nil && r.Track("video") != nil }, 2*time.Second, 20*time.Millisecond)
	r1 := newHarnessRelay(t, store, "r1")
	target.Store(r1)
	var drops atomic.Uint64
	public := spikeFaultAddr(t, r1, fault, &drops)
	if len(impairments) > 0 {
		public = d4Proxy(t, public, impairments[0][2], impairments[0][3])
	}
	if fault == "slow-nomination" {
		public = d1DelayNomination(t, public)
	}
	l, e := store.GetRelay(ctx, "r1")
	require.NoError(t, e)
	reg := controlplane.RelayWorkerRegistry{Slot: "r1"}
	require.NoError(t, reg.Sync(ctx, p, &spikeR1Registry{RemoteRelay: r1api, public: public, donor: w, r: r1, epoch: l.Epoch}))
	const window = 2 * time.Second
	time.Sleep(window + 100*time.Millisecond)
	start := time.Now()
	event := start.Sub(call.rec.start)
	done := make(chan error, 1)
	go func() { done <- p.ChangeRelay(ctx, call.SessionID(), "r1") }()
	var pending, commit, retired, outer, attemptBound, recoveredCommit time.Duration
	var result error
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
trace:
	for {
		select {
		case result = <-done:
			break trace
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-tick.C:
			at, rec, e := store.RelayConfirmation(ctx, call.SessionID())
			require.NoError(t, e)
			if at.Pending == "r1" && pending == 0 {
				pending = time.Since(start)
			}
			if rec.Attempt != nil && rec.Attempt.Generation == 1 {
				outer = rec.Attempt.PlannedDeadline.Sub(start)
				if !rec.Attempt.AttemptBound.IsZero() {
					attemptBound = rec.Attempt.AttemptBound.Sub(start)
				}
			}
			if rec.Commit.Switched == 2 && recoveredCommit == 0 {
				recoveredCommit = time.Since(start)
			}
			if rec.Commit.Switched == 1 && commit == 0 {
				commit = time.Since(start)
			}
			if (rec.Commit.Retired == 1 || at.Generation >= 1 && at.Pending == slot) && retired == 0 {
				retired = time.Since(start)
			}
		}
	}
	if success {
		require.NoError(t, result)
	} else {
		require.Error(t, result)
		if fault == "drop-checks" {
			require.ErrorIs(t, result, controlplane.ErrRelayRolledBack)
			require.Zero(t, commit)
			require.InDelta(t, 3., retired.Seconds(), 0.3)
		} else {
			require.ErrorContains(t, result, "unconfirmed")
			require.Positive(t, commit)
		}
		require.Eventually(t, func() bool {
			at, rec, e := store.RelayConfirmation(ctx, call.SessionID())
			return e == nil && at.Slot == slot && at.Generation == 2 && rec.Confirmed(at)
		}, 6*time.Second, 10*time.Millisecond)
	}
	elapsed := time.Since(start)
	require.InDelta(t, 5., outer.Seconds(), 0.20)
	if fault == "slow-nomination" {
		require.Greater(t, commit, 3*time.Second)
		require.Less(t, elapsed, 5*time.Second)
	}
	if fault == "late-no-A" {
		require.Positive(t, withheld.Load())
		require.InDelta(t, 5., attemptBound.Seconds(), 0.2)
	}
	owner, _, e := store.RelayOwner(ctx, call.SessionID())
	require.NoError(t, e)
	require.Equal(t, initial.Worker, owner.Worker)
	require.Equal(t, initial.Epoch, owner.Epoch)
	at, rec, e := store.RelayConfirmation(ctx, call.SessionID())
	require.NoError(t, e)
	require.True(t, rec.Confirmed(at))
	require.ElementsMatch(t, []string{"0", "1"}, rec.Attempt.Decoded)
	require.Equal(t, 1, s.server.AllocationCount())
	require.EqualValues(t, 1, s.created.Load())
	require.Zero(t, s.deleted.Load())
	mu.Lock()
	replies := []string{call.answer.SDP, answers["1"]}
	if !success {
		replies = append(replies, answers["2"])
	}
	mu.Unlock()
	var fingerprint, ufrag, pwd string
	for i, raw := range replies {
		var desc sdp.SessionDescription
		require.NoError(t, desc.UnmarshalString(raw))
		_, lite := desc.Attribute("ice-lite")
		require.Equal(t, i == 1, lite)
		if i == 1 {
			require.Contains(t, raw, " typ host")
			require.Equal(t, public.String(), answerCandidate(raw))
		} else {
			require.Contains(t, raw, " typ relay")
			require.Equal(t, s.public.String(), answerCandidate(raw))
		}
		fp, u, p := spikeAttr(&desc, "fingerprint"), spikeAttr(&desc, "ice-ufrag"), spikeAttr(&desc, "ice-pwd")
		if i != 0 {
			require.Equal(t, fingerprint, fp)
		}
		require.NotEmpty(t, fp)
		require.NotEqual(t, ufrag, u)
		require.NotEqual(t, pwd, p)
		fingerprint, ufrag, pwd = fp, u, p
	}
	if success {
		spikePair(t, call, public, "host")
		// Retain for at least the complete previous-path grace after durable A.
		time.Sleep(500 * time.Millisecond)
		require.NoError(t, w.ConfigureRelays(ctx, mediaworker.RelaySetRequest{Cutoffs: map[string]uint64{slot: 1}}))
	} else {
		spikePair(t, call, s.public, "relay")
		if fault != "late-no-A" {
			require.Positive(t, drops.Load())
		}
	}
	if wait := window - time.Since(start); wait > 0 {
		time.Sleep(wait)
	}
	spikeTrackProgress(t, call)
	r := call.rec.report()
	base = d1Window(t, r, event-window, event)
	end := event + window
	if fault != "success" {
		end = time.Since(call.rec.start)
	}
	change = d1Window(t, r, event, end)
	require.Same(t, pc, call.pc)
	connected := 0
	for _, st := range call.RelayDTLSStates() {
		if st.State == "connected" {
			connected++
		}
	}
	require.Equal(t, 1, connected)
	failures, e := w.SessionDecryptFailures(call.SessionID())
	require.NoError(t, e)
	require.Zero(t, failures)
	if success {
		require.NoError(t, s.release())
		spikeTrackProgress(t, call)
	}
	stop()
	rep, e := call.Hangup(ctx)
	require.NoError(t, e)
	require.Zero(t, rep.DecryptionFailures.Total())
	require.Zero(t, rep.SRTPDiagnostics.Failures.Total())
	require.Zero(t, rep.Track("audio").UnmatchedPayloads)
	if fault != "impaired" {
		require.Zero(t, rep.Track("video").Video.UnmatchedFrames)
	}
	if !success {
		require.Equal(t, 1, s.server.AllocationCount())
		require.NoError(t, s.release())
	}
	require.Eventually(t, func() bool { return s.server.AllocationCount() == 0 && s.deleted.Load() == 1 }, time.Second, 5*time.Millisecond)
	require.EqualValues(t, 1, s.created.Load())
	t.Logf("%s generation=%d mode=%s firstPending=%s firstCommit=%s retiredOrRollingBack=%s outer=%s A-bound=%s recoveryCommit=%s confirmed=%s baseline=%v change=%v drops=%d withheld=%d allocations=+1/-1", fault, at.Generation, rec.Mode, pending, commit, retired, outer, attemptBound, recoveredCommit, elapsed, base, change, drops.Load(), withheld.Load())
	return
}

func TestTURNSpikeD1Rollback(t *testing.T) {
	for _, fault := range []string{"drop-checks", "stale-after-switch", "late-no-A", "slow-nomination"} {
		t.Run(fault, func(t *testing.T) { d1Change(t, fault) })
	}
}

func TestTURNSpikeD1Changes20(t *testing.T) {
	var distributions [4][]time.Duration
	for i := 1; i <= 20; i++ {
		if !t.Run(fmt.Sprintf("call-%02d", i), func(t *testing.T) {
			base, change := d1Change(t, "success")
			for j, v := range []time.Duration{base[0], change[0], base[1], change[1]} {
				distributions[j] = append(distributions[j], v)
			}
		}) {
			return
		}
	}
	if len(distributions[0]) != 20 {
		return
	} // filtered subtest invocation
	for j, values := range distributions {
		slices.Sort(values)
		t.Logf("%s n=%d nearest-rank p95=%s max=%s", []string{"baseline audio", "change audio", "baseline video", "change video"}[j], len(values), values[18], values[19])
	}
}

// Forward ordinary checks immediately. Hold nomination and all other caller
// datagrams until 3.3 s after the first check, then pass the complete stream.
func d1DelayNomination(t *testing.T, target netip.AddrPort) netip.AddrPort {
	front, back := spikeUDP(t), spikeUDP(t)
	var peer atomic.Pointer[netip.AddrPort]
	var wg sync.WaitGroup
	wg.Go(func() {
		buf := make([]byte, 65536)
		var until time.Time
		for {
			n, src, e := front.ReadFromUDPAddrPort(buf)
			if e != nil {
				return
			}
			peer.Store(&src)
			if until.IsZero() {
				until = time.Now().Add(3300 * time.Millisecond)
			}
			if time.Now().Before(until) {
				m := &stun.Message{Raw: buf[:n]}
				if !stun.IsMessage(buf[:n]) || m.Decode() != nil || m.Contains(stun.AttrUseCandidate) {
					continue
				}
			}
			_, _ = back.WriteToUDPAddrPort(buf[:n], target)
		}
	})
	wg.Go(func() {
		buf := make([]byte, 65536)
		for {
			n, _, e := back.ReadFromUDPAddrPort(buf)
			if e != nil {
				return
			}
			if src := peer.Load(); src != nil {
				_, _ = front.WriteToUDPAddrPort(buf[:n], *src)
			}
		}
	})
	t.Cleanup(func() { _ = front.Close(); _ = back.Close(); wg.Wait() })
	return front.LocalAddr().(*net.UDPAddr).AddrPort()
}
