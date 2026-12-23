//go:build turnspike

package main

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"syscall"
	"time"

	"github.com/chromedp/chromedp"
)

//go:embed chrome.js
var chromeJS string

// browserAttr gives Chrome its own process group, so that cleanup can reach
// the helper processes that outlive it.
var browserAttr = syscall.SysProcAttr{Setpgid: true}

func chromeCall(ctx context.Context, p provider, dir, binary string) (err error) {
	profile, err := os.MkdirTemp(dir, "chrome-profile-")
	if err != nil {
		return errors.New("cannot create browser profile")
	}
	var browserCmd *exec.Cmd
	defer func() {
		// Chrome's network service can outlive the browser and save its cache
		// index, which creates the profile again after a successful removal. Wait
		// for the whole group to end. chromedp has reaped its leader, so the group
		// ID may be another group's by now: probe it, never signal it.
		if browserCmd != nil && browserCmd.Process != nil {
			end := time.Now().Add(5 * time.Second)
			for syscall.Kill(-browserCmd.Process.Pid, 0) != syscall.ESRCH && time.Now().Before(end) {
				time.Sleep(10 * time.Millisecond)
			}
		}
		// A helper in its own session can still write for a moment.
		for range 50 {
			if os.RemoveAll(profile) == nil {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		if err == nil {
			err = errors.New("cannot remove browser profile")
		}
	}()
	c, err := p.mint(ctx, 120)
	if err != nil {
		return err
	}
	a, _, err := allocate(ctx, c, "udp4")
	if err != nil {
		return err
	}
	defer a.close()
	f, err := startCarrier(ctx, a, p.eligible, netip.Addr{})
	if err != nil {
		return err
	}
	defer f.close()
	mux := http.NewServeMux()
	mux.Handle("/calls", f.handler(ctx, p.eligible, netip.AddrPort{}))
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<!doctype html><title>TURN measurement</title><script src="/probe.js" defer></script>`)
	})
	mux.HandleFunc("GET /probe.js", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/javascript")
		fmt.Fprint(w, chromeJS)
	})
	page := httptest.NewServer(mux)
	defer page.Close()
	opts := append(chromedp.DefaultExecAllocatorOptions[:], chromedp.UserDataDir(profile), chromedp.Flag("remote-debugging-port", "0"),
		chromedp.ModifyCmdFunc(func(cmd *exec.Cmd) {
			cmd.SysProcAttr = &browserAttr
			// Every way to stop the browser cancels its context, which calls this
			// in place of a kill of the main process alone. An unreaped leader
			// reserves the group ID. A leader that ends by itself and is reaped
			// between the two calls leaves a small window.
			cmd.Cancel = func() error {
				if err := cmd.Process.Signal(syscall.Signal(0)); err != nil {
					return err
				}
				return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			}
			browserCmd = cmd
		}),
		chromedp.Flag("autoplay-policy", "no-user-gesture-required"))
	if binary != "" {
		opts = append(opts, chromedp.ExecPath(binary))
	}
	if p.base != cloudflare {
		// Keep fixture traffic local, including browser background requests.
		opts = append(opts,
			chromedp.Flag("host-resolver-rules", "MAP * ~NOTFOUND, EXCLUDE 127.0.0.1"),
			chromedp.Flag("proxy-server", page.URL),
			chromedp.Flag("disable-quic", true),
			chromedp.Flag("disable-component-update", true),
			chromedp.Flag("allow-loopback-in-peer-connection", true),
			chromedp.Flag("disable-gpu", true),
			chromedp.Flag("disable-features", "WebRtcHideLocalIpsWithMdns,Translate,MediaRouter"),
		)
		if runtime.GOOS == "linux" {
			// Ubuntu 24.04 runners block the user namespaces Chrome's sandbox
			// needs. The fixture page is local and trusted.
			opts = append(opts, chromedp.NoSandbox)
		}
	}
	launchCtx, abort := context.WithCancel(ctx)
	defer abort()
	alloc, closeAlloc := chromedp.NewExecAllocator(launchCtx, opts...)
	defer closeAlloc()
	browser, closeBrowser := chromedp.NewContext(alloc, chromedp.WithErrorf(func(string, ...any) {}))
	defer closeBrowser()
	target := tuple(a.LocalAddr())
	query := url.Values{"stun": {"stun:" + c.stun}, "address": {target.Addr().String()}, "port": {fmt.Sprint(target.Port())}}
	var result string
	// Keep the initial Run context alive: chromedp owns the process through
	// that context. A phase deadline aborts only this command's browser.
	phase := func(name string, budget time.Duration, actions ...chromedp.Action) error {
		remaining := budget
		if overall, ok := ctx.Deadline(); ok {
			remaining = max(0, min(budget, time.Until(overall)))
		}
		end := time.Now().Add(remaining)
		timer := time.AfterFunc(remaining, abort)
		err := chromedp.Run(browser, actions...)
		fired := !timer.Stop()
		if fired || errors.Is(ctx.Err(), context.DeadlineExceeded) || !time.Now().Before(end) {
			return fmt.Errorf("chrome %s timeout (limit %d ms)", name, remaining.Milliseconds())
		}
		if err != nil {
			return fmt.Errorf("chrome %s failed (limit %d ms)", name, remaining.Milliseconds())
		}
		return nil
	}
	if err := phase("launch", 20*time.Second); err != nil {
		return err
	}
	if err := phase("navigate", 3*time.Second, chromedp.Navigate(page.URL+"/?"+query.Encode())); err != nil {
		return err
	}
	for _, step := range []struct {
		name   string
		next   int
		budget time.Duration
	}{{"gather", 2, 8 * time.Second}, {"connect", 3, 6 * time.Second}, {"audio", 4, 4 * time.Second}} {
		// The page may complete several phases between two polls.
		expr := fmt.Sprintf("window.probeResult || (window.probeStep >= %d && 'next')", step.next)
		err := phase(step.name, step.budget, chromedp.Poll(expr, &result, chromedp.WithPollingInterval(40*time.Millisecond), chromedp.WithPollingTimeout(0)))
		if err != nil {
			return err
		}
		switch result {
		case "next":
			continue
		case "audio":
		case "no_srflx":
			return errors.New("chrome gather failed: no IPv4 STUN candidate")
		case "placement_failed":
			f.mu.Lock()
			cause := f.failure
			f.mu.Unlock()
			return fmt.Errorf("chrome connect failed: placement (%s)", cause)
		case "gather_failed":
			return errors.New("chrome gather failed: WebRTC error")
		case "connect_failed":
			return errors.New("chrome connect failed: WebRTC error")
		case "audio_failed":
			return errors.New("chrome audio failed: WebRTC error")
		default:
			return fmt.Errorf("chrome %s failed: WebRTC error", step.name)
		}
		break
	}
	if result != "audio" {
		return errors.New("chrome audio evidence missing")
	}
	f.mu.Lock()
	id := f.id
	f.mu.Unlock()
	same, err := f.worker.SpikeSameAssociation(id)
	if err != nil || !same(true) {
		return errors.New("browser controlled carrier association missing")
	}
	return nil
}
