package controlplane

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/relaishq/relais/pkg/framecache"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// Control may stop after persisting End, before either the release or its
// reply. The stored source or transferred candidate is enough to finish End.
func TestRebuildEndsRecordedTenure(t *testing.T) {
	for _, path := range []string{"source", "candidate", "already-released"} {
		t.Run(path, func(t *testing.T) {
			forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
				ctx := t.Context()
				p, a, b, _ := setup(t)
				p.store, a.store, b.store = store, store, store
				id, _, err := p.Create(ctx, "offer", "a")
				require.NoError(t, err)
				old, err := store.Get(ctx, id)
				require.NoError(t, err)
				journal := store.(sessionstore.ControlStore)
				intent := sessionstore.ControlIntent{ID: id, Lease: old, Kind: "end", Token: "old-end"}
				require.NoError(t, journal.PutControlIntent(ctx, intent))
				target := old
				if path == "candidate" {
					target, err = store.Transfer(sessionstore.WithTransitionIntent(ctx, id, intent.Token), old, b.OwnerID(), time.Minute)
					require.NoError(t, err)
				}
				if path == "already-released" {
					require.NoError(t, store.Release(ctx, target))
				}
				next := New(&terminalTenureRelay{fakeRelay: &fakeRelay{}}, store)
				require.NoError(t, next.Register("a", a.addr, a))
				authorizeTestControl(t, next)
				next.SetRelayReady(true)
				require.NoError(t, next.rebuild(ctx, nil))
				ended, err := store.Get(ctx, id)
				require.ErrorIs(t, err, sessionstore.ErrEnded)
				require.True(t, sameTenure(target, ended))
				require.True(t, a.runs(id), "rebuild must not resend the worker command")
				intents, err := journal.ControlIntents(ctx)
				require.NoError(t, err)
				require.Empty(t, intents)
			})
		})
	}
}

func TestInterruptedEndWithOptionalFrameDeletion(t *testing.T) {
	for _, tc := range []struct {
		name        string
		conditional bool
		wantFrames  int
	}{
		{"conditional-cache", true, 0},
		{"store-only-cache", false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			p, a, _, base := setup(t)
			lease, err := p.store.Claim(ctx, "interrupted", a.OwnerID(), time.Minute)
			require.NoError(t, err)
			relay := &terminalTenureRelay{fakeRelay: base}
			p.SetRelay(relay)
			cache := framecache.NewMemory(framecache.Limits{})
			p.config.FrameCache = cache
			if !tc.conditional {
				p.config.FrameCache = struct{ framecache.Store }{cache}
			}
			frame := framecache.Frame{Track: framecache.Track{Kind: "video", SSRC: 1}, Keyframe: true, Packets: []framecache.Packet{{Marker: true, Payload: []byte("old")}}}
			require.NoError(t, cache.Append(ctx, lease.SessionID, frame))
			authorizeTestControl(t, p)
			p.SetRelayReady(true)
			intent := sessionstore.ControlIntent{ID: lease.SessionID, Kind: "end", Token: "old", Lease: lease}
			require.NoError(t, p.restart.store.PutControlIntent(ctx, intent))

			require.NoError(t, p.rebuild(ctx, nil))
			ended, err := p.store.Get(ctx, lease.SessionID)
			require.ErrorIs(t, err, sessionstore.ErrEnded)
			require.True(t, sameTenure(lease, ended))
			require.Equal(t, []sessionstore.Lease{lease}, relay.forgottenTenures)
			intents, err := p.restart.store.ControlIntents(ctx)
			require.NoError(t, err)
			require.Empty(t, intents)
			frames, err := cache.Current(ctx, lease.SessionID, frame.Track)
			require.NoError(t, err)
			require.Len(t, frames, tc.wantFrames)
		})
	}
}

func TestInterruptedEndPreservesReusedID(t *testing.T) {
	forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
		ctx := t.Context()
		p, a, b, _ := setup(t)
		p.store, a.store, b.store = store, store, store
		id, _, err := p.Create(ctx, "old", "a")
		require.NoError(t, err)
		old, err := store.Get(ctx, id)
		require.NoError(t, err)
		journal := store.(sessionstore.ControlStore)
		intent := sessionstore.ControlIntent{ID: id, Lease: old, Kind: "end", Token: "interrupted"}
		require.NoError(t, journal.PutControlIntent(ctx, intent))
		candidate, err := store.Transfer(sessionstore.WithTransitionIntent(ctx, id, intent.Token), old, b.OwnerID(), time.Minute)
		require.NoError(t, err)
		require.NoError(t, store.Release(ctx, candidate))
		a.next = 0
		nextID, _, err := p.Create(ctx, "new", "a")
		require.NoError(t, err)
		require.Equal(t, id, nextID)
		next, err := store.Get(ctx, id)
		require.NoError(t, err)
		frame := framecache.Frame{Track: framecache.Track{Kind: "video", SSRC: 1}, Keyframe: true, Packets: []framecache.Packet{{Marker: true, Payload: []byte("new")}}}
		cache := framecache.NewMemory(framecache.Limits{})
		require.NoError(t, cache.Append(ctx, id, frame))
		r := &terminalTenureRelay{fakeRelay: &fakeRelay{}}
		fresh := New(r, store)
		require.NoError(t, fresh.Register("a", a.addr, a))
		fresh.config.FrameCache = cache
		authorizeTestControl(t, fresh)
		fresh.SetRelayReady(true)
		require.NoError(t, fresh.rebuild(ctx, nil))
		current, err := store.Get(ctx, id)
		require.NoError(t, err)
		require.True(t, sameTenure(next, current))
		status, err := fresh.Status(ctx)
		require.NoError(t, err)
		require.Len(t, status.Calls, 1)
		require.Equal(t, next.Epoch, status.Calls[0].Epoch)
		require.Len(t, r.forgottenTenures, 2)
		var epochs []uint64
		for _, l := range r.forgottenTenures {
			epochs = append(epochs, l.Epoch)
		}
		require.ElementsMatch(t, []uint64{old.Epoch, candidate.Epoch}, epochs)
		frames, err := cache.Current(ctx, id, frame.Track)
		require.NoError(t, err)
		require.Len(t, frames, 1)
		intents, err := journal.ControlIntents(ctx)
		require.NoError(t, err)
		require.Empty(t, intents)
	})
}

