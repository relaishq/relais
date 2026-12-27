package mediaworker

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/relaishq/relais/internal/agenthost"
	legacy "github.com/relaishq/relais/pkg/agent"
	agent "github.com/relaishq/relais/pkg/agent/v2"
	"github.com/stretchr/testify/require"
)

// One late Save is a stall of the host: the input is dropped, the accepted
// state is back and the call goes on. Two in a row end the call (#645).
func TestLateSaveDropsOneInput(t *testing.T) {
	inTime := func(context.Context) error { return nil }
	late := func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }
	finishedLate := func(ctx context.Context) error { <-ctx.Done(); return nil }
	run := func(t *testing.T, event agent.Event, check func(rig acceptedEventRig, submit func(save func(context.Context) error) error)) {
		synctest.Test(t, func(t *testing.T) {
			rig := newAcceptedEventRig(t, agenthost.Bounds{}, nil)
			rig.s.worker.cfg.Agent.CallbackTimeout = 100 * time.Millisecond
			_, err := (acceptedEvents{rig.s}).submit(agent.Event{Kind: agent.Started}, eventLive)
			require.NoError(t, err)
			rig.app.handle = func(context.Context, agent.Event) (agent.Effects, error) {
				rig.app.state.Bytes = append(bytes.Clone(rig.app.state.Bytes), '+')
				return agent.Effects{}, nil
			}
			check(rig, func(save func(context.Context) error) error {
				rig.app.save = save
				_, err := (acceptedEvents{rig.s}).submit(event, eventLive)
				return err
			})
		})
	}
	audio := agent.Event{ID: "audio/1/1", Kind: agent.AudioInput, Input: &legacy.Input{Payload: []byte{1}, Progress: legacy.Progress{SSRC: 1, Index: 1}}}
	video := agent.Event{ID: "video/1/1", Kind: agent.VideoInput, Video: &agent.VideoFrame{}}
	for _, tc := range []struct {
		event   agent.Event
		dropped error
	}{{audio, nil}, {video, errVideoDropped}} {
		t.Run(string(tc.event.Kind), func(t *testing.T) {
			run(t, tc.event, func(rig acceptedEventRig, submit func(func(context.Context) error) error) {
				latest := func() agentState { return rig.s.unit.agent.latest }
				for _, stall := range []func(context.Context) error{late, finishedLate} {
					before := cloneAgentState(latest())
					require.ErrorIs(t, submit(stall), tc.dropped)
					require.True(t, agentStateEqual(before, latest()), "the dropped input published nothing")
					require.Equal(t, before.Progress, latest().Progress, "the dropped input was not consumed")
					require.Equal(t, before.State.Bytes, rig.app.state.Bytes, "Restore ran")
					// An accepted event between two stalls resets the count.
					require.NoError(t, submit(inTime))
					require.Equal(t, append(bytes.Clone(before.State.Bytes), '+'), latest().State.Bytes)
				}
				require.ErrorIs(t, submit(late), tc.dropped)
				err := submit(late)
				require.ErrorIs(t, err, legacy.ErrSave)
				require.NotErrorIs(t, err, errVideoDropped)
			})
		})
	}
	for name, tc := range map[string]struct {
		event agent.Event
		save  func(context.Context) error
	}{
		"save error in time":          {audio, func(context.Context) error { return errors.New("broken") }},
		"save deadline of its own":    {audio, func(context.Context) error { return context.DeadlineExceeded }},
		"another event is not resent": {agent.Event{ID: "timer/1", Kind: agent.TimerFired, Timer: &agent.TimerNotice{ID: "t", Generation: 1}}, late},
	} {
		t.Run(name, func(t *testing.T) {
			run(t, tc.event, func(_ acceptedEventRig, submit func(func(context.Context) error) error) {
				require.ErrorIs(t, submit(tc.save), legacy.ErrSave)
			})
		})
	}
}
