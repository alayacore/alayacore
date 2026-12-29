package terminal

// toolRenderer draws a tool call and its result: the call's arguments as they
// stream, its output while it runs, and the settled pair.
//
// Its folded row is this renderer's alone: it is the one that can cut from the
// *front*, with a leading "…" marking a preview that shows where the output has
// got to rather than what the message is about. That is why tailParts, firstLine
// and flattenDelta live here, and not with the head+tail arithmetic the other two
// renderers share.

import (
	"strings"

	"github.com/alayacore/alayacore/internal/cellwidth"
	"github.com/alayacore/alayacore/internal/wire"

	"github.com/alayacore/alayacore/internal/adapters/terminal/text"
)

// tailParts returns the tail of content (no leading "…") and a flag
// indicating whether truncation occurred. Callers that need to style the
// "…" marker differently from the content (e.g. dim vs muted) use this so
// they can render each piece with its own Style.
//
// A cut is always reported, even when it leaves no cell for content: the caller
// draws the marker with the cell it already reserved (see toolFoldedInput), and a
// summary that hid its own cut would read as the whole message.
func tailParts(content string, maxWidth int) (string, bool) {
	m := cellwidth.Measure(content)
	if escapedWidth(content, m.Cells()) <= maxWidth {
		return escapeBreaks(content), false
	}
	if maxWidth <= 1 {
		return "", true
	}
	// Take the tail that fits. We deliberately use the FULL maxWidth
	// here (not maxWidth-1) — a caller that prepends a "…" marker subtracts
	// 1 from its own budget before calling (see toolFoldedInput), since we
	// don't know if it wants a marker at all.
	//
	// The cut is cellwidth.Tail, so it lands on a cluster boundary. It used to be a
	// backwards walk over []rune measuring one rune at a time, which split
	// multi-rune clusters: tailParts("aaaa 👨‍👩‍👧‍👦", 2) returned
	// ZWJ+boy, the back half of a family emoji, on the row a user watches while
	// a command runs. That walk also allocated a string per rune it examined.
	return cutMeasured(m, maxWidth, true), true
}

// firstLine returns the first line of s (up to the first '\n').
func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// flattenDelta flattens a streaming delta to a single line, unfolding
// tabs first so width accounting matches the final render: the row this feeds is
// drawn after a prefix, and a tab there draws to the next stop rather than at the
// column the layout counted (constants.go → text.TabStop).
func flattenDelta(delta string) string {
	d := strings.ReplaceAll(delta, "\n", " ")
	d = strings.ReplaceAll(d, "\r", "")
	return text.ExpandTabs(d)
}

// toolRenderer handles tool call windows that show input and optional output.
type toolRenderer struct {
	name    string          // tool name (e.g. "read")
	display ToolCallDisplay // the call's formatted argument block and annotation, complete from AF
	output  []toolOutputRow // the result, one row per content item the tool returned
	status  ToolStatus

	// deltaBuffer accumulates partial JSON from Af frames during streaming.
	// Not appended to window content — rendered as a one-line preview
	// alongside the tool name in the pending state.
	deltaBuffer string
}

func (r *toolRenderer) Tag() string { return wire.TagAssistantF }

func (r *toolRenderer) ToolInfo() *ToolInfo {
	return &ToolInfo{
		Name:  r.name,
		Input: r.display.full(),
	}
}

// setName, setDisplay, setOutput and the delta writer below are the only
// things that assign a tool renderer's drawn fields, and each one repairs what
// it is given. That is what makes "a Window's content is well-formed UTF-8"
// hold structurally rather than by every caller remembering: the fields are
// written in four places and all four sanitize, so a path added later either
// goes through one of them or fails TestEveryContentIngressDrawsWellFormedUTF8.
// setDisplay takes the block and the annotation together, so replacing an
// input replaces the annotation that goes with it.
func (r *toolRenderer) setName(s string) { r.name = text.SanitizeUTF8(s) }

