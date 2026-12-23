//go:build !windows

package main

import (
	"context"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/relaishq/relais/internal/clusterprocess"
	"github.com/relaishq/relais/internal/realtime/gptlive/gptlivefake"
	"github.com/relaishq/relais/internal/realtime/realtimetest"
	"github.com/relaishq/relais/internal/workerdriver"
	"github.com/relaishq/relais/pkg/callharness"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/mediaworker"
)

const (
	modelBridgeKey     = "crash-run-loopback-key"
	modelBridgePackets = 50 // 20 ms packets per second of speech
	// modelPermitWait is the least time from a takeover's transfer to the new
	// owner's create: the permit cap, lengthened for clocks that run up to
	// 83,333 ppm fast or slow (ADR 0021 "Cross-epoch replacement"), 5.909 s.
	modelPermitWait = mediaworker.BridgePermitCap * (1e6 + 83_333) / (1e6 - 83_333)
	// modelMediaStall is how long a stream may stand still after the new
	// session settled. It asks only for progress, not for low latency.
	modelMediaStall = time.Second
)

// keepsGoing watches streams, each a packet count, for d. Every stream must
// go on, with no pause over stall, and still go on after d.
func keepsGoing(ctx context.Context, d, stall time.Duration, streams map[string]func() int) error {
	type mark struct {
		count int
		at    time.Time
	}
	marks := map[string]mark{}
	start := time.Now()
	for name, count := range streams {
		marks[name] = mark{count(), start}
	}
	var atEnd map[string]int // the counts at the first look after d
	for {
		now := time.Now()
		first := atEnd == nil && now.Sub(start) >= d
		if first {
			atEnd = map[string]int{}
		}
		done := atEnd != nil
		for name, count := range streams {
			n := count()
			if n > marks[name].count {
				marks[name] = mark{n, now}
			}
			if last := marks[name].at; now.Sub(last) > stall {
				return fmt.Errorf("%s stopped %s into the observation of %s", name, last.Sub(start), d)
			}
			if first {
				atEnd[name] = n
			}
			done = done && n > atEnd[name]
		}
		if done {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// onlyCanceled reports an error made only of context.Canceled. SendMedia joins
// the audio and video senders' errors, so errors.Is would hide a real failure
// of one behind the other's cancellation.
func onlyCanceled(err error) bool {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		return !slices.ContainsFunc(joined.Unwrap(), func(e error) bool { return !onlyCanceled(e) })
	}
	return err == context.Canceled
}

// modelBridgeDrill SIGKILLs the worker that owns an H.264 call on a realtime
// model (ADR 0021 slice 4), once per run, each on a fresh topology. The
// workers are the model-bridge example; the model is the loopback fake, in
// this process. The new owner's model session must start from a whole
// keyframe, audio must go on both ways, and the caller must keep its call.
func modelBridgeDrill(ctx context.Context, manager *clusterprocess.Manager, bin, dir string, env func(run int) []string, runs int, after time.Duration) error {
	for run := 1; run <= runs; run++ {
		runDir := filepath.Join(dir, fmt.Sprintf("model-bridge-%02d", run))
		if err := os.Mkdir(runDir, 0700); err != nil {
			return err
		}
		if err := modelBridgeRun(ctx, manager, bin, runDir, env(run), run, after); err != nil {
			return fmt.Errorf("model bridge run %d: %w (logs %s)", run, err, runDir)
		}
	}
	fmt.Printf("PASS: %d real-process SIGKILLs of a model-bridge worker with H.264 video\n", runs)
	return nil
}

func modelBridgeRun(ctx context.Context, manager *clusterprocess.Manager, bin, dir string, env []string, run int, after time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, after+90*time.Second)
	defer cancel()
	// Each session speaks its own packets, longer than the run lasts.
	speech := func(create int) [][]byte {
		n := modelBridgePackets * int((after+90*time.Second)/time.Second)
		return realtimetest.FixtureM(create*n, realtimetest.TOC20ms)[(create-1)*n:]
	}
	fake, err := gptlivefake.New(gptlivefake.Options{Key: modelBridgeKey, OutputFor: speech, OutputInterval: time.Second / modelBridgePackets})
	if err != nil {
		return err
	}
	defer fake.Close()
	topology, err := newPairTopology(manager, dir, env, "", 0, 0)
	if err != nil {
		return err
	}
	defer topology.close()
	release := &pairRelease{Dir: bin, Version: "model-bridge"}
	if err := topology.startRelay(ctx, release); err != nil {
		return err
	}
	worker := workerdriver.Options{Binary: release.binary("model-bridge"), Agent: "model", Args: []string{"-agent-split-checkpoints"}}
	workerEnv := append(slices.Clone(env), "RELAIS_MODEL_API_KEY="+modelBridgeKey, "RELAIS_MODEL_ADAPTER=openai-gpt-live/v1", "RELAIS_MODEL_ENDPOINT="+fake.URL, "RELAIS_MODEL_LOOPBACK_TEST=1")
	for i := range topology.workers {
		p, err := topology.launch(pairWorkerName(i), "worker", release, workerEnv, worker.Command(bin, "-name", strconv.Itoa(i), "-media", topology.workerMedia[i], "-http", topology.workerHTTP[i],
			"-relay-leg", topology.relayLeg, "-relay-media", topology.relayMedia, "-control", "http://"+topology.controlAddr)...)
		if err != nil {
			return err
		}
		topology.workers[i] = p
		if err := topology.ready(ctx, p, 10*time.Second); err != nil {
			return err
		}
	}
	if _, err := topology.startControl(ctx, release); err != nil {
		return err
	}
	h, err := callharness.Start(callharness.Options{External: &callharness.ExternalTopology{
		SignalingURL: "http://" + topology.controlAddr + "/calls",
		RelayAddr:    netip.MustParseAddrPort(topology.relayMedia),
	}})
	if err != nil {
		return err
	}
	defer func() { _ = h.Close() }()
	call, err := h.Dial(ctx, callharness.CallOptions{H264Video: true, RecordAudioHashes: true, Worker: -1})
	if err != nil {
		return err
	}
	mediaCtx, stop := context.WithCancel(ctx)
	sent := make(chan error, 1)
	go func() { sent <- call.SendMedia(mediaCtx, time.Hour) }()
	joined := false
	defer func() {
		stop()
		if !joined {
			<-sent
		}
	}()

	spoken := [][][]byte{speech(1), speech(2)}
	heard := func(create int) int {
		counts, _ := gptlivefake.SpeechProblems(call.ReceivedAudio(), spoken)
		return counts[create-1]
	}
	// settled waits until a session has two seconds of media in each direction.
	settled := func(create int) error {
		for len(fake.Video(create)) < 60 || len(fake.Audio(create)) < 100 || heard(create) < 100 {
			if err := topology.pause(ctx, 50*time.Millisecond); err != nil {
				return fmt.Errorf("model session %d has %d video and %d audio packets, the caller heard %d: %w", create, len(fake.Video(create)), len(fake.Audio(create)), heard(create), err)
			}
		}
		return nil
	}
	if err := settled(1); err != nil {
		return err
	}
	status, err := topology.controlStatus(ctx)
	if err != nil {
		return err
	}
	if len(status.Calls) != 1 || len(status.Takeovers) != 0 {
		return fmt.Errorf("before the crash: %d calls, %d takeovers", len(status.Calls), len(status.Takeovers))
	}
	owner, err := strconv.Atoi(status.Calls[0].Owner)
	if err != nil {
		return err
	}
	victim := topology.workers[owner].Child
	before := heard(1)
	killed := time.Now()
	if err := victim.SignalGroup(syscall.SIGKILL); err != nil {
		return err
	}
	h.RecordProcessKill(status.Calls[0].Owner, killed)
	<-victim.Done()
	if err := victim.Err(); err == nil || !strings.Contains(err.Error(), "killed by "+syscall.SIGKILL.String()) {
		return fmt.Errorf("the owning worker did not die of SIGKILL: %v", err)
	}
	status, err = topology.waitControl(ctx, 5*time.Second, "takeover", func(s controlplane.Status) bool { return len(s.Takeovers) == 1 })
	if err != nil {
		return err
	}
	event := status.Takeovers[0]
	if event.Lost || event.Error != "" || status.LostCount != 0 {
		return fmt.Errorf("takeover failed: %+v", event)
	}
	takeover := time.Since(killed)
	if err := settled(2); err != nil {
		return err
	}
	if err := keepsGoing(ctx, after, modelMediaStall, map[string]func() int{
		"caller audio at the model": func() int { return len(fake.Audio(2)) },
		"caller video at the model": func() int { return len(fake.Video(2)) },
		"model audio at the caller": func() int { return len(call.ReceivedAudio()) },
	}); err != nil {
		return err
	}
	stop()
	mediaErr := <-sent
	joined = true
	if !onlyCanceled(mediaErr) {
		return fmt.Errorf("caller media: %w", mediaErr)
	}
	report, err := call.Hangup(ctx)
	if err != nil {
		return err
	}

	creates := fake.Creates()
	// Control starts a takeover before the transfer, so this bound never fails
	// a correct run, but it misses a wait cut short by less than that lead.
	// pkg/mediaworker's takeover tests check the wait from the transfer.
	// Both are wall clock times on this host.
	permitWait := creates[1].At.Round(0).Sub(event.Start)
	activation := fake.Audio(2)[0].At.Sub(killed)
	keyframe := fake.Video(2)[0].At.Sub(killed)
	fmt.Printf("MODEL_BRIDGE run=%d killed_worker=%d pid=%d takeover_ms=%.1f takeover_to_create_ms=%.1f model_audio_ms=%.1f model_keyframe_ms=%.1f session_1_video=%d session_2_video=%d session_2_audio=%d caller_heard=%d/%d\n",
		run, owner, victim.PID(), ms(takeover), ms(permitWait), ms(activation), ms(keyframe), len(fake.Video(1)), len(fake.Video(2)), len(fake.Audio(2)), heard(1), heard(2))
	var problems []string
	for create := 1; create <= 2; create++ {
		for _, p := range append(gptlivefake.VideoProblems(fake.Video(create)), gptlivefake.AudioProblems(fake.Audio(create))...) {
			problems = append(problems, fmt.Sprintf("model session %d: %s", create, p))
		}
	}
	_, speechProblems := gptlivefake.SpeechProblems(call.ReceivedAudio(), spoken)
	for _, p := range speechProblems {
		problems = append(problems, "model audio at the caller: "+p)
	}
	if n := len(creates); n != 2 {
		problems = append(problems, fmt.Sprintf("%d model sessions, want one per owner", n))
	}
	if permitWait < modelPermitWait {
		problems = append(problems, fmt.Sprintf("a new model session %s after the takeover began: the dead owner's permit had not expired", permitWait))
	}
	if heard(1) < before {
		problems = append(problems, "the caller heard less than before the crash")
	}
	if !report.ConnectedThroughout() || report.Renegotiations != 0 || report.ICERestarts != 0 || report.OfferAnswerExchanges != 1 || report.DecryptionFailures.Total() != 0 || report.RemoteAddr != topology.relayMedia {
		problems = append(problems, fmt.Sprintf("the caller did not keep its connection: renegotiations=%d ice_restarts=%d offers=%d decryption_failures=%d remote=%s",
			report.Renegotiations, report.ICERestarts, report.OfferAnswerExchanges, report.DecryptionFailures.Total(), report.RemoteAddr))
	}
	if len(problems) > 0 {
		return fmt.Errorf("%d problems, the first: %q", len(problems), problems[:min(len(problems), 5)])
	}
	return nil
}
