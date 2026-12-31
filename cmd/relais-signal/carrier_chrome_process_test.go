package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
	"github.com/pion/stun/v4"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// startCarrierSTUN answers as if the caller were behind a NAT that keeps its
// port. It is the same NAT that the allocations of carrierTURN see, so a
// browser finds the public address itself and nobody rewrites its offer.
func startCarrierSTUN(t *testing.T) string {
	t.Helper()
	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	go func() {
		packet := make([]byte, 1500)
		for {
			n, from, err := conn.ReadFrom(packet)
			if err != nil {
				return
			}
			request := &stun.Message{Raw: packet[:n]}
			if request.Decode() != nil || request.Type != stun.BindingRequest {
				continue
			}
			mapped := &stun.XORMappedAddress{IP: callerIP, Port: from.(*net.UDPAddr).Port}
			if answer, err := stun.Build(request, stun.BindingSuccess, mapped, stun.Fingerprint); err == nil {
				_, _ = conn.WriteTo(answer.Raw, from)
			}
		}
	}()
	return conn.LocalAddr().String()
}

// chromeOrigin is the application that a browser needs in front of signaling,
// which has a bearer token and no CORS. It serves the shipped page and passes
// its calls to signaling with the token and the documented retry of a create.
func (h *carrierHosts) chromeOrigin(t *testing.T) string {
	t.Helper()
	signaling, err := url.Parse(strings.TrimSuffix(h.harness.SignalingURL(), "/calls"))
	require.NoError(t, err)
	direct := h.caller.(publicCandidate).base
	proxy := &httputil.ReverseProxy{Transport: h.calls.retryCreate(direct), Rewrite: func(r *httputil.ProxyRequest) {
		r.SetURL(signaling)
		r.Out.Header.Del("X-Relais-Demo-Launch-ID")
		if r.In.URL.Path == "/calls" {
			offer, _ := io.ReadAll(r.In.Body)
			r.Out.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(offer)), nil }
			r.Out.Body, _ = r.Out.GetBody()
		}
	}}
	mux := http.NewServeMux()
	mux.Handle("/", http.FileServer(http.Dir("../relais-demo/web")))
	mux.Handle("/calls", proxy)
	mux.Handle("/calls/", proxy)
	mux.HandleFunc("GET /demo/status", func(w http.ResponseWriter, r *http.Request) {
		// Between calls there is no control process to answer.
		status := map[string]any{"calls": []any{}}
		request, err := http.NewRequestWithContext(r.Context(), http.MethodGet, signaling.String()+"/status", nil)
		if err == nil {
			if answer, err := direct.RoundTrip(request); err == nil {
				if answer.StatusCode == http.StatusOK {
					_ = json.NewDecoder(answer.Body).Decode(&status)
				}
				_ = answer.Body.Close()
			}
		}
		status["launchId"], status["selected_agent"], status["relayBuffer"] = "chrome", "echo", "off"
		_ = json.NewEncoder(w).Encode(status)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server.URL
}

// chromeObserver only reads the connections that the page makes. Chrome keeps
// one getStats report for 50 ms, so reads are about 70 ms apart. That limits the
// resolution of a gap. The concealed audio is exact.
// Own is the time at which the page last read a new number from its own test
// pattern in the returned video.
const chromeObserver = `{
  const Peer = RTCPeerConnection;
  window.RTCPeerConnection = class extends Peer {
    constructor(...args) {
      super(...args);
      const samples = window.chromeSamples = [];
      const read = async () => {
        if (this.connectionState === 'closed') return;
        const report = await this.getStats(), rows = [...report.values()];
        const inbound = kind => rows.find(r => r.type === 'inbound-rtp' && r.kind === kind) ?? {};
        const audio = inbound('audio'), video = inbound('video');
        const pair = report.get(rows.find(r => r.type === 'transport')?.selectedCandidatePairId);
        const local = report.get(pair?.localCandidateId), remote = report.get(pair?.remoteCandidateId);
        const gap = relaisDemo.results()?.media?.videoGapMs;
        samples.push({at:performance.now(), own:Number.isFinite(gap) ? performance.now() - gap : 0, energy:audio.totalAudioEnergy ?? 0,
          heard:(audio.totalSamplesReceived - audio.concealedSamples) || 0, concealed:audio.concealedSamples ?? 0, frames:video.framesDecoded ?? 0,
          pair:pair?.id ?? '', local:local?.candidateType ?? '', remote:remote?.candidateType ?? '', address:remote ? remote.address + ':' + remote.port : ''});
        setTimeout(read, 20);
      };
      void read();
    }
  };
}`

// chromeSample is one read of getStats. Heard counts the audio samples that
// were played out and not concealed, at 48 kHz.
type chromeSample struct {
	At, Own, Energy              float64
	Heard, Concealed, Frames     int
	Pair, Local, Remote, Address string
}

// chromeCaller is the shipped demo page in a browser of its own.
type chromeCaller struct {
	t       *testing.T
	browser context.Context
}

func (h *carrierHosts) startChrome(t *testing.T, binary string) *chromeCaller {
	t.Helper()
	// Chrome's network process can outlive the browser and still write its cache.
	// The profile is not in the test's own directory, whose removal must succeed.
	profile, err := os.MkdirTemp("", "relais-carrier-chrome-")
	require.NoError(t, err)
	t.Cleanup(func() {
		for range 50 {
			if err = os.RemoveAll(profile); err == nil {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Logf("the browser profile stays: %v", err)
	})
	options := append(chromedp.DefaultExecAllocatorOptions[:], chromedp.ExecPath(binary), chromedp.UserDataDir(profile),
		chromedp.WSURLReadTimeout(time.Minute), // the first start on a new runner is slow
		chromedp.Flag("use-fake-device-for-media-stream", true), chromedp.Flag("use-fake-ui-for-media-stream", true),
		chromedp.Flag("autoplay-policy", "no-user-gesture-required"), chromedp.Flag("remote-debugging-port", "0"))
	allocator, stop := chromedp.NewExecAllocator(h.ctx, options...)
	t.Cleanup(stop)
	browser, closeBrowser := chromedp.NewContext(allocator)
	t.Cleanup(closeBrowser)
	origin := h.chromeOrigin(t) + "/?stun=" + url.QueryEscape("stun:"+startCarrierSTUN(t))
	require.NoError(t, chromedp.Run(browser, chromedp.Navigate(origin), chromedp.Evaluate(chromeObserver, nil)))
	return &chromeCaller{t: t, browser: browser}
}

// chromeCall is what the page itself reports about its call.
type chromeCall struct {
	Error               string
	ID                  string
	ConnectedThroughout bool
	IceRestartCalls     []struct{ AtMs float64 }
}

// do runs one of the page's own actions and waits for its result.
func (c *chromeCaller) do(action string) (call chromeCall) {
	c.t.Helper()
	start := "window.chromeResult = undefined; " + action + ".then(r => { chromeResult = r; }, err => { chromeResult = {error: String(err)}; }); true"
	require.NoError(c.t, chromedp.Run(c.browser, chromedp.Evaluate(start, nil), chromedp.Poll("window.chromeResult", &call)), action)
	require.Empty(c.t, call.Error, action)
	return call
}

// samples returns the samples of the current call from an index on.
func (c *chromeCaller) samples(from int) (out []chromeSample) {
	c.t.Helper()
	require.NoError(c.t, chromedp.Run(c.browser, chromedp.Evaluate(fmt.Sprintf("chromeSamples.slice(%d)", from), &out)))
	return out
}

// requireMedia returns when the call has two seconds of audio that is not silent
// and of the page's own video on one candidate pair whose remote end has this type.
func (c *chromeCaller) requireMedia(from int, remote string) []chromeSample {
	c.t.Helper()
	for limit := time.Now().Add(20 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		all := c.samples(from)
		on := all
		for i, s := range all {
			if s.Remote != remote || s.Pair != all[len(all)-1].Pair {
				on = all[i+1:]
			}
		}
		if len(on) > 0 {
			first, last := on[0], on[len(on)-1]
			if last.At-first.At >= 2000 && last.Heard-first.Heard >= 48000 && last.Energy > first.Energy && last.Frames-first.Frames >= 20 &&
				last.Own-first.At >= 1000 && last.At-last.Own < 1000 {
				return on
			}
		}
		if time.Now().After(limit) {
			require.NotEmpty(c.t, all, "the page made no samples")
			require.FailNow(c.t, "no returned audio and video", "remote candidate %s: %d of %d samples, first %+v, last %+v", remote, len(on), len(all), all[len(all)-max(len(on), 1)], all[len(all)-1])
		}
	}
}

// longestGaps returns the longest time, in milliseconds, without audio that was
// not concealed and without a decoded video frame.
func longestGaps(samples []chromeSample) (audio, video float64) {
	heard, seen := samples[0], samples[0]
	for _, s := range samples {
		audio, video = max(audio, s.At-heard.At), max(video, s.At-seen.At)
		if s.Heard > heard.Heard {
			heard = s
		}
		if s.Frames > seen.Frames {
			seen = s
		}
	}
	return audio, video
}

// A real browser makes the whole cycle twice with the shipped page. It hears
// and sees itself on a TURN allocation while the media host is off. The page's
// own ICE restart and media report take the call to the relay, and the call
// moves to the media host. The page hangs up and the deployment is idle again.
func TestChromeCarrierCycles(t *testing.T) {
	binary := os.Getenv("RELAIS_CHROME")
	if binary == "" {
		t.Skip("NOT-RUN: set RELAIS_CHROME to an explicit Chrome binary")
	}
	h := startCarrierHosts(t)
	chrome := h.startChrome(t, binary)
	for range 2 {
		c := &carrierCall{started: time.Now()}
		c.id = chrome.do("relaisDemo.start({source:'microphone'})").ID
		c.connected, c.attempts = time.Since(c.started), h.calls.take()
		c.audible = c.connected // the page waits for returned audio and video
		h.dialed++
		require.True(t, sessionstore.IsCarrierCall(c.id))
		h.requireOneAllocation(t)
		cold := chrome.requireMedia(0, "relay")

		h.boot(t)
		h.requireMoved(t, c)
		_, confirmation, err := h.store.RelayConfirmation(h.ctx, c.id)
		require.NoError(t, err)
		require.Equal(t, sessionstore.RelayConfirmDecode, confirmation.Mode)
		warm := chrome.requireMedia(len(chrome.samples(0)), "host")
		require.Equal(t, h.relayMedia, warm[0].Address)

		all := chrome.samples(0)
		call := chrome.do("relaisDemo.stop()")
		h.requireIdle(t, c, time.Now())
		require.True(t, call.ConnectedThroughout)
		require.NotEmpty(t, call.IceRestartCalls)
		playing := slices.IndexFunc(all, func(s chromeSample) bool { return s.Heard > 0 && s.Frames > 0 })
		restart := slices.IndexFunc(all, func(s chromeSample) bool { return s.At > call.IceRestartCalls[0].AtMs })
		require.GreaterOrEqual(t, playing, 0)
		require.Greater(t, restart, playing)
		audioBefore, videoBefore := longestGaps(all[playing:restart])
		audio, video := longestGaps(all[restart-1:])
		t.Logf("call %d: %d ICE restarts, selected pair %s-%s and then %s-%s, longest gap on the carrier %.0f ms audio and %.0f ms video, from the restart to the hangup %.0f ms and %.0f ms with %d ms of concealed audio",
			h.dialed, len(call.IceRestartCalls), cold[0].Local, cold[0].Remote, warm[0].Local, warm[0].Remote, audioBefore, videoBefore, audio, video, (all[len(all)-1].Concealed-all[restart-1].Concealed)/48)
		audio, video = longestGaps(all[playing:]) // also a gap that the restart splits
		require.Less(t, max(audio, video), 2000.0, "the media stopped during the call")
	}
}
