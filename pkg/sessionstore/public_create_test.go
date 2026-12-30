package sessionstore

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestPublicCreateDecisionProtectsAndBoundsAnswer(t *testing.T) {
	forComponentStores(t, func(t *testing.T, store Store) {
		ctx := t.Context()
		journal := store.(ControlStore)
		wakes := store.(PublicCreateStore)
		lease, err := journal.ClaimControl(ctx, "controller", 10*time.Second)
		require.NoError(t, err)
		req := WakeRequest{ID: "create:bound-request"}
		res, err := wakes.ReserveWake(ctx, req, 10*time.Second)
		require.NoError(t, err)
		prior := json.RawMessage(`{"phase":"pending"}`)
		next := json.RawMessage(`{"phase":"answered"}`)
		require.NoError(t, wakes.BeginWakeCreate(ctx, lease, res, hex.EncodeToString(req.Digest[:]), prior))
		expiry := time.Now().Add(time.Minute)
		const secret = "private-answer-password"
		require.ErrorIs(t, wakes.AdvancePublicCreate(ctx, ControlLease{}, res, prior, next, true, secret, expiry), ErrLeaseLost)
		require.ErrorIs(t, wakes.AdvancePublicCreate(ctx, lease, res, next, next, true, secret, expiry), ErrWakeConflict)
		require.ErrorIs(t, wakes.AdvancePublicCreate(ctx, lease, res, prior, next, true, strings.Repeat("x", MaxPublicAnswerBytes+1), expiry), ErrControlLimit)
		require.ErrorIs(t, wakes.AdvancePublicCreate(ctx, lease, res, prior, next, true, secret, time.Now().Add(-time.Second)), ErrWakeExpired)
		rows, err := wakes.PendingWakes(ctx, lease)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.NoError(t, wakes.AdvancePublicCreate(ctx, lease, res, prior, next, true, secret, expiry))
		records, err := journal.ControlRecords(ctx, lease)
		require.NoError(t, err)
		require.Equal(t, next, records[req.ID])
		rows, err = wakes.PendingWakes(ctx, lease)
		require.NoError(t, err)
		require.Empty(t, rows)
		var sealed []byte
		if m, ok := store.(*Memory); ok {
			sealed = m.createAnswers[req.ID].sealed
		} else {
			r := store.(*Redis)
			key := r.wakeKeys("public_answer", req.ID)[2]
			sealed, err = r.client.Get(ctx, key).Bytes()
			require.NoError(t, err)
			ttl, err := r.client.PTTL(ctx, key).Result()
			require.NoError(t, err)
			require.Positive(t, ttl)
			require.LessOrEqual(t, ttl, time.Minute)
		}
		require.NotEmpty(t, sealed)
		require.False(t, bytes.Contains(sealed, []byte(secret)))
		_, err = componentEngine(store).openCreateAnswer("another-key", sealed)
		require.Error(t, err)
		require.Error(t, wakes.AdvancePublicCreate(ctx, lease, res, prior, prior, false, "", expiry))
		answer, err := wakes.PublicCreateAnswer(ctx, lease, req.ID)
		require.NoError(t, err)
		require.Equal(t, secret, answer)

		req.ID = "create:failed-request"
		res, err = wakes.ReserveWake(ctx, req, 10*time.Second)
		require.NoError(t, err)
		require.NoError(t, wakes.BeginWakeCreate(ctx, lease, res, hex.EncodeToString(req.Digest[:]), prior))
		ending := json.RawMessage(`{"phase":"ending"}`)
		require.NoError(t, wakes.AdvancePublicCreate(ctx, lease, res, prior, ending, false, "", expiry))
		// A delayed success from the same control tenure cannot beat End.
		require.ErrorIs(t, wakes.AdvancePublicCreate(ctx, lease, res, prior, next, true, secret, expiry), ErrWakeConflict)
		_, err = wakes.PublicCreateAnswer(ctx, lease, req.ID)
		require.ErrorIs(t, err, ErrWakeExpired)
		rows, err = wakes.PendingWakes(ctx, lease)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.True(t, rows[0].Dispatched)
		require.NoError(t, wakes.AdvancePublicCreate(ctx, lease, res, ending, json.RawMessage(`{"phase":"ended"}`), true, "", expiry))

	})
}

func TestCreateBurstLeavesSafetyRecordCapacity(t *testing.T) {
	forComponentStores(t, func(t *testing.T, store Store) {
		ctx := t.Context()
		control := store.(ControlStore)
		lease, err := control.ClaimControl(ctx, "owner", 30*time.Second)
		require.NoError(t, err)
		for i := range MaxCreateRecords {
			key := fmt.Sprintf("create:%d", i)
			require.NoError(t, control.PutControlRecord(ctx, lease, key, json.RawMessage(`true`)))
		}
		require.ErrorIs(t, control.PutControlRecord(ctx, lease, "create:overflow", json.RawMessage(`true`)), ErrControlLimit)
		for _, key := range []string{"relay-cutoff:r0", "drain:worker", "worker:worker"} {
			require.NoError(t, control.PutControlRecord(ctx, lease, key, json.RawMessage(`true`)))
		}
	})
}

func TestWarmFinalDecisionSurvivesLateWorkerFinish(t *testing.T) {
	forComponentStores(t, func(t *testing.T, s Store) {
		ctx := t.Context()
		store := s.(PublicCreateStore)
		lease, err := s.(ControlStore).ClaimControl(ctx, "owner", time.Second)
		require.NoError(t, err)
		warm := WakeReservation{RequestID: "create:late-finish"}
		prior := json.RawMessage(`{"worker":"a"}`)
		answered := json.RawMessage(`{"disposition":"answered"}`)
		refused := json.RawMessage(`{"disposition":"failed"}`)
		require.ErrorIs(t, store.AdvancePublicCreate(ctx, lease, warm, nil, answered, true, "SDP", time.Now().Add(time.Minute)), ErrWakeConflict)
		require.NoError(t, store.BeginWakeCreate(ctx, lease, warm, "binding", prior))
		require.NoError(t, store.AdvancePublicCreate(ctx, lease, warm, prior, answered, true, "SDP", time.Now().Add(time.Minute)))
		require.Error(t, store.FinishWakeCreate(ctx, lease, warm, refused))
		record, _, err := store.CreateRecord(ctx, lease, warm.RequestID, "", false)
		require.NoError(t, err)
		require.Equal(t, answered, record)
	})
}
