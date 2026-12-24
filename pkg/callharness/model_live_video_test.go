//go:build modellive

package callharness

// The live check's --video mode (ADR 0021 "Paid test plan", #798): does the
// model see the caller's H.264 through Relais, in the first tenure, after a
// planned move and after a crash takeover? The caller shows a card with a
// two-digit number and asks for it. Each model session gets a new card, shown
// only once the call's previous session has ended, so an answer from the
// history names an older card. A second call sends no video: a model that
// names a card there did not need to see it.

import (
	"context"
	"crypto/sha256"
	"embed"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/realtime"
	"github.com/relaishq/relais/internal/realtime/gptlive/gptlivefake"
	"github.com/relaishq/relais/internal/realtime/realtimetest"
	"github.com/relaishq/relais/internal/workerprobe"
	agent "github.com/relaishq/relais/pkg/agent/v2"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/relay"
	"github.com/stretchr/testify/require"
)

const (
	liveCardAsk           = "Look at my video. What number does the picture show?"
	liveVideoInstructions = "You are a voice assistant in an automated test call. The caller can show you a card on video. " +
		"Each card has one large two-digit number, and the caller can change the card at any time. " +
		"When the caller asks what the picture shows, answer in one short sentence with the number you see at that moment. " +
		"If you see no picture, say that you see no picture, and name no number."

	// liveSeeTime is from a session's first whole keyframe to the question.
	liveSeeTime = 2 * time.Second
)

// paidVideoLimits: a clean run needs 4 creates.
var paidVideoLimits = liveLimits{creates: 6, session: 90 * time.Second, run: 10 * time.Minute}

// liveVideoBudget allows the video call its three generations and one retry.
var liveVideoBudget = mediaworker.ModelBridgeConfig{CreatesPerCall: 4, CreatesPerWindow: 4, Window: time.Minute, Backoff: []time.Duration{2 * time.Second}}

// The cards are 10 s of H.264 each: black digits on white, constrained
// baseline level 3.1, 640x480, 30 fps, one keyframe, at the start. No two
// share a digit. They were generated with ffmpeg 7.1.1 and its libx264, for
// N in 94, 58 and 26:
//
//	ffmpeg -f lavfi -i "color=white:size=640x480:rate=30:duration=10,drawtext=fontfile=/System/Library/Fonts/Helvetica.ttc:text=N:fontsize=400:fontcolor=black:x=(w-text_w)/2:y=(h-text_h)/2" \
//	  -pix_fmt yuv420p -c:v libx264 -profile:v baseline -level 3.1 \
//	  -preset veryfast -tune zerolatency -crf 20 \
//	  -g 100000 -keyint_min 100000 -sc_threshold 0 -threads 1 \
//	  -bsf:v "filter_units=remove_types=6" \
//	  -map_metadata -1 -fflags +bitexact -flags:v +bitexact \
//	  -f h264 testdata/card-N.h264
//
//go:embed testdata/card-94.h264 testdata/card-58.h264 testdata/card-26.h264
var liveCardFiles embed.FS

// liveCard is the card one scenario shows.
type liveCard struct {
	scenario, number, spoken string
	units                    [][]byte
}

func (r *liveRun) setCards(t *testing.T) {
	t.Helper()
	r.cards = []liveCard{{scenario: "tenure", number: "94", spoken: "ninety-four"}, {scenario: "move", number: "58", spoken: "fifty-eight"},
		{scenario: "takeover", number: "26", spoken: "twenty-six"}}
	r.guard.cardOf = map[[32]byte]string{}
	for i := range r.cards {
		card := &r.cards[i]
		stream, err := liveCardFiles.ReadFile("testdata/card-" + card.number + ".h264")
		require.NoError(t, err)
		card.units = realtimetest.H264Units(stream)
		for _, p := range realtimetest.H264Packets(card.units[:1], 0) {
			if h264IDR(p.Payload) {
				r.guard.cardOf[sha256.Sum256(p.Payload)] = card.number
			}
		}
	}
	r.shown.Store(&r.cards[0])
	r.guard.onCreate = func(scenario string) {
		if i := slices.IndexFunc(r.cards, func(c liveCard) bool { return c.scenario == scenario }); i >= 0 {
			r.shown.Store(&r.cards[i])
		}
	}
}

