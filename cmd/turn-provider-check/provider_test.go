//go:build turnspike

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
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/pion/logging"
	"github.com/pion/turn/v5"
	"github.com/relaishq/relais/pkg/callharness"
	"github.com/stretchr/testify/require"
)

const fakeID = "synthetic-key-id"
const fakeToken = "synthetic-token"
const fakePassword = "synthetic-password"
const fakeUser = "synthetic:user/0"

type fixture struct {
	provider
	server  *turn.Server
	keyPath string
}

func newFixture(t *testing.T, network, bind string) fixture {
	t.Helper()
	socket, err := net.ListenPacket(network, bind)
	require.NoError(t, err)
	var mu sync.Mutex
	var expires time.Time
	server, err := turn.NewServer(turn.ServerConfig{Realm: "fixture", StrictAddressFamily: true, LoggerFactory: &logging.DefaultLoggerFactory{Writer: io.Discard},
		AuthHandler: func(a *turn.RequestAttributes) (string, []byte, bool) {
			mu.Lock()
			defer mu.Unlock()
			return a.Username, turn.GenerateAuthKey(a.Username, a.Realm, fakePassword), a.Username == fakeUser && time.Now().Before(expires)
		}, PacketConnConfigs: []turn.PacketConnConfig{{PacketConn: socket, RelayAddressGenerator: &turn.RelayAddressGeneratorStatic{Address: "127.0.0.1", RelayAddress: net.IPv4(127, 0, 0, 1)}}}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = server.Close() })
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/turn/keys/{key}/credentials/generate-ice-servers", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("key") != fakeID || r.Header.Get("Authorization") != "Bearer "+fakeToken || r.Header.Get("Content-Type") != "application/json" {
			http.Error(w, fakeToken, http.StatusForbidden)
			return
		}
		var req struct{ TTL int }
		if json.NewDecoder(r.Body).Decode(&req) != nil || req.TTL < 1 {
			http.Error(w, fakeUser, 400)
			return
		}
		mu.Lock()
		expires = time.Now().Add(time.Duration(req.TTL) * time.Second)
		mu.Unlock()
		w.WriteHeader(201)
		addr := socket.LocalAddr().String()
		_ = json.NewEncoder(w).Encode(map[string]any{"iceServers": []any{
			map[string]any{"urls": "stun:" + addr},
			map[string]any{"urls": []string{"turn:" + addr + "?transport=tcp", "turn:" + addr + "?transport=udp"}, "username": fakeUser, "credential": fakePassword},
		}})
	})
	mux.HandleFunc("POST /v1/turn/keys/{key}/credentials/{user}/revoke", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("key") != fakeID || r.PathValue("user") != fakeUser || r.Header.Get("Authorization") != "Bearer "+fakeToken {
			http.Error(w, fakePassword, http.StatusForbidden)
			return
		}
		mu.Lock()
		expires = time.Time{}
		mu.Unlock()
		w.WriteHeader(204)
	})
	api := httptest.NewServer(mux)
	t.Cleanup(api.Close)
	// Synthetic input. No test consults the operator's file or environment.
	path := filepath.Join(t.TempDir(), "fixture-key")
	require.NoError(t, os.WriteFile(path, []byte("UNUSED=ignore\nexport CF_TURN_KEY_ID='"+fakeID+"'\nCF_TURN_API_TOKEN="+fakeToken+"\n"), 0600))
	p, err := loadProvider(api.URL, path)
	require.NoError(t, err)
	return fixture{p, server, path}
}

func TestColdCallAndRelayChange(t *testing.T) {
	f := newFixture(t, "udp4", "127.0.0.1:0")
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	c, err := f.mint(ctx, 120)
	require.NoError(t, err)
	var changed string
	row := trial{Stages: map[string]float64{}}
	err = runCall(ctx, f.provider, c, &row, &changed, nil, false)
	require.NoError(t, err, "stages %v", row.Stages)
	t.Logf("loopback nomination %.1f ms, first check %.1f ms", row.Stages["answer_to_nomination"], row.Stages["answer_to_first_check"])
	require.Less(t, row.Stages["answer_to_nomination"], 1500.0)
	require.Contains(t, changed, "confirmed R1 generation 1")
	for _, name := range []string{"allocate", "allocate_challenge_rtt", "allocate_authenticated_rtt", "create_permission", "answer_to_first_check", "answer_to_returned_audio", "answer_to_nomination"} {
		require.Positive(t, row.Stages[name], name)
	}
	require.Greater(t, row.Stages["answer_to_returned_audio"], row.Stages["answer_to_first_check"])
	require.Eventually(t, func() bool { return f.server.AllocationCount() == 0 }, 2*time.Second, 10*time.Millisecond)
}

