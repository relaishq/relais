package gptlivefake

import (
	"crypto/sha256"
	"fmt"

	"github.com/relaishq/relais/internal/realtime"
	"github.com/relaishq/relais/internal/realtime/realtimetest"
)

// VideoProblems lists what a decoder in one session could not play: any inter
// picture before the session's first whole keyframe or after a loss, and any
// second video source.
func VideoProblems(video []VideoPacket) []string {
	var packets []realtime.Packet
	var problems []string
	for i, p := range video {
		if p.SSRC != video[0].SSRC {
			problems = append(problems, fmt.Sprintf("packet %d: a second video source", i))
		}
		packets = append(packets, p.Packet)
	}
	return append(problems, realtimetest.H264Problems(packets)...)
}

// AudioProblems lists the holes and repeats in one session's caller audio.
// Every caller payload must be unique.
func AudioProblems(audio []AudioPacket) []string {
	var problems []string
	seen := map[[32]byte]bool{}
	for i, p := range audio {
		if seen[p.Hash] {
			problems = append(problems, fmt.Sprintf("packet %d: its payload came before", i))
		}
		seen[p.Hash] = true
		if i == 0 {
			continue
		}
		if step := audio[i].Seq - audio[i-1].Seq; step != 1 {
			problems = append(problems, fmt.Sprintf("packet %d: sequence step %d", i, int16(step)))
		}
	}
	return problems
}

// FixtureProblems also checks the payloads: each packet is the next one of
// the fixture the caller sent. first is where in the fixture audio starts.
func FixtureProblems(audio []AudioPacket, fixture [][]byte) (first int, problems []string) {
	problems = AudioProblems(audio)
	places := map[[32]byte]int{}
	for i, payload := range fixture {
		places[sha256.Sum256(payload)] = i
	}
	for i, p := range audio {
		at, ok := places[p.Hash]
		switch {
		case !ok:
			problems = append(problems, fmt.Sprintf("packet %d: not in the fixture", i))
		case i == 0:
			first = at
		case at != first+i:
			problems = append(problems, fmt.Sprintf("packet %d: fixture packet %d, want %d", i, at, first+i))
		}
	}
	return first, problems
}

// SpeechProblems checks what the caller heard, as ordered hashes, against
// what each session spoke, in order: each session's speech from its first
// packet, with no hole, repeat or foreign packet, until the next session's. It
// returns how many packets of each session the caller heard.
func SpeechProblems(heard [][32]byte, spoken [][][]byte) (counts []int, problems []string) {
	type place struct{ session, index int }
	places := map[[32]byte]place{}
	for session, payloads := range spoken {
		for index, payload := range payloads {
			places[sha256.Sum256(payload)] = place{session, index}
		}
	}
	counts = make([]int, len(spoken))
	last := 0
	for i, hash := range heard {
		at, ok := places[hash]
		switch {
		case !ok:
			problems = append(problems, fmt.Sprintf("packet %d: no session spoke it", i))
			continue
		case at.session < last:
			problems = append(problems, fmt.Sprintf("packet %d: session %d after session %d", i, at.session+1, last+1))
		case at.index != counts[at.session]:
			problems = append(problems, fmt.Sprintf("packet %d: session %d speech %d, want %d", i, at.session+1, at.index, counts[at.session]))
		}
		last = max(last, at.session)
		counts[at.session] = at.index + 1
	}
	return counts, problems
}
