package chat

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
)

// counter is a numbering source that behaves like a session's: one ID per block,
// ascending, never reused.
func counter(start uint64) func() uint64 {
	n := start
	return func() uint64 {
		got := n
		n++
		return got
	}
}

// callNameMinter is a call-id source that behaves like a Loop's: one id per
// call, ascending, never reused, and carrying a prefix of its own so a minted
// id cannot meet one already in the conversation.
func callNameMinter(prefix string) func() string {
	n := 0
	return func() string {
		n++
		return "call_" + prefix + "_" + strconv.Itoa(n)
	}
}

// render summarizes a record as "kind:text id=N" entries for comparison.
func render(parts []ContentPart) string {
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		var label string
		switch v := p.(type) {
		case *ReasoningPart:
			label = "reasoning(" + v.Text + ")"
		case *TextPart:
			label = "text(" + v.Text + ")"
		case *ToolInputPart:
			label = "call(" + v.ID + ")"
		}
		out = append(out, label+" id="+strconv.FormatUint(p.GetHistoryID(), 10))
	}
	return strings.Join(out, " | ")
}

// Two different orders, both deliberate, and the assembler must keep them
// apart: a block's history ID is minted when it first appears (which is what the
// display windows are keyed by), while its position in the record is where the
// provider closed it (which is what gets persisted and replayed).
func TestAssemblerNumbersByArrivalAndLaysOutByClose(t *testing.T) {
	a := newStreamAssembler(counter(1), nil, nil)
	a.text(0, "text", "Answer.")            // arrives first, so takes the lower ID
	a.reasoning(0, "reasoning", "thinking") // arrives second
	a.close(0, "reasoning")                 // closed first, so leads the record
	a.close(0, "text")

	got := render(a.parts())
	want := "reasoning(thinking) id=2 | text(Answer.) id=1"
	if got != want {
		t.Errorf("record = [%s], want [%s]", got, want)
	}
}

// A step that was cut has no close order for the blocks that never closed. They
// must still reach the record, in the only order left — the order they appeared —
// and after the blocks that did close, so a partial tail can never shuffle a
// finished head.
func TestAssemblerAppendsUnclosedAfterClosed(t *testing.T) {
	a := newStreamAssembler(nil, nil, nil)
	a.reasoning(0, "r1", "first thought")
	a.close(0, "r1")
	a.text(0, "t1", "second, never closed")
	a.reasoning(0, "r2", "third, never closed")

	got := render(a.parts())
	want := "reasoning(first thought) id=0 | text(second, never closed) id=0 | reasoning(third, never closed) id=0"
	if got != want {
		t.Errorf("record = [%s], want [%s]", got, want)
	}
}

// Naming the end of a block that never sent content must not create one. With one
// assembler and content arriving through one channel there is nothing to reject:
// the record is built from what was streamed, so a ghost has no content to carry.
func TestAssemblerCannotBeToldContentItNeverReceived(t *testing.T) {
	a := newStreamAssembler(counter(1), nil, nil)
	a.text(0, "text", "real")
	a.close(0, "text")
	a.close(0, "ghost") // a provider naming a block it never streamed

	if got := len(a.touched); got != 1 {
		t.Fatalf("assembler holds %d blocks, want 1", got)
	}
	if got := render(a.parts()); got != "text(real) id=1" {
		t.Errorf("record = [%s], want only the streamed block", got)
	}
}

