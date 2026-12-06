package main

import (
	"encoding/binary"

	"golang.org/x/sys/unix"
)

// vm.loadavg is Darwin's struct loadavg: three 32-bit fixed-point averages,
// padding, then a native long scale. Read the same value as sysctl -n vm.loadavg
// without launching a process in the move window.
func oneMinuteHostLoad() (float64, bool) {
	raw, err := unix.SysctlRaw("vm.loadavg")
	if err != nil || len(raw) != 24 {
		return 0, false
	}
	scale := binary.NativeEndian.Uint64(raw[16:])
	if scale == 0 {
		return 0, false
	}
	return float64(binary.NativeEndian.Uint32(raw)) / float64(scale), true
}
