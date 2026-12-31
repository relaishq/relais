//go:build !linux && !windows

package processrss

import (
	"runtime"
	"syscall"
)

func peak() (uint64, error) {
	var usage syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &usage); err != nil {
		return 0, err
	}
	rss := uint64(usage.Maxrss)
	if runtime.GOOS != "darwin" {
		rss <<= 10
	}
	return rss, nil
}
