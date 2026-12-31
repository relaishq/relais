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
		"status":          "a9b15a8cdfb67e07ef26eac808d76cbfacc2e796e6565e3f783db8d2d3a6979a",
		"worker-down":     "7c2ca2559035332796703046482f7465b68cc5e577065f5b6499b3798d6dd143",
		"worker-start":    "74179e1aaa5f844f51e275c2bd82e5b864b128386b9eaa185ed0738e8105bb52",
		"relay-stop":      "0dcb98db7837caa5c83cef9ffda88fbffb2e9ecf4c5ffba64f6aa5f82a84cb78",
		"relay-replenish": "46f8c90d684ccd0bae9dcf73672231dad1d3cf7a3972731562792a5bb99d0474",
		"relay-isolate":   "869c7bf469cc46dc54310cf451bb0a01b8021be01d723591b8a0af2c74177da8",
		"relay-restore":   "ec8f945bbc25c9fc865168ca6d01a251dc2764cbdf687e25fee18715d8654198",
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