func (r *toolRenderer) setDisplay(d ToolCallDisplay) {
	r.display = ToolCallDisplay{
		Block:      text.SanitizeUTF8(d.Block),
		Annotation: text.SanitizeUTF8(d.Annotation),
	}
}

func (r *toolRenderer) setOutput(rows []toolOutputRow) {
	r.output = make([]toolOutputRow, len(rows))
	for i, row := range rows {
		r.output[i] = toolOutputRow{text: text.SanitizeUTF8(row.text), badge: row.badge}
	}
}

// outputText returns the result's rows as the one string the copy paths and the
// streaming preview need: a badge contributes the text it draws, because that
// is the only text the row has.
func (r *toolRenderer) outputText() string {
	switch len(r.output) {
	case 0:
		return ""
	case 1:
		return r.rowText(r.output[0])
	}
	texts := make([]string, len(r.output))
	for i, row := range r.output {
		texts[i] = r.rowText(row)
	}
	return strings.Join(texts, "\n")
}

// rowText is the row's text: a badge's as drawn, settings and all, or the text
// the item carried.
func (r *toolRenderer) rowText(row toolOutputRow) string {
	if row.badge != nil {
		return row.badge.Text()
	}
	return row.text
}

func (r *toolRenderer) AppendFromFrame(value frameValue) {
	// Tool data normally arrives via the structured setters above; this
	// interface method exists for a Window built outside them, and its value
	// is the call's argument block.
	r.setDisplay(ToolCallDisplay{Block: value.text})
}

func (r *toolRenderer) Invalidate() {}

// AppendDelta sets the latest partial JSON chunk for one-line preview.
// Each call replaces the previous delta — the window shows only the
// most recently received chunk.
func (r *toolRenderer) AppendDelta(delta string) {
	r.deltaBuffer = text.SanitizeUTF8(delta)
}

// BuildInner renders the tool window content as visual lines. Each
// returned line is one terminal row (no '\n' inside); lineCount
// includes the window's own line (len(lines) + 1).
//
// The first body line names the tool in the muted register, with its
// single-line parameters: read/edit/write inline the argument block's first
// line ("read /path, start = 1", "edit /path", "write /path"), and shell puts
// its workdir annotation beside its name ("shell workdir = /path") while its
// command stays in the body below. The window's own line is the label column
// and the timestamp; the tool name lives here.
// Everything else is the argument block (diff rows colored for edit), then the
// separator and the output. Plain body rows gain the dim Body color under an
// overlay via styleBodyLines; the muted name line already resolves to dim
// there.
func (r *toolRenderer) BuildInner(width int, _ bool, styles *Styles) ([]text.VisualLine, int) {
	innerWidth := max(0, width)

	var call string
	if r.deltaBuffer != "" {
		// Arguments still streaming in — one-line preview showing the
		// LATEST chunk: like every other folded/delta summary, keep the
		// tail of the delta (new JSON arrives at the tail) and mark the
		// truncated head with a leading "…" (never a trailing ellipsis).
		deltaContent := flattenDelta(r.deltaBuffer)
		tail, truncated := tailParts(deltaContent, max(0, innerWidth-1))
		var preview strings.Builder
		if truncated {
			preview.WriteString(styles.Status.Render("…"))
		}
		preview.WriteString(tail)
		call = r.withNameLine(styles, preview.String())
	} else {
		plain := defaultToolRender(r.display.Block, r.name)
		head, body := r.bodyHeadAndRest(plain)
		if r.name == "edit" && body != "" {
			// edit's input is a real diff (the model emits -/+ prefixed rows):
			// the row's first line (the path) now rides the name line above,
			// so every body row is a diff row and gets colored per row.
			lines := strings.Split(body, "\n")
			for i := range lines {
				lines[i] = styleDiffRow(lines[i], styles)
			}
			body = strings.Join(lines, "\n")
		}
		var parts []string
		if head != "" {
			if styles != nil {
				head = styles.System.Render(head)
			}
			parts = append(parts, head)
		}
		if body != "" {
			parts = append(parts, body)
		}
		call = strings.Join(parts, "\n")
	}

	// (parameters/results divider; edit and write included). The result rows are
	// drawn below it, each in its own register; the separator keeps its muted
	// color.
	if len(r.output) > 0 {
		sep := styles.System.Render(Separator)
		call = call + "\n" + sep + "\n" + r.outputBody(innerWidth, styles)
	}

	lines := text.WrapVisualLines(call, innerWidth)
	return styleBodyLines(lines, styles), len(lines) + 1
}