func TestExpiryAndRevocationOnLiveCall(t *testing.T) {
	for _, expire := range []bool{false, true} {
		t.Run(fmt.Sprint("expiry=", expire), func(t *testing.T) {
			f := newFixture(t, "udp4", "127.0.0.1:0")
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			life := lifecycle{TTL: 120}
			if expire {
				life.TTL = 6
			}
			c, err := f.mint(ctx, life.TTL)
			require.NoError(t, err)
			err = runCall(ctx, f.provider, c, &trial{Stages: map[string]float64{}}, nil, &life, expire)
			require.NoError(t, err, "life %+v", life)
			if expire {
				require.Greater(t, life.AgeMS, 6000.)
			} else {
				require.Equal(t, 204, life.HTTP)
			}
			require.NotNil(t, life.Audio)
			require.Positive(t, life.Audio.Matched)
			require.GreaterOrEqual(t, life.Audio.DurationMS, 2000.)
			require.Equal(t, "create_permission TURN 400", life.Permission)
			require.Equal(t, "authenticated_allocate TURN 400", life.Fresh)
		})
	}
}

func TestIPv6ControlRequestsIPv4Relay(t *testing.T) {
	f := newFixture(t, "udp6", "[::1]:0")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	r := probeFamilies(ctx, f.provider, false)
	require.Equal(t, addressProbe{Control: "IPv6", Relayed: "IPv4"}, r)
}

func TestProviderErrorsExcludeSecrets(t *testing.T) {
	var redirectReached bool
	redirect := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { redirectReached = true }))
	defer redirect.Close()
	for _, status := range []int{307, 401, 201} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Location", redirect.URL)
				w.WriteHeader(status)
				fmt.Fprint(w, strings.Join([]string{fakeID, fakeToken, fakeUser, fakePassword}, " "))
			}))
			defer api.Close()
			_, err := (provider{base: api.URL, key: fakeID, token: fakeToken}).mint(t.Context(), 120)
			require.Error(t, err)
			for _, secret := range []string{fakeID, fakeToken, fakeUser, fakePassword} {
				require.NotContains(t, err.Error(), secret)
			}
		})
	}
	require.False(t, redirectReached)
}

func TestSummaryCountsOnlyObservedStages(t *testing.T) {
	var rows []trial
	for i := 10; i >= 1; i-- {
		rows = append(rows, trial{Stages: map[string]float64{"allocate": float64(i)}})
	}
	rows[0].Stages["create_permission"] = 2
	rows = append(rows, trial{Error: "permission denied"})
	s := summarize(rows)
	require.Equal(t, summary{10, 5, 10}, s["allocate"])
	require.Equal(t, summary{1, 2, 2}, s["create_permission"])
	require.NotContains(t, s, "answer_to_returned_audio")
}

func TestOperatorReportAgainstLocalProvider(t *testing.T) {
	if testing.Short() {
		t.Skip("ten cold calls and a real-time credential expiry")
	}
	f := newFixture(t, "udp4", "127.0.0.1:0")
	dir := t.TempDir()
	path := filepath.Join(dir, "report.json")
	var stdout bytes.Buffer
	// A missing executable and IPv4-only server exercise partial reports.
	err := run([]string{"-provider-env", f.keyPath, "-provider-base", f.base, "-expiry-ttl", "6", "-chrome", filepath.Join(dir, "absent-chrome"), "-out", path}, &stdout)
	require.EqualError(t, err, "partial measurements recorded")
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	var r report
	require.NoError(t, json.Unmarshal(raw, &r))
	require.Equal(t, "loopback_fixture", r.Source)
	require.Len(t, r.Trials, runs)
	for _, row := range r.Trials {
		require.Empty(t, row.Error)
	}
	for _, stage := range []string{"allocate", "allocate_challenge_rtt", "allocate_authenticated_rtt", "create_permission", "answer_to_first_check", "answer_to_nomination", "answer_to_returned_audio"} {
		require.Equal(t, runs, r.Timings[stage].N, stage)
		require.GreaterOrEqual(t, r.Timings[stage].Max, r.Timings[stage].P50)
	}
	t.Logf("loopback answer to nomination n=%d p50=%.1f ms max=%.1f ms", r.Timings["answer_to_nomination"].N, r.Timings["answer_to_nomination"].P50, r.Timings["answer_to_nomination"].Max)
	require.NotEmpty(t, r.IPv6.Error)
	require.Regexp(t, `^chrome launch failed \(limit [0-9]+ ms\)$`, r.Chrome)
	require.Len(t, r.Diagnostics.Mints, 12)
	require.LessOrEqual(t, len(r.Diagnostics.Allocations), 14)
	require.Equal(t, 204, r.Revoke.HTTP)
	require.Equal(t, "authenticated_allocate TURN 400", r.Expiry.Fresh)
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0600), info.Mode().Perm())
	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, files, 1)
	for _, s := range []string{fakeID, fakeToken, fakePassword, fakeUser} {
		require.NotContains(t, stdout.String(), s)
		require.NotContains(t, string(raw), s)
	}
}