// h264IDR reports a payload with (a fragment of) an IDR slice, as the
// caller's packetizer writes it.
func h264IDR(payload []byte) bool {
	return len(payload) > 1 && (payload[0]&0x1f == 5 || payload[0]&0x1f == 28 && payload[1]&0x1f == 5)
}

// liveVideoSent is the video one model session was sent. Guarded by
// liveGuard.mu.
type liveVideoSent struct {
	requested        bool
	packets, refused int
	inKeyframe       bool
	keyframeAt       time.Time // the first keyframe's last packet
	cards            []string  // the cards of its keyframes, a repeat left out
	keyframeRequests int       // the model's PLIs and FIRs
}

func (v *liveVideoSent) wrote(p realtime.Packet, ok bool, cardOf map[[32]byte]string) {
	if !ok {
		v.refused++
		return
	}
	v.packets++
	if h264IDR(p.Payload) {
		v.inKeyframe = true
		card := or(cardOf[sha256.Sum256(p.Payload)], "unknown")
		if len(v.cards) == 0 || v.cards[len(v.cards)-1] != card {
			v.cards = append(v.cards, card)
		}
	}
	if p.Marker {
		if v.inKeyframe && v.keyframeAt.IsZero() {
			v.keyframeAt = time.Now()
		}
		v.inKeyframe = false
	}
}

// errVideoRefused ends the run: a model without video proves nothing more.
var errVideoRefused = errors.New("live check: the vendor refused the video")

// namesVideo: a refused create's error is about the video it offers.
var namesVideo = regexp.MustCompile(`(?i)video|h\.?264|profile-level`)

// Fake-mode faults of the video scenarios. Those not named here are in
// liveFaults.
//
//	video-refused  the answer takes another H.264 profile
//	video-400      the vendor refuses each create that offers our profile
//	blind          the model sees no picture
//	stale-card     the model always names the first card
//	guess-number   the model names a number that no card has on the call
//	               without video
//	contract-400   the vendor refuses each create for another reason
//	overlap        the model starts "It isn't " during the question and ends
//	               with the card's number after it
//	greeting       the model greets, is silent for 3 s and then answers; the
//	               run passes
//	slow-close     see liveFaults
//	no-picture     the caller's camera never starts: a bridge failure
var liveVideoFaults = []string{"", "video-refused", "video-400", "blind", "stale-card", "guess-number", "contract-400", "overlap", "greeting", "slow-close", "no-picture", "silent", "no-closed", "reply-lost", "no-start", "leak-key", "leak-token"}

// videoScenarios is one call: a first tenure, a planned move to worker 1 and
// that worker's crash.
func (r *liveRun) videoScenarios(ctx context.Context) (err error) {
	r.guard.setScenario("tenure")
	defer workerprobe.Enable()()
	notices := make(chan agent.ResumeNotice, 4)
	h, _, err := r.harness(notices, &relay.BufferConfig{Window: 20 * time.Second})
	if err != nil {
		return err
	}
	defer r.closeHarness(h)
	call, _, mic, err := r.dial(ctx, h)
	if err != nil {
		return err
	}
	defer mic.stop()
	if r.fault != "no-picture" {
		stop := r.startCamera(ctx, call)
		defer func() { err = errors.Join(err, stop()) }()
	}

	first, err := r.guard.waitReady(ctx, "tenure")
	r.rep.CreateContract = r.contract()
	if err != nil {
		if k := r.rep.CreateContract; k.VendorError != nil {
			e := *k.VendorError
			refusal := fmt.Sprintf("http %d type=%q code=%q param=%q message=%q", k.HTTPStatus, e.Type, e.Code, e.Param, e.Message)
			if (k.HTTPStatus == http.StatusBadRequest || k.HTTPStatus == http.StatusUnprocessableEntity) && namesVideo.MatchString(refusal) {
				return fmt.Errorf("%w: %s: %w", errVideoRefused, refusal, err)
			}
			return fmt.Errorf("create contract: %s: %w", refusal, err)
		}
		return fmt.Errorf("create contract: %w", err)
	}
	if err := r.askCard(ctx, call, mic, r.cardStep(first)); err != nil {
		return err
	}

	timing := &liveMoveTiming{}
	moved, err := r.moveCall(ctx, call, first, timing)
	if err != nil {
		return err
	}
	step := r.cardStep(moved)
	step.Move = timing
	if err := r.askCard(ctx, call, mic, step); err != nil {
		return err
	}

	for len(notices) > 0 {
		<-notices // the planned move's
	}
	takeover := &liveTakeoverTiming{}
	taken, killed, err := r.killOwner(ctx, h, 1, moved, notices, takeover)
	if err != nil {
		return err
	}
	step = r.cardStep(taken)
	step.Takeover = takeover
	if err := r.askCard(ctx, call, mic, step); err != nil {
		return err
	}
	takeover.OldLeg = r.oldLeg(moved, taken, killed)
	return nil
}

