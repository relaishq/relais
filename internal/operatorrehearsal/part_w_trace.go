package operatorrehearsal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	j "github.com/relaishq/relais/internal/operatorevidence/workerjudge"
	pt "github.com/relaishq/relais/internal/packettrace"
	"github.com/relaishq/relais/pkg/callharness"
)

// The deployment owns the collectors. Source aliases identify a physical
// member incarnation, including a new worker placed in an old logical slot.
type workerTrace struct {
	armElapsed time.Duration
	pacing     []tracePacing
	journal    *pt.Journal
	app        *pt.Writer
	collectors map[string]*pt.Collector
	drop       *echoOmission
}
type tracePacing struct {
	Case      string        `json:"case"`
	Intervals int           `json:"intervals"`
	PeakCPU   float64       `json:"peakCpuPerCore"`
	PeakP99   time.Duration `json:"peakIntervalP99Ns"`
	Sent      uint64        `json:"sentFrames"`
	Skipped   uint64        `json:"skippedTicks"`
}
type traceCoverage struct {
	Complete        bool `json:"complete"`
	CountsMatch     bool `json:"countsMatch"`
	ArtifactFailure bool `json:"artifactFailure,omitempty"`
}
type traceManifest struct {
	traceCoverage
	Arm      time.Duration    `json:"armNs"`
	Finalize time.Duration    `json:"finalizeNs"`
	Pacing   []tracePacing    `json:"generator"`
	Version  int              `json:"version"`
	SHA256   string           `json:"sha256"`
	Calls    []pt.CallSummary `json:"calls"`
}

// Match the published counts to the ordinary judge's measured rows,
// including runs where case A stopped the procedure before B.
func (m traceManifest) matchesCounts(result j.Result) bool {
	var rows int
	for _, c := range result.Cases {
		for _, row := range c.Calls {
			if row.Audio.Settled == 0 {
				continue
			}
			rows++
			call := traceCall(c.Case, row.Ordinal)
			if !slices.ContainsFunc(m.Calls, func(s pt.CallSummary) bool {
				return s.Call == call && s.Settled == row.Audio.Settled && s.Losses == row.Audio.Settled-row.Audio.Returned
			}) {
				return false
			}
		}
	}
	return rows > 0 && rows == len(m.Calls)
}

func newWorkerTrace(inject bool) *workerTrace {
	j := pt.NewJournal()
	t := &workerTrace{journal: j, app: j.Open(pt.Application), collectors: map[string]*pt.Collector{}}
	if inject {
		t.drop = newEchoOmission()
	}
	return t
}
func (d *Deployment) armTrace(ctx context.Context, slot, ip string, source pt.Source) error {
	start := time.Now()
	d.trace.journal.Expect(source)
	err := d.startTrace(ctx, slot, ip, source)
	d.trace.armElapsed += time.Since(start)
	if d.trace.drop != nil {
		return err
	}
	// Failed arming leaves an expected source without a stream. Normal
	// rehearsals continue and publish that gap in coverage.
	return nil
}

func (d *Deployment) startTrace(ctx context.Context, slot, ip string, source pt.Source) error {
	config := pt.CaptureConfig{Source: source, LocalIP: netip.MustParseAddr(ip), CallerIP: netip.MustParseAddr("10.42.0.1"),
		Relays: [2]netip.Addr{netip.MustParseAddr(d.Topology.Hosts["relay"].IP), netip.MustParseAddr(d.Topology.Hosts["relay-two"].IP)}}
	if source == pt.Caller {
		if !dockerID.MatchString(d.networkID) {
			return errors.New("trace-network-unconfirmed")
		}
		config.Interface = "br-" + d.networkID[:12]
	} else {
		id := d.containerIDs[slot]
		if !dockerID.MatchString(id) {
			return errors.New("trace-member-unconfirmed")
		}
		r, err := d.command(ctx, "trace-namespace", []string{"docker", "inspect", "--format", "{{.State.Pid}}", id}, nil)
		if err != nil {
			return err
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(r.Stdout)))
		if err != nil || pid <= 1 {
			return errors.New("trace-namespace-unavailable")
		}
		config.NamespacePID, config.Interface = pid, "eth0"
	}
	c, err := pt.Start(d.trace.journal, config)
	if err != nil {
		return err
	}
	d.trace.collectors[slot] = c
	return nil
}
func (d *Deployment) armInitialTraces(ctx context.Context) error {
	for _, s := range []struct {
		slot, ip string
		source   pt.Source
	}{
		{"caller", "10.42.0.1", pt.Caller},
		{"relay", d.Topology.Hosts["relay"].IP, pt.RelayOne}, {"relay-two", d.Topology.Hosts["relay-two"].IP, pt.RelayTwo},
		{"w1", d.Topology.Hosts["w1"].IP, pt.WorkerOne}, {"w2", d.Topology.Hosts["w2"].IP, pt.WorkerTwo},
	} {
		if err := d.armTrace(ctx, s.slot, s.ip, s.source); err != nil {
			return err
		}
	}
	return nil
}
func (g *simulatedGroup) omitDuringService(ctx context.Context, b j.Binding, ids []j.CallID) error {
	if b.Case == "A" && b.Step == "service" && len(ids) == 1 && ids[0].Ordinal == 3 {
		return g.armOmission(ctx, ids[0])
	}
	return nil
}

