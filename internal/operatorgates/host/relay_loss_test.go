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
		"status":          "a1a9f1701d41360ed18fbbc01499ab3df66645aff5f49e6027e63faa4c30f4a7",
		"worker-down":     "2702a988adbe2724bba5796361ab0029b48e233f62b8f3bf727f7212ce136653",
		"worker-start":    "548cf44c8341c342f5d3d93944728f80e4b7e471c3cb4bfd5341da6699578a4f",
		"relay-stop":      "59e39878b5375327073c58806fbe555aba56cee69677347e72f6406ec930a115",
		"relay-replenish": "84ce2d020c3459d3a29e89469917e6db8c0eeda7420f745ffb0c393822b8a588",
		"relay-isolate":   "40f245a9c2eb3c45c8dfb65652c3e626b02e4f6f93a9a9749f6f3b777fcbf619",
		"relay-restore":   "c76a0d0312bdea602985e3dafbdab2dc810b4325eee2cc1e2507a9d64c2555c8",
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