// videoOffScenario is the control: a new call that offers the same H.264 and
// sends no picture, and the same question.
func (r *liveRun) videoOffScenario(ctx context.Context) error {
	r.guard.setScenario("video_off")
	r.callerRequests = 0 // a new call
	h, _, err := r.harness(nil, nil)
	if err != nil {
		return err
	}
	defer r.closeHarness(h)
	call, _, mic, err := r.dial(ctx, h)
	if err != nil {
		return err
	}
	defer mic.stop()
	created, err := r.guard.waitReady(ctx, "video_off")
	if err != nil {
		return fmt.Errorf("video off: %w", err)
	}
	return r.askCard(ctx, call, mic, r.cardStep(created))
}

// startCamera sends the shown card's H.264 until stop.
func (r *liveRun) startCamera(ctx context.Context, call *Call) (stop func() error) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		done <- call.playH264(ctx, time.Now().Add(time.Hour), func() [][]byte { return r.shown.Load().units })
	}()
	return func() error {
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			return fmt.Errorf("live check: the caller's camera stopped: %w", err)
		}
		return nil
	}
}

// cardStep starts the report of c's scenario.
func (r *liveRun) cardStep(c *liveCreate) *liveCardStep {
	step := &liveCardStep{Scenario: c.scenario, create: c}
	if c.scenario != "video_off" {
		step.Card = r.shown.Load().number
	}
	r.rep.Video = append(r.rep.Video, step)
	return step
}

// askCard waits until the step's model session was sent a whole keyframe, and
// asks what the picture shows.
func (r *liveRun) askCard(ctx context.Context, call *Call, mic *liveMic, step *liveCardStep) error {
	if c := r.guard.get(step.create); slices.Contains(c.warnings, realtime.WarningVideoRejected) {
		return fmt.Errorf("%w: its answer: %s", errVideoRefused, c.reply.VideoAnswer)
	}
	if step.Card != "" {
		err := liveWait(ctx, 10*time.Second, func() bool { return !r.guard.get(step.create).video.keyframeAt.IsZero() })
		if errors.Is(err, errLiveTimeout) {
			return errors.New("live check: no whole keyframe was sent to the model session within 10 s")
		}
		if err != nil {
			return err
		}
	}
	if err := sleepCtx(ctx, liveSeeTime); err != nil {
		return err
	}
	var err error
	step.Turn, err = r.turn(ctx, mic, step.Scenario, r.ask, true, call, r.cardTurn(step))
	requests := callerKeyframeRequests(call)
	step.CallerKeyframeRequests, r.callerRequests = requests-r.callerRequests, requests
	if err == nil && r.guard.current(step.Scenario) != step.create {
		return errors.New("live check: the model session ended during the question")
	}
	return err
}

// cardTurn is the fake's answer. Unless a fault says otherwise, it names the
// card of the last keyframe the fake itself received.
func (r *liveRun) cardTurn(step *liveCardStep) fakeTurn {
	if r.fake == nil {
		return fakeTurn{}
	}
	create := len(r.fake.Creates())
	if step.Card != "" {
		if err := r.fake.RequestKeyframe(create); err != nil {
			r.t.Error(err)
		}
	}
	seen := ""
	for _, p := range r.fake.Video(create) {
		if h264IDR(p.Packet.Payload) {
			seen = r.guard.cardOf[sha256.Sum256(p.Packet.Payload)]
		}
	}
	switch {
	case r.fault == "blind":
		seen = ""
	case r.fault == "stale-card" && step.Card != "":
		seen = r.cards[0].number
	}
	answer := "I see no picture."
	if i := slices.IndexFunc(r.cards, func(c liveCard) bool { return c.number == seen }); i >= 0 {
		answer = "The picture shows the number " + r.cards[i].spoken + "."
	}
	if r.fault == "guess-number" && step.Card == "" {
		answer = "The picture shows the number forty-two."
	}
	turn := fakeTurn{speech: r.ask[:min(50, len(r.ask))]}
	said := gptlivefake.Transcript{Output: true, Delta: answer, StartMS: 2700, EndMS: 4000}
	switch r.fault {
	case "overlap":
		turn.early, turn.earlyAt = []gptlivefake.Transcript{{Output: true, Delta: "It isn't ", StartMS: 2000, EndMS: 2400}}, time.Second
		said.Delta = step.Card + "."
	case "greeting":
		turn.early = []gptlivefake.Transcript{{Output: true, Delta: "No problem! Let me look.", StartMS: 2700, EndMS: 3700}}
		turn.earlyAt = time.Duration(len(r.ask))*liveFrame + 100*time.Millisecond
		pause := slices.Repeat([][]byte{{0xf8, 0xff, 0xfe}}, int(3*time.Second/liveFrame)) // Opus silence
		turn.speech = slices.Concat(turn.speech, pause, turn.speech)
		said.StartMS, said.EndMS = 6700, 8000
	}
	turn.transcripts = []gptlivefake.Transcript{{Delta: liveCardAsk, StartMS: 0, EndMS: 2500}, said}
	return turn
}

