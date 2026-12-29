package llm

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

// streamAssembler tasks one step's event stream into that step's content parts.
// It is the only place that does this: providers describe what arrived and where
// a block ended, and the record is built from those descriptions alone. Being
// the only one is the point — a step used to be assembled in three places, on
// the path that finished and the paths that were cut, and nothing could keep
// them in agreement. This assembler serves every path a step can end by, which
// is the property its tests are named for.
//
// Two rules make that possible:
//
//   - Content reaches the record through the delta methods only. A provider
//     that receives a whole block at once (a buffered final chunk) calls a delta
//     method with the entire text and then closes the block. Boundary events
//     carry no content, so a block's body has one source and the record cannot
//     be told something the stream did not carry.
//   - The assembler owns each block's history ID, minting it when the block
//     first appears. Numbering and content are then the same fact about the same
//     object: the window an adapter built and the part that gets persisted are
//     two views of one block rather than two records that must be reconciled.
type streamAssembler struct {
	byKey map[string]*assembledBlock
	// nextID hands out history IDs. Nil means number nothing, and every block
	// comes out carrying ID 0.
	//
	// Only a caller exercising the assembler directly can ask for that: an Agent
	// always supplies a numbering, its own counter when its config has none (see
	// Agent.historyIDs), because for an Agent "number nothing" means "number
	// every block the same" and a consumer correlating by ID cannot tell.
	nextID func() uint64
	// nextCallID names a tool call the provider left without a usable id (see
	// claimCallID), or is nil when the assembler mints from its own counter.
	nextCallID func() string
	// now reads the clock a block's time is taken from: AgentConfig.Clock,
	// or time.Now when the caller gave none (newStreamAssembler defaults it).
	now func() time.Time
	// callIDs holds the tool call ids this step already gave out, so a second
	// call claiming one is named something else instead of becoming a pair no
	// result can be matched to.
	callIDs map[string]bool
	// localCallSeq is the minting fallback for a caller with no generator.
	localCallSeq int
	// touched records first-sight order; closed records the order blocks were
	// declared finished. Both are needed: closed is the record's layout, while
	// touched is the only order that means anything for a block the stream cut
	// off before it closed.
	touched []*assembledBlock
	closed  []*assembledBlock
}

type assembledKind uint8

const (
	textBlockKind assembledKind = iota
	reasoningBlockKind
	toolBlockKind
)

// assembledBlock is one content block of the step: its identity, what kind of
// content it carries, and the body as it arrived.
type assembledBlock struct {
	key    string
	kind   assembledKind
	id     string // tool call ID; empty for text and reasoning
	name   string // tool name; empty for text and reasoning
	body   strings.Builder
	histID uint64
	// at is the block's time: the moment the stream opened it, taken with the
	// history ID from the run's clock (AgentConfig.Clock; time.Now when none
	// was given). It is the one time the block carries — the frames that open
	// and close it and the part it becomes all read this value — so a row on
	// screen and the part in the record cannot disagree, and a step's blocks do
	// not share one time: a reasoning block, the text after it and a tool call
	// appear at their own moments, which can be minutes apart.
	at     time.Time
	closed bool
	// position is the block's declared slot in the record: 1-based, 0 when the
	// provider declared nothing. closeSeq is its rank in closure order. Both
	// declare layout; position is the stronger claim because it is available even
	// when the closure never arrives.
	position int
	closeSeq int
	// part is the tool call this block became, once its arguments were complete
	// and execution started. The record emits this same object, so the input a
	// tool ran with and the input history stores cannot differ; nil for
	// non-tool blocks and for a tool the stream never finished.
	part *ToolInputPart
	// state is the protocol state that arrived for this block, if any. It is
	// what keeps a block with no body — a signature-only part — in the record,
	// and it is the only thing here the domain does not interpret.
	state *ProtocolState
}

func newStreamAssembler(nextID func() uint64, nextCallID func() string, now func() time.Time) *streamAssembler {
	if now == nil {
		now = time.Now
	}
	return &streamAssembler{
		byKey:      map[string]*assembledBlock{},
		nextID:     nextID,
		nextCallID: nextCallID,
		now:        now,
		callIDs:    map[string]bool{},
	}
}

