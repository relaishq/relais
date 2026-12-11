package operatorrehearsal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	j "github.com/relaishq/relais/internal/operatorevidence/workerjudge"
	pt "github.com/relaishq/relais/internal/packettrace"
)

// The rule is independent of the collector. Its counter is checked only
// after blind analysis of the artifact.
type omissionReceipt struct {
	Ordinal  uint32 `json:"ordinal"`
	Packets  uint64 `json:"rulePackets"`
	Verified bool   `json:"verified"`
}
type echoOmission struct {
	mu               sync.Mutex
	listening        bool
	inputs           [8]pt.Event
	prevIn, prevEcho pt.Event
	chosen           chan pt.Event
	table            string
	receipt          omissionReceipt
}

func newEchoOmission() *echoOmission { return &echoOmission{chosen: make(chan pt.Event, 1)} }
func (o *echoOmission) observe(e pt.Event) {
	// Call 3 starts after handoff completion. Use sends at least one second
	// past the protected 2 s tail before choosing a later echo. SentAt uses
	// the same call-relative clock as the judge's lost-unit inventory.
	const minimumSendAge = 3 * time.Second
	if time.Duration(e.SentAt) < minimumSendAge || (e.Hop != pt.Packetized && e.Hop != pt.Matched) {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.listening {
		return
	}
	idx := e.Ordinal % uint32(len(o.inputs))
	if e.Hop == pt.Packetized {
		o.inputs[idx] = e
		return
	}
	in := o.inputs[idx]
	if in.Ordinal == 0 || in.Ordinal != e.Ordinal {
		return
	}
	prev, last := o.prevIn, o.prevEcho
	o.prevIn, o.prevEcho = in, e
	if prev.Ordinal == 0 || prev.Ordinal+1 != in.Ordinal || prev.SSRC != in.SSRC || last.SSRC != e.SSRC || in.Seq-prev.Seq != 1 || e.Seq-last.Seq != 1 {
		return
	}
	step := in.TS - prev.TS
	if step == 0 || e.TS-last.TS != step {
		return
	}
	// Two seconds of lead at 20 ms per unit to install the rule.
	// The 30 s service hold starts after installation.
	const future = 100
	e.Ordinal += future
	e.Seq += future
	e.TS += future * step
	o.listening = false
	o.chosen <- e
}
func (g *simulatedGroup) armOmission(ctx context.Context, id j.CallID) error {
	s, err := g.status(ctx)
	if err != nil {
		return err
	}
	for _, call := range s.Calls {
		if call.ID != id.Session || call.Relay == nil || call.Relay.Pending != "" {
			continue
		}
		switch call.Relay.Slot {
		case "preview":
			return g.d.armOmissionRule(ctx, g.d.Topology.Hosts["relay"].IP)
		case "preview-two":
			return g.d.armOmissionRule(ctx, g.d.Topology.Hosts["relay-two"].IP)
		}
	}
	return errors.New("echo-omission-relay-unconfirmed")
}

func (d *Deployment) armOmissionRule(ctx context.Context, relayIP string) error {
	o := d.trace.drop
	o.mu.Lock()
	o.listening = true
	o.mu.Unlock()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case e := <-o.chosen:
		if !dockerID.MatchString(d.networkID) {
			return errors.New("trace-network-unconfirmed")
		}
		table := "relais_pt_" + d.owner
		// All predicates are read from typed deployment and caller data.
		// The rate limit also permits at most one drop if the header is replayed.
		rules := fmt.Sprintf(`create table ip %s
add counter ip %s omitted
add chain ip %s ingress { type filter hook input priority -100; policy accept; }
add rule ip %s ingress iifname "br-%s" ip saddr %s ip daddr 10.42.0.1 udp sport 24780 udp dport %d @th,64,16 & 0xc07f == 0x806f @th,80,16 %d @th,96,32 %d @th,128,32 %d limit rate 1/day burst 1 packets counter name omitted drop
`, table, table, table, table, d.networkID[:12], relayIP, e.Flow, e.Seq, e.TS, e.SSRC)
		result, err := d.command(ctx, "arm-echo-omission", []string{"nft", "-f", "-"}, []byte(rules))
		// An interrupted executor can lose the acknowledgement after the
		// atomic transaction applied. Retain the run-owned table for cleanup.
		if err == nil || result.Code == nil {
			o.table = table
		}
		if err == nil {
			o.receipt.Ordinal = e.Ordinal
		}
		return err
	}
}
func (d *Deployment) finishOmission() (err error) {
	o := d.trace.drop
	if o == nil || o.table == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	defer func() {
		clean, done := context.WithTimeout(context.Background(), 15*time.Second)
		defer done()
		_, e := d.command(clean, "remove-echo-omission", []string{"nft", "delete", "table", "ip", o.table}, nil)
		if e == nil {
			o.table = ""
		}
		err = errors.Join(err, e)
	}()
	r, err := d.command(ctx, "read-echo-omission", []string{"nft", "-j", "list", "counter", "ip", o.table, "omitted"}, nil)
	if err != nil {
		return err
	}
	var envelope struct {
		Nftables []struct {
			Counter *struct {
				Family, Table, Name string
				Packets             *uint64
			}
		}
	}
	if err = json.Unmarshal(r.Stdout, &envelope); err != nil {
		return err
	}
	for _, v := range envelope.Nftables {
		if c := v.Counter; c != nil && c.Name == "omitted" && c.Table == o.table && c.Family == "ip" && c.Packets != nil {
			o.receipt.Packets = *c.Packets
			return nil
		}
	}
	return errors.New("echo-omission-counter-unavailable")
}
func (r omissionReceipt) verified(m traceManifest, result j.Result) bool {
	if !m.Complete || r.Packets != 1 || r.Ordinal == 0 || result.Latched || len(m.Calls) != 3 || len(result.Cases) != 2 {
		return false
	}
	a, b := result.Cases[0], result.Cases[1]
	if a.Case != "A" || a.Procedure != "complete" || a.Cleanup != "confirmed" || a.Outcome != "pass" || len(a.Calls) != 3 || b.Outcome != "not-run" {
		return false
	}
	target := a.Calls[2]
	if target.Ordinal != 3 || target.Audio.Settled-target.Audio.Returned != 1 || target.Audio.BudgetedLosses != 1 {
		return false
	}
	// Every other track must show complete delivery in the judge itself.
	for _, row := range a.Calls {
		if row.Video.Settled != row.Video.Returned || (row.Ordinal != 3 && row.Audio.Settled != row.Audio.Returned) {
			return false
		}
	}
	found := false
	for _, call := range m.Calls {
		if call.Call != 3 {
			if call.Losses != 0 {
				return false
			}
			continue
		}
		found = true
		if call.Incomplete || call.Losses != 1 || call.Localized != 1 || len(call.Findings) != 1 {
			return false
		}
		f := call.Findings[0]
		if f.Ordinal != r.Ordinal || f.LastPresent != "caller-ingress" || f.FirstAbsent != "socket-read" {
			return false
		}
	}
	return found
}