// OpenAI's protocol shape: ID and name arrive once, then argument fragments
// keyed by index with an empty ID. The assembler joins them, and the part it
// freezes at the boundary is the same object the record emits — so a tool cannot
// run with one input and be stored with another.
func TestAssemblerJoinsToolArgsAndFreezesOnePart(t *testing.T) {
	a := newStreamAssembler(counter(1), nil, nil)
	a.toolStart(0, "tool:0", "c1", "read")
	a.toolArgs(0, "tool:0", `{"path":`)
	a.toolArgs(0, "tool:0", `"README.md"}`)
	a.close(0, "tool:0")

	id, name, args := a.toolCall("tool:0")
	if id != "c1" || name != "read" {
		t.Errorf("identity = (%q,%q), want (c1,read)", id, name)
	}
	if args != `{"path":"README.md"}` {
		t.Errorf("args = %q", args)
	}
	if !json.Valid([]byte(args)) {
		t.Errorf("joined arguments are not valid JSON: %q", args)
	}

	part, created := a.beginToolCall("tool:0", json.RawMessage(args))
	if !created {
		t.Error("the first boundary did not create the call's part")
	}
	repeat, createdAgain := a.beginToolCall("tool:0", json.RawMessage(`{"path":"OTHER"}`))
	if repeat != part {
		t.Error("a repeated boundary replaced the call's input")
	}
	if createdAgain {
		t.Error("a repeated boundary reported creating the part a second time")
	}
	got := render(a.parts())
	if got != "call(c1) id=1" {
		t.Errorf("record = [%s], want the call once", got)
	}
	stored := a.parts()[0].(*ToolInputPart)
	if string(stored.Input) != args {
		t.Errorf("stored input = %q, want the input execution got (%q)", stored.Input, args)
	}
}

// A call whose arguments never completed must stay out of the record: an
// assistant tool_use without its tool_result is an unloadable conversation.
func TestAssemblerDropsToolWithoutPart(t *testing.T) {
	a := newStreamAssembler(nil, nil, nil)
	a.toolStart(0, "tool:0", "c1", "read")
	a.toolArgs(0, "tool:0", `{"path":`) // cut before the arguments finished
	if got := len(a.parts()); got != 0 {
		t.Errorf("record holds %d parts, want 0: %#v", got, a.parts())
	}
}

// An empty slot is not content. Providers open a reasoning and a text block for
// every task, and the one that was never used must not be saved as an empty part
// the model then sees.
func TestAssemblerSkipsEmptyBlocks(t *testing.T) {
	a := newStreamAssembler(counter(1), nil, nil)
	a.reasoning(0, "reasoning", "")
	a.close(0, "reasoning")
	a.text(0, "text", "hi")
	a.close(0, "text")

	// The ID the empty reasoning slot consumed is not a mistake to fix: only a
	// block that streamed content opens one, and no provider opens a delta with
	// an empty string. What matters is that the empty part is gone.
	if got := render(a.parts()); got != "text(hi) id=2" {
		t.Errorf("record = [%s], want the empty reasoning slot dropped", got)
	}
}

// Assembled with no numbering, every block still gets its content — the record
// does not depend on anything numbering it.
//
// This is the assembler's own contract, reached by a caller constructing one
// directly. It is not what an Loop does with an unconfigured LoopConfig.IDs:
// an Loop supplies its own counter there, because at that level "number nothing"
// means every block carries ID 0 (see Loop.nextHistoryID).
func TestAssemblerToleratesNoNumbering(t *testing.T) {
	a := newStreamAssembler(nil, nil, nil)
	a.reasoning(0, "r", "thought")
	a.text(0, "t", "answer")
	a.close(0, "r")
	a.close(0, "t")

	parts := a.parts()
	if len(parts) != 2 {
		t.Fatalf("assembled %d parts, want 2: %#v", len(parts), parts)
	}
	for _, p := range parts {
		if p.GetHistoryID() != 0 {
			t.Errorf("%T got ID %d with no numbering configured", p, p.GetHistoryID())
		}
		if p.GetRole() != RoleAssistant {
			t.Errorf("%T role = %q, want assistant", p, p.GetRole())
		}
	}
}

