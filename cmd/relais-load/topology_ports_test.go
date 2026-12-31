package main

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMediaAndLegPortsAreUDP(t *testing.T) {
	require.True(t, bindsUDP("-media"))
	require.True(t, bindsUDP("-leg"))
	require.False(t, bindsUDP("-http"))
}
