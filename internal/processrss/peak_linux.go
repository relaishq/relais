package processrss

import (
	"errors"
	"os"
	"strconv"
	"strings"
)

// peak reads VmHWM, which starts at zero when the program starts. The kernel
// keeps getrusage's ru_maxrss across exec, and Go starts a child in the
// parent's address space, so a child's ru_maxrss is at least its parent's peak.
func peak() (uint64, error) {
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0, err
	}
	for line := range strings.Lines(string(data)) {
		value, ok := strings.CutPrefix(line, "VmHWM:")
		if !ok {
			continue
		}
		kib, err := strconv.ParseUint(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(value), "kB")), 10, 64)
		return kib << 10, err
	}
	return 0, errors.New("missing VmHWM")
}
