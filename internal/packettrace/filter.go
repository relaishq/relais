package packettrace

import (
	"encoding/binary"
	"errors"
	"net/netip"

	"github.com/relaishq/relais/pkg/relay"
	"golang.org/x/net/bpf"
)

// CaptureConfig describes one named interface in the IPv4 rehearsal. A
// private relay header can identify either an IPv4 or an IPv6 caller.
type CaptureConfig struct {
	Source       Source
	Interface    string
	NamespacePID int // zero uses the runner namespace
	CallerIP     netip.Addr
	Relays       [2]netip.Addr
	LocalIP      netip.Addr
}

const (
	publicPort = 24780
	legPort    = 24781
	workerPort = 24711
)

type leg struct {
	src, dst     netip.Addr
	sport, dport uint16
	hop          Hop
	private      bool
}

func (c CaptureConfig) legs() []leg {
	var legs []leg
	for _, r := range c.Relays {
		if c.Source == Caller {
			legs = append(legs, leg{c.CallerIP, r, 0, publicPort, CallerOut, false}, leg{r, c.CallerIP, publicPort, 0, CallerIn, false})
		} else if c.Source == RelayOne || c.Source == RelayTwo {
			if r != c.LocalIP {
				continue
			}
			legs = append(legs, leg{c.CallerIP, r, 0, publicPort, RelayPublicIn, false}, leg{r, c.CallerIP, publicPort, 0, RelayPublicOut, false},
				leg{r, netip.Addr{}, legPort, workerPort, RelayPrivateOut, true}, leg{netip.Addr{}, r, workerPort, legPort, RelayPrivateIn, true})
		} else {
			legs = append(legs, leg{r, c.LocalIP, legPort, workerPort, WorkerIn, true}, leg{c.LocalIP, r, workerPort, legPort, WorkerOut, true})
		}
	}
	return legs
}
func ipWord(a netip.Addr) uint32 {
	v := a.As4()
	return binary.BigEndian.Uint32(v[:])
}

// The socket is SOCK_DGRAM: offset zero is the network header. Every
// accepting return specifies the end of that layout's RTP base header.
// Suspect layouts return only the IPv4 base header as an incomplete receipt.
func socketFilter(legs []leg) []bpf.Instruction {
	var ins []bpf.Instruction
	load := func(off, size int) { ins = append(ins, bpf.LoadAbsolute{Off: uint32(off), Size: size}) }
	ret := func(n int) { ins = append(ins, bpf.RetConstant{Val: uint32(n)}) }
	eq := func(value uint32, falseSkip uint8) {
		ins = append(ins, bpf.JumpIf{Cond: bpf.JumpEqual, Val: value, SkipFalse: falseSkip})
	}
	ins = append(ins, bpf.LoadExtension{Num: bpf.ExtProto}, bpf.JumpIf{Cond: bpf.JumpEqual, Val: 0x0800, SkipTrue: 1})
	ret(0)
	load(9, 1)
	ins = append(ins, bpf.JumpIf{Cond: bpf.JumpEqual, Val: 17, SkipTrue: 1})
	ret(0)
	for _, l := range legs {
		var misses []int
		match := func(off, size int, v uint32) {
			load(off, size)
			misses = append(misses, len(ins))
			eq(v, 0)
		}
		if l.src.IsValid() {
			match(12, 4, ipWord(l.src))
		}
		if l.dst.IsValid() {
			match(16, 4, ipWord(l.dst))
		}
		load(0, 1)
		ins = append(ins, bpf.JumpIf{Cond: bpf.JumpEqual, Val: 0x45, SkipTrue: 1})
		ret(20)
		load(6, 2)
		ins = append(ins, bpf.JumpIf{Cond: bpf.JumpBitsSet, Val: 0x3fff, SkipFalse: 1})
		ret(20)
		if l.sport != 0 {
			match(20, 2, uint32(l.sport))
		}
		if l.dport != 0 {
			match(22, 2, uint32(l.dport))
		}
		minSize := func(n int) {
			ins = append(ins, bpf.LoadExtension{Num: bpf.ExtLen}, bpf.JumpIf{Cond: bpf.JumpGreaterOrEqual, Val: uint32(n), SkipTrue: 1})
			ret(20)
		}
		audio := func(off int) {
			minSize(off + 2)
			load(off, 1)
			ins = append(ins, bpf.ALUOpConstant{Op: bpf.ALUOpAnd, Val: 0xc0}, bpf.JumpIf{Cond: bpf.JumpEqual, Val: 0x80, SkipTrue: 1})
			ret(0)
			load(off+1, 1)
			ins = append(ins, bpf.ALUOpConstant{Op: bpf.ALUOpAnd, Val: 0x7f}, bpf.JumpIf{Cond: bpf.JumpEqual, Val: 111, SkipTrue: 1})
			ret(0)
			minSize(off + 12)
			ret(off + 12)
		}
		if l.private {
			minSize(32)
			load(28, 4)
			eq(0x524c5301, 1)
			ret(0) // relay drain barrier
			eq(0x524c5302, 1)
			ret(0) // relay binding control; its token must stay in the kernel
			load(28, 2)
			ipv6 := len(ins)
			eq(0x0104, 0)
			audio(36)
			ins[ipv6] = bpf.JumpIf{Cond: bpf.JumpEqual, Val: 0x0104, SkipFalse: uint8(len(ins) - ipv6 - 1)}
			ins = append(ins, bpf.JumpIf{Cond: bpf.JumpEqual, Val: 0x0106, SkipTrue: 1})
			ret(20)
			audio(48)
		} else {
			audio(28)
		}
		for _, idx := range misses {
			j := ins[idx].(bpf.JumpIf)
			j.SkipFalse = uint8(len(ins) - idx - 1)
			ins[idx] = j
		}
	}
	ret(0)
	return ins
}

func parseCapture(p []byte, legs []leg) (Event, error) {
	if len(p) < 40 || p[0] != 0x45 || p[9] != 17 {
		return Event{}, errSchema
	}
	size := binary.BigEndian.Uint16(p[2:4])
	length := binary.BigEndian.Uint16(p[24:26])
	if int(size) < len(p) || int(size) != 20+int(length) {
		return Event{}, errSchema
	}
	src, dst := netip.AddrFrom4([4]byte(p[12:16])), netip.AddrFrom4([4]byte(p[16:20]))
	sport, dport := binary.BigEndian.Uint16(p[20:22]), binary.BigEndian.Uint16(p[22:24])
	for _, l := range legs {
		sourceMatches := (!l.src.IsValid() || src == l.src) && (l.sport == 0 || sport == l.sport)
		destinationMatches := (!l.dst.IsValid() || dst == l.dst) && (l.dport == 0 || dport == l.dport)
		if !sourceMatches || !destinationMatches {
			continue
		}
		flow := sport
		raw := p[28:]
		if l.private {
			caller, rtp, err := relay.ParseHeader(raw)
			if err != nil {
				return Event{}, err
			}
			flow, raw = caller.Port(), rtp
		} else if l.sport == publicPort {
			flow = dport
		}
		opusHeader := len(raw) == 12 && raw[0]>>6 == 2 && raw[1]&127 == 111
		if flow == 0 || !opusHeader {
			return Event{}, errSchema
		}
		return Event{Hop: l.hop, Flow: flow, Length: length - 8, Header: Header{binary.BigEndian.Uint32(raw[8:]), binary.BigEndian.Uint16(raw[2:]), binary.BigEndian.Uint32(raw[4:])}}, nil
	}
	return Event{}, errors.New("unexpected media leg")
}