// block returns the block for key, creating it on first sight — and minting the
// history ID there, so a block's number is fixed by when it appeared, whatever
// the caller's display wiring does with it. Reusing a key for a second kind of
// content is a provider mislabeling its own stream: the kind was decided at the
// first touch, so the later content is folded into the block the stream opened.
//
// opened reports that this call created the block — the one moment the caller
// can announce it (the empty AX a text/reasoning block opens with, like the AF
// start of a tool call) before its first fragment goes out.
func (a *streamAssembler) block(key string, kind assembledKind) (*assembledBlock, bool) {
	if existing, ok := a.byKey[key]; ok {
		return existing, false
	}
	b := &assembledBlock{key: key, kind: kind, at: a.now()}
	if a.nextID != nil {
		b.histID = a.nextID()
	}
	a.byKey[key] = b
	a.touched = append(a.touched, b)
	return b, true
}

// historyID reports the ID minted for a block, or 0 if it never appeared.
func (a *streamAssembler) historyID(key string) uint64 {
	if b, ok := a.byKey[key]; ok {
		return b.histID
	}
	return 0
}

// openedAt reports the time the block for key opened — the value its frames
// and its part carry — or the zero time for a key that never appeared.
func (a *streamAssembler) openedAt(key string) time.Time {
	if b, ok := a.byKey[key]; ok {
		return b.at
	}
	return time.Time{}
}

// text appends a text delta and reports whether it opened the block.
func (a *streamAssembler) text(position int, key, delta string) bool {
	b, opened := a.block(key, textBlockKind)
	a.declare(b, position).body.WriteString(delta)
	return opened
}

// reasoning appends a reasoning delta and reports whether it opened the block.
func (a *streamAssembler) reasoning(position int, key, delta string) bool {
	b, opened := a.block(key, reasoningBlockKind)
	a.declare(b, position).body.WriteString(delta)
	return opened
}

// toolStart names a tool call. OpenAI sends the ID and name once and then
// argument fragments keyed only by index, so identity arrives separately from
// content by protocol rather than by choice.
//
// The id the block ends up with is the assembler's, as its history ID is: the
// server's own id is used as it came, and a call the provider left unnamed — an
// empty id, or one another call of this step already holds — is minted one here.
// The id returned is therefore the one the adapter is shown, the one the tool
// runs under and the one history records, so a provider that omits the field or
// repeats a value cannot produce two calls that no result can be paired to:
// there is one place that hands out identities and it never hands out the same
// one twice.
//
// A repeated start for the same block keeps the id it already has: the adapter
// is holding a window for that id, and renaming a call after telling the
// adapter about it would leave the window and the record describing different
// calls.
func (a *streamAssembler) toolStart(position int, key, id, name string) string {
	b, _ := a.block(key, toolBlockKind)
	b = a.declare(b, position)
	if b.id == "" {
		b.id = a.claimCallID(id)
	}
	if name != "" {
		b.name = name
	}
	return b.id
}

// claimCallID returns the identity a tool call is known by: the server's own
// when it is usable and no call of this step holds it yet, and a minted one
// otherwise. Either way the id is recorded as taken.
func (a *streamAssembler) claimCallID(id string) string {
	if id != "" && !a.callIDs[id] {
		a.callIDs[id] = true
		return id
	}
	// A minted id is fresh by construction — the agent's generator counts up,
	// and so does the local fallback — so this loop is a collision check and
	// not a search: it ends on the first id this step has not used.
	for {
		minted := a.mintCallID()
		if !a.callIDs[minted] {
			a.callIDs[minted] = true
			return minted
		}
	}
}

// mintCallID names one call. The generator the agent passes is a counter with a
// per-agent random prefix, which keeps a minted id from meeting one that is
// already in the conversation — an earlier step's, or one an earlier process
// wrote into a session file that was reopened. A caller with no generator gets
// the local counter, which is enough to keep the step's own ids apart.
func (a *streamAssembler) mintCallID() string {
	if a.nextCallID != nil {
		if id := a.nextCallID(); id != "" {
			return id
		}
	}
	a.localCallSeq++
	return fmt.Sprintf("call_%d", a.localCallSeq)
}

