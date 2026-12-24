package loglimit

import (
	"bytes"
	"log"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

// Every line is either printed or in a left_out count, also when the burst
// stops, and an unrelated line is not held back.
func TestLinesPrintOncePerSecondAndCountTheRest(t *testing.T) {
	var out syncBuffer
	saved, flags := log.Writer(), log.Flags()
	log.SetOutput(&out)
	log.SetFlags(0)
	t.Cleanup(func() { log.SetOutput(saved); log.SetFlags(flags) })
	synctest.Test(t, func(t *testing.T) {
		var l Lines
		for range 5 {
			l.Print("a")
		}
		l.Print("b")
		time.Sleep(1500 * time.Millisecond)
		l.Print("a") // still inside the second that the count line began
		time.Sleep(3 * time.Second)
		l.Print("a") // quiet long enough: printed at once
		time.Sleep(3 * time.Second)
		synctest.Wait()
		require.Empty(t, l.leftOut, "nothing is kept after a quiet second")
	})
	require.Equal(t, "a\nb\na left_out=4\na left_out=1\na\n", strings.TrimLeft(out.b.String(), " "))
}