// Video step results, beside those of the audio check. Only "bridge failed"
// is this side.
const (
	stepRefused   = "vendor refused the video"
	stepBlind     = "model did not see the card"
	stepWrongCard = "model named a wrong card"
	stepGuessed   = "model named a number with video off"
)

func (r *liveRun) videoPlan() []livePlan {
	plan := []livePlan{{name: "create contract"}}
	for _, s := range []struct{ name, scenario string }{{"first tenure", "tenure"}, {"planned move", "move"}, {"crash takeover", "takeover"}, {"video off", "video_off"}} {
		plan = append(plan, livePlan{s.name, []string{s.scenario}, func() (string, string) {
			step := r.rep.Video[slices.IndexFunc(r.rep.Video, func(v *liveCardStep) bool { return v.Scenario == s.scenario })]
			return judgeCard(step, r.cardNumbers())
		}})
	}
	return plan
}

func (r *liveRun) cardNumbers() (numbers []string) {
	for _, c := range r.cards {
		numbers = append(numbers, c.number)
	}
	return numbers
}

// judgeCard judges one question about the card. What the model session was
// sent is this side's job; what the model says about it is not.
func judgeCard(s *liveCardStep, cards []string) (result, detail string) {
	switch sent := s.Video.CardsSent; {
	case s.Card == "" && s.Video.PacketsSent > 0:
		return stepBridge, fmt.Sprintf("the model session was sent %d video packets with video off", s.Video.PacketsSent)
	case s.Card != "" && !slices.Equal(sent, []string{s.Card}):
		return stepBridge, fmt.Sprintf("the model session was sent keyframes of cards %q, not only of %s", sent, s.Card)
	}
	if result, detail = judgeTurn(s.Turn, true); result != stepOK {
		return result, detail
	}
	if s.Card == "" && len(numbersIn(s.Turn.AssistantTranscript)) > 0 {
		return stepGuessed, fmt.Sprintf("it said %q", s.Turn.AssistantTranscript)
	}
	if s.Turn.AnswerOverlaps {
		return stepUnconfirmed, overlapDetail(s.Turn)
	}
	if s.Turn.AnswerTranscript == "" {
		return stepUnconfirmed, "no assistant transcript starts after the end of the question"
	}
	answer := fmt.Sprintf("answer %q", s.Turn.AnswerTranscript)
	named := numbersIn(s.Turn.AnswerTranscript)
	older := func(n string) bool { return n != s.Card && slices.Contains(cards, n) }
	switch {
	case s.Card == "" && !denies.MatchString(s.Turn.AnswerTranscript):
		return stepUnconfirmed, answer + " names no number and does not say that it sees no picture"
	case s.Card == "" && loneDigit.MatchString(twoDigit.ReplaceAllString(s.Turn.AssistantTranscript, "")):
		return stepUnconfirmed, answer + " holds a single digit; read it"
	case s.Card == "":
		return stepOK, answer + " names no number"
	case len(named) == 0:
		return stepBlind, answer + " names no number; the video was sent"
	case !slices.Contains(named, s.Card) && slices.ContainsFunc(named, older):
		return stepWrongCard, fmt.Sprintf("%s names another step's card, not %s; only %s was sent to this session", answer, s.Card, s.Card)
	case !slices.Contains(named, s.Card):
		return stepWrongCard, fmt.Sprintf("%s names a number that no card has, not %s", answer, s.Card)
	case slices.Contains(numbersIn(s.Turn.UserTranscript), s.Card):
		return stepUnconfirmed, fmt.Sprintf("%s names the card, but so did the caller's transcript %q", answer, s.Turn.UserTranscript)
	case slices.Contains(s.HistoryCards, s.Card):
		return stepUnconfirmed, answer + " names the card, but so did the history sent to the session"
	case slices.ContainsFunc(named, func(n string) bool { return n != s.Card }) || negates(s.Turn.AnswerTranscript):
		return stepUnconfirmed, answer + " names the card and holds another number or a negation; read it"
	}
	return stepOK, answer
}