// Closing twice must not place a block twice, and a key reused across kinds
// keeps the kind the stream opened it as.
func TestAssemblerIsIdempotentOnCloseAndKind(t *testing.T) {
	a := newStreamAssembler(counter(7), nil, nil)
	a.text(0, "t", "one")
	a.close(0, "t")
	a.close(0, "t")
	a.reasoning(0, "t", "-smuggled") // same key, different kind

	if got := render(a.parts()); got != "text(one-smuggled) id=7" {
		t.Errorf("record = [%s]", got)
	}
}

// The declaration travels with the content, not only with the closure, because a
// stream can be cut before any block closes. Here nothing closes, and the deltas
// arrive in the wrong order — without the declaration the persisted record comes
// out inverted against the protocol's shape for an assistant message, and is
// replayed that way on every later task.
func TestDeclaredPositionOrdersBlocksThatNeverClosed(t *testing.T) {
	a := newStreamAssembler(counter(1), nil, nil)
	a.text(2, "text", "ANSWER")          // arrives first, declared second
	a.reasoning(1, "reasoning", "THINK") // arrives second, declared first

	if got := render(a.parts()); got != "reasoning(THINK) id=2 | text(ANSWER) id=1" {
		t.Errorf("record = [%s], want the declared slots to decide layout"+
			" (IDs stay arrival-based: numbering is display identity, layout is protocol shape)", got)
	}
}

// A declared position is a claim about layout, not about numbering: the block that
// arrives second still takes the second ID even though it leads the record. If
// these ever coincide again in the implementation, one of the two has stopped
// being what it is for.
func TestPositionDoesNotReorderIDs(t *testing.T) {
	a := newStreamAssembler(counter(10), nil, nil)
	a.toolStart(3, "tool:0", "c1", "noop")
	a.reasoning(1, "reasoning", "think")
	a.text(2, "text", "answer")
	if got := render(a.parts()); got != "reasoning(think) id=11 | text(answer) id=12" {
		t.Errorf("record = [%s]", got)
	}
	if a.historyID("reasoning") != 11 || a.historyID("text") != 12 {
		t.Errorf("IDs moved with layout: reasoning=%d text=%d, want 11 and 12 by arrival",
			a.historyID("reasoning"), a.historyID("text"))
	}
}

// Mixed: a provider that declares for some blocks only. The declared ones keep
// their slots, the undeclared ones fall back to arrival behind them — the fallback
// is per block, and an absent claim never drags a declared one around.
func TestUndeclaredBlocksLandAfterDeclaredOnes(t *testing.T) {
	a := newStreamAssembler(counter(1), nil, nil)
	a.text(0, "mystery", "surprise") // no declaration
	a.text(1, "text", "answer")
	a.close(0, "text")
	a.close(0, "mystery")

	if got := render(a.parts()); got != "text(answer) id=2 | text(surprise) id=1" {
		t.Errorf("record = [%s], want the declared block placed and the undeclared one appended", got)
	}
}

// A provider may state layout best where it has the whole picture — at closure,
// from the complete set of blocks — so a boundary event's declaration counts even
// for a block whose deltas carried none.
//
// The closure order here deliberately contradicts the declared order: if the
// assembler ignored a closure's position, these two would land in closure order
// and the test could not tell the difference. That is the point.
func TestClosureCanDeclarePositionWhenDeltasDidNot(t *testing.T) {
	a := newStreamAssembler(counter(1), nil, nil)
	a.text(0, "text", "ANSWER")          // no declaration on the content
	a.reasoning(0, "reasoning", "THINK") // no declaration on the content
	a.close(2, "text")                   // closes FIRST but belongs second
	a.close(1, "reasoning")              // closes SECOND but belongs first

	got := render(a.parts())
	want := "reasoning(THINK) id=2 | text(ANSWER) id=1"
	if got != want {
		t.Errorf("record = [%s], want [%s]: a closure's declaration must place the block, "+
			"not the sequence the closures happened to arrive in", got, want)
	}
}

