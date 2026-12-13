package host

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
)

// These rendered script receipts include the store contract 18 owner-ID reader.
func TestRenderedHostScriptReceipts(t *testing.T) {
	hashes := map[string]string{
		"status":          "2dda270971f32a1fe8266e7d30194aeae08853f20401336b8029448cce8ae831",
		"worker-down":     "ddbc600019cfe0beacf5a7bb30ea56c90e637f6d3911747ccd34ca15defbef82",
		"worker-start":    "b6f78617775edfd1776ce980fb29bf2044d2fe9897272b00aa8dfb8c3de444b6",
		"relay-stop":      "cf983f5e6a7a2a215bb2903721506d0bb59e855fee727bbd60c57428e1e86ee4",
		"relay-replenish": "51e020abce7768dba98a3988e74786579aa62473d9517b422c9b65490bd02838",
		"relay-isolate":   "48b4b34abe90824f73b7cb4d8460d31d717d723f7a7ffb0e507a216ac2d2a4c0",
		"relay-restore":   "56ba91a4f845ebd4094c78bd1a5f87ed992aa05a37d32d49d8de5a1d486d3ad0",
	}
	for op, want := range hashes {
		stage := &Stage{Version: "0.4.0", Arch: "arm64", ArchiveSHA256: strings.Repeat("a", 64), ManifestSHA256: strings.Repeat("b", 64), Pool: "e30=", Operation: "upgrade"}
		if IsRead(op) {
			stage = nil
		}
		script, err := Process(op, map[string]string{"worker": "w1"}, stage)
		if err != nil || fmt.Sprintf("%x", sha256.Sum256([]byte(script))) != want {
			t.Errorf("%s rendered digest %x, want %s (render error %v)", op, sha256.Sum256([]byte(script)), want, err)
		}
	}
	stage := &Stage{Version: "0.4.0", Arch: "arm64", ArchiveSHA256: strings.Repeat("a", 64), ManifestSHA256: strings.Repeat("b", 64), Pool: "e30=", Operation: "upgrade"}
	for _, op := range []string{"relay-start", "relay-loss-stop"} {
		script, err := Process(op, map[string]string{"slot": "relay-two"}, stage)
		if err != nil || !strings.Contains(script, "data=relay_loss_execute(") {
			t.Fatal(op, err)
		}
	}
}
