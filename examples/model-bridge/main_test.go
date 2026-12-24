package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/realtime"
	"github.com/relaishq/relais/internal/realtime/gptlive/gptlivefake"
	"github.com/relaishq/relais/internal/realtime/opusws"
	"github.com/relaishq/relais/internal/realtime/realtimetest"
)

// The TURN settings are all or none. The username and the credential leave
// the environment, which every child process inherits, whether or not they are
// accepted.
func TestTURNSettings(t *testing.T) {
	const url, username, credential = "turns:turn.example.com:443?transport=tcp", "turn-canary-username-77ab", "turn-canary-credential-1f0c"
	for _, tc := range []struct {
		name, url, username, credential string
		on, refused                     bool
	}{
		{name: "none"},
		{name: "all", url: url, username: username, credential: credential, on: true},
		{name: "no credential", url: url, username: username, refused: true},
		{name: "no server", credential: credential, refused: true},
		{name: "no TLS", url: "turn:turn.example.com:443?transport=tcp", username: username, credential: credential, refused: true},
		{name: "UDP", url: "turns:turn.example.com:443?transport=udp", username: username, credential: credential, refused: true},
		{name: "credential in the server", url: "turns:" + username + ":" + credential + "@turn.example.com:443", username: username, credential: credential, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(turnEnv+"URL", tc.url)
			t.Setenv(turnEnv+"USERNAME", tc.username)
			t.Setenv(turnEnv+"CREDENTIAL", tc.credential)
			turn, err := turnFromEnv(false)
			if turn.Enabled() != tc.on || errors.Is(err, realtime.ErrTURN) != tc.refused || (err != nil) != tc.refused {
				t.Fatalf("enabled %v, error %v", turn.Enabled(), err)
			}
			for name, value := range map[string]string{"USERNAME": username, "CREDENTIAL": credential} {
				if err != nil && strings.Contains(err.Error(), value) {
					t.Fatalf("the error shows the %s", name)
				}
				if _, ok := os.LookupEnv(turnEnv + name); ok {
					t.Fatalf("the %s stays in the environment", name)
				}
			}
		})
	}
}

// The two ways to reach a WebRTC model over TCP exclude each other, and the
// WebSocket adapter needs neither.
func TestNetworkSettingsNeedTheWebRTCAdapter(t *testing.T) {
	turn, err := realtime.ParseTURN("turns:turn.example.com:443", "worker", "secret")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, adapter string
		turn          realtime.TURN
		iceTCP        bool
		want          string // in the refusal; empty: accepted
	}{
		{name: "no setting"},
		{name: "TURN", turn: turn},
		{name: "ICE-TCP", iceTCP: true},
		{name: "both", turn: turn, iceTCP: true, want: iceTCPEnv},
		{name: "WebSocket", adapter: opusws.Name},
		{name: "WebSocket with TURN", adapter: opusws.Name, turn: turn, want: turnEnv},
		{name: "WebSocket with ICE-TCP", adapter: opusws.Name, iceTCP: true, want: iceTCPEnv},
	} {
		_, err := newAdapter(realtime.NewKey("test-key"), tc.turn, tc.iceTCP, tc.adapter, "https://model.example", false)
		if (err != nil) != (tc.want != "") || err != nil && !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error %v, want %q", tc.name, err, tc.want)
		}
	}
}

// Against a model that offers only a TCP candidate, a session needs ICE-TCP on.
func TestICETCPReachesATCPCandidate(t *testing.T) {
	fake, err := gptlivefake.New(gptlivefake.Options{Key: "test-key", ICETCP: true, NoUDP: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fake.Close)
	for _, iceTCP := range []bool{true, false} {
		adapter, err := newAdapter(realtime.NewKey("test-key"), realtime.TURN{}, iceTCP, "", fake.URL, true)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		defer cancel()
		s, err := adapter.Open(ctx, realtime.OpenRequest{}, realtimetest.NewSink())
		if (err == nil) != iceTCP {
			t.Fatalf("ICE-TCP %v: Open = %v", iceTCP, err)
		}
		if err == nil {
			if path := fake.Path(1); !strings.HasSuffix(path, " tcp") {
				t.Fatalf("path %q, want TCP", path)
			}
			s.Close()
		}
	}
}

// A wrong setting ends the process with the exit code that its service does not
// retry, and the error never shows a value: the owner can paste the key into
// the wrong field.
func TestWrongSettingIsNotRetried(t *testing.T) {
	const canary = "canary-model-key-5d21"
	if os.Getenv("MODEL_BRIDGE_TEST_MAIN") == "1" {
		os.Args = []string{"model-bridge"}
		main()
		return
	}
	for name, setting := range map[string]string{
		"ICE-TCP":  iceTCPEnv + "=true",
		"TURN":     turnEnv + "URL=turns:turn.example.com:443",
		"endpoint": "RELAIS_MODEL_ENDPOINT=https://model.example/" + canary,
		"adapter":  "RELAIS_MODEL_ADAPTER=" + canary,
	} {
		t.Run(name, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestWrongSettingIsNotRetried$")
			cmd.Env = append(os.Environ(), "MODEL_BRIDGE_TEST_MAIN=1", keyEnv+"="+canary, "RELAIS_MODEL_ENDPOINT=https://model.example", setting)
			out, _ := cmd.CombinedOutput()
			if code := cmd.ProcessState.ExitCode(); code != 78 {
				t.Errorf("exit code %d, want 78: %s", code, out)
			}
			variable, _, _ := strings.Cut(setting, "=")
			if text := string(out); !strings.Contains(text, variable) || strings.Contains(text, canary) {
				t.Errorf("want the name %s and no value: %s", variable, text)
			}
		})
	}
}
