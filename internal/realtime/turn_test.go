package realtime

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

func TestTURNShowsNoSecret(t *testing.T) {
	const username, credential = "turn-canary-username-40d9", "turn-canary-credential-6b2e"
	turn, err := ParseTURN("turns:turn.example.com:443", username, credential)
	if err != nil {
		t.Fatal(err)
	}
	if url, name, got := turn.Client(); url != "turns:turn.example.com:443?transport=tcp" || name != username || got != credential {
		t.Fatalf("client gets %q %q", url, name)
	}
	encoded, err := json.Marshal(map[string]any{"server": turn})
	if err != nil {
		t.Fatal(err)
	}
	var logs strings.Builder
	slog.New(slog.NewTextHandler(&logs, nil)).Info("turn", "server", turn, "pointer", &turn)
	slog.New(slog.NewJSONHandler(&logs, nil)).Info("turn", "server", turn, "pointer", &turn)
	all := fmt.Sprintf("%v %+v %#v %v %+v %#v", turn, turn, turn, &turn, &turn, &turn) + string(encoded) + logs.String()
	for _, secret := range []string{username, credential} {
		if strings.Contains(all, secret) || strings.Contains(all, fmt.Sprintf("%x", secret)) {
			t.Fatalf("%q leaked: %s", secret, all)
		}
	}
}

// The test option takes only a loopback server, so a test authority can
// never vouch for a real one.
func TestLoopbackTestTURNRefusesOtherHosts(t *testing.T) {
	for _, uri := range []string{"turns:turn.example.com:443", "turns:8.8.8.8:443"} {
		if _, err := LoopbackTestTURN(uri, "worker", "secret", nil); err == nil {
			t.Fatalf("%s accepted", uri)
		}
	}
}
