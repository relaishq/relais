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
		"status":          "ef9f62dcff3d4fb644bdac1aa45df335904dda540ed5bd9e500290638dabd472",
		"worker-down":     "06d2511dbe36239aec4bfd93f08d8c2e132000a1a792eb1a1a2e1c009a80c1df",
		"worker-start":    "b9af71a0bf981633c9ab32d6fc39924520e02430537f63ebdf5052c4aaf0fafd",
		"relay-stop":      "1492481207b602479809916a7286757299643bb89342b7a20fb9a56338461d29",
		"relay-replenish": "26e12e4581dc2a262d71994e5a61bc6565029349f66056754565b5a41a13940b",
		"relay-isolate":   "ff677bdaa133a01cf0e4316829dee60457629a7c615bfb5baed1863ec54ccd3f",
		"relay-restore":   "0e2a5e6f1854ed7724bc726c18fb6024ed676f44fc6000b79ec603dc1a96b5ef",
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
