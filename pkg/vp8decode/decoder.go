// Package vp8decode decodes a caller's VP8 video for agents (ADR 0019).
//
// It wraps github.com/gen2brain/vpx/vp8 with the settings that ADR 0019
// fixes: a pure-Go build (the noasm build tag), one decoder thread, and a
// frame-size limit from the operator's MaxPixels. A decoder panic is
// recovered at this package's boundary and returned as [ErrDecodePanic].
package vp8decode

import (
	"errors"
	"fmt"

	"github.com/gen2brain/vpx/vp8"
)

// DefaultMaxPixels is the default operator frame-size limit, 1920×1088.
const DefaultMaxPixels = 1920 * 1088

var (
	// ErrAssemblyBuild means the binary was built without the noasm tag.
	// ADR 0019 supports only the pure-Go decoder: its slice accesses are
	// bounds-checked, the assembly kernels' are not.
	ErrAssemblyBuild = errors.New("vp8decode: built without the noasm build tag")
	// ErrTooLarge means a keyframe is larger than MaxPixels (outcome too_large).
	// The decoder refuses it before it allocates buffers.
	ErrTooLarge = errors.New("vp8decode: too_large")
	// ErrDecodePanic means the decoder panicked (outcome decode_panic). The
	// Decoder's state is then unknown, so it refuses every later frame.
	ErrDecodePanic = errors.New("vp8decode: decode_panic")
)

// Picture is a decoded frame that the caller owns. I420 holds the planes
// packed without padding: Width×Height luma bytes, then the U and V planes of
// ((Width+1)/2)×((Height+1)/2) bytes each.
type Picture struct {
	Width, Height int
	I420          []byte
}

// frameDecoder is the seam over vp8.Decoder; tests replace it to inject a panic.
type frameDecoder interface {
	DecodeFrame(data []byte) (*vp8.Picture, error)
}

// Decoder decodes the frames of one VP8 track in order. It is not safe for
// concurrent use.
type Decoder struct {
	dec       frameDecoder
	maxPixels int
	failed    error
	last      *vp8.Picture // the last shown picture, valid until the next decode
}

// New returns a decoder that refuses keyframes with more than maxPixels
// pixels. It fails with [ErrAssemblyBuild] unless the binary was built with
// the noasm tag.
func New(maxPixels int) (*Decoder, error) {
	if !BuiltWithNoAsm {
		return nil, ErrAssemblyBuild
	}
	if maxPixels < 1 {
		return nil, fmt.Errorf("vp8decode: MaxPixels %d is not positive", maxPixels)
	}
	return &Decoder{dec: newVP8(maxPixels), maxPixels: maxPixels}, nil
}

// newVP8 returns an empty library decoder. Threads: 0 would start GOMAXPROCS
// goroutines whose panics no caller can recover; one thread decodes on the
// calling goroutine.
func newVP8(maxPixels int) *vp8.Decoder {
	return &vp8.Decoder{Threads: 1, FrameSizeLimit: maxPixels}
}

// Decode decodes one complete frame and returns an owned copy of the
// picture. It returns a nil picture and a nil error for a frame that the
// stream marks as not shown. Errors wrap [ErrTooLarge], [ErrDecodePanic] or
// the decoder's own vp8.ErrInvalid and vp8.ErrUnsupported. After any error
// the decoder refuses inter frames until a keyframe decodes.
func (d *Decoder) Decode(frame []byte) (*Picture, error) {
	shown, err := d.DecodeShown(frame)
	if err != nil || !shown {
		return nil, err
	}
	return d.CopyPicture(nil)
}

// DecodeShown decodes one complete frame, as [Decoder.Decode] does, without
// copying the picture. It reports whether the frame produced a shown picture,
// which [Decoder.CopyPicture] then copies until the next decode.
func (d *Decoder) DecodeShown(frame []byte) (shown bool, err error) {
	d.last = nil
	if d.failed != nil {
		return false, d.failed
	}
	defer func() {
		if r := recover(); r != nil {
			d.failed = fmt.Errorf("%w: %v", ErrDecodePanic, r)
			shown, err = false, d.failed
		}
	}()
	p, err := d.dec.DecodeFrame(frame)
	if err != nil {
		// The library keeps its reference pictures after a frame refused at
		// its header, and a frame that fails mid-decode leaves its buffer
		// marked in use, so each such error would hold one more picture.
		// A fresh decoder frees them all and needs a keyframe to continue.
		d.dec = newVP8(d.maxPixels)
		// The decoder reports an oversize keyframe as ErrUnsupported; name it.
		if errors.Is(err, vp8.ErrUnsupported) {
			if h, herr := vp8.ParseFrameHeader(frame); herr == nil && h.KeyFrame && h.Width*h.Height > d.maxPixels {
				return false, fmt.Errorf("%w: %dx%d exceeds %d pixels", ErrTooLarge, h.Width, h.Height, d.maxPixels)
			}
		}
		return false, err
	}
	d.last = p
	return p != nil, nil
}

// KeyframeFits reports whether frame is a keyframe whose header parses and
// whose size is within MaxPixels. It reads only the header; decoding the
// frame can still fail.
func (d *Decoder) KeyframeFits(frame []byte) bool {
	h, err := vp8.ParseFrameHeader(frame)
	return err == nil && h.KeyFrame && h.Width*h.Height <= d.maxPixels
}

// CopyPicture copies the last shown picture into buf, reusing its capacity
// when it is large enough, and returns the owned copy. It fails when the
// last decode produced no shown picture.
func (d *Decoder) CopyPicture(buf []byte) (pic *Picture, err error) {
	if d.last == nil {
		return nil, errors.New("vp8decode: no shown picture to copy")
	}
	defer func() {
		if r := recover(); r != nil {
			d.failed = fmt.Errorf("%w: copy: %v", ErrDecodePanic, r)
			pic, err = nil, d.failed
		}
	}()
	return copyI420(d.last, buf), nil
}

// copyI420 copies the visible area out of the decoder's padded buffers,
// which the next DecodeFrame call overwrites.
func copyI420(p *vp8.Picture, buf []byte) *Picture {
	w, h := p.Width, p.Height
	cw, ch := (w+1)/2, (h+1)/2
	size := w*h + 2*cw*ch
	out := buf[:0]
	if cap(out) < size {
		out = make([]byte, size)
	}
	out = out[:size]
	n := 0
	for row := range h {
		n += copy(out[n:], p.Y[row*p.YStride:row*p.YStride+w])
	}
	for _, plane := range [][]byte{p.U, p.V} {
		for row := range ch {
			n += copy(out[n:], plane[row*p.UVStride:row*p.UVStride+cw])
		}
	}
	return &Picture{Width: w, Height: h, I420: out}
}
