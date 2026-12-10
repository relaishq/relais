package packettrace

import (
	"bytes"
	"encoding/binary"
	"net/netip"
	"testing"

	"github.com/relaishq/relais/pkg/relay"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/bpf"
)

// Run the assembled filter on a cooked IPv4 datagram. The userspace VM
// supports packet length but has no link protocol metadata.
func filterVM(t *testing.T, legs []leg) *bpf.VM {
	t.Helper()
	instructions := socketFilter(legs)
	require.Equal(t, bpf.LoadExtension{Num: bpf.ExtProto}, instructions[0])
	instructions[0] = bpf.LoadConstant{Val: 0x0800}
	vm, err := bpf.NewVM(instructions)
	require.NoError(t, err)
	return vm
}
func TestFilterExportsOnlyAudioHeadersOnEveryLeg(t *testing.T) {
	c := CaptureConfig{CallerIP: netip.MustParseAddr("10.42.0.1"), Relays: [2]netip.Addr{netip.MustParseAddr("10.42.0.10"), netip.MustParseAddr("10.42.1.10")}}
	worker := netip.MustParseAddr("10.42.10.102")
	for _, source := range []Source{Caller, RelayOne, RelayTwo, ReplacementOne} {
		c.Source = source
		switch source {
		case Caller:
			c.LocalIP = c.CallerIP
		case RelayOne, RelayTwo:
			c.LocalIP = c.Relays[source-RelayOne]
		default:
			c.LocalIP = worker
		}
		legs := c.legs()
		vm := filterVM(t, legs)
		for _, l := range legs {
			for _, caller := range []netip.AddrPort{netip.MustParseAddrPort("10.42.0.1:51000"), netip.MustParseAddrPort("[2001:db8::1]:51000")} {
				ip := make([]byte, 28)
				ip[0], ip[9] = 0x45, 17
				src, dst := l.src, l.dst
				if !src.IsValid() {
					src = worker
				}
				if !dst.IsValid() {
					dst = worker
				}
				copy(ip[12:], src.AsSlice())
				copy(ip[16:], dst.AsSlice())
				sport, dport := l.sport, l.dport
				if sport == 0 {
					sport = 51000
				}
				if dport == 0 {
					dport = 51000
				}
				binary.BigEndian.PutUint16(ip[20:], sport)
				binary.BigEndian.PutUint16(ip[22:], dport)
				if l.private {
					ip = relay.AppendHeader(ip, caller)
				}
				off := len(ip)
				input := append(ip, 0x80, 0xef, 0xff, 0xfe, 0x12, 0x34, 0x56, 0x78, 0, 0, 0, 77)
				input = append(input, bytes.Repeat([]byte{0xad}, 57)...)
				binary.BigEndian.PutUint16(input[2:], uint16(len(input)))
				binary.BigEndian.PutUint16(input[24:], uint16(len(input)-20))
				n, err := vm.Run(input)
				require.NoError(t, err)
				require.Equal(t, off+12, n)
				e, err := parseCapture(input[:n], legs)
				require.NoError(t, err)
				require.Equal(t, Header{77, 65534, 0x12345678}, e.Header)
				require.Equal(t, l.hop, e.Hop)
				require.EqualValues(t, 51000, e.Flow)
				input[off+1] = 96
				n, err = vm.Run(input)
				require.NoError(t, err)
				require.Zero(t, n)
				input[off+1] = 111
				n, err = vm.Run(input[:off+4])
				require.NoError(t, err)
				require.Equal(t, 20, n)
				_, err = parseCapture(input[:n], legs)
				require.Error(t, err)
				if l.private {
					for _, version := range []byte{1, 2} {
						copy(input[28:], []byte{'R', 'L', 'S', version})
						n, err = vm.Run(input)
						require.NoError(t, err)
						require.Zero(t, n, "private control frame")
					}
					input[28], input[29] = 1, 7
					n, err = vm.Run(input)
					require.NoError(t, err)
					require.Equal(t, 20, n)
				}
				input[12], input[16] = 203, 203
				n, err = vm.Run(input)
				require.NoError(t, err)
				require.Zero(t, n)
			}
		}
	}
}