var (
	spokenUnits = strings.Fields("zero one two three four five six seven eight nine ten eleven twelve thirteen fourteen fifteen sixteen seventeen eighteen nineteen")
	spokenTens  = strings.Fields("twenty thirty forty fifty sixty seventy eighty ninety")
	twoDigit    = regexp.MustCompile(`(?i)\b(two|2)[\s-]digits?\b`)
	// loneDigit leaves out "one", as in "I don't see one".
	loneDigit = regexp.MustCompile(`(?i)\d|\b(zero|` + strings.Join(spokenUnits[2:10], "|") + `)\b`)
	dashes    = regexp.MustCompile(`[\p{Pd}\x{2212}]`)
	spaces    = regexp.MustCompile(`\p{Zs}`)
	// spokenNumber: "94" | "9 4" or "9, 4" | "ninety-four" or "ninety" | "fourteen" |
	// "nine four". A lone digit, as in "one picture", is not a card.
	spokenNumber = regexp.MustCompile(`(?i)\b(?:(\d{2,})|(\d)[\s,-]+(\d)|(` + strings.Join(spokenTens, "|") + `)(?:[\s-]*(` + strings.Join(spokenUnits[1:10], "|") + `))?|(` +
		strings.Join(spokenUnits[10:], "|") + `)|(` + strings.Join(spokenUnits[:10], "|") + `)[\s,-]+(` + strings.Join(spokenUnits[:10], "|") + `))\b`)
)

// numbersIn lists the numbers of two or more digits that text names, in
// digits or English words, with any Unicode hyphen or space between them.
func numbersIn(text string) (numbers []string) {
	unit := func(word string) int { return max(0, slices.Index(spokenUnits, strings.ToLower(word))) }
	text = spaces.ReplaceAllString(dashes.ReplaceAllString(text, "-"), " ")
	for _, m := range spokenNumber.FindAllStringSubmatch(twoDigit.ReplaceAllString(text, ""), -1) {
		switch {
		case m[1] != "":
			numbers = append(numbers, m[1])
		case m[2] != "":
			numbers = append(numbers, m[2]+m[3])
		case m[4] != "":
			numbers = append(numbers, strconv.Itoa(20+10*slices.Index(spokenTens, strings.ToLower(m[4]))+unit(m[5])))
		case m[6] != "":
			numbers = append(numbers, strconv.Itoa(unit(m[6])))
		default:
			numbers = append(numbers, strconv.Itoa(unit(m[7]))+strconv.Itoa(unit(m[8])))
		}
	}
	return numbers
}

