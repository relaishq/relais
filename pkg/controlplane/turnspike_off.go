//go:build !turnspike

package controlplane

import "net/netip"

func (*Plane) spikePendingCheck(string, netip.AddrPort, uint64) bool { return false }

const turnSpike = false
