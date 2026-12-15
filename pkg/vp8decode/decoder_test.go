package vp8decode

import (
	"bufio"
	"bytes"
	"crypto/md5"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/gen2brain/vpx/vp8"
	"github.com/pion/webrtc/v4/pkg/media/ivfreader"
)

// callerVideo is the call harness's 320×240 caller fixture (150 frames, a
// keyframe every 30).
const callerVideo = "../callharness/testdata/caller-video.ivf"

// wantPicture is one reference picture: its size and the MD5 of its I420 bytes.
type wantPicture struct {
	sum           string
	width, height int
}

func TestBuiltWithNoAsm(t *testing.T) {
	if !BuiltWithNoAsm {
		t.Fatal("built without the noasm tag: ADR 0019 supports only the pure-Go VP8 decoder; build and test with -tags noasm (the Makefile and CI set GOFLAGS=-tags=noasm)")
	}
	if _, err := New(DefaultMaxPixels); err != nil {
		t.Fatalf("New: %v", err)
	}
}

func TestNewRefusesNonPositiveMaxPixels(t *testing.T) {
	for _, maxPixels := range []int{0, -1} {
		if _, err := New(maxPixels); err == nil {
			t.Fatalf("New(%d) succeeded", maxPixels)
		}
	}
}

// TestFixtureMatchesReference decodes the caller fixture and compares every
// picture with ffmpeg's native VP8 decoder. The reference was made with:
//
//	ffmpeg -c:v vp8 -i pkg/callharness/testdata/caller-video.ivf -f framemd5 pkg/vp8decode/testdata/caller-video.framemd5
func TestFixtureMatchesReference(t *testing.T) {
	frames := readIVF(t, callerVideo)
	want := readFrameMD5(t, "testdata/caller-video.framemd5")
	if len(want) != 150 {
		t.Fatalf("reference has %d pictures, want 150", len(want))
	}
	if err := checkPictures(frames, want); err != nil {
		t.Fatal(err)
	}
}

// TestFixtureKnownBadControls checks that the shared check fails a wrong
// expected MD5 at the comparison and a corrupted keyframe at decode.
func TestFixtureKnownBadControls(t *testing.T) {
	frames := readIVF(t, callerVideo)
	want := readFrameMD5(t, "testdata/caller-video.framemd5")
	requireKnownBadControls(t, frames, want)
}

// requireKnownBadControls runs the two controls for one stream: the last
// expected MD5 changed (every earlier picture must still match), and one
// flipped byte in the middle of the first keyframe.
func requireKnownBadControls(t *testing.T, frames [][]byte, want []wantPicture) {
	t.Helper()
	wrong := slices.Clone(want)
	wrong[len(wrong)-1].sum = strings.Repeat("0", 32)
	if err := checkPictures(frames, wrong); !errors.Is(err, errMD5Mismatch) {
		t.Errorf("changed expected MD5: err %v; want an MD5 mismatch", err)
	}
	bad := cloneFrames(frames)
	bad[0][len(bad[0])/2] ^= 0xff
	if err := checkPictures(bad, want); !errors.Is(err, vp8.ErrInvalid) {
		t.Errorf("flipped keyframe byte: err %v; want vp8.ErrInvalid", err)
	}
}

// TestCorruptKeyframesDoNotHoldBuffers checks that failed decodes do not
// accumulate pictures. vpx v0.4.1 leaves the buffer of a frame that fails
// mid-decode marked in use; reusing that decoder held one more 320×240
// buffer (about 0.18 MB) per corrupt keyframe.
func TestCorruptKeyframesDoNotHoldBuffers(t *testing.T) {
	frames := readIVF(t, callerVideo)
	corrupt := bytes.Clone(frames[0])
	corrupt[len(corrupt)/2] ^= 0xff
	d, err := New(320 * 240)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Decode(frames[0]); err != nil {
		t.Fatal(err)
	}
	before := liveHeap()
	for range 200 {
		if _, err := d.Decode(corrupt); !errors.Is(err, vp8.ErrInvalid) {
			t.Fatalf("corrupt keyframe: err %v; want vp8.ErrInvalid", err)
		}
	}
	if pic, err := d.Decode(frames[0]); err != nil || pic == nil {
		t.Fatalf("keyframe after the errors: picture %t, err %v", pic != nil, err)
	}
	// 200 held buffers would add about 36 MB.
	if grown := int64(liveHeap()) - int64(before); grown > 4<<20 {
		t.Fatalf("live heap grew %d bytes over 200 failed decodes", grown)
	}
	runtime.KeepAlive(d)
}

