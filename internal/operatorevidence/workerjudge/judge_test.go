package workerjudge

import (
	"compress/gzip"
	"encoding/json"
	"io"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func fixture(t *testing.T) Input {
	t.Helper()
	f, err := os.Open("testdata/replacement.json.gz")
	require.NoError(t, err)
	defer f.Close()
	z, err := gzip.NewReader(f)
	require.NoError(t, err)
	defer z.Close()
	var in Input
	require.NoError(t, json.NewDecoder(z).Decode(&in))
	return in
}

func TestStoredRows(t *testing.T) {
	f, err := os.Open("testdata/replacement.json.gz")
	require.NoError(t, err)
	defer f.Close()
	z, err := gzip.NewReader(f)
	require.NoError(t, err)
	defer z.Close()
	raw, err := io.ReadAll(z)
	require.NoError(t, err)
	in, err := DecodeInput(raw)
	require.NoError(t, err)
	got, err := json.Marshal(Judge(in))
	require.NoError(t, err)
	want, err := os.ReadFile("testdata/replacement.rows.json")
	require.NoError(t, err)
	require.Equal(t, string(want), string(got)+"\n")
}

func TestAmbiguousOrUnknownWireFormat(t *testing.T) {
	for _, raw := range []string{`{"version":2}`, `{"version":1,"version":1}`, `{"version":1,"Version":1}`, `{"version":1,"a":{"unrecognized":true}}`, `{"version":1}{}`} {
		_, err := DecodeInput([]byte(raw))
		require.Error(t, err, raw)
	}
	in, err := DecodeInput([]byte(`{"version":1}`))
	require.NoError(t, err)
	r := Judge(in)
	require.Len(t, r.Cases[0].Calls, 3)
	require.Len(t, r.Cases[1].Calls, 2)
	require.Equal(t, uncertain, r.Cases[0].Outcome)
}

func TestMembershipAdmissionAndOwnership(t *testing.T) {
	tests := []struct {
		name, which, outcome, cause string
		change                      func(*Case)
	}{
		{"wrong target", "A", uncertain, "owner-target", func(c *Case) { c.Actions[0].Target = c.Before.Members[1].Worker.Instance }},
		{"planned shutdown", "A", uncertain, "owner-target", func(c *Case) { c.Actions[0].WithoutShutdown = false }},
		{"old identity", "A", uncertain, "replacement-identity", func(c *Case) { c.After.Members[1].Worker.Instance = c.Before.Members[0].Worker.Instance }},
		{"address reuse", "A", uncertain, "replacement-identity", func(c *Case) { c.After.Members[1].Worker.Address = c.Before.Members[0].Worker.Address }},
		{"wrong recovery", "A", fail, "handoff-owner", func(c *Case) {
			o := &c.After.Owners[0]
			o.Process = c.Admission.Worker.Process
			o.Registration = c.Admission.Worker.Registration
			c.Handoff.To = *o
		}},
		{"old epoch", "B", fail, "handoff-owner", func(c *Case) { c.After.Owners[0].Epoch = c.Handoff.From.Epoch; c.Handoff.To = c.After.Owners[0] }},
		{"two live owners", "A", fail, "conflicting-owners", func(c *Case) {
			o := c.After.Owners[2]
			o.Session = c.Expected[0].Session
			c.After.Owners = append(c.After.Owners, o)
		}},
		{"loss with missing caller", "A", fail, "call-lost", func(c *Case) { c.Calls = nil; c.Handoff.Result = "lost" }},
		{"survivor epoch changed", "B", fail, "unaffected-owner-changed", func(c *Case) { c.After.Owners[1].Epoch++ }},
		{"no owner affected", "B", uncertain, "initial-call-distribution", func(c *Case) {
			c.Before.Owners[0].Registration = c.Before.Owners[1].Registration
			c.Before.Owners[0].Process = c.Before.Owners[1].Process
			c.After.Owners[0] = c.Before.Owners[0]
		}},
		{"wrong initial owner despite final placement", "A", fail, "new-call-wrong-owner", func(c *Case) { c.Created.Owner.Registration = c.Before.Members[0].Worker.Registration }},
		{"missing initial placement", "A", uncertain, "creation-receipt", func(c *Case) { c.Created = Placement{} }},
		{"challenge mismatch", "A", uncertain, "admission-challenge-binding", func(c *Case) { c.Admission.AnsweredChallenge = c.Admission.Worker.Process }},
		{"inventory of a prior process", "A", uncertain, "admission-challenge-binding", func(c *Case) { c.Admission.InventoryProcess = c.Before.Members[0].Worker.Process }},
		{"pinned new call", "A", uncertain, "unpinned-placement", func(c *Case) { c.Calls[2].Placement = "pinned" }},
		{"status only", "A", uncertain, "admission-proof", func(c *Case) { c.Admission.Source = "status" }},
		{"stale challenge", "A", uncertain, "admission-proof", func(c *Case) { c.Admission.Challenge = "stale" }},
		{"missing empty inventory", "A", uncertain, "admission-proof", func(c *Case) { c.Admission.Inventory = nil }},
		{"admission from old control", "A", uncertain, "admission-proof", func(c *Case) { c.Admission.Control = "other" }},
		{"bad credential admitted", "A", fail, "unauthorized-admission", func(c *Case) { c.Admission.Heartbeat = "rejected"; c.Calls = nil }},
		{"unauthorized admission after unknown mutation", "A", fail, "unauthorized-admission", func(c *Case) { c.Actions[0].Effect = "unknown"; c.Admission.Heartbeat = "rejected" }},
		{"retired application unhealthy", "B", uncertain, "zone-return", func(c *Case) { c.Actions[0].Activities[1].ServingBefore = false }},
		{"healthy machine without serving application", "A", uncertain, "restored-membership", func(c *Case) { c.After.Members[1].Serving = false }},
		{"fresh member denied", "A", fail, "replacement-registration-denied", func(c *Case) { c.Admission.Decision = "denied"; c.After = Snapshot{} }},
		{"boot failed", "A", fail, "replacement-boot-failed", func(c *Case) {
			c.Admission.Source = "production-boot"
			c.Admission.Decision = "failed"
			c.After = Snapshot{}
		}},
		{"explicit unready pair", "A", fail, "replacement-pair-ineligible", func(c *Case) { m := &c.After.Members[1]; m.Unready = m.Ready[1:]; m.Ready = m.Ready[:1] }},
		{"old relay epoch", "A", uncertain, "restored-membership", func(c *Case) { c.After.Members[1].Ready[1].Epoch++ }},
		{"early retirement", "A", fail, "premature-retirement", func(c *Case) {
			c.Retired.LastPresent -= 2 * time.Second
			c.Retired.FirstAbsent = c.Retired.LastContact + 2*time.Minute - 1
		}},
		{"poll straddles grace", "A", uncertain, "retirement-grace-unproven", func(c *Case) { c.Retired.LastPresent-- }},
		{"leases still held", "A", fail, "premature-retirement", func(c *Case) { *c.Retired.Leases = 1 }},
		{"setup retire", "B", uncertain, "activity-attribution", func(c *Case) { c.Actions[0].Activities[1].Action = "setup" }},
		{"old activity cursor", "B", uncertain, "activity-attribution", func(c *Case) { c.Actions[0].Activities[0].Cursor = c.Before.Cursor }},
		{"health replacement", "B", uncertain, "activity-attribution", func(c *Case) { c.Actions[0].Activities[1].Cause = "unhealthy" }},
		{"owner health unknown", "B", uncertain, "zone-return", func(c *Case) { c.Actions[0].Activities[1].HealthyBefore = false }},
		{"capacity refused", "B", uncertain, "fault-unproven", func(c *Case) { c.Actions[0].Effect = "refused" }},
		{"repair", "A", uncertain, "close-unproven", func(c *Case) { c.Close.Unassisted = false }},
		{"stale release", "A", uncertain, "lease-release", func(c *Case) { c.Close.Released = c.Close.Released[1:] }},
		{"missing row", "B", uncertain, "caller-missing", func(c *Case) { c.Calls = c.Calls[1:] }},
		{"duplicate row", "A", uncertain, "caller-binding", func(c *Case) { c.Calls[1] = c.Calls[0] }},
		{"wrong peer", "B", fail, "peer-changed", func(c *Case) { c.Calls[1].FinalPeer = "reconnected" }},
		{"mixed caller generation", "B", uncertain, "caller-binding", func(c *Case) { c.Calls[0].Binding.Generation = "other" }},
		{"different build", "A", uncertain, "admission-proof", func(c *Case) { c.Admission.Binding.Builds = "other" }},
		{"different run", "A", uncertain, "handoff-receipt", func(c *Case) { c.Handoff.Binding.Run = "other" }},
		{"different step", "B", uncertain, "fault-unproven", func(c *Case) { c.Actions[0].Binding.Step = "setup" }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			in := fixture(t)
			idx := 0
			c := &in.A
			if tc.which == "B" {
				c = &in.B
				idx = 1
			}
			tc.change(c)
			r := Judge(in).Cases[idx]
			require.Equal(t, tc.outcome, r.Outcome, r.Causes)
			require.Contains(t, r.Causes, tc.cause)
			require.Len(t, r.Calls, 3-idx)
		})
	}
}

