package mediaworker_test

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/relaishq/relais/pkg/callharness"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/stretchr/testify/require"
)

func TestCarrierPlacementEchoesAudioAndVideo(t *testing.T) {
	handler, workerAddr := mediaworker.LoopbackCarrierSignaling(t)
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