// outputBody draws the result: one line per item, except that a run of media
// items shares one line, the way a user message's attachments do — the labels
// wrap together (wrapLabels, the prompt box's own) so a run wider than the
// window breaks instead of overflowing. A text item starts a line of its own, so
// order reads top to bottom and, inside a run of badges, left to right.
//
// Each row is prepared on its own — a tool's own escape sequences stripped, its
// tabs unfolded — and painted after, which is the order the package's ANSI
// gotcha asks for: prepareContent strips escapes, so a row painted first would
// come back plain.
//
// While the tool is still running the rows are replaced by the Uf preview's
// single truncated line (see previewOutput), which is a snapshot of text and
// carries no register of its own.
func (r *toolRenderer) outputBody(innerWidth int, styles *Styles) string {
	if p := r.previewOutput(innerWidth, styles); p != "" {
		return p
	}
	var sb strings.Builder
	var badges []string

	// writeLine puts one line down, separated from whatever came before.
	writeLine := func(line string) {
		if line == "" {
			return
		}
		if sb.Len() > 0 {
			sb.WriteString("\n")
		}
		sb.WriteString(line)
	}
	flushBadges := func() {
		if len(badges) > 0 {
			writeLine(wrapLabels(badges, innerWidth, styles.Attachment))
			badges = nil
		}
	}

	for _, row := range r.output {
		if row.badge != nil {
			badges = append(badges, prepareContent(row.badge.Text()))
			continue
		}
		flushBadges()
		writeLine(prepareContent(row.text))
	}
	flushBadges()
	return sb.String()
}

// bodyHeadAndRest splits the unfolded body into its muted name line and the
// remaining content, given the argument block already unframed by
// defaultToolRender. read/edit/write and generic tools inline the block's
// first line with the name; shell keeps its command in the body (it may span
// lines) and shows its workdir annotation beside its name instead. A tool
// window with no name yet (before the frame names it) has no head line.
func (r *toolRenderer) bodyHeadAndRest(plain string) (head, body string) {
	if r.name == "" {
		return "", plain
	}
	head = r.name
	if r.display.Annotation != "" {
		head += " " + prepareContent(r.display.Annotation)
	}
	if r.name == "shell" {
		return head, plain
	}
	first, rest, _ := strings.Cut(plain, "\n")
	if first != "" {
		head += " " + first
	}
	return head, rest
}

// withNameLine puts the muted tool-name line above preview while arguments are
// still streaming; no single-line parameters exists yet, so only the name (and
// any annotation already known) is shown. An unnamed window shows the preview
// alone.
func (r *toolRenderer) withNameLine(styles *Styles, preview string) string {
	if r.name == "" {
		return preview
	}
	head := r.name
	if r.display.Annotation != "" {
		head += " " + prepareContent(r.display.Annotation)
	}
	if styles != nil {
		head = styles.System.Render(head)
	}
	if preview == "" {
		return head
	}
	return head + "\n" + preview
}

