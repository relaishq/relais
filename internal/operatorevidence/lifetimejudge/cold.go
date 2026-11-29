package lifetimejudge

import (
	"errors"
	"slices"
	"time"

	"github.com/relaishq/relais/pkg/callharness"
)

type ColdMedia struct {
	SubmitToAudio       time.Duration `json:"submitToAudioNs"`
	DialToAudio         time.Duration `json:"dialToAudioNs"`
	DialToVideo         time.Duration `json:"dialToDecodedVideoNs,omitempty"`
	MatchedAudioPackets int           `json:"matchedAudioPackets"`
}

func hasMonotonic(t time.Time) bool {
	return t != t.Round(0) //nolint:staticcheck // QF1009: Round(0) strips the monotonic reading. Equal compares the same instant.
}

// MeasureColdMedia runs inside the caller, while both time values still have
// their process-local monotonic readings. Serialized wall times cannot be used.
func MeasureColdMedia(submitted time.Time, report *callharness.Report) (*ColdMedia, error) {
	if report == nil || !hasMonotonic(submitted) || !hasMonotonic(report.StartedAt) || report.StartedAt.Before(submitted) {
		return nil, errors.New("missing caller monotonic start")
	}
	audio := report.Track("audio")
	if audio == nil || audio.Packets <= 0 || audio.UnmatchedPayloads != 0 || audio.FirstArrival <= 0 || report.SentAudio.Frames <= 0 || report.SentAudio.SSRC == 0 || audio.SSRC == 0 {
		return nil, errors.New("first matched decrypted audio unavailable")
	}
	m := &ColdMedia{SubmitToAudio: report.StartedAt.Sub(submitted) + audio.FirstArrival, DialToAudio: audio.FirstArrival, MatchedAudioPackets: audio.Packets}
	if video := report.Track("video"); video != nil && video.Video != nil {
		m.DialToVideo = video.Video.FirstDecodedFrameAt
	}
	return m, nil
}

type ColdSummary struct {
	MemoryMiB int            `json:"memoryMiB"`
	Complete  bool           `json:"complete"`
	Expected  int            `json:"expected"`
	Counts    map[string]int `json:"counts"`
	Outcome   string         `json:"outcome"`
	// Percentiles describe observed cold successes. Counts retain censoring.
	P50 *time.Duration `json:"observedP50Ns"`
	P95 *time.Duration `json:"observedP95Ns"`
}

func coldStatus(c *Cold, invocation string) string {
	if c == nil {
		return "missing"
	}
	switch c.Class {
	case "warm":
		if c.InitInvocation == invocation {
			return "warm"
		}
		return "unknown"
	case "unknown":
		return "unknown"
	case "cold":
		if !c.FreshProcess || c.InvocationOrdinal != 1 || c.InitInvocation != invocation {
			return "unknown"
		}
		if c.Media == nil || c.Media.MatchedAudioPackets <= 0 || c.Media.DialToAudio <= 0 || c.Media.SubmitToAudio < c.Media.DialToAudio || c.Media.DialToVideo < 0 {
			return "missing"
		}
		return "cold"
	default:
		return "invalid"
	}
}

func summarizeCold(rows []Row, size int) ColdSummary {
	s := ColdSummary{MemoryMiB: size, Counts: map[string]int{}, Outcome: "inconclusive"}
	var observed []time.Duration
	for _, r := range rows {
		if r.Phase != "cold" || r.MemoryMiB != size {
			continue
		}
		s.Expected++
		s.Counts[r.Status]++
		if r.Status == "cold" {
			observed = append(observed, r.Media.SubmitToAudio)
		}
	}
	s.Complete = len(observed) == s.Expected
	if len(observed) > 0 {
		slices.Sort(observed)
		s.P50, s.P95 = rank(observed, 50), rank(observed, 95)
	}
	// A bound timeout or failure ranks at positive infinity. Count proven
	// misses so unknown trials cannot erase a failure or qualify a pass.
	misses := s.Counts["timeout"] + s.Counts["failed"]
	for _, d := range observed {
		if d > 2*time.Second {
			misses++
		}
	}
	required := (95*s.Expected + 99) / 100
	if s.Expected-misses < required {
		s.Outcome = "fail"
	} else if s.Complete {
		s.Outcome = "pass"
	}
	return s
}

func coldOutcome(sizes []ColdSummary) string {
	outcome := "fail"
	for _, s := range sizes {
		if s.Outcome == "pass" {
			return "pass"
		}
		if s.Outcome == "inconclusive" {
			outcome = "inconclusive"
		}
	}
	return outcome
}

// rank takes a nonempty sorted sample.
func rank(sorted []time.Duration, percentile int) *time.Duration {
	v := sorted[(percentile*len(sorted)+99)/100-1]
	return &v
}
