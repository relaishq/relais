package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/rediswiretest"
	"github.com/relaishq/relais/internal/relayruntime"
	"github.com/stretchr/testify/require"
)

// commitHook places a test action at the first idle commit control sends.
// before runs while the command waits at the proxy; false drops the command
// and cuts the connection, so the script never runs. reply runs with the
// script's reply; false loses it and cuts the connection.
type commitHook struct {
	before func(args []string) bool
	reply  func(reply []byte) bool
	// unknown fails every later reread of the desired generation, so the
	// commit's outcome stays unknown to control.
	unknown bool
}

// commitProxy forwards control's Redis connections. It intercepts only the
// first wake-script call whose operation is commit_idle; every other command
// and reply passes through in order.
type commitProxy struct {
	listener net.Listener
	target   string
	hook     commitHook
	armed    atomic.Bool
	// failRereads answers control's reread of the desired generation with an
	// error, so a lost commit reply stays unknown while Redis is reachable.
	failRereads atomic.Bool
	mu          sync.Mutex
	conns       []net.Conn
	wg          sync.WaitGroup
}

func newCommitProxy(t *testing.T, target string, hook commitHook) *commitProxy {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	p := &commitProxy{listener: listener, target: target, hook: hook}
	p.armed.Store(true)
	p.wg.Go(func() {
		for {
			in, err := listener.Accept()
			if err != nil {
				return
			}
			p.wg.Go(func() { p.serve(in) })
		}
	})
	t.Cleanup(func() {
		_ = listener.Close()
		p.mu.Lock()
		for _, c := range p.conns {
			_ = c.Close()
		}
		p.mu.Unlock()
		p.wg.Wait()
	})
	return p
}

func (p *commitProxy) Addr() string { return p.listener.Addr().String() }

func (p *commitProxy) serve(in net.Conn) {
	defer func() { _ = in.Close() }()
	out, err := net.DialTimeout("tcp", p.target, time.Second)
	if err != nil {
		return
	}
	defer func() { _ = out.Close() }()
	p.mu.Lock()
	p.conns = append(p.conns, in, out)
	p.mu.Unlock()
	// One reply filter per forwarded command, in command order. A nil
	// result loses the reply and cuts the connection.
	filters := make(chan func([]byte) []byte, 256)
	p.wg.Go(func() {
		defer func() { _ = in.Close() }()
		replies := bufio.NewReader(out)
		for {
			reply, err := rediswiretest.Read(replies)
			if err != nil {
				return
			}
			if filter := <-filters; filter != nil {
				if reply = filter(reply); reply == nil {
					_ = out.Close()
					return
				}
			}
			if _, err := in.Write(reply); err != nil {
				return
			}
		}
	})
	commands := bufio.NewReader(in)
	for {
		raw, err := rediswiretest.Read(commands)
		if err != nil {
			return
		}
		var filter func([]byte) []byte
		args, err := rediswiretest.Command(raw)
		switch {
		case err != nil:
		case slices.Contains(args, "commit_idle") && p.armed.CompareAndSwap(true, false):
			if p.hook.before != nil && !p.hook.before(args) {
				return
			}
			if reply := p.hook.reply; reply != nil {
				filter = func(r []byte) []byte {
					if p.hook.unknown {
						p.failRereads.Store(true)
					}
					if !reply(r) {
						return nil
					}
					return r
				}
			}
		case p.failRereads.Load() && len(args) == 3 && strings.EqualFold(args[0], "hmget") && strings.HasSuffix(args[1], ":wake") && args[2] == "generation":
			filter = func([]byte) []byte { return []byte("-ERR injected reread failure\r\n") }
		}
		filters <- filter
		if _, err := out.Write(raw); err != nil {
			return
		}
	}
}

// commitArgs returns the generation and sequence the commit compares, and
// its primary-clock cutoff in Unix milliseconds.
func commitArgs(args []string) (generation, sequence, cutoff string) {
	i := slices.Index(args, "commit_idle")
	if i < 0 || i+6 >= len(args) {
		return "", "", ""
	}
	return args[i+4], args[i+5], args[i+6]
}

// commitApplied reports whether a commit_idle reply committed the stop.
func commitApplied(reply []byte) bool {
	return bytes.Equal(reply, []byte("*2\r\n$2\r\nok\r\n$1\r\n1\r\n"))
}

// lateStop delivers a stop command for a retired member to the runtime socket
// that its successor now owns, skipping the caller-side identity check.
func lateStop(t *testing.T, socket string, cmd relayruntime.Stop) relayruntime.Receipt {
	t.Helper()
	conn, err := net.DialTimeout("unix", socket, time.Second)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
	dec := json.NewDecoder(conn)
	var id relayruntime.Identity
	require.NoError(t, dec.Decode(&id))
	require.NotEqual(t, cmd.Identity, id, "a successor owns the socket")
	require.NoError(t, json.NewEncoder(conn).Encode(cmd))
	var receipt relayruntime.Receipt
	require.NoError(t, dec.Decode(&receipt))
	return receipt
}
