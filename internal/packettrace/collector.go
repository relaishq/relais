package packettrace

import "sync/atomic"

// Collector owns a socket in the service namespace. Its journal and drain
// goroutine belong to the operator and survive removal of the service.
type Collector struct {
	stop     chan struct{}
	done     chan struct{}
	retiring atomic.Bool
}

func (c *Collector) Retiring() { c.retiring.Store(true) }
func (c *Collector) Close()    { close(c.stop); <-c.done }