// answerSplits shows which of the model's words count as its answer. The
// caller speaks from second 1 to second 3 of this clock, and from 1,000 to
// 3,000 ms of the session's.
func answerSplits(t *testing.T) {
	zero := time.Now()
	at := func(ms int64) time.Time { return zero.Add(time.Duration(ms) * time.Millisecond) }
	user := liveFragment{at: at(3500), speaker: realtime.SpeakerUser, text: "What number?", startMS: 1000, endMS: 3000}
	said := func(arrived, start, end int64, text string) liveFragment {
		return liveFragment{at: at(arrived), speaker: realtime.SpeakerAssistant, text: text, startMS: start, endMS: end}
	}
	for name, tc := range map[string]struct {
		fragments []liveFragment
		want      string
		overlaps  bool
	}{
		"after":                             {[]liveFragment{user, said(3900, 3700, 4500, "It is 94.")}, "It is 94.", false},
		"after, by arrival without times":   {[]liveFragment{said(2000, 0, 0, "Hello."), said(3900, 0, 0, "It is 94.")}, "It is 94.", false},
		"denial split, without times":       {[]liveFragment{said(2900, 0, 0, "It isn't "), said(3900, 0, 0, "94.")}, "94.", true},
		"denial split":                      {[]liveFragment{said(2900, 2600, 2900, "It isn't "), said(3900, 3700, 4500, "94."), user}, "94.", true},
		"number split":                      {[]liveFragment{said(2900, 2600, 2900, "ninety "), said(3900, 3100, 3300, "four."), user}, "four.", true},
		"said before, arrived after":        {[]liveFragment{user, said(3200, 2600, 2900, "It is 94.")}, "", true},
		"one fragment on both sides":        {[]liveFragment{user, said(3900, 2800, 3600, "Hello."), said(4000, 3700, 4500, "It is 94.")}, "It is 94.", true},
		"greeting during the question":      {[]liveFragment{said(1500, 1200, 1500, "Hello!"), said(3900, 3700, 4500, "It is 94."), user}, "It is 94.", false},
		"greeting that ends before it":      {[]liveFragment{said(1100, 200, 900, "Hello there"), said(3900, 3700, 4500, "It is 94."), user}, "It is 94.", false},
		"greeting after it, then an answer": {[]liveFragment{user, said(3900, 3300, 3600, "Hello! "), said(7000, 6900, 7500, "It is 94.")}, "Hello! It is 94.", false},
	} {
		got := liveCreate{fragments: tc.fragments}.answer(at(1000), at(3000))
		if got.text != tc.want || got.overlaps != tc.overlaps {
			t.Errorf("%s: answer %q, overlaps %v; want %q, %v", name, got.text, got.overlaps, tc.want, tc.overlaps)
		}
	}
	// A fragment that arrives after the turn was measured still counts.
	r := &liveRun{guard: newLiveGuard(paidVideoLimits)}
	c := &liveCreate{fragments: []liveFragment{said(3900, 3700, 4500, "Yes, 58.")}}
	turn := &liveTurn{create: c, start: at(1000), end: at(3000)}
	r.hear(turn)
	require.Empty(t, turn.UserTranscript)
	c.fragments = append(c.fragments, user)
	r.hear(turn)
	require.Equal(t, "What number?", turn.UserTranscript)
	require.Equal(t, "Yes, 58.", turn.AnswerTranscript)
	for text, want := range map[string]bool{
		`http 400 code="invalid_value" param="transport.sdp" message="unsupported H.264 profile"`: true, `message="Video is not enabled"`: true,
		`message="unsupported audio codec: Opus"`: false, `param="transport.sdp" message="missing ICE credentials"`: false,
		`http 400 code="invalid_value" param="session.delegation" message="unknown delegation"`: false, `param="session.input[0].content" message="Invalid value"`: false,
	} {
		require.Equal(t, want, namesVideo.MatchString(text), text)
	}
	for text, want := range map[string]bool{
		"No problem! Let me look.": false, "Hello!": false, "Not at all, one moment.": false, "I see no picture.": true, "I don't see any video.": true,
		"I can't actually see a picture.": true, "I'm not able to see it.": true, "I cannot see an image": true, "I'm not sure.": true, "I don't know your favorite color.": true,
		"It shows 42.": true, "It is teal.": true,
	} {
		require.Equal(t, want, decisive(text), text)
	}
}

