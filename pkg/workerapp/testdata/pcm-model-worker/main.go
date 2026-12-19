// pcm-model-worker is a worker whose model adapter declares PCM input. v1
// has no codec plug-in, so startup must refuse it with codec_unsupported
// before it opens anything (ADR 0021, slice 1 gate 10).
package main

import (
	"context"
	"errors"

	"github.com/relaishq/relais/internal/realtime"
	"github.com/relaishq/relais/pkg/workerapp"
)

type pcmAdapter struct{}

func (pcmAdapter) Name() string { return "pcm-test/v1" }
func (pcmAdapter) Capabilities() realtime.Capabilities {
	opus := realtime.AudioFormat{Encoding: realtime.EncodingOpus, Framing: realtime.FramingRaw, Channels: 1}
	pcm := opus
	pcm.Encoding = "pcm16"
	return realtime.Capabilities{Input: pcm, Output: opus, Commands: []realtime.CommandKind{realtime.CommandClose}}
}
func (pcmAdapter) Open(context.Context, realtime.OpenRequest, realtime.Sink) (realtime.Session, error) {
	return nil, errors.New("pcm-model-worker: never opened")
}

func main() {
	workerapp.Main(workerapp.Options{DefaultAgent: "model", Agents: []workerapp.Registration{{Name: "model", Model: &workerapp.ModelBridge{Adapter: pcmAdapter{}}}}})
}