type reclaimDuringEndCleanup struct {
	*terminalTenureRelay
	onForget func()
}

func (r *reclaimDuringEndCleanup) ForgetSessionTenure(ctx context.Context, lease sessionstore.Lease) error {
	if r.onForget != nil {
		r.onForget()
		r.onForget = nil
	}
	return r.terminalTenureRelay.ForgetSessionTenure(ctx, lease)
}

func TestReclaimedCallSurvivesEndCleanupAfterRelease(t *testing.T) {
	ctx := t.Context()
	p, a, _, base := setup(t)
	id, _, err := p.Create(ctx, "old", "a")
	require.NoError(t, err)
	old, err := p.store.Get(ctx, id)
	require.NoError(t, err)
	cache := framecache.NewMemory(framecache.Limits{})
	p.config.FrameCache = cache
	authorizeTestControl(t, p)
	intent := sessionstore.ControlIntent{ID: id, Kind: "end", Token: "old", Lease: old}
	require.NoError(t, p.restart.store.PutControlIntent(ctx, intent))
	frame := framecache.Frame{Track: framecache.Track{Kind: "video", SSRC: 1}, Keyframe: true, Packets: []framecache.Packet{{Marker: true, Payload: []byte("reclaimed")}}}
	r := &reclaimDuringEndCleanup{terminalTenureRelay: &terminalTenureRelay{fakeRelay: base}}
	var next sessionstore.Lease
	r.onForget = func() {
		ended, err := p.store.Get(ctx, id)
		require.ErrorIs(t, err, sessionstore.ErrEnded)
		require.True(t, sameTenure(old, ended))
		next, err = p.store.Claim(ctx, id, a.OwnerID(), time.Minute)
		require.NoError(t, err)
		p.adoptCreatedCall(next, "")
		require.NoError(t, cache.Append(ctx, id, frame))
	}
	p.SetRelay(r)
	p.SetRelayReady(true)
	require.NoError(t, p.rebuild(ctx, nil))
	require.Nil(t, r.onForget)
	status, err := p.Status(ctx)
	require.NoError(t, err)
	require.Len(t, status.Calls, 1)
	require.Equal(t, next.Epoch, status.Calls[0].Epoch)
	frames, err := cache.Current(ctx, id, frame.Track)
	require.NoError(t, err)
	require.Len(t, frames, 1)
	require.Equal(t, frame.Packets, frames[0].Packets)
}

// A failed route cleanup leaves the exact End intent across a second restart.
// With no terminal slot receipt, every named relay checks only the old tenure.
func TestInterruptedEndRetriesRouteAfterIDReuse(t *testing.T) {
	ctx := t.Context()
	store := sessionstore.NewMemory()
	first, _ := handoffPlane(t, store, true)
	old := handoffCalls(t, first, 2)[1]
	intent := sessionstore.ControlIntent{ID: old.SessionID, Kind: "end", Lease: old, Token: "old"}
	require.NoError(t, store.PutControlIntent(ctx, intent))
	blocked, _ := handoffPlane(t, store, true)
	authorizeTestControl(t, blocked)
	binding := blocked.relaySet["r2"]
	binding.Relay = &unavailableCleanupRelay{terminalTenureRelay: &terminalTenureRelay{fakeRelay: &fakeRelay{}}, blocked: true}
	blocked.relaySet["r2"] = binding
	require.ErrorIs(t, blocked.rebuild(ctx, nil), sessionstore.ErrTransient)
	ended, err := store.Get(ctx, old.SessionID)
	require.ErrorIs(t, err, sessionstore.ErrEnded)
	require.True(t, sameTenure(old, ended))
	intents, err := store.ControlIntents(ctx)
	require.NoError(t, err)
	require.Len(t, intents, 1)
	require.Equal(t, intent.Token, intents[0].Token)
	require.NoError(t, blocked.ReleaseControl(ctx))
	next, err := store.Claim(ctx, old.SessionID, old.Worker, time.Minute)
	require.NoError(t, err)
	fresh, relays := handoffPlane(t, store, true)
	authorizeTestControl(t, fresh)
	require.NoError(t, fresh.rebuild(ctx, nil))
	for _, r := range relays {
		require.Equal(t, []string{fmt.Sprintf("forget-%d", old.Epoch)}, r.commands[old.SessionID])
	}
	current, err := store.Get(ctx, old.SessionID)
	require.NoError(t, err)
	require.True(t, sameTenure(next, current))
	intents, err = store.ControlIntents(ctx)
	require.NoError(t, err)
	require.Empty(t, intents)
}
