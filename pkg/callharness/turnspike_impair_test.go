//go:build turnspike

package callharness

import (
	"fmt"
	"math/rand"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// One seeded sequence per path direction. Own the datagram until delivery.
type spikeImpair struct {
	mu      sync.Mutex
	random  *rand.Rand
	wg      sync.WaitGroup
	stopped bool
	n, drop int
}

func impair(seed int64) *spikeImpair { return &spikeImpair{random: rand.New(rand.NewSource(seed))} }
func (i *spikeImpair) put(b []byte, peer netip.AddrPort, deliver func([]byte, netip.AddrPort)) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.stopped {
		return
	}
	i.n++
	if i.random.Intn(100) < 2 {
		i.drop++
		return
	}
	delay := time.Duration(i.random.Int63n(int64(50*time.Millisecond) + 1))
	raw := append([]byte(nil), b...)
	i.wg.Add(1)
	time.AfterFunc(delay, func() { defer i.wg.Done(); deliver(raw, peer) })
}
func (i *spikeImpair) stop() { i.mu.Lock(); i.stopped = true; i.mu.Unlock(); i.wg.Wait() }

func d4Proxy(t *testing.T, target netip.AddrPort, in, out *spikeImpair) netip.AddrPort {
	front, back := spikeUDP(t), spikeUDP(t)
	var caller atomic.Pointer[netip.AddrPort]
	var wg sync.WaitGroup
	wg.Go(func() {
		b := make([]byte, 65536)
		for {
			n, a, e := front.ReadFromUDPAddrPort(b)
			if e != nil {
				return
			}
			caller.Store(&a)
			in.put(b[:n], target, func(b []byte, p netip.AddrPort) { _, _ = back.WriteToUDPAddrPort(b, p) })
		}
	})
	wg.Go(func() {
		b := make([]byte, 65536)
		for {
			n, _, e := back.ReadFromUDPAddrPort(b)
			if e != nil {
				return
			}
			if a := caller.Load(); a != nil {
				out.put(b[:n], *a, func(b []byte, p netip.AddrPort) { _, _ = front.WriteToUDPAddrPort(b, p) })
			}
		}
	})
	t.Cleanup(func() { _ = front.Close(); _ = back.Close(); wg.Wait(); in.stop(); out.stop() })
	return front.LocalAddr().(*net.UDPAddr).AddrPort()
}
func TestTURNSpikeS0dImpaired20(t *testing.T) {
	for n := 1; n <= 20; n++ {
		t.Run(fmt.Sprintf("call-%02d", n), func(t *testing.T) {
			var paths [4]*spikeImpair
			for j := range paths {
				paths[j] = impair(int64(n*100 + j))
			}
			t.Cleanup(func() {
				for j, p := range paths {
					p.stop()
					t.Logf("seed=%d path=%d dropped=%d/%d", n*100+j, j, p.drop, p.n)
					require.Positive(t, p.n)
				}
			})
			d1Change(t, "impaired", paths)
		})
	}
}