// BuildFolded returns the single-line folded form for tool windows:
// "TOOL CALL ⠋  shell lscpu…" — bold TOOL CALL + status
// indicator (rotating spinner while streaming/executing, ✓/✗ when done,
// the label in the label color and the indicator in the chrome register)
// in the fixed label column, then the tool name (bold + muted) + the input's
// one-line summary (or the streaming delta preview tail, ellipsis at the
// line start in dim), truncated to fit width minus arrow. No wrapping is
// performed — the summary is one line by construction.
func (r *toolRenderer) BuildFolded(width int, styles *Styles) (string, int) {
	if styles == nil {
		return "", 0
	}

	labelStyle := lineStyleForTag(r.Tag(), styles)
	dot, dotStyle := r.status.statusDot(chromeStyle(styles))

	labelPart := padLabel(toolLabelWithIndicator(dot))
	line := labelPart
	// The tool name and input preview are payload: they start only past the
	// fixed label column, so a row exactly as wide as the column (plus the
	// fold prefix) keeps its label whole — no truncation marker for a payload
	// that never had a cell.
	var inputFirst string
	var inputFirstHasEllipsis bool
	if width-foldedPrefixWidth > FoldedLabelWidth {
		inputFirst, inputFirstHasEllipsis = r.toolFoldedInput(width, dot)
		if r.name != "" {
			line += r.name
		}
		if inputFirst != "" {
			line += " " + inputFirst
		}
	}
	// The marker a cut appends is a run of its own — renderToolFoldedLine paints it —
	// so the cut reports itself rather than being left inside the row's segments.
	line, cutAtEnd := text.TruncateWithSuffix(line, max(0, width-foldedPrefixWidth))
	cells := cellwidth.Width(line)

	return renderToolFoldedLine(line, labelStyle, dotStyle, dot, r.name, inputFirstHasEllipsis, cutAtEnd, styles), cells
}

// toolFoldedInput returns the input portion that follows the tool
// name in the folded view: the streaming delta preview tail, or a one-line
// summary of the completed input — the argument block's first line for most
// tools, and for shell the whole command flattened (its breaks spelled \n,
// its tabs \t), the one-line summary a shell row has always shown. The
// annotation (shell's workdir) is not part of the block and is drawn in the
// unfolded body only. The second return value is true when the delta preview
// was truncated and has a leading "…" marker.
func (r *toolRenderer) toolFoldedInput(width int, dot string) (string, bool) {
	if r.deltaBuffer != "" {
		// Streaming delta preview: keep the LATEST chunk's tail (new JSON
		// arrives at the tail) with the ellipsis at the line START, exactly
		// like the folded text windows — the tail shows what just
		// arrived, "…" marks the truncated head (rendered dim). Room is
		// everything after the label column + tool name + separator space.
		prefix := padLabel(toolLabelWithIndicator(dot))
		if r.name != "" {
			prefix += r.name + " "
		}
		room := max(0, width-foldedPrefixWidth-cellwidth.Width(prefix))
		tail, hasEllipsis := tailParts(flattenDelta(r.deltaBuffer), room-1)
		if hasEllipsis {
			return "…" + tail, true
		}
		return tail, false
	}
	if r.display.Block == "" {
		return "", false
	}
	source := r.display.Block
	if r.name == "shell" {
		// The folded row is one line, and the shell summary keeps the
		// one-line form it has always shown: the whole command with its
		// breaks spelled \n and its tabs \t. The command's own breaks stay
		// in the block for the unfolded body; only this summary flattens
		// them, and only the block's own trailing newline (the framing's)
		// is dropped before escaping.
		source = escapeNewlines(strings.TrimSuffix(source, "\n"))
	}
	inputFirst := firstLine(prepareContent(source))
	// The input's first line is usually "name: args". The tool name is
	// shown right after the label column, so strip the repeated prefix
	// ("TOOL CALL ⠋ shell lscpu", not "shell:
	// shell: lscpu").
	if r.name != "" {
		if stripped, ok := strings.CutPrefix(inputFirst, r.name+":"); ok {
			inputFirst = strings.TrimSpace(stripped)
		}
	}
	return inputFirst, false
}

