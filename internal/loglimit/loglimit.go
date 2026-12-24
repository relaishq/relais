// Package loglimit bounds repeated journal lines without losing their count.
package loglimit

import (
	"log"
	"sync"
	"time"
)

const interval = time.Second

// Lines prints equal lines at most once per second. The zero value is ready.
// Callers must build lines from a small set of values, never from caller text.
type Lines struct {
	mu      sync.Mutex
	leftOut map[string]int // lines printed less than an interval ago
}

// Print logs line, or counts it when the same line was printed less than a
// second ago. That second ends with "<line> left_out=N" for N counted lines,
// so a burst that stops still leaves its size in the journal.
func (l *Lines) Print(line string) {
	l.mu.Lock()
	n, waiting := l.leftOut[line]
	if waiting {
		l.leftOut[line] = n + 1
		l.mu.Unlock()
		return
	}
	if l.leftOut == nil {
		l.leftOut = make(map[string]int)
	}
	l.leftOut[line] = 0
	l.mu.Unlock()
	log.Print(line)
	time.AfterFunc(interval, func() { l.flush(line) })
}

func (l *Lines) flush(line string) {
	l.mu.Lock()
	n := l.leftOut[line]
	if n == 0 {
		delete(l.leftOut, line)
		l.mu.Unlock()
		return
	}
	l.leftOut[line] = 0
	l.mu.Unlock()
	log.Printf("%s left_out=%d", line, n)
	time.AfterFunc(interval, func() { l.flush(line) })
}
