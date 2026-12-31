package host

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
)

// These rendered script receipts include the layout-specific lease readers.
func TestRenderedHostScriptReceipts(t *testing.T) {
	hashes := map[string]string{
		"status":          "f36808b0c4fce8b8418d703610e0000ebdbf148c73e0b12670f68ee5360f8e6b",
		"worker-down":     "e9e5a25a436dd0deb6941f003ec575de6e283677fbf6ffc86b5addc29c5baad6",
		"worker-start":    "73ed09df6681ff99bcd816e4f36a6f266f4cff9a8a514bd88b79aa77d2678a2e",
		"relay-stop":      "a6fe3a840701f06514447c93754b352c5039cfeb16ef8c5c0097f7285aa98c06",
		"relay-replenish": "8c020554d052c83318ce6096dadf6c33aec41bea77fcf0a256041f2b0cbb1d27",
		"relay-isolate":   "f47f7c82c78f3377aabe49c104f0161faad5488d0a9ab40eb508e6c699035831",
		"relay-restore":   "72896f59fe95fca5d132967151dc5d8d59932ebbccf4c6b4dc249a3bb8ccdc9b",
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
