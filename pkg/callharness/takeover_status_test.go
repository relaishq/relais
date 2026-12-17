package callharness

import (
	"context"
	"testing"
	"time"

	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/stretchr/testify/require"
)

func TestStatusHistoryDoesNotTurnDeferredMoveIntoTakeover(t *testing.T) {
	r := newRecorder()
	c := &Call{harness: &Harness{external: &ExternalTopology{}, workers: &workers{}}, rec: r, remoteUfrag: "call"}
	// The operator request already owns the planned-move caller record.
	move := moveRecord{start: r.start.Add(time.Second), end: r.start.Add(1030 * time.Millisecond), from: 0, to: 1}
	c.rec.move(move)
	events := []controlplane.MoveResult{
		{Kind: "move", ID: "call", From: "0", To: "1", Start: move.start, End: r.start.Add(1200 * time.Millisecond)},
		{Kind: "takeover", ID: "call", From: "1", To: "0", LastHeartbeat: r.start.Add(2 * time.Second), DetectedAt: r.start.Add(2400 * time.Millisecond), End: r.start.Add(2500 * time.Millisecond)},
	}
	read := func(context.Context) (controlplane.Status, error) { return controlplane.Status{Takeovers: events}, nil }
	require.NoError(t, c.collectStatusTakeovers(context.Background(), read))
	require.NoError(t, c.collectStatusTakeovers(context.Background(), read))
	require.Len(t, c.rec.moves, 2, "deferred move history must not duplicate or relabel the operator record")
	require.Equal(t, move.start, c.rec.moves[0].start)
	require.Equal(t, move.end, c.rec.moves[0].end)
	require.Equal(t, "takeover", c.rec.moves[1].kind)
	require.Equal(t, 400*time.Millisecond, c.rec.moves[1].detection)
}

// One SIGKILL gives one control takeover event. A slow remote kill (#780)
// records the kill only after the 1 s maintenance poll has already read
// the event, so its derived start moves from the last heartbeat to the kill
// time between reads. The caller must still hold one takeover, starting at
// the kill.
func TestStatusTakeoverReadBeforeKillRecordedStaysOneEvent(t *testing.T) {
	for _, tc := range []struct {
		name       string
		killBefore bool
	}{
		{name: "kill recorded after first poll", killBefore: false},
		{name: "kill recorded before first poll", killBefore: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRecorder()
			c := &Call{harness: &Harness{external: &ExternalTopology{}, workers: &workers{}, failures: map[string][]time.Time{}}, rec: r, remoteUfrag: "call"}
			kill := r.start.Add(10 * time.Second)
			detected := kill.Add(900 * time.Millisecond)
			events := []controlplane.MoveResult{{Kind: "takeover", ID: "call", From: "1", To: "0",
				LastHeartbeat: kill.Add(-200 * time.Millisecond), DetectedAt: detected, Start: detected, End: kill.Add(1277 * time.Millisecond)}}
			read := func(context.Context) (controlplane.Status, error) { return controlplane.Status{Takeovers: events}, nil }
			if tc.killBefore {
				c.harness.RecordProcessKill("1", kill)
			}
			require.NoError(t, c.collectStatusTakeovers(context.Background(), read)) // maintenance poll
			if !tc.killBefore {
				c.harness.RecordProcessKill("1", kill)
			}
			require.NoError(t, c.collectStatusTakeovers(context.Background(), read)) // hangup read
			require.Len(t, c.rec.moves, 1, "one control takeover must stay one caller entry")
			require.Equal(t, "takeover", c.rec.moves[0].kind)
			require.Equal(t, kill, c.rec.moves[0].start, "timing starts at the kill once it is known")
			require.Equal(t, 900*time.Millisecond, c.rec.moves[0].detection)

			// A later takeover of the same call from the same worker, with its own
			// detection and end, stays a second entry.
			second := events[0]
			second.DetectedAt, second.Start, second.End = detected.Add(20*time.Second), detected.Add(20*time.Second), kill.Add(21*time.Second)
			events = append(events, second)
			require.NoError(t, c.collectStatusTakeovers(context.Background(), read))
			require.Len(t, c.rec.moves, 2, "a different control event is a different entry")
		})
	}
}
