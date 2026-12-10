package packettrace

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"runtime"

	"golang.org/x/net/bpf"
	"golang.org/x/sys/unix"
)

func Start(j *Journal, c CaptureConfig) (*Collector, error) {
	if !c.CallerIP.Is4() || !c.LocalIP.Is4() || !c.Relays[0].Is4() || !c.Relays[1].Is4() || c.Relays[0] == c.Relays[1] ||
		c.Interface == "" || c.NamespacePID < 0 || c.Source < Caller || c.Source >= 32 {
		return nil, errSchema
	}
	if (c.Source == RelayOne || c.Source == RelayTwo) && c.LocalIP != c.Relays[c.Source-RelayOne] {
		return nil, errSchema
	}
	type result struct {
		fd  int
		err error
	}
	ready := make(chan result, 1)
	legs := c.legs()
	go func() {
		if c.NamespacePID > 0 {
			// Go retires a locked thread when its goroutine exits. No other
			// runner goroutine can inherit the service namespace.
			runtime.LockOSThread()
			ns, err := unix.Open(fmt.Sprintf("/proc/%d/ns/net", c.NamespacePID), unix.O_RDONLY|unix.O_CLOEXEC, 0)
			if err != nil {
				ready <- result{-1, err}
				return
			}
			defer unix.Close(ns)
			if err = unix.Setns(ns, unix.CLONE_NEWNET); err != nil {
				ready <- result{-1, err}
				return
			}
		}
		fd, err := captureSocket(c, legs)
		ready <- result{fd, err}
	}()
	r := <-ready
	if r.err != nil {
		return nil, r.err
	}
	effective, err := unix.GetsockoptInt(r.fd, unix.SOL_SOCKET, unix.SO_RCVBUF)
	if err != nil {
		_ = unix.Close(r.fd)
		return nil, err
	}
	h := &Collector{stop: make(chan struct{}), done: make(chan struct{})}
	go h.drain(r.fd, legs, j.open(c.Source, effective, func() Stats { return socketStats(r.fd) }))
	return h, nil
}

func setFilter(fd int, ins []bpf.Instruction) error {
	raw, err := bpf.Assemble(ins)
	if err != nil {
		return err
	}
	f := make([]unix.SockFilter, len(raw))
	for i, r := range raw {
		f[i] = unix.SockFilter{Code: r.Op, Jt: r.Jt, Jf: r.Jf, K: r.K}
	}
	return unix.SetsockoptSockFprog(fd, unix.SOL_SOCKET, unix.SO_ATTACH_FILTER, &unix.SockFprog{Len: uint16(len(f)), Filter: &f[0]})
}
func captureSocket(c CaptureConfig, legs []leg) (fd int, err error) {
	iface, err := net.InterfaceByName(c.Interface)
	if err != nil {
		return -1, err
	}
	addrs, err := iface.Addrs()
	if err != nil {
		return -1, err
	}
	local := false
	for _, addr := range addrs {
		prefix, err := netip.ParsePrefix(addr.String())
		if err == nil && prefix.Addr().Unmap() == c.LocalIP {
			local = true
			break
		}
	}
	if !local {
		return -1, errors.New("trace interface has no matching local address")
	}
	fd, err = unix.Socket(unix.AF_PACKET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
	if err != nil {
		return -1, err
	}
	defer func(socket int) {
		if err != nil {
			_ = unix.Close(socket)
		}
	}(fd)
	const bufferBytes = 32 << 20
	err = unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_RCVBUFFORCE, bufferBytes)
	if errors.Is(err, unix.EPERM) || errors.Is(err, unix.EACCES) {
		err = unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_RCVBUF, bufferBytes)
	}
	if err != nil {
		return -1, err
	}
	if err = setFilter(fd, socketFilter(legs)); err != nil {
		return -1, err
	}
	// Packet sockets need ETH_P_ALL to observe locally generated egress.
	proto := binary.NativeEndian.Uint16([]byte{0, unix.ETH_P_ALL})
	err = unix.Bind(fd, &unix.SockaddrLinklayer{Protocol: proto, Ifindex: iface.Index})
	return fd, err
}
func (w *Writer) malformedPacket() {
	w.j.mu.Lock()
	defer w.j.mu.Unlock()
	w.received++
	w.account(Stats{ParseFailures: 1})
}

func socketStats(fd int) Stats {
	stats, err := unix.GetsockoptTpacketStats(fd, unix.SOL_PACKET, unix.PACKET_STATISTICS)
	if err != nil {
		return Stats{ParseFailures: 1}
	}
	return Stats{Reads: 1, Packets: uint64(stats.Packets), KernelDrops: uint64(stats.Drops)}
}

func (c *Collector) drain(fd int, legs []leg, w *Writer) {
	defer close(c.done)
	defer unix.Close(fd)
	defer w.Close() // final statistics while the socket is still open
	poll := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	buf := make([]byte, 60)
	received := 0
	stopping := false
	for {
		select {
		case <-c.stop:
			if !stopping {
				stopping = true
				if setFilter(fd, []bpf.Instruction{bpf.RetConstant{Val: 0}}) != nil {
					w.Account(Stats{ParseFailures: 1})
					return
				}
			}
		default:
		}
		n, _, err := unix.Recvfrom(fd, buf, 0)
		if err == nil {
			received++
			if w.j.writers == nil && received%chunkSize == 0 {
				w.Account(socketStats(fd))
			}
			e, err := parseCapture(buf[:n], legs)
			if err != nil {
				w.malformedPacket()
			} else {
				w.Add(e)
			}
			continue
		}
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if !errors.Is(err, unix.EAGAIN) {
			interfaceGone := errors.Is(err, unix.ENETDOWN) || errors.Is(err, unix.ENODEV)
			if c.retiring.Load() && interfaceGone {
				// sk_err is delivered before already queued datagrams. Drain
				// through EAGAIN before taking the final statistics receipt.
				stopping = true
				continue
			}
			w.Account(Stats{ParseFailures: 1})
			return
		}
		if stopping {
			return
		}
		if w.j.writers == nil {
			w.Account(socketStats(fd))
		}
		_, err = unix.Poll(poll, 100)
		if err != nil && !errors.Is(err, unix.EINTR) {
			w.Account(Stats{ParseFailures: 1})
			return
		}
		if poll[0].Revents&(unix.POLLERR|unix.POLLHUP) != 0 && poll[0].Revents&unix.POLLIN == 0 {
			if c.retiring.Load() {
				stopping = true
				continue
			}
			w.Account(Stats{ParseFailures: 1})
			return
		}
	}
}