// Replace just the interval that crosses a chosen instant. The two returned
// packets are exact caller observations on opposite sides of the gap.
func pause(t *Track, at, length time.Duration) {
	start, end := at-length/2, at+(length-length/2)
	t.Arrivals = slices.DeleteFunc(t.Arrivals, func(v time.Duration) bool { return v >= start && v <= end })
	t.Arrivals = append(t.Arrivals, start, end)
	slices.Sort(t.Arrivals)
}

func TestMediaEvidence(t *testing.T) {
	const ms = time.Millisecond
	for _, tc := range []struct {
		name, which, outcome, cause string
		mutate                      func(*Case)
	}{
		{"takeover below", "A", pass, "", func(c *Case) { pause(c.Calls[0].Audio, 4*time.Second, 2*time.Second-1) }},
		{"takeover exact", "A", fail, "video-pause-ceiling", func(c *Case) { pause(c.Calls[0].Video, 4*time.Second, 2*time.Second) }},
		{"definite ceiling with uncertain event window", "A", fail, "audio-pause-ceiling", func(c *Case) {
			c.Handoff.Completion.Upper += 3 * time.Second
			pause(c.Calls[0].Audio, 4*time.Second, 2*time.Second)
		}},
		{"move inclusive", "B", pass, "", func(c *Case) { pause(c.Calls[0].Audio, 3800*ms, 70*ms) }},
		{"move plus one", "B", fail, "audio-handoff-gap", func(c *Case) { pause(c.Calls[0].Audio, 3800*ms, 70*ms+1) }},
		{"move start missing", "B", uncertain, "event-clock", func(c *Case) { c.Handoff.ActualStart = nil }},
		{"baseline spread", "B", uncertain, "audio-handoff-gap", func(c *Case) {
			pause(c.Calls[0].Audio, 2900*ms, 100*ms)
			pause(c.Calls[0].Audio, 3100*ms, 100*ms)
			pause(c.Calls[0].Audio, 3300*ms, 100*ms)
		}},
		{"steady inclusive", "A", pass, "", func(c *Case) { pause(c.Calls[1].Video, 15*time.Second, 150*ms) }},
		{"steady outside event", "A", fail, "video-outside-gap", func(c *Case) { pause(c.Calls[0].Video, 15*time.Second, 150*ms+1) }},
		{"tail loss", "A", fail, "audio-outside-gap", func(c *Case) {
			tr := c.Calls[1].Audio
			tr.Arrivals = slices.DeleteFunc(tr.Arrivals, func(v time.Duration) bool { return v > 69*time.Second })
		}},
		{"silent healthy call", "A", fail, "video-silent", func(c *Case) {
			tr := c.Calls[1].Video
			tr.Arrivals = []time.Duration{}
			tr.Live = []Return{}
			tr.Delivery.Returned = 0
			tr.Delivery.Lost = tr.Delivery.Sent
			tr.Delivery.LostAt = slices.Repeat([]time.Duration{2 * time.Second}, tr.Delivery.Lost)
		}},
		{"caller stopped sending before event", "A", uncertain, "audio-send-coverage", func(c *Case) {
			tr := c.Calls[0].Audio
			tr.Live = tr.Live[:1]
			tr.LastWrite = 2 * time.Second
			tr.Arrivals = slices.DeleteFunc(tr.Arrivals, func(v time.Duration) bool { return v > 2*time.Second })
		}},
		{"missing history", "A", uncertain, "audio-track-missing", func(c *Case) { c.Calls[2].Audio = nil }},
		{"generator saturated", "A", uncertain, "caller-generator", func(c *Case) {
			for i := range c.Generator.Samples {
				*c.Generator.Samples[i].CPU = 99
			}
			pause(c.Calls[0].Audio, 4*time.Second, 2*time.Second)
		}},
		{"generator missing with corruption", "A", fail, "media-integrity", func(c *Case) { c.Generator.Samples = nil; *c.Calls[0].Transport.IntegrityErrors = 1 }},
		{"unsettled accounting", "A", uncertain, "audio-delivery-accounting", func(c *Case) { c.Calls[1].Audio.Delivery.Unsettled++ }},
		{"outside content loss", "B", fail, "video-content-lost", func(c *Case) {
			d := c.Calls[1].Video.Delivery
			d.LostAt = []time.Duration{8 * time.Second}
			d.Returned--
			d.Lost++
		}},
		{"ice restart", "B", fail, "peer-changed", func(c *Case) { *c.Calls[0].Transport.Restarts = 1 }},
		{"no hangup", "A", uncertain, "hangup-unconfirmed", func(c *Case) { c.Calls[1].HungUp = false }},
		{"short hold", "A", uncertain, "consent-hold", func(c *Case) { c.Calls[0].Consent.Last = 64040*ms - 1 }},
		{"exact hold", "A", pass, "", func(c *Case) { c.Calls[0].Consent.Last = 64040 * ms }},
		{"missing consent", "A", uncertain, "consent-evidence", func(c *Case) { c.Calls[0].Consent = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := fixture(t)
			idx := 0
			c := &in.A
			if tc.which == "B" {
				idx = 1
				c = &in.B
			}
			tc.mutate(c)
			r := Judge(in).Cases[idx]
			require.Equal(t, tc.outcome, r.Outcome, r.Causes)
			if tc.cause != "" {
				require.Contains(t, r.Causes, tc.cause)
			}
		})
	}
}