// A declared position outranks a closure, and the two are different claims: the
// position says where the block belongs, the closure only says it ended. Here the
// provider closes the wrong-order block first while the content carried the true
// layout, which is the shape of a transport that finishes blocks out of order.
func TestDeclaredPositionOutranksClosureOrder(t *testing.T) {
	a := newStreamAssembler(counter(1), nil, nil)
	a.text(2, "text", "ANSWER")
	a.reasoning(1, "reasoning", "THINK")
	a.close(2, "text")      // closed first
	a.close(1, "reasoning") // closed last

	got := render(a.parts())
	if got != "reasoning(THINK) id=2 | text(ANSWER) id=1" {
		t.Errorf("record = [%s], want the declared positions to win over closure order", got)
	}
}

// A call the provider did not name still has an identity: the assembler mints
// one at the start event, and it is the id the part, the record and the result
// pairing are keyed by. Without it the tool ran under an empty id and the step
// failed when its result could not be paired with the call.
func TestAssemblerMintsAnIDTheProviderOmitted(t *testing.T) {
	a := newStreamAssembler(counter(1), callNameMinter("t"), nil)
	id := a.toolStart(1, "tool:0", "", "read")
	if id == "" {
		t.Fatal("a call the provider left unnamed got no id")
	}
	a.toolArgs(1, "tool:0", `{}`)
	a.close(1, "tool:0")

	gotID, name, args := a.toolCall("tool:0")
	if gotID != id || name != "read" {
		t.Errorf("identity = (%q,%q), want (%q,read)", gotID, name, id)
	}
	part, _ := a.beginToolCall("tool:0", json.RawMessage(args))
	if part.ID != id {
		t.Errorf("part id = %q, want the minted %q", part.ID, id)
	}
	if got := a.callID("tool:0"); got != id {
		t.Errorf("callID = %q, want %q", got, id)
	}
}

// Two calls claiming one id are named apart at the start event, so the record
// holds two calls each result can be paired with rather than one id the pairing
// would have to guess at.
func TestAssemblerRenamesARepeatedCallID(t *testing.T) {
	a := newStreamAssembler(counter(1), callNameMinter("t"), nil)
	first := a.toolStart(1, "tool:0", "c1", "a")
	second := a.toolStart(2, "tool:1", "c1", "b")
	if first != "c1" {
		t.Errorf("first id = %q, want the server's own c1", first)
	}
	if second == "" || second == "c1" {
		t.Errorf("second id = %q, want a minted id of its own", second)
	}
	if got := a.callID("tool:0"); got != first {
		t.Errorf("first block id = %q, want %q", got, first)
	}
	if got := a.callID("tool:1"); got != second {
		t.Errorf("second block id = %q, want %q", got, second)
	}
}

// A repeated start for one block keeps the id it has: the adapter is holding a
// window for that id already, so a second event cannot rename the call.
func TestAssemblerKeepsTheFirstIDOnARepeatedStart(t *testing.T) {
	a := newStreamAssembler(counter(1), callNameMinter("t"), nil)
	first := a.toolStart(0, "tool:0", "", "t")
	if again := a.toolStart(0, "tool:0", "late", "t"); again != first {
		t.Errorf("id = %q on the repeated start, want the first one (%q)", again, first)
	}
}

// The generator names a call the step left unnamed, and a minted id the step
// already uses is passed over rather than handed out twice.
func TestAssemblerSkipsAMintedIDTheStepAlreadyUses(t *testing.T) {
	ids := []string{"taken", "call_gen_1"}
	next := 0
	gen := func() string {
		id := ids[next]
		next++
		return id
	}
	a := newStreamAssembler(counter(1), gen, nil)
	a.toolStart(1, "tool:0", "taken", "a") // the server's own id
	if got := a.toolStart(2, "tool:1", "", "b"); got != "call_gen_1" {
		t.Errorf("minted id = %q, want call_gen_1 (the generator's first answer is already used)", got)
	}
}
