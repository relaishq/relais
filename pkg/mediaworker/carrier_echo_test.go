package mediaworker_test

import (
	"context"
	"net"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"

	"github.com/relaishq/relais/pkg/callharness"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/stretchr/testify/require"
)

func TestCarrierPlacementEchoesAudioAndVideo(t *testing.T) {
	carrierEcho(t, "")
}

func TestCarrierBridgeUsesBoundSocket(t *testing.T) {
	t.Run("dial-out wildcard with translated port", func(t *testing.T) { carrierEcho(t, "0.0.0.0:0") })
	t.Run("dial-out IPv6 wildcard with translated port", func(t *testing.T) { carrierEcho(t, "[::]:0") })
	t.Run("IPv6 worker with IPv4 TURN", func(t *testing.T) { carrierEcho(t, "[::1]:0") })
	t.Run("specific non-loopback address", func(t *testing.T) {
		addrs, err := net.InterfaceAddrs()
		require.NoError(t, err)
		for _, addr := range addrs {
			prefix, err := netip.ParsePrefix(addr.String())
			if err == nil && prefix.Addr().Is4() && prefix.Addr().IsGlobalUnicast() {
				carrierEcho(t, netip.AddrPortFrom(prefix.Addr(), 0).String())
				return
			}
		}
		t.Skip("no local non-loopback IPv4 address")
	})
}

func carrierEcho(t *testing.T, bind string) {
	t.Helper()
	handler, workerAddr := mediaworker.LoopbackCarrierSignaling(t, bind)
	signaling := httptest.NewServer(handler)
	defer signaling.Close()
	h, err := callharness.Start(callharness.Options{External: &callharness.ExternalTopology{
		SignalingURL: signaling.URL + "/calls", RelayAddr: workerAddr,
		Status: func(context.Context) (controlplane.Status, error) { return controlplane.Status{}, nil },
	}})
	require.NoError(t, err)
	defer h.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	call, err := h.Dial(ctx, callharness.CallOptions{Worker: -1, Video: true})
	require.NoError(t, err)
	require.NoError(t, call.SendMedia(ctx, 2*time.Second))
	report, err := call.Hangup(ctx)
	require.NoError(t, err)
	require.Positive(t, report.Track("audio").Packets)
	require.Positive(t, report.Track("video").Video.KeyframesDecoded)
}
