package host

import (
	"encoding/json"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	"github.com/relaishq/relais/pkg/sessionstore"
)

func TestPythonHostContracts(t *testing.T) {
	cmd := exec.Command("python3", "-B", "-m", "unittest", "discover", "-p", "*_test.py")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("host contracts: %v\n%s", err, out)
	}
}

// The store reader accepts one owner-ID layout. A layout bump must reach it, or
// every store read of the next release is refused.
func TestStoreReaderAcceptsCurrentKeyLayout(t *testing.T) {
	out, err := exec.Command("python3", "-B", "-c", "import preview_process; print(preview_process.OWNER_ID_LAYOUT)").CombinedOutput()
	if err != nil {
		t.Fatalf("read the layout: %v\n%s", err, out)
	}
	if got, want := strings.TrimSpace(string(out)), strconv.Itoa(sessionstore.KeyContractVersion); got != want {
		t.Fatalf("preview_process.py reads owner-ID layout %s, the session store writes %s: check the lease key and fields, then update OWNER_ID_LAYOUT", got, want)
	}
}

// The shared manifest selects each original Python test through a named Go
// subtest. Errors and syntax failures deliberately omit the assertion marker.
func TestPythonGuards(t *testing.T) {
	data, err := os.ReadFile("../../../scripts/ci/gate-mutation/cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct{ ID, PythonTest string }
	if err := json.Unmarshal(data, &cases); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		if c.PythonTest == "" {
			continue
		}
		t.Run(c.ID, func(t *testing.T) {
			cmd := exec.Command("python3", "-B", "-m", "unittest", c.PythonTest)
			out, err := cmd.CombinedOutput()
			if err == nil {
				return
			}
			parts := strings.Split(c.PythonTest, ".")
			method := parts[len(parts)-1]
			text := string(out)
			if strings.Contains(text, "FAIL: "+method+" (") && strings.Contains(text, "AssertionError:") && strings.Contains(text, "FAILED (failures=") && !strings.Contains(text, "ERROR:") {
				t.Fatalf("MUTATION: python-guard %s\n%s", c.ID, out)
			}
			t.Fatalf("INVALID Python guard %s: %v\n%s", c.ID, err, out)
		})
	}
}

func TestMutatingWrapperKeepsUnknownFailure(t *testing.T) {
	stage := &Stage{Version: "0.3.0", Arch: "arm64", ArchiveSHA256: strings.Repeat("a", 64), ManifestSHA256: strings.Repeat("b", 64), Pool: "e30=", Operation: "upgrade"}
	script, err := Process("freeze", struct{}{}, stage)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(script, "except Exception as error:\n    emit(dict(kind='unknown',") || strings.Contains(script, "except Exception as error:\n    emit({'kind':'failed'") {
		t.Fatal("MUTATION: mutating-wrapper-unknown")
	}
}
