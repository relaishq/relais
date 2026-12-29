package main

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIdleHostRequiresMembersAndLinger(t *testing.T) {
	require.ErrorContains(t, runIdleHost(nil), "-idle-relay-stop")
	require.ErrorContains(t, runIdleHost([]string{"-idle-relay=a", "extra"}), "-idle-relay-stop")
	require.ErrorContains(t, runIdleHost([]string{"-idle-relay=a", "-linger=0"}), "positive -linger")
	require.ErrorContains(t, runIdleHost([]string{"-idle-worker=../w"}), "invalid idle worker unit")
}