func traceCall(caseName string, n int) uint8 {
	if caseName == "B" {
		return uint8(3 + n)
	}
	return uint8(n)
}

var callerHops = [...]pt.Hop{0, callharness.AudioPacketized: pt.Packetized, callharness.AudioSocketWrite: pt.SocketWrite, callharness.AudioSocketRead: pt.SocketRead, callharness.AudioTrackRead: pt.TrackRead, callharness.AudioMatched: pt.Matched, callharness.AudioSampleWritten: pt.SampleWritten}

func (t *workerTrace) audio(caseName string, n int) func(callharness.AudioReceipt) {
	call := traceCall(caseName, n)
	return func(r callharness.AudioReceipt) {
		e := pt.Event{Header: pt.Header{SSRC: r.SSRC, Seq: r.Sequence, TS: r.Timestamp}, Hop: callerHops[r.Boundary], Call: call, Flow: r.Port, Ordinal: r.Ordinal, SentAt: int64(r.SentAt), Length: r.Length, Bytes: r.Bytes, ErrorCode: uint8(r.ErrorCode)}
		t.app.Add(e)
		if call == 3 && t.drop != nil {
			t.drop.observe(e)
		}
	}
}
func (t *workerTrace) delivered(caseName string, n int, d callharness.ContentDelivery) {
	call := traceCall(caseName, n)
	v := pt.Delivery{Call: call, Settled: d.Sent, Lost: d.Lost}
	for _, at := range d.LostAt {
		v.LostAt = append(v.LostAt, int64(at))
	}
	t.journal.RecordDelivery(v)
}

func (t *workerTrace) recordPacing(caseName string, samples []j.Sample) {
	p := tracePacing{Case: caseName}
	for _, s := range samples {
		if s.CPU == nil || s.P99 == nil || s.Skipped == nil {
			continue
		}
		p.Intervals++
		p.PeakCPU = max(p.PeakCPU, *s.CPU)
		p.PeakP99 = max(p.PeakP99, *s.P99)
		p.Sent += s.Sent
		p.Skipped += *s.Skipped
	}
	t.pacing = append(t.pacing, p)
}

// Only fully written, schema-checked files acquire the upload names. Setup
// failures can still publish a valid artifact with incomplete coverage.
func (t *workerTrace) finish(output string) (traceManifest, error) {
	started := time.Now()
	for _, c := range t.collectors {
		c.Close()
	}
	t.app.Close()

	if err := os.MkdirAll(output, 0700); err != nil {
		return traceManifest{}, err
	}
	f, err := os.CreateTemp(output, ".trace-")
	if err != nil {
		return traceManifest{}, err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if err = t.journal.Archive().Write(f); err != nil {
		return traceManifest{}, err
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return traceManifest{}, err
	}
	h := sha256.New()
	a, err := pt.Read(io.TeeReader(f, h))
	if err != nil {
		return traceManifest{}, err
	}
	m := traceManifest{Calls: pt.Analyze(a)}
	m.Complete = a.Complete() && len(m.Calls) > 0 && !slices.ContainsFunc(m.Calls, func(call pt.CallSummary) bool { return call.Incomplete })
	m.Arm, m.Finalize, m.Pacing = t.armElapsed, time.Since(started), t.pacing
	if err = os.Rename(f.Name(), filepath.Join(output, "trace.json.gz")); err != nil {
		return m, err
	}
	m.SHA256 = hex.EncodeToString(h.Sum(nil))
	return m, nil
}

// Publish after cleanup, when the ordinary judge has its final rows.
func (m traceManifest) save(output string) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	mf, err := os.CreateTemp(output, ".manifest-")
	if err != nil {
		return err
	}
	defer os.Remove(mf.Name())
	_, err = mf.Write(append(b, '\n'))
	if err = errors.Join(err, mf.Close()); err != nil {
		return err
	}
	return os.Rename(mf.Name(), filepath.Join(output, "trace-manifest.json"))
}
