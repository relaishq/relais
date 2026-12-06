//go:build !darwin

package main

// The local Mac study uses vm.loadavg. Other runners omit this optional sample.
func oneMinuteHostLoad() (float64, bool) { return 0, false }