func liveHeap() uint64 {
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

func TestMaxPixelsAtLimitAndAbove(t *testing.T) {
	frames := readIVF(t, callerVideo)
	const area = 320 * 240

	d, err := New(area)
	if err != nil {
		t.Fatal(err)
	}
	pic, err := d.Decode(frames[0])
	if err != nil || pic == nil || pic.Width != 320 || pic.Height != 240 {
		t.Fatalf("keyframe at the limit: picture %t, err %v", pic != nil, err)
	}

	d, err = New(area - 1)
	if err != nil {
		t.Fatal(err)
	}
	if pic, err := d.Decode(frames[0]); !errors.Is(err, ErrTooLarge) || pic != nil {
		t.Fatalf("keyframe one pixel over the limit: picture %t, err %v; want ErrTooLarge", pic != nil, err)
	}
}

// TestKeyframeFits reads only the header: at the limit, one pixel over, an
// inter frame and a keyframe cut after its header.
func TestKeyframeFits(t *testing.T) {
	frames := readIVF(t, callerVideo)
	const area = 320 * 240
	at, err := New(area)
	if err != nil {
		t.Fatal(err)
	}
	over, err := New(area - 1)
	if err != nil {
		t.Fatal(err)
	}
	cut := frames[0][:20]
	if !at.KeyframeFits(frames[0]) || over.KeyframeFits(frames[0]) || at.KeyframeFits(frames[1]) || !at.KeyframeFits(cut) {
		t.Fatalf("fits at limit %t, over %t, inter %t, cut %t", at.KeyframeFits(frames[0]), over.KeyframeFits(frames[0]), at.KeyframeFits(frames[1]), at.KeyframeFits(cut))
	}
	if _, err := at.Decode(cut); err == nil {
		t.Fatal("a keyframe cut after its header decodes")
	}
}

// TestErrorRequiresKeyframe checks that after a refused frame the decoder
// does not decode an inter frame against the references it held before.
func TestErrorRequiresKeyframe(t *testing.T) {
	frames := readIVF(t, callerVideo)
	large := bytes.Clone(frames[0])
	binary.LittleEndian.PutUint16(large[6:], 16383) // width, no upscaling
	for name, refused := range map[string][]byte{"too large keyframe": large, "truncated header": frames[1][:2]} {
		d, err := New(320 * 240)
		if err != nil {
			t.Fatal(err)
		}
		if pic, err := d.Decode(frames[0]); err != nil || pic == nil {
			t.Fatalf("%s: keyframe: picture %t, err %v", name, pic != nil, err)
		}
		if _, err := d.Decode(refused); err == nil {
			t.Fatalf("%s: decoded", name)
		}
		if pic, err := d.Decode(frames[1]); !errors.Is(err, vp8.ErrInvalid) || pic != nil {
			t.Fatalf("%s: inter frame after the refusal: picture %t, err %v; want vp8.ErrInvalid", name, pic != nil, err)
		}
		if pic, err := d.Decode(frames[30]); err != nil || pic == nil {
			t.Fatalf("%s: next keyframe: picture %t, err %v", name, pic != nil, err)
		}
	}
}

func TestDefaultMaxPixels(t *testing.T) {
	if testing.Short() {
		t.Skip("encodes two full-HD keyframes")
	}
	d, err := New(DefaultMaxPixels)
	if err != nil {
		t.Fatal(err)
	}
	pic, err := d.Decode(grayKeyframe(t, 1920, 1088))
	if err != nil || pic == nil || pic.Width != 1920 || pic.Height != 1088 {
		t.Fatalf("1920x1088 keyframe: picture %t, err %v", pic != nil, err)
	}
	if _, err := d.Decode(grayKeyframe(t, 1920, 1090)); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("1920x1090 keyframe: err %v; want ErrTooLarge", err)
	}
}

func TestOddSizePictureIsPacked(t *testing.T) {
	d, err := New(DefaultMaxPixels)
	if err != nil {
		t.Fatal(err)
	}
	pic, err := d.Decode(grayKeyframe(t, 17, 9))
	if err != nil || pic == nil {
		t.Fatalf("picture %t, err %v", pic != nil, err)
	}
	if pic.Width != 17 || pic.Height != 9 || len(pic.I420) != 17*9+2*9*5 {
		t.Fatalf("picture %dx%d with %d bytes; want 17x9 with %d", pic.Width, pic.Height, len(pic.I420), 17*9+2*9*5)
	}
}

type panicDecoder struct{ calls int }

func (p *panicDecoder) DecodeFrame([]byte) (*vp8.Picture, error) {
	p.calls++
	panic("injected decoder fault")
}

func TestDecoderPanicIsRecovered(t *testing.T) {
	fake := &panicDecoder{}
	d := &Decoder{dec: fake, maxPixels: DefaultMaxPixels}
	pic, err := d.Decode([]byte{0})
	if !errors.Is(err, ErrDecodePanic) || pic != nil {
		t.Fatalf("picture %t, err %v; want ErrDecodePanic", pic != nil, err)
	}
	if !strings.Contains(err.Error(), "injected decoder fault") {
		t.Fatalf("error %q does not name the panic", err)
	}
	// The decoder state is unknown after a panic: later frames are refused
	// without reaching it.
	if _, err := d.Decode([]byte{0}); !errors.Is(err, ErrDecodePanic) || fake.calls != 1 {
		t.Fatalf("after a panic: err %v, decoder calls %d; want ErrDecodePanic and 1 call", err, fake.calls)
	}
}