// renderToolFoldedLine applies per-segment styling to a tool window's
// folded line. The "TOOL CALL" label takes labelStyle (see lineStyleForTag);
// the status indicator takes chromeStyle; the tool name takes toolNameStyle —
// so the cursor's register recolors the label and leaves the mark and the
// name alone; the separator space and the label-column padding are plain (they
// are spaces); everything after the name is content and takes the muted
// content color (with the "…" marker dim when inputFirstHasEllipsis is true).
//
// The name has to be the same style the unfolded row paints it with: see
// toolNameStyle.
//
// Every offset here is a position in the line as BuildFolded BUILT it, and
// the line it receives has been through text.TruncateWithSuffix since — so each one
// goes through cut (cellwidth.RuneBoundary) before it is used, and the name segment is
// measured against the line rather than against `name`, which the truncation
// may have shortened (a 32-column pane cuts any name past 16 cells — a
// server's tool name can be that long). See
// cellwidth.RuneBoundary for what an unaligned offset costs.
func renderToolFoldedLine(
	line string,
	labelStyle, dotStyle Style,
	dot, name string,
	inputFirstHasEllipsis, cutAtEnd bool,
	styles *Styles,
) string {
	// The marker a cut appended belongs to the row, not to a segment, so it is
	// peeled off before the segments are painted and drawn last: a cut that lands
	// inside the label column or the tool name would otherwise paint it in that
	// run's weight, and a cut inside the input would paint it muted. Every summary
	// marker in this UI is dim (styles.Status — docs/tui.md → Folded Summary
	// Truncation); this row is the one that gets its marker from text.TruncateWithSuffix
	// rather than from tailParts.
	body, marker := line, ""
	if cutAtEnd && strings.HasSuffix(line, "…") {
		body = line[:len(line)-len("…")]
		marker = styles.Status.Render("…")
	}
	return renderToolFoldedBody(body, labelStyle, dotStyle, dot, name, inputFirstHasEllipsis, styles) + marker
}

// renderToolFoldedBody paints a folded tool row's segments, one per register, with
// the row's truncation marker already off it (renderToolFoldedLine owns that).
func renderToolFoldedBody(
	line string,
	labelStyle, dotStyle Style,
	dot, name string,
	inputFirstHasEllipsis bool,
	styles *Styles,
) string {
	toolLen := len(toolHeaderLabel)
	sepLen := len(toolLabelSep)
	dotLen := len(dot)
	contentStart := len(padLabel(toolLabelWithIndicator(dot)))

	// cut turns a built-position into a usable one.
	cut := func(i int) int { return cellwidth.RuneBoundary(line, i) }

	labelEnd := cut(toolLen)
	if labelEnd == len(line) {
		return labelStyle.Render(line)
	}
	var sb strings.Builder
	sb.WriteString(labelStyle.Render(line[:labelEnd]))

	// Separator space between the label and the indicator (plain, part of
	// the fixed label column) — only when it survived truncation.
	sepEnd := cut(toolLen + sepLen)
	sb.WriteString(line[labelEnd:sepEnd])

	// Status indicator — the tool-content color (muted + bold), the same
	// register as the name, so the cursor's accent and underline stop at the
	// "TOOL CALL" label and do not reach it.
	dotEnd := cut(toolLen + sepLen + dotLen)
	if dotEnd > sepEnd {
		sb.WriteString(dotStyle.Render(line[sepEnd:dotEnd]))
	}
	if dotEnd == len(line) {
		return sb.String()
	}

	// Label column padding (plain spaces) + the tool name. The name takes
	// toolNameStyle — the same style the unfolded line paints it with — so
	// that folding a window does not repaint it; the padding around it is
	// part of the label column and moves with the line.
	padEnd := cut(contentStart)
	sb.WriteString(line[dotEnd:padEnd])

	// What follows the label column is the name only for as far as the name
	// actually survived: the truncation can cut the name itself (a long
	// server tool name arrives as its first cells and "…", while `name` still
	// holds the whole of it), so the segment is measured against the line
	// rather than against `name`.
	nameEnd := cut(padEnd + sharedPrefixLen(line[padEnd:], name))
	if nameEnd > padEnd {
		sb.WriteString(toolNameStyle(styles).Render(line[padEnd:nameEnd]))
	}

	// When the inputFirst delta was truncated, the leading "…" in the
	// content area gets the dim color (styles.Status) instead of the muted
	// ToolContent. Position: right after the name + space. The layout is
	// checked rather than assumed — a name the truncation cut leaves the
	// marker somewhere else, and styling from a guessed offset is what
	// split the rune.
	if inputFirstHasEllipsis && nameEnd+1+len("…") <= len(line) &&
		line[nameEnd] == ' ' && strings.HasPrefix(line[nameEnd+1:], "…") {
		sb.WriteString(line[nameEnd : nameEnd+1]) // space
		sb.WriteString(styles.Status.Render(line[nameEnd+1 : nameEnd+1+len("…")]))
		sb.WriteString(styles.ToolContent.Render(line[nameEnd+1+len("…"):]))
		return sb.String()
	}
	if len(line) > nameEnd {
		sb.WriteString(styles.ToolContent.Render(line[nameEnd:]))
	}
	return sb.String()
}