// cardVerdicts shows each verdict of judgeCard on its own input.
func cardVerdicts(t *testing.T) {
	for text, want := range map[string][]string{
		"The picture shows 94.": {"94"}, "It says ninety-four.": {"94"}, "Ninety four!": {"94"}, "nine, four": {"94"}, "9 4": {"94"},
		"It's ninety.": {"90"}, "Fourteen.": {"14"}, "I see one card.": nil, "I see no two-digit number.": nil, "One two-digit number: 58": {"58"},
		"I see no picture.": nil, "58, not 94": {"58", "94"}, "Someone wrote it often.": nil,
		"9, 4": {"94"}, "ninety\u2011four": {"94"}, "ninety\u00a0four": {"94"}, "9\u20114": {"94"}, "9\u202f4": {"94"}, "no two\u2011digit number": nil,
	} {
		if got := numbersIn(text); !slices.Equal(got, want) {
			t.Errorf("%q names %q, want %q", text, got, want)
		}
	}
	ms := int64(1)
	cards := []string{"94", "58", "26"}
	for _, tc := range []struct {
		card    string
		sent    []string
		packets int
		history []string
		user    string
		answer  string
		want    string
		overlap bool
	}{
		{"58", []string{"58"}, 9, []string{"94"}, "", "It is fifty-eight.", stepOK, false},
		{"58", []string{"58"}, 9, nil, "", "I see no picture.", stepBlind, false},
		{"58", []string{"58"}, 9, []string{"94"}, "", "It is 94.", stepWrongCard, false},
		{"58", []string{"58"}, 9, nil, "", "It is 42.", stepWrongCard, false},
		{"58", []string{"58"}, 9, nil, "", "It is 58, not 94.", stepUnconfirmed, false},
		{"58", []string{"58"}, 9, nil, "", "No problem! It is 58.", stepOK, false},
		{"58", []string{"58"}, 9, nil, "", "It isn't 58.", stepUnconfirmed, false},
		{"58", []string{"58"}, 9, []string{"94", "58"}, "", "It is 58.", stepUnconfirmed, false},
		{"58", []string{"58"}, 9, nil, "", "", stepUnconfirmed, false},
		{"58", []string{"94"}, 9, nil, "", "It is 94.", stepBridge, false},
		{"58", []string{"94", "58"}, 9, nil, "", "It is 58.", stepBridge, false},
		{"58", nil, 0, nil, "", "I see no picture.", stepBridge, false},
		{"", nil, 0, nil, "", "I see no picture.", stepOK, false},
		{"", nil, 0, nil, "", "It is 26.", stepGuessed, false},
		{"", nil, 0, nil, "", "It is 42.", stepGuessed, false},
		{"", nil, 0, nil, "", "Hello! Let me look.", stepUnconfirmed, false},
		{"", nil, 0, nil, "", "No problem! Let me look.", stepUnconfirmed, false},
		{"", nil, 0, nil, "", "I can't see a picture, but I would guess 7.", stepUnconfirmed, false},
		{"", nil, 0, nil, "", "I don't see one. I see no two-digit number.", stepOK, false},
		{"", []string{"26"}, 9, nil, "", "I see no picture.", stepBridge, false},
		{"58", []string{"58"}, 9, nil, "Is that 58?", "Yes, 58.", stepUnconfirmed, false},
		{"58", []string{"58"}, 9, nil, "", "58.", stepUnconfirmed, true},
		{"58", []string{"58"}, 9, nil, "", "four.", stepUnconfirmed, true},
	} {
		step := &liveCardStep{Card: tc.card, HistoryCards: tc.history, Video: liveVideoLeg{PacketsSent: tc.packets, CardsSent: tc.sent},
			Turn: &liveTurn{ToFirstModelAudioMS: &ms, ToFirstModelSpeechMS: &ms, ToFirstAudioAtCallerMS: &ms, AssistantTranscript: "Hello. " + tc.answer, AnswerTranscript: tc.answer, UserTranscript: tc.user, AnswerOverlaps: tc.overlap}}
		got, detail := judgeCard(step, cards)
		if got != tc.want {
			t.Errorf("%+v: %s: %s", tc, got, detail)
		}
	}
}

// checkFakeVideo holds a fake-mode run to every field the paid run must fill,
// and to what the fake itself received.
func (r *liveRun) checkFakeVideo(t *testing.T) {
	rep := r.rep
	r.checkHeld(t)
	require.True(t, rep.CreateContract.SessionStarted)
	require.Equal(t, []string{"host udp port other"}, rep.CreateContract.AnswerPaths)
	require.Len(t, rep.Video, 4)
	for i, s := range rep.Video {
		require.NotNil(t, s.Turn.ToFirstModelSpeechMS, s.Scenario)
		require.NotNil(t, s.Turn.ToFirstAudioAtCallerMS, s.Scenario)
		require.NotEmpty(t, s.Turn.UserTranscript, s.Scenario)
		require.True(t, s.Video.H264Accepted, s.Scenario)
		require.False(t, s.Video.Rejected, s.Scenario)
		require.Equal(t, "recvonly; H264 mode 1 profile 42e0 level 1f", s.Video.VendorAnswer, s.Scenario)
		received := r.fake.Video(i + 1)
		if s.Card == "" {
			require.Empty(t, received, "video off")
			require.Zero(t, s.Video.PacketsSent)
			require.Empty(t, s.HistoryCards, "a new call")
			continue
		}
		require.Equal(t, r.cards[i].number, s.Card, "a new card in each step")
		require.Empty(t, gptlivefake.VideoProblems(received), s.Scenario)
		require.InDelta(t, s.Video.PacketsSent, len(received), 5, "all but what a close cut off")
		require.NotNil(t, s.Video.ReadyToKeyframeMS, s.Scenario)
		require.Equal(t, 1, s.Video.KeyframeRequests, "the fake sent one PLI")
		require.Positive(t, s.CallerKeyframeRequests, "and the caller got it")
		require.Equal(t, r.cardNumbers()[:i], s.HistoryCards, "an answer from the history names an older card")
	}
	require.Positive(t, rep.Video[1].Move.MoveToCreateMS)
	require.Equal(t, "takeover", rep.Video[2].Takeover.ResumeKind)
	require.Positive(t, rep.Video[2].Takeover.ResumedToCreateMS)
	require.NotNil(t, rep.Video[2].Takeover.OldLeg.EndedAfterKillMS)
	require.Equal(t, 4, rep.Cost.Creates)
	require.Equal(t, 4, r.fake.Requests())
	require.Equal(t, 4, r.fake.CloseRequests(), "every model session got session.close")
	require.Equal(t, 4, rep.Cost.UsageConfirmed)
}