// callID reports the id a tool call block is known by, or "" for a key that
// names no tool call (or one no start event has named yet). Every frame about a
// call reads its id here, so the id on a delta or a completion is the one the
// start frame carried.
func (a *streamAssembler) callID(key string) string {
	b, ok := a.byKey[key]
	if !ok || b.kind != toolBlockKind {
		return ""
	}
	return b.id
}

func (a *streamAssembler) toolArgs(position int, key, delta string) {
	b, _ := a.block(key, toolBlockKind)
	a.declare(b, position).body.WriteString(delta)
}

// close records that the provider declared this block finished and reports
// whether such a block exists. It is idempotent, and a boundary naming a block
// the stream never opened is refused: that block has no content, no history ID,
// and must not reach either the record or the display as an empty window.
// declare records a layout claim. The first one for a block wins, and a later
// event carrying no position (a provider that declares on some events only) keeps
// it rather than erasing it back to the undeclared zero.
func (a *streamAssembler) declare(b *assembledBlock, position int) *assembledBlock {
	if b.position == 0 && position > 0 {
		b.position = position
	}
	return b
}

// close also adopts the position the boundary event declares, so a provider that
// states layout only where it knows it best — at closure, from the complete set of
// blocks — is still heard. declare() keeps the first claim, which means a delta
// that already pinned the block wins unless it pinned nothing.
func (a *streamAssembler) close(position int, key string) bool {
	b, ok := a.byKey[key]
	if !ok {
		return false
	}
	a.declare(b, position)
	if b.closed {
		return true
	}
	b.closed = true
	b.closeSeq = len(a.closed)
	a.closed = append(a.closed, b)
	return true
}

// state records the protocol state that arrived for a block. It never opens a
// block: a block's kind is the block's, so a part that carries state and no
// text opens its block with an empty delta first. Reporting state for a key the
// stream never opened is refused, like a boundary for one.
//
// Unlike close it does not wait for anything: the state arrived with the block's
// content, and a stream cut after it arrived still delivered it. A later state
// for the same block replaces the earlier one, which is how a protocol that
// sends its signature in fragments (Anthropic's signature_delta) and one that
// sends it once (Gemini, Responses) are the same case here.
func (a *streamAssembler) state(position int, key string, st *ProtocolState) bool {
	b, ok := a.byKey[key]
	if !ok || st == nil {
		return false
	}
	a.declare(b, position)
	b.state = st
	// A tool call's part is frozen when its arguments complete, which may be
	// before or after the state arrived; both orders record it.
	if b.part != nil {
		b.part.SetState(st)
	}
	return true
}

// body returns what has arrived for a block so far, which is what a boundary
// handler needs: the text to hand to an adapter, the arguments to execute.
func (a *streamAssembler) body(key string) string {
	b, ok := a.byKey[key]
	if !ok {
		return ""
	}
	return b.body.String()
}

// toolCall returns a tool block's identity and assembled arguments, so the
// boundary handler can repair them and start execution without the provider
// having shipped a second copy.
func (a *streamAssembler) toolCall(key string) (id, name, args string) {
	b, ok := a.byKey[key]
	if !ok || b.kind != toolBlockKind {
		return "", "", ""
	}
	return b.id, b.name, b.body.String()
}

// beginToolCall freezes a tool block into the part its execution starts with.
// The record emits this same object, so what a tool ran with and what history
// stores are one value rather than two derived from the same fragments.
//
// The second result reports whether this call created the part. It is false
// when the key already had one — a provider (or a proxy) repeating a
// completion boundary. The caller must branch on it to start the call once:
// the existing part is returned rather than nil, because the record needs it
// either way, which is exactly why the part alone cannot tell a repeat from a
// first completion.
func (a *streamAssembler) beginToolCall(key string, input json.RawMessage) (*ToolInputPart, bool) {
	b, ok := a.byKey[key]
	if !ok || b.kind != toolBlockKind {
		return nil, false
	}
	if b.part != nil {
		return b.part, false
	}
	b.part = &ToolInputPart{
		ID:    b.id,
		Name:  b.name,
		Input: input,
		ContentPartMeta: ContentPartMeta{
			HistoryID: b.histID,
			Role:      RoleAssistant,
			Time:      b.at,
			State:     b.state,
		},
	}
	return b.part, true
}