// sharedPrefixLen returns the count of leading bytes s and prefix have in
// common, rounded down to a rune boundary of s — so a caller can slice
// s[:sharedPrefixLen(s, prefix)] and get whole characters.
func sharedPrefixLen(s, prefix string) int {
	n := 0
	for n < len(s) && n < len(prefix) && s[n] == prefix[n] {
		n++
	}
	return cellwidth.RuneBoundary(s, n)
}

// previewOutput renders the Uf preview snapshot (Pending status) as a
// single line filling the window width, mirroring how Af previews fill
// the window. When the snapshot does not fit, the LATEST part of the
// output is kept with a leading "…" (never a trailing ellipsis) —
// consistent with the delta previews. The truncation marker is
// rendered dim (styles.Status) so it's visually distinct from the
// actual content. Returns "" when the output is authoritative (UF has
// arrived) or empty, so callers fall through to full multiline
// rendering.
func (r *toolRenderer) previewOutput(innerWidth int, styles *Styles) string {
	if r.status != ToolStatusPending || len(r.output) == 0 {
		return ""
	}
	// Flatten to a single line.
	out := strings.ReplaceAll(r.outputText(), "\n", " ")
	out = strings.ReplaceAll(out, "\r", "")
	// Unfold tabs BEFORE truncation: this preview is a single row cut to the
	// window width, and a tab draws to the next stop wherever it lands, so the
	// cells it spends are not the ones truncation counted (constants.go →
	// text.TabStop). Left raw, the preview could overflow the row it was cut for.
	out = text.ExpandTabs(out)
	// Tail kept with a leading ellipsis (dim) when it does not fit.
	tail, truncated := tailParts(out, max(0, innerWidth-1))
	if !truncated {
		return tail
	}
	return styles.Status.Render("…") + tail
}

// defaultToolRender renders a tool call's argument block without the header
// framing: no status indicator and no "name: " prefix (the label column and
// the body's name line carry those).
//
// What it strips is exactly the framing FormatCall added — "<name>:", one
// space, and the trailing newline — and not a byte more. TrimSpace would also
// eat whitespace the handler meant to keep, and with it the block's line
// structure: a write's or diff's own blank rows are content, and trimming
// them would delete rows the call wrote.
func defaultToolRender(input, name string) string {
	content := input
	if name != "" {
		if stripped, ok := strings.CutPrefix(content, name+":"); ok {
			content = strings.TrimSuffix(strings.TrimPrefix(stripped, " "), "\n")
		}
	}
	// Unfolded after the framing came off: prepareContent spends a tab as the cells
	// it draws from the column it starts in, and the column this block starts at is
	// 0 — unfolding first priced a leading tab from behind the `name: ` it was about
	// to drop, one stop late for the first line and right for every line below it.
	return prepareContent(content)
}