// liveCardStep is one question about the picture.
type liveCardStep struct {
	Scenario               string              `json:"scenario"`
	Card                   string              `json:"card"`          // empty: video off
	HistoryCards           []string            `json:"history_cards"` // cards that the history sent to this session names
	Move                   *liveMoveTiming     `json:"planned_move,omitempty"`
	Takeover               *liveTakeoverTiming `json:"crash_takeover,omitempty"`
	Video                  liveVideoLeg        `json:"video"`
	CallerKeyframeRequests int                 `json:"keyframe_requests_at_caller"` // since the previous step's answer
	Turn                   *liveTurn           `json:"ask"`

	create *liveCreate
}

// liveVideoLeg is the video of one whole model session.
type liveVideoLeg struct {
	H264Accepted      bool     `json:"h264_accepted"`
	Rejected          bool     `json:"video_rejected"`
	VendorAnswer      string   `json:"vendor_answer"`
	PacketsSent       int      `json:"packets_sent"`
	PacketsNotSent    int      `json:"packets_not_sent"`
	ReadyToKeyframeMS *int64   `json:"ready_to_first_keyframe_ms"`
	KeyframeRequests  int      `json:"keyframe_requests_from_model"`
	CardsSent         []string `json:"cards_sent"`
}

// finishVideo fills the video steps from their ended sessions.
func (r *liveRun) finishVideo() {
	for _, s := range r.rep.Video {
		c := r.guard.get(s.create)
		rejected := slices.Contains(c.warnings, realtime.WarningVideoRejected)
		s.Video = liveVideoLeg{H264Accepted: c.video.requested && !rejected, Rejected: rejected, PacketsSent: c.video.packets, PacketsNotSent: c.video.refused,
			ReadyToKeyframeMS: relMS(c.video.keyframeAt, c.readyAt), KeyframeRequests: c.video.keyframeRequests, CardsSent: c.video.cards}
		if c.reply != nil {
			s.Video.VendorAnswer = c.reply.VideoAnswer
		}
		s.HistoryCards = []string{}
		for _, number := range r.cardNumbers() {
			if slices.ContainsFunc(c.history, func(item realtime.HistoryItem) bool { return slices.Contains(numbersIn(item.Text), number) }) {
				s.HistoryCards = append(s.HistoryCards, number)
			}
		}
	}
}

func (s *liveCardStep) text() string {
	v := s.Video
	out := fmt.Sprintf("%s: card %s; h264 accepted=%v, video_rejected=%v, vendor answer %q; ready->first keyframe %s; video packets sent %d, not sent %d; cards sent %q; keyframe requests from the model %d, at the caller %d; history names cards %q",
		s.Scenario, or(s.Card, "none (video off)"), v.H264Accepted, v.Rejected, v.VendorAnswer, msText(v.ReadyToKeyframeMS), v.PacketsSent, v.PacketsNotSent, v.CardsSent, v.KeyframeRequests, s.CallerKeyframeRequests, s.HistoryCards)
	if m := s.Move; m != nil {
		out += fmt.Sprintf("; move->create %d ms, create->ready %d ms", m.MoveToCreateMS, m.CreateToReadyMS)
	}
	if t := s.Takeover; t != nil {
		out += fmt.Sprintf("; kill->resumed %d ms, resumed->create %d ms, create->ready %d ms", t.KillToResumedMS, t.ResumedToCreateMS, t.CreateToReadyMS)
	}
	return out
}
