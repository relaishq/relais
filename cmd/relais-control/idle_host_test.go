package main

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIdleHostRequiresMembersAndLinger(t *testing.T) {
	require.ErrorContains(t, runIdleHost(nil), "-idle-relay-stop")
	members := []string{"-idle-relay=a", "-idle-relay-stop=one", "-idle-worker=w"}
	for i := range members {
		require.ErrorContains(t, runIdleHost(slices.Delete(slices.Clone(members), i, i+1)), "requires at least one", "without %s", members[i])
	}
	require.ErrorContains(t, runIdleHost(append(slices.Clone(members), "extra")), "requires at least one")
	require.ErrorContains(t, runIdleHost(append(slices.Clone(members), "-linger=0")), "positive -linger")
	require.ErrorContains(t, runIdleHost(append(slices.Clone(members), "-idle-worker=../w")), "invalid idle worker unit")
}