func TestSeparateStatusesAndUnknownEffectLatch(t *testing.T) {
	in := fixture(t)
	in.A.Cleanup = "failed"
	in.A.Cost = "pending"
	r := Judge(in)
	require.Equal(t, pass, r.Cases[0].Outcome)
	require.Equal(t, "failed", r.Cases[0].Cleanup)
	require.Equal(t, "pending", r.Cases[0].Cost)
	in.A.Actions[0].Effect = "unknown"
	in.A.Procedure = "failed"
	r = Judge(in)
	require.True(t, r.Latched)
	require.Contains(t, r.Cases[1].Causes, "fault-after-latch")
	in.B.Actions = nil
	in.B.Procedure = skipped
	r = Judge(in)
	require.True(t, r.Latched)
	require.Equal(t, uncertain, r.Cases[0].Outcome)
	require.Len(t, r.Cases[0].Calls, 3)
	require.Equal(t, skipped, r.Cases[1].Outcome)
	require.Len(t, r.Cases[1].Calls, 2)
	for _, row := range r.Cases[1].Calls {
		require.Equal(t, skipped, row.Outcome)
	}
}

func TestZoneReturnCanUseCrashTakeover(t *testing.T) {
	in := fixture(t)
	in.B.Handoff.Path = "takeover"
	in.B.Handoff.ActualStart = nil
	r := Judge(in).Cases[1]
	require.Equal(t, pass, r.Outcome)
	require.Equal(t, pass, r.HealthyOwnerTakeover)
	require.Equal(t, 1, r.Takeovers)
	require.Nil(t, r.Calls[0].KillToLive)
	in.B.Handoff.ActualStart = &Bounds{Lower: 3500 * time.Millisecond, Upper: 3500 * time.Millisecond}
	in.B.Handoff.Origin = "action-ack"
	r = Judge(in).Cases[1]
	require.Nil(t, r.Calls[0].KillToLive)
	in.B.Handoff.Origin = "worker-kill"
	in.B.Handoff.OriginProcess = in.B.Handoff.From.Process
	r = Judge(in).Cases[1]
	require.Equal(t, pass, r.Outcome)
	require.Equal(t, &Bounds{Lower: 540 * time.Millisecond, Upper: 540 * time.Millisecond}, r.Calls[0].KillToLive)
}

