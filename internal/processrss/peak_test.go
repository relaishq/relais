//go:build !windows

package processrss

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

const childVariable = "RELAIS_TEST_PEAK_CHILD"

// A child program must not report the peak of the program that started it. On
// Linux, ru_maxrss does.
func TestPeakExcludesParent(t *testing.T) {
	if os.Getenv(childVariable) == "1" {
		rss, err := Peak()
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("child peak=%d", rss)
		return
	}
	if testing.Short() {
		t.Skip("uses 256 MiB")
	}
	const size = 256 << 20
	memory := make([]byte, size)
	for i := 0; i < size; i += os.Getpagesize() {
		memory[i] = 1
	}
	parent, err := Peak()
	if err != nil || parent < size {
		t.Fatalf("parent peak=%d after touching %d: %v", parent, size, err)
	}
	child := exec.Command(os.Args[0], "-test.run=^TestPeakExcludesParent$", "-test.v")
	child.Env = append(os.Environ(), childVariable+"=1")
	output, err := child.CombinedOutput()
	if err != nil {
		t.Fatalf("child: %v\n%s", err, output)
	}
	if memory[0] != 1 {
		t.Fatal("parent memory was released before the child started")
	}
	_, value, _ := strings.Cut(string(output), "child peak=")
	value, _, _ = strings.Cut(value, "\n")
	peak, err := strconv.ParseUint(value, 10, 64)
	if err != nil {
		t.Fatalf("child output %q: %v", output, err)
	}
	t.Logf("parent peak=%d, child peak=%d, child ru_maxrss=%d", parent, peak, child.ProcessState.SysUsage().(*syscall.Rusage).Maxrss)
	if peak == 0 || peak > size/2 {
		t.Fatalf("child peak=%d, parent peak=%d", peak, parent)
	}
}
