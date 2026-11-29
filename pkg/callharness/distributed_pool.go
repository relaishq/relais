package callharness

import "time"

const distributedMoveCeiling = 150 * time.Millisecond

// DistributedPool describes the same guaranteed and possible populations used
// for judgment. Each track has one event interval per included move.
type DistributedPool struct {
	Outcome string                 `json:"outcome"`
	Causes  []string               `json:"causes"`
	Tracks  map[string]PooledTrack `json:"tracks"`
}

type PooledTrack struct {
	Moves       int              `json:"moves"`
	OverCeiling int              `json:"guaranteedOver150ms"`
	Certain     int              `json:"certainIntervals"`
	Possible    int              `json:"possibleIntervals"`
	BaselineP95 DurationInterval `json:"baselineP95"`
	GapP95      DurationInterval `json:"gapP95"`
}

// FailsAbsoluteLimit remains true even if every missing move has zero gap.
func (p PooledTrack) FailsAbsoluteLimit(expected int) bool { return p.OverCeiling > expected/20 }

// HasBaselineSamples reports whether a track can enter the distributed pool.
func (g DistributedGap) HasBaselineSamples() bool {
	return len(g.BaselineCertain) >= baselineMinSamples
}

// JudgeDistributedMoves applies window and pooled-gap policy to moves only.
// The experiment owns its planned population and must check its completeness.
func JudgeDistributedMoves(trials []MoveReport) DistributedPool {
	var moves []MoveReport
	for _, m := range trials {
		if m.Kind == "move" {
			moves = append(moves, m)
		}
	}
	result, count := judgeDistributedPool(moves, false)
	if count == 0 {
		result.Outcome = "inconclusive"
		result.Causes = append(result.Causes, "no distributed moves")
	}
	return result
}
