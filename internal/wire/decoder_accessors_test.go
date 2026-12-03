package wire

import "github.com/alayacore/alayacore/internal/lines"

// Accessors the tests need and the program does not.
//
// The decoder's own bound is fixed (MaxFrameSize) and its zero value is what the
// program uses, so the only caller that needs a different one is a test checking
// where the limit falls. It lives here rather than in wire.go for the reason
// window_accessors_test.go states for its package: the shipped file should not
// carry surface a reader has to work out is not real.

// newDecoder returns a Decoder with the bound spelled out, so a test can reach
// the limit without allocating it.
func newDecoder(limit int) *Decoder {
	return &Decoder{sp: lines.NewSplitter(limit)}
}