// collectResults finishes what attachToolResults needs on a path that never
// waited for the tools: whatever was already collected, plus everything still
// queued. The channel is buffered and every sender has already returned by the
// time this runs (the caller waits on the tool WaitGroup first), so the drain is
// non-blocking and complete.
func collectResults(collected []ContentPart, queue <-chan ContentPart) []ContentPart {
	out := collected
	for {
		select {
		case r := <-queue:
			out = append(out, r)
		default:
			return out
		}
	}
}

// attachToolResults pairs each recorded tool call with the result that answers
// it, appending the results in call order after the step's other content. It
// also reports the calls it could not answer, and what it did about each:
//
//   - A call with no result is recorded as one that did not complete, carrying
//     the sentence `note` supplies. Its ID is reported, because whether that is
//     acceptable is the caller's to decide: a step the provider finished should
//     have answered every call, and a step that was cut legitimately has not.
//   - A call whose ID appears more than once cannot be paired with either
//     result, so it is left out and reported. A record assembled from a stream
//     cannot hold an ID twice, so this is a malformed record, not an early end.
//
// The function decides neither. It pairs, settles what it can, and hands back
// what it could not — the policy lives with the two callers, which are the only
// ones that know how the step ended.
//
// This is the second half of the record, and it is shared by every path a step
// can end by — which is the point. It used to be two functions: one for the path
// that finished and one for salvage, agreeing on the pairing rules only because
// both were written from the same idea.
//
// settledAt is when the pairing happened, and the time a settled result carries:
// the moment the step gave up on the call, not the moment the call was announced.
//
// note is the sentence a settled result carries. It is a parameter rather than
// a constant here for the same reason the policy is the caller's: the callers are
// the only ones that know how the step ended, and what a call left without a
// result means depends on that. This function still decides nothing — it writes
// down the sentence it is given.
//
// Results naming no recorded call are discarded: they answer something the
// record does not contain, and attaching them would invent a call.
func attachToolResults(record, results []ContentPart, settledAt time.Time, note error) ([]ContentPart, []string) {
	occurrences := make(map[string]int)
	var callIDs []string
	for _, p := range record {
		if tc, ok := p.(*ToolInputPart); ok {
			occurrences[tc.ID]++
			callIDs = append(callIDs, tc.ID)
		}
	}
	answer := make(map[string]ContentPart, len(callIDs))
	for _, r := range results {
		if tr, ok := r.(*ToolOutputPart); ok && tr.ID != "" {
			answer[tr.ID] = r
		}
	}

	kept := make([]ContentPart, 0, len(record))
	answered := make([]ContentPart, 0, len(callIDs))
	var incomplete []string
	for _, p := range record {
		tc, isCall := p.(*ToolInputPart)
		if !isCall {
			kept = append(kept, p)
			continue
		}
		r, ok := answer[tc.ID]
		if occurrences[tc.ID] > 1 {
			// Two calls, one ID: no pairing is safe, so neither is recorded and
			// the ID is reported. A record assembled from a stream cannot hold one
			// twice (claimCallID names a second call differently), so this is a
			// malformed record rather than a step that ended early.
			incomplete = append(incomplete, tc.ID)
			continue
		}
		if !ok {
			// The call stayed and the interruption is its result. Settled this way
			// rather than dropped so the record and the window agree: the window is
			// closed with this same sentence by settleUnansweredToolCalls. Reported
			// all the same — settling it is not the same as answering it, and the
			// caller is the one that knows whether an unanswered call was allowed.
			incomplete = append(incomplete, tc.ID)
			kept = append(kept, tc)
			answered = append(answered, &ToolOutputPart{
				ID:      tc.ID,
				Output:  []ContentPart{&TextPart{Text: note.Error()}},
				IsError: true,
				ContentPartMeta: ContentPartMeta{
					HistoryID: tc.HistoryID,
					Role:      RoleTool,
					Time:      settledAt,
				},
			})
			continue
		}
		kept = append(kept, tc)
		answered = append(answered, r)
	}
	return append(kept, answered...), incomplete
}

