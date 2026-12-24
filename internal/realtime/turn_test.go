package realtime

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

func TestTURNShowsNoCredential(t *testing.T) {
	const credential = "turn-canary-credential-6b2e"
	turn, err := ParseTURN("turns:turn.example.com:443", "worker", credential)
	if err != nil {
		t.Fatal(err)
	}
	if url, username, got := turn.Client(); url != "turns:turn.example.com:443?transport=tcp" || username != "worker" || got != credential {
		t.Fatalf("client gets %q %q", url, username)
	}
	encoded, err := json.Marshal(map[string]any{"server": turn})
	if err != nil {
		t.Fatal(err)
	}
	var logs strings.Builder
	slog.New(slog.NewTextHandler(&logs, nil)).Info("turn", "server", turn, "pointer", &turn)
	slog.New(slog.NewJSONHandler(&logs, nil)).Info("turn", "server", turn, "pointer", &turn)
	all := fmt.Sprintf("%v %+v %#v %v %+v %#v", turn, turn, turn, &turn, &turn, &turn) + string(encoded) + logs.String()
	if strings.Contains(all, credential) || strings.Contains(all, fmt.Sprintf("%x", credential)) {
		t.Fatalf("the credential leaked: %s", all)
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
