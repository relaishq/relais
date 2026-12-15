//go:build !noasm

package vp8decode

// BuiltWithNoAsm reports whether the binary was built with the noasm tag,
// which ADR 0019 requires for VP8 decoding in the worker.
const BuiltWithNoAsm = false