// parts renders the step's blocks into content parts, ordered by lessForRecord:
// the position the provider declared for each block, wherever it declared it.
//
// Layout is protocol knowledge, and it is the record's own property — not a
// by-product of how the transport ended. A block the server announced first is
// placed first whether it closed at once, at the end, or never at all, because
// this array is what gets replayed to the model on the next task and what a
// reopened session re-lays.
//
// A tool block contributes only if it got a part — its arguments were complete
// and execution started. A call the stream never finished is not recorded,
// because an assistant tool_use must never appear without the tool_result that
// answers it. An empty text or reasoning block is skipped likewise — a slot the
// provider opened but never filled adds nothing to the conversation — unless it
// carries protocol state, which is a thing the protocol handed us and expects
// back: a signature-only part is a slot the provider filled with something the
// conversation cannot be replayed without.
// empty reports whether this attempt recorded nothing at all: no block was ever
// opened or closed. It is the question the retry loop must ask, and it is not
// "did an event arrive": a provider may declare the boundaries of blocks it never
// opened — the OpenAI provider closes all three before reporting a body that
// stopped — and those declare nothing to anyone.
func (a *streamAssembler) empty() bool { return len(a.touched) == 0 }

// toolBlocks returns the tool blocks this step opened, in the order the stream
// opened them: one entry per call an adapter was told about, whether or not its
// arguments ever finished. It is what settlement iterates — parts() deliberately
// omits a call the stream never completed, while the adapter already has a window
// for it, and that window is exactly what must not be left running.
func (a *streamAssembler) toolBlocks() []*assembledBlock {
	out := make([]*assembledBlock, 0, len(a.touched))
	for _, b := range a.touched {
		if b.kind == toolBlockKind {
			out = append(out, b)
		}
	}
	return out
}

func (a *streamAssembler) parts() []ContentPart {
	out := make([]ContentPart, 0, len(a.touched))
	emit := func(b *assembledBlock) {
		var part ContentPart
		switch b.kind {
		case toolBlockKind:
			if b.part == nil {
				return
			}
			out = append(out, b.part)
			return
		case reasoningBlockKind:
			if b.body.Len() == 0 && b.state == nil {
				return
			}
			part = &ReasoningPart{Text: b.body.String()}
		case textBlockKind:
			if b.body.Len() == 0 && b.state == nil {
				return
			}
			part = &TextPart{Text: b.body.String()}
		}
		part.SetRole(RoleAssistant)
		part.SetHistoryID(b.histID)
		part.SetTime(b.at)
		part.SetState(b.state)
		out = append(out, part)
	}
	blocks := append([]*assembledBlock(nil), a.touched...)
	sort.SliceStable(blocks, func(i, j int) bool {
		return lessForRecord(blocks[i], blocks[j])
	})
	for _, b := range blocks {
		emit(b)
	}
	return out
}

// lessForRecord is the record's layout rule - one total order, used whether the
// step finished, failed, or was cut:
//
//  1. A declared position beats everything: it is the provider stating where the
//     block belongs, and it holds whether or not the block ever closed.
//  2. Blocks the server closed come before blocks it did not - a closure is a
//     weaker form of the same declaration (providers deliver closures in declared
//     order), while an open block has no claim beyond arrival.
//  3. Close order, then first-sight order.
//
// Blocks no one declared for land after the declared ones, in arrival order.
// That is the only order available for them: inventing a slot the protocol never
// named is the move behind every ordering bug in this area.
func lessForRecord(a, b *assembledBlock) bool {
	if (a.position > 0) != (b.position > 0) {
		return a.position > 0
	}
	if a.position > 0 && a.position != b.position {
		return a.position < b.position
	}
	if a.closed != b.closed {
		return a.closed
	}
	if a.closed && a.closeSeq != b.closeSeq {
		return a.closeSeq < b.closeSeq
	}
	return a.histID < b.histID
}