func TestQualifiedPauseSurvivesMissingAttribution(t *testing.T) {
	for _, tc := range []struct {
		name   string
		call   int
		change func(*Case)
	}{
		{"unknown effect", 0, func(c *Case) { c.Actions[0].Effect = "unknown" }},
		{"missing completion", 0, func(c *Case) { c.Handoff.Completion = nil }},
		{"unbound owner snapshot", 1, func(c *Case) { c.Before.Binding.Step = "x" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := fixture(t)
			tc.change(&in.A)
			track := in.A.Calls[tc.call].Audio
			pause(track, 30*time.Second, 5*time.Second)
			row := Judge(in).Cases[0]
			require.Equal(t, fail, row.Outcome)
			require.Equal(t, fail, row.Calls[tc.call].Audio.Outcome)
			require.Contains(t, row.Calls[tc.call].Audio.Causes, "pause-ceiling")
		})
	}
}

func TestPostSnapshotCannotSkipGroupActivity(t *testing.T) {
	in := fixture(t)
	in.B.After.Cursor += 5
	r := Judge(in).Cases[1]
	require.Equal(t, uncertain, r.Outcome)
	require.Contains(t, r.Causes, "activity-attribution")
}

func TestNewCallNeedsThirtySecondsOfService(t *testing.T) {
	shorten := func(c *Call) {
		c.Hangup = c.Started + 5*time.Second
		c.Consent.Last = c.Hangup
		c.Consent.Requests, c.Consent.Answers = 2, 2
		for _, track := range []*Track{c.Audio, c.Video} {
			track.Arrivals = slices.DeleteFunc(track.Arrivals, func(at time.Duration) bool { return at > c.Hangup })
			track.Live[1] = Return{Sent: c.Hangup - time.Millisecond, Received: c.Hangup}
			track.LastWrite = track.Live[1].Sent
			track.Written = len(track.Arrivals)
			track.Delivery.Sent, track.Delivery.Returned = track.Written, track.Written
		}
	}
	for _, tc := range []struct {
		name, outcome, cause string
		change               func(*Call)
	}{
		{"planned short call", fail, "service-too-short", shorten},
		{"unknown hangup reason", uncertain, "live-hold", func(c *Call) { shorten(c); c.PlannedHangup = false }},
		{"missing hangup", uncertain, "hangup-unconfirmed", func(c *Call) { shorten(c); c.HungUp = false }},
		{"late first returned media", fail, "service-too-short", func(c *Call) {
			c.Video.Live[0] = Return{Sent: c.Hangup - time.Second, Received: c.Hangup - time.Second + time.Millisecond}
		}},
		{"missing live hold", uncertain, "live-hold", func(c *Call) { c.Video.Live = c.Video.Live[:1] }},
		{"missing consent hold", uncertain, "consent-hold", func(c *Call) { c.Consent.Last = c.Consent.First + time.Second }},
		{"only one consent answer", uncertain, "consent-evidence", func(c *Call) { c.Consent.Answers = 1; c.Consent.Requests = 1 }},
		{"exact common hold", pass, "", func(c *Call) {
			end := c.Consent.First + 30*time.Second
			c.Consent.Last = end
			for _, track := range []*Track{c.Audio, c.Video} {
				track.Live[1] = Return{Sent: end, Received: end + time.Millisecond}
			}
		}},
		{"media hold one ns short", uncertain, "live-hold", func(c *Call) {
			end := c.Consent.First + 30*time.Second
			c.Video.Live[1] = Return{Sent: end - 1, Received: end + time.Millisecond}
		}},
		{"new call gap", fail, "video-outside-gap", func(c *Call) { pause(c.Video, c.Started+time.Second, 151*time.Millisecond) }},
		{"new call lost content", fail, "audio-content-lost", func(c *Call) {
			d := c.Audio.Delivery
			d.LostAt = []time.Duration{c.Started + time.Second}
			d.Lost++
			d.Returned--
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := fixture(t)
			tc.change(&in.A.Calls[2])
			r := Judge(in).Cases[0].Calls[2]
			require.Equal(t, tc.outcome, r.Outcome, r.Causes)
			if tc.cause != "" {
				require.Contains(t, r.Causes, tc.cause)
			} else {
				require.Empty(t, r.Causes)
			}
		})
	}
}

func TestPauseWithoutAttributionRequiresQualifiedEvidence(t *testing.T) {
	for _, tc := range []struct {
		name    string
		gap     time.Duration
		change  func(*Case)
		outcome string
	}{
		{"exact ceiling", 2 * time.Second, func(*Case) {}, fail},
		{"below ceiling", 2*time.Second - 1, func(*Case) {}, uncertain},
		{"missing history", 5 * time.Second, func(c *Case) { c.Calls[0].Audio.Complete = false }, uncertain},
		{"generator saturated", 5 * time.Second, func(c *Case) { *c.Generator.Samples[30].CPU = 99 }, uncertain},
		{"stopped sending", 5 * time.Second, func(c *Case) { c.Calls[0].Audio.LastWrite = 2 * time.Second }, uncertain},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := fixture(t)
			in.A.Actions[0].Effect = "unknown"
			pause(in.A.Calls[0].Audio, 30*time.Second, tc.gap)
			tc.change(&in.A)
			r := Judge(in).Cases[0]
			require.Equal(t, tc.outcome, r.Outcome, r.Causes)
			require.Equal(t, tc.outcome == fail, slices.Contains(r.Calls[0].Audio.Causes, "pause-ceiling"))
		})
	}
}
