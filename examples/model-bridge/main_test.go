package main

import (
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/relaishq/relais/internal/realtime"
)

// The TURN settings are all or none. The credential leaves the environment,
// which every child process inherits, whether or not they are accepted.
func TestTURNSettings(t *testing.T) {
	const url, credential = "turns:turn.example.com:443?transport=tcp", "turn-canary-credential-1f0c"
	for _, tc := range []struct {
		name, url, username, credential string
		on, refused                     bool
	}{
		{name: "none"},
		{name: "all", url: url, username: "worker", credential: credential, on: true},
		{name: "no credential", url: url, username: "worker", refused: true},
		{name: "no server", credential: credential, refused: true},
		{name: "no TLS", url: "turn:turn.example.com:443?transport=tcp", username: "worker", credential: credential, refused: true},
		{name: "UDP", url: "turns:turn.example.com:443?transport=udp", username: "worker", credential: credential, refused: true},
		{name: "credential in the server", url: "turns:worker:" + credential + "@turn.example.com:443", username: "worker", credential: credential, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(turnEnv+"URL", tc.url)
			t.Setenv(turnEnv+"USERNAME", tc.username)
			t.Setenv(turnEnv+"CREDENTIAL", tc.credential)
			turn, err := turnFromEnv(false)
			if turn.Enabled() != tc.on || errors.Is(err, realtime.ErrTURN) != tc.refused || (err != nil) != tc.refused {
				t.Fatalf("enabled %v, error %v", turn.Enabled(), err)
			}
			if err != nil && strings.Contains(err.Error(), credential) {
				t.Fatal("the error names the credential")
			}
			if _, ok := os.LookupEnv(turnEnv + "CREDENTIAL"); ok {
				t.Fatal("the credential stays in the environment")
			}
		})
	}
}

// Only the WebRTC adapter has media that a TURN server can carry.
func TestTURNNeedsTheWebRTCAdapter(t *testing.T) {
	turn, err := realtime.ParseTURN("turns:turn.example.com:443", "worker", "secret")
	if err != nil {
		t.Fatal(err)
	}
	key := realtime.NewKey("test-key")
	if _, err := newAdapter(key, turn, "", "https://model.example", false); err != nil {
		t.Fatal(err)
	}
	if _, err := newAdapter(key, turn, "raw-opus-ws/v1", "https://model.example", false); err == nil {
		t.Fatal("a TURN server that no media would use was accepted")
	}
}
