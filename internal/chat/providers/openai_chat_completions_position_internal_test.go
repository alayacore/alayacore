package providers

import (
	"math"
	"testing"
)

// openAIToolPos's contract is about slots it must never occupy: the two flat
// fields have their own declared positions, and a value that is zero or negative
// reads back as "not declared" and silently drops the claim. A raw index is
// server-supplied, so both failure modes are reachable without the clamping:
// -1 computed slot 2 (the text block's), and an index near math.MaxInt overflowed
// to a negative.
func TestOpenAIChatCompletionsToolPositionsCannotCollideOrVanish(t *testing.T) {
	reserved := map[int]string{
		openAIReasoningPos: "reasoning",
		openAITextPos:      "text",
	}
	// The values chosen to sit either side of the clamp points.
	for _, raw := range []int{
		math.MinInt, -1000, -2, -1, 0, 1, 2, 7, 1 << 20, (1 << 20) + 1,
		math.MaxInt - 1, math.MaxInt,
	} {
		got := openAIToolPos(raw)
		if owner, taken := reserved[got]; taken {
			t.Errorf("openAIToolPos(%d) = %d, which is the %s block's slot", raw, got, owner)
		}
		if got <= 0 {
			t.Errorf("openAIToolPos(%d) = %d; a non-positive slot reads back as undeclared", raw, got)
		}
		if got < openAIToolPosBase {
			t.Errorf("openAIToolPos(%d) = %d, before the first tool slot %d", raw, got, openAIToolPosBase)
		}
	}
}

// Well-behaved indices must keep the protocol's relative order, since that is the
// order the model asked for its parallel calls.
func TestOpenAIChatCompletionsToolPositionsPreserveIndexOrder(t *testing.T) {
	if !(openAIToolPos(0) < openAIToolPos(1) && openAIToolPos(1) < openAIToolPos(2)) {
		t.Errorf("positions out of order: %d %d %d",
			openAIToolPos(0), openAIToolPos(1), openAIToolPos(2))
	}
}