func TestTimeoutIsDistinctFromTURNResponse(t *testing.T) {
	sock, err := net.ListenPacket("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer sock.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	_, _, err = allocate(ctx, credentials{turn: sock.LocalAddr().String()}, "udp4")
	require.EqualError(t, err, "challenge timeout")
}

func TestLiveAudioRequiresNewlyPacketizedOrdinal(t *testing.T) {
	a := audioWitness{ready: make(chan struct{}), start: time.Now(), armed: true}
	a.observe(callharness.AudioReceipt{Boundary: callharness.AudioPacketized, Ordinal: 20})
	a.observe(callharness.AudioReceipt{Boundary: callharness.AudioMatched, Ordinal: 19})
	require.Zero(t, a.window.Matched)
	a.observe(callharness.AudioReceipt{Boundary: callharness.AudioMatched, Ordinal: 20})
	require.Equal(t, 1, a.window.Matched)
}

func TestOperatorUsesPublicPeerPolicy(t *testing.T) {
	p := provider{base: cloudflare}
	require.False(t, p.eligible(netip.MustParseAddr("127.0.0.1")))
	require.False(t, p.eligible(netip.MustParseAddr("10.0.0.1")))
	require.True(t, p.eligible(netip.MustParseAddr("8.8.8.8")))
}

func TestCIRefusesProviderBeforeReadingFile(t *testing.T) {
	t.Setenv("CI", "true")
	dir := t.TempDir()
	err := run([]string{"-provider-env", filepath.Join(dir, "absent"), "-out", filepath.Join(dir, "report")}, io.Discard)
	require.EqualError(t, err, "real-provider runs require an operator shell outside CI")
	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, files)
}

// Chrome's network service can outlive the browser and create the profile
// again after its removal (#803). A stand-in browser with one helper does so on
// every run. The helper holds a FIFO open, so its exit is an EOF here.
func TestChromeHelperCannotRestoreProfile(t *testing.T) {
	for _, test := range []struct{ name, helper, leader, want string }{
		{
			// Cleanup must end this helper with its browser.
			name:   "browser is stopped",
			helper: `exec >/dev/null 2>&1; i=0; while [ -d "$profile" ] && [ $i -lt 1000 ]; do sleep 0.01; i=$((i+1)); done; mkdir -p "$profile/Default/Cache"; echo restored >&3`,
			leader: `exec sleep 30 >/dev/null 2>&1`, // Both closed the output: the launch fails.
			want:   "ready\n",
		},
		{
			// chromedp reaps the browser before this launch fails, because the
			// helper still holds the output. Cleanup may then only wait: the group
			// ID is no longer ours to signal.
			name:   "browser ended by itself",
			helper: `sleep 0.5; mkdir -p "$profile/Default/Cache"; echo finished >&3`,
			leader: `exit 0`,
			want:   "ready\nfinished\n",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newFixture(t, "udp4", "127.0.0.1:0")
			browser := filepath.Join(t.TempDir(), "browser")
			require.NoError(t, syscall.Mkfifo(browser+".fifo", 0600))
			require.NoError(t, os.WriteFile(browser, []byte(`#!/bin/sh
for arg; do case $arg in --user-data-dir=*) profile=${arg#*=} ;; esac; done
(exec 3>"$0.fifo"; echo ready >&3; : >"$0.ready"; `+test.helper+`) &
i=0; while [ ! -e "$0.ready" ] && [ $i -lt 1000 ]; do sleep 0.01; i=$((i+1)); done
`+test.leader+"\n"), 0700))
			helper := make(chan string, 1)
			go func() {
				said, _ := os.ReadFile(browser + ".fifo") // Returns when the helper has exited.
				helper <- string(said)
			}()
			dir := t.TempDir()
			path := filepath.Join(dir, "report.json")
			err := run([]string{"-only", "chrome", "-provider-env", f.keyPath, "-provider-base", f.base, "-chrome", browser, "-out", path}, io.Discard)
			require.EqualError(t, err, "partial measurements recorded")
			select {
			case said := <-helper:
				require.Equal(t, test.want, said)
			case <-time.After(30 * time.Second):
				t.Fatal("the helper did not start or did not exit")
			}
			entries, err := os.ReadDir(dir)
			require.NoError(t, err)
			require.Len(t, entries, 1, "a helper created the profile again")
		})
	}
}

func TestChromeColdCallWithLocalTURN(t *testing.T) {
	binary := os.Getenv("RELAIS_TURN_FIXTURE_CHROME")
	if binary == "" {
		t.Skip("set RELAIS_TURN_FIXTURE_CHROME to an installed headless browser")
	}
	f := newFixture(t, "udp4", "127.0.0.1:0")
	dir := t.TempDir()
	path := filepath.Join(dir, "report.json")
	var out bytes.Buffer
	runErr := run([]string{"-only", "chrome", "-provider-env", f.keyPath, "-provider-base", f.base, "-chrome", binary, "-out", path}, &out)
	require.NoError(t, runErr, "%s", out.String())
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	var report report
	require.NoError(t, json.Unmarshal(raw, &report))
	require.Equal(t, chromeOK, report.Chrome)
	require.Empty(t, report.Trials)
	require.Len(t, report.Diagnostics.Mints, 1)
	require.Len(t, report.Diagnostics.Allocations, 1)
	require.Equal(t, []permissionRecord{{Kind: "accepted"}}, report.Diagnostics.Allocations[0].Permission)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
}