// FuzzDecoder feeds arbitrary frame sequences through the wrapper. A
// recovered panic is still a decoder bug, so it fails the target; every
// picture must respect the size limit and the packed I420 layout.
func FuzzDecoder(f *testing.F) {
	frames := readIVF(f, callerVideo)
	f.Add(joinFrames(frames[0], frames[1], frames[2]))
	f.Add(joinFrames(frames[1], frames[0]))
	large := bytes.Clone(frames[0])
	binary.LittleEndian.PutUint16(large[6:], 16383) // width, no upscaling
	f.Add(joinFrames(large, frames[1]))
	f.Add(joinFrames(frames[0][:len(frames[0])/3], frames[1]))

	const maxPixels = 320 * 240
	f.Fuzz(func(t *testing.T, data []byte) {
		d, err := New(maxPixels)
		if err != nil {
			t.Fatal(err)
		}
		for _, frame := range splitFrames(data) {
			pic, err := d.Decode(frame)
			if errors.Is(err, ErrDecodePanic) {
				t.Fatal(err)
			}
			if pic == nil {
				continue
			}
			cw, ch := (pic.Width+1)/2, (pic.Height+1)/2
			if pic.Width*pic.Height > maxPixels || len(pic.I420) != pic.Width*pic.Height+2*cw*ch {
				t.Fatalf("picture %dx%d with %d bytes over limit %d", pic.Width, pic.Height, len(pic.I420), maxPixels)
			}
		}
	})
}

// errMD5Mismatch marks a picture whose size or MD5 differs from the reference.
var errMD5Mismatch = errors.New("picture differs from the reference")

// checkPictures decodes frames with the default limit and compares each
// shown picture with want. It is the check shared by the fixture, the
// conformance vectors and their known-bad controls.
func checkPictures(frames [][]byte, want []wantPicture) error {
	d, err := New(DefaultMaxPixels)
	if err != nil {
		return err
	}
	shown := 0
	for i, frame := range frames {
		pic, err := d.Decode(frame)
		if err != nil {
			return fmt.Errorf("frame %d: %w", i, err)
		}
		if pic == nil {
			continue
		}
		if shown == len(want) {
			return fmt.Errorf("frame %d: more than %d pictures", i, len(want))
		}
		w := want[shown]
		sum := md5.Sum(pic.I420)
		if got := hex.EncodeToString(sum[:]); got != w.sum || pic.Width != w.width || pic.Height != w.height {
			return fmt.Errorf("%w: picture %d: %dx%d md5 %s, want %dx%d md5 %s", errMD5Mismatch, shown, pic.Width, pic.Height, got, w.width, w.height, w.sum)
		}
		shown++
	}
	if shown != len(want) {
		return fmt.Errorf("%d pictures, want %d", shown, len(want))
	}
	return nil
}

func readIVF(tb testing.TB, path string) [][]byte {
	tb.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		tb.Fatal(err)
	}
	return parseIVF(tb, data)
}

func parseIVF(tb testing.TB, data []byte) [][]byte {
	tb.Helper()
	reader, _, err := ivfreader.NewWith(bytes.NewReader(data))
	if err != nil {
		tb.Fatal(err)
	}
	var frames [][]byte
	for {
		frame, _, err := reader.ParseNextFrame()
		if errors.Is(err, io.EOF) {
			return frames
		}
		if err != nil {
			tb.Fatal(err)
		}
		frames = append(frames, frame)
	}
}

// readFrameMD5 reads ffmpeg framemd5 output.
func readFrameMD5(t *testing.T, path string) []wantPicture {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	var width, height int
	var want []wantPicture
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := scanner.Text()
		if dims, ok := strings.CutPrefix(line, "#dimensions 0: "); ok {
			if _, err := fmt.Sscanf(dims, "%dx%d", &width, &height); err != nil {
				t.Fatal(err)
			}
		}
		if strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, ",")
		want = append(want, wantPicture{sum: strings.TrimSpace(fields[len(fields)-1]), width: width, height: height})
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return want
}

// grayKeyframe encodes a flat gray keyframe with the library's encoder.
func grayKeyframe(t *testing.T, width, height int) []byte {
	t.Helper()
	cw, ch := (width+1)/2, (height+1)/2
	src := &vp8.Picture{
		Y:     bytes.Repeat([]byte{128}, width*height),
		U:     bytes.Repeat([]byte{128}, cw*ch),
		V:     bytes.Repeat([]byte{128}, cw*ch),
		Width: width, Height: height, YStride: width, UVStride: cw,
	}
	var e vp8.Encoder
	frame, err := e.Encode(src, vp8.EncodeOptions{Quality: 50, Threads: 1})
	if err != nil {
		t.Fatal(err)
	}
	return frame
}

// joinFrames and splitFrames frame a sequence with 16-bit length prefixes.
func joinFrames(frames ...[]byte) []byte {
	var out []byte
	for _, frame := range frames {
		out = binary.LittleEndian.AppendUint16(out, uint16(len(frame)))
		out = append(out, frame...)
	}
	return out
}

func splitFrames(data []byte) [][]byte {
	var frames [][]byte
	for len(data) >= 2 {
		n := min(int(binary.LittleEndian.Uint16(data)), len(data)-2)
		frames = append(frames, data[2:2+n])
		data = data[2+n:]
	}
	return frames
}
