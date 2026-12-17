package terminal

// ModelSelector manages model selection and configuration UI.
// It provides a searchable list of models with keyboard navigation.

import (
	"fmt"
	"strings"

	"github.com/alayacore/alayacore/internal/adapters/terminal/elm"
	"github.com/alayacore/alayacore/internal/adapters/terminal/keys"
	"github.com/alayacore/alayacore/internal/adapters/terminal/text"
	"github.com/alayacore/alayacore/internal/protocol"
)

type searchableModel struct {
	protocol.ModelInfo
	searchStr string
}

// ModelSelector is an overlay for selecting the active model.
//
// All fields are Elm UI state (value types, copied on every WithXxx).
// No external dependencies — model list is built from system info messages.
type ModelSelector struct {
	FilteredListCore

	models         []searchableModel
	filteredModels []searchableModel

	activeModel    *searchableModel
	lastModelCount int
}

func NewModelSelector(styles *Styles) ModelSelector {
	input := newFilterInput("Search models...")
	ms := ModelSelector{
		models: []searchableModel{},
	}
	ms.Width = 60
	ms.Height = 20
	ms.HasFocus = true
	ms.FilterInput = input
	ms.lastFilterValue = "\x00"
	ms.Styles = styles
	return ms
}

// newFilterInput builds the filter box shared by every selector overlay. It is
// a single-line field: NewInputField strips line breaks from a pasted block, so
// a multi-line paste cannot strand a newline in a value that would match no
// item — see InputField's type doc.
func newFilterInput(placeholder string) InputField {
	input := NewInputField()
	input.Placeholder = placeholder
	// No decorative prompt prefix — the filter box is a bare input.
	input.Prompt = ""
	input = input.WithWidth(50)
	return input
}

// --- Model Management ---

// LoadModels rebuilds the selector's list from a model snapshot. It returns no
// Cmd: it is pure state, and a component reports facts as Results, not Cmds
// (result.go) — the second return value it used to carry was always nil.
func (ms ModelSelector) LoadModels(models []protocol.ModelInfo, activeID int) ModelSelector {
	if ms.modelsUnchangedSinceLastLoad(models) {
		for i := range ms.models {
			if ms.models[i].ID == activeID {
				ms.activeModel = &ms.models[i]
				break
			}
		}
		return ms
	}

	prevModelCount := ms.lastModelCount
	ms.lastModelCount = len(models)
	ms.models = make([]searchableModel, len(models))

	savedSelectedIdx := ms.SelectedIdx
	savedScrollIdx := ms.ScrollIdx
	shouldPreserveSelection := ms.State != FilteredListClosed

	for i, m := range models {
		ms.models[i] = searchableModel{
			ModelInfo: m,
			searchStr: buildSearchStr(&searchableModel{ModelInfo: m}),
		}
		if m.ID == activeID {
			ms.activeModel = &ms.models[i]
		}
	}

	ms.lastFilterValue = "\x00"
	ms = ms.updateFilteredModels()
	if shouldPreserveSelection && prevModelCount > 0 {
		ms.SelectedIdx = savedSelectedIdx
		ms.ScrollIdx = savedScrollIdx
		ms.FilteredListCore = ms.FilteredListCore.ClampSelection(len(ms.filteredModels))
	}
	return ms
}

func (ms ModelSelector) modelsUnchangedSinceLastLoad(models []protocol.ModelInfo) bool {
	if len(models) != len(ms.models) || len(models) != ms.lastModelCount {
		return false
	}
	for i, m := range models {
		if i >= len(ms.models) || ms.models[i].ID != m.ID || ms.models[i].Name != m.Name {
			return false
		}
	}
	return true
}

// --- Open / Close ---

func (ms ModelSelector) WithSize(width, height int) ModelSelector {
	ms.FilteredListCore = ms.FilteredListCore.WithSize(width, height)
	return ms
}

func (ms ModelSelector) WithStyles(styles *Styles) ModelSelector {
	ms.FilteredListCore = ms.FilteredListCore.WithStyles(styles)
	return ms
}

func (ms ModelSelector) WithFocus(focused bool) ModelSelector {
	ms.FilteredListCore = ms.FilteredListCore.WithFocus(focused)
	return ms
}

func (ms ModelSelector) Open() ModelSelector {
	ms.State = FilteredListOpen
	ms.SelectionArmed = false
	ms.FilterInput = ms.FilterInput.WithValue("")
	ms.lastFilterValue = "\x00"
	ms.FilterInputFocused = true
	ms.FilterInput = ms.FilterInput.WithActive(true)
	ms.FilteredListCore = ms.FilteredListCore.updateFilterInputStyles()
	ms.ScrollIdx = 0
	ms = ms.updateFilteredModels()
	return ms
}

// --- Key Handling ---

//nolint:gocyclo // key dispatch over filter/list/focus states; each case is simple
func (ms ModelSelector) Update(msg elm.Msg) (ModelSelector, []Result) {
	if ms.State == FilteredListClosed {
		return ms, nil
	}

	// A paste is text for the filter box, not a key: the list navigation it
	// would otherwise trigger is not wanted, and the re-filter is the same one
	// typing a character causes.
	if pmsg, isPaste := msg.(elm.PasteMsg); isPaste {
		var changed bool
		ms.FilteredListCore, changed = ms.InsertBlockText(pmsg.Content)
		if changed {
			ms = ms.updateFilteredModels()
		}
		return ms, nil
	}

	keyMsg, ok := msg.(elm.KeyMsg)
	if !ok {
		return ms, nil
	}
	key := keyMsg.Chord()

	fl, result := ms.FilteredListCore.HandleKey(keyMsg)
	ms.FilteredListCore = fl

	if key == keyCtrlR {
		return ms, []Result{ReloadModelsMsg{}}
	}

	if key == keyEnter && result.Handled {
		if idx, ok := fl.EnterTarget(len(ms.filteredModels)); ok {
			ms.activeModel = &ms.filteredModels[idx]
			ms.FilteredListCore = fl.Close()
			return ms, []Result{ModelSelectedMsg{ID: ms.activeModel.ID}}
		}
	}

	if result.Handled {
		if result.FilterChanged && ms.FilterInputFocused {
			ms = ms.updateFilteredModels()
		}
		if !ms.FilterInputFocused {
			ms = ms.handleListKeys(key)
		}
		return ms, nil
	}

	if !ms.FilterInputFocused {
		ms = ms.handleListKeys(key)
	}
	return ms, nil
}

func (ms ModelSelector) handleListKeys(key keys.Chord) ModelSelector {
	switch key {
	case keyJ:
		if ms.SelectedIdx < len(ms.filteredModels)-1 {
			ms.SelectedIdx++
		}
	case keyK:
		if ms.SelectedIdx > 0 {
			ms.SelectedIdx--
		}
	}
	return ms
}

// --- Rendering ---

func (ms ModelSelector) renderList() string {
	var sb strings.Builder

	searchBox := ms.Styles.RenderOpenBox(ms.FilterInput.View(), ms.Width, ms.FilterBorderColor())
	sb.WriteString(searchBox)
	sb.WriteString("\n")

	boxWidth := Width(searchBox)
	sb.WriteString(ms.renderModelList(boxWidth))

	var hints []helpHint
	if ms.FilterInputFocused {
		hints = []helpHint{{"tab", "list"}}
		if ms.SelectionActive() {
			hints = append(hints, helpHint{"enter", "select"})
		}
		hints = append(hints, helpHint{"esc", "close"}, helpHint{"ctrl+r", "reload"})
	} else {
		hints = []helpHint{{"j/k", "navigate"}, {"tab", "search"}, {"enter", "select"}, {"esc", "close"}}
	}
	sb.WriteString("\n")
	sb.WriteString(renderHelpBar(hints, boxWidth, ms.Styles))

	return sb.String()
}

func (ms ModelSelector) renderModelList(width int) string {
	var content strings.Builder
	listHeight := SelectorListRows
	innerWidth := max(0, width)

	switch {
	case len(ms.filteredModels) == 0:
		content.WriteString(ms.Styles.System.Render("No models match your search."))
	default:
		ms.FilteredListCore = ms.FilteredListCore.EnsureVisible()
		// Column widths come from the whole model set, never the visible
		// window: scrolling or filtering must not re-flow the columns.
		idWidth := ms.maxIDWidth()
		nameMaxWidth, ctxColWidth, provColWidth := ms.measureColumns(innerWidth, idWidth)

		for i := ms.ScrollIdx; i < min(ms.ScrollIdx+listHeight, len(ms.filteredModels)); i++ {
			line := ms.renderModelRow(i, idWidth, nameMaxWidth, ctxColWidth, provColWidth)
			content.WriteString(line)
			if i < min(ms.ScrollIdx+listHeight, len(ms.filteredModels))-1 {
				content.WriteString("\n")
			}
		}
	}

	return ms.Styles.RenderListBody(content.String(), listHeight)
}

// maxIDWidth returns the index-column width. It measures every loaded model,
// not the filtered subset, so the index column keeps its width when a filter
// hides the model with the largest ID.
func (ms ModelSelector) maxIDWidth() int {
	maxID := 0
	for _, m := range ms.models {
		if m.ID > maxID {
			maxID = m.ID
		}
	}
	return len(fmt.Sprintf("%d", maxID))
}

// measureColumns allocates the name/context/provider widths for the list.
// It measures the full model set (ms.models), not the visible window or the
// filtered subset, so a scroll or a filter cannot move a column: for a given
// width the layout is fixed — the same property the help overlay gets by
// sizing its columns from every item (help_window.recalculateColumnWidths).
//
// The right pair takes its natural width while the name can still show its
// longest entry, then gives cells back a cell at a time — and is dropped as a
// pair, never one column at a time. Dropping one alone would hand its cells to
// the name, a column to its LEFT, and shove the surviving right column
// sideways as the terminal narrows; dropping the pair only shortens the row.
func (ms ModelSelector) measureColumns(innerWidth, idWidth int) (nameMaxWidth, ctxColWidth, provColWidth int) {
	longestName := 0
	naturalCtx := 0
	for _, m := range ms.models {
		if w := Width(m.Name); w > longestName {
			longestName = w
		}
		if w := Width(formatContextLimit(m.ContextLimit)); w > naturalCtx {
			naturalCtx = w
		}
	}
	naturalCtx = max(1, naturalCtx)
	naturalProv := max(1, protocolColumnWidth())

	// row is what is left of the line after the index column and its gap.
	row := max(1, innerWidth-(2+idWidth))
	minName := max(10, longestName)

	// Cells for the right pair, their gaps included: their natural width
	// while the name keeps its longest entry, whatever is left below that.
	right := min(row-minName, 1+naturalCtx+1+naturalProv)
	if floor := 1 + 1 + 1 + 1; right < floor {
		// Not even a gap and one cell each: the name keeps the row and the
		// right pair goes whole, which is why the survivors never shift.
		right = 0
	}

	// Context is served before the provider, and always leaves the provider
	// its gap and one cell, so the two shrink together.
	ctxColWidth = min(naturalCtx, max(0, right-1-1-1))
	provColWidth = min(naturalProv, max(0, right-1-ctxColWidth-1))

	used := 0
	if ctxColWidth > 0 {
		used += 1 + ctxColWidth
	}
	if provColWidth > 0 {
		used += 1 + provColWidth
	}
	nameMaxWidth = max(1, row-used)
	return nameMaxWidth, ctxColWidth, provColWidth
}

func (ms ModelSelector) renderModelRow(i, idWidth, nameMaxWidth, ctxColWidth, provColWidth int) string {
	m := ms.filteredModels[i]
	isSelected := ms.SelectionActive() && i == ms.SelectedIdx

	idxStr := fmt.Sprintf("%0*d", idWidth, m.ID)
	leftRaw := idxStr // flush left — no indent, no "> " marker

	// Each column can be cut, and a cut's marker is dim inside the row's one style
	// (renderCuts): the row is assembled plain and the columns report where their
	// markers landed.
	var cuts []int

	ctx := formatContextLimit(m.ContextLimit)
	ctxCut := false
	if ctxColWidth > 0 {
		ctx, ctxCut = text.TruncateWithSuffix(ctx, ctxColWidth)
	}
	ctxRaw := fmt.Sprintf("%*s", ctxColWidth, ctx)

	provider := protocolLabel(m.ProtocolType)
	provCut := false
	if provColWidth > 0 {
		provider, provCut = text.TruncateWithSuffix(provider, provColWidth)
	}
	provRaw := fmt.Sprintf("%-*s", provColWidth, provider)

	name := m.Name
	nameCut := false
	if nameMaxWidth > 0 {
		name, nameCut = text.TruncateWithSuffix(name, nameMaxWidth)
	}

	padding := max(0, nameMaxWidth-Width(name))
	namePadded := name + strings.Repeat(" ", padding)
	base := ms.Styles.Body
	// The runs a selected row is marked on: its text, one run per field, so the
	// padding that aligns the columns stays plain — a mark over the blanks would
	// be ruling a line under what the row does not say. An unselected row marks
	// nothing, and collects none of this.
	var runs []styledSpan
	mark := func(from, to int, style Style) {
		if isSelected {
			runs = append(runs, styledSpan{from: from, to: to, style: style})
		}
	}
	mark(0, len(leftRaw), base.Underline(true))

	line := leftRaw + "  "
	nameFrom := len(line)
	nameTo := nameFrom + len(name)
	if nameCut {
		// Byte offsets into the plain row, which is what renderCuts splices on: the
		// prefix is ASCII, and the marker is the last byte-run of its own column.
		cuts = append(cuts, len(line)+len(name)-len(text.CutMarker))
	}
	// The name takes the weight as well, so the underline says which row and the
	// weight says what in it is being selected.
	mark(nameFrom, nameTo, base.Bold(true).Underline(true))
	line += namePadded
	if ctxColWidth > 0 {
		line += " "
		if ctxCut {
			cuts = append(cuts, len(line)+len(ctxRaw)-len(text.CutMarker))
		}
		// Right-aligned in its column: the leading cells are padding, not text.
		mark(len(line)+len(ctxRaw)-len(ctx), len(line)+len(ctxRaw), base.Underline(true))
		line += ctxRaw
	}
	if provColWidth > 0 {
		line += " "
		if provCut {
			cuts = append(cuts, len(line)+len(provider)-len(text.CutMarker))
		}
		// Left-aligned: the trailing cells are padding.
		mark(len(line), len(line)+len(provider), base.Underline(true))
		line += provRaw
	}

	if !isSelected {
		return renderCuts(line, base, ms.Styles, cuts...)
	}
	return renderSpans(line, base, runs, ms.Styles, cuts...)
}

// formatContextLimit is the selector's column: the window in the same units the
// status bar prints, plus the one value a window can have that a token count
// cannot — 0 is the config saying unlimited.
func formatContextLimit(n int64) string {
	if n <= 0 {
		return "∞"
	}
	return formatTokenCount(n)
}

func buildSearchStr(m *searchableModel) string {
	ctx := formatContextLimit(m.ContextLimit)
	provider := protocolLabel(m.ProtocolType)
	return strings.ToLower(fmt.Sprintf("%d %s %s %s", m.ID, m.Name, ctx, provider))
}

// protocolLabel is the provider column: the protocol a model speaks, spelled as
// the protocol spells itself — every word of the name, since a shortened one
// ("Anthropic" for anthropic-messages) is a name no other file in this tree
// uses. A value this build does not know (a newer core's protocol) is shown as
// it arrived rather than blanked.
func protocolLabel(protocolType string) string {
	if protocolType == "" {
		return ""
	}
	words := strings.Split(protocolType, "-")
	for i, w := range words {
		switch {
		case w == "":
		case w == "openai":
			words[i] = "OpenAI"
		default:
			words[i] = strings.ToUpper(w[:1]) + w[1:]
		}
	}
	return strings.Join(words, " ")
}

// protocolColumnWidth is the provider column's natural width: the longest label
// among the protocols this build speaks, so the column is a property of the
// binary rather than of the config in front of it. Sizing it from the models on
// hand would cut a name for want of a row that is not in this file, and would
// move the column every time the user added one.
func protocolColumnWidth() int {
	w := 0
	for _, protocolType := range protocol.ProtocolTypes {
		if lw := Width(protocolLabel(protocolType)); lw > w {
			w = lw
		}
	}
	return w
}

func (ms ModelSelector) View() elm.View {
	if ms.State == FilteredListClosed {
		return elm.NewView("")
	}
	return elm.NewView(ms.renderList())
}

func (ms ModelSelector) RenderOverlay(baseContent string, screenWidth, screenHeight int) string {
	if ms.State == FilteredListClosed {
		return baseContent
	}
	return renderOverlay(baseContent, ms.View().Content, screenWidth, screenHeight, 0)
}

// CaretPosition returns the screen position of the filter input's real
// screen cursor when the overlay is open and the filter has focus.
func (ms ModelSelector) CaretPosition(screenWidth, screenHeight int) (x, y int, ok bool) {
	return ms.FilteredListCore.CaretPosition(ms.View().Content, screenWidth, screenHeight)
}

func (ms ModelSelector) updateFilteredModels() ModelSelector {
	search := ms.FilterInput.Value()
	if search == ms.lastFilterValue {
		return ms
	}

	var prevSelectedID = -1
	if !ms.FilterInputFocused && ms.SelectedIdx >= 0 && ms.SelectedIdx < len(ms.filteredModels) {
		prevSelectedID = ms.filteredModels[ms.SelectedIdx].ID
	}

	ms.lastFilterValue = search

	if search == "" {
		ms.filteredModels = make([]searchableModel, len(ms.models))
		copy(ms.filteredModels, ms.models)
	} else {
		term := strings.ToLower(search)
		ms.filteredModels = ms.filteredModels[:0]
		for _, m := range ms.models {
			if FuzzyMatch(term, m.searchStr) {
				ms.filteredModels = append(ms.filteredModels, m)
			}
		}
	}

	if prevSelectedID >= 0 {
		found := false
		for i, m := range ms.filteredModels {
			if m.ID == prevSelectedID {
				ms.SelectedIdx = i
				found = true
				break
			}
		}
		if found {
			ms.FilteredListCore = ms.FilteredListCore.EnsureVisible()
			ms.FilteredListCore = ms.FilteredListCore.ClampScroll(len(ms.filteredModels))
		} else {
			ms.SelectedIdx = 0
			ms.ScrollIdx = 0
			ms.FilteredListCore = ms.FilteredListCore.ClampSelection(len(ms.filteredModels))
		}
	} else {
		ms.SelectedIdx = 0
		ms.ScrollIdx = 0
		ms.FilteredListCore = ms.FilteredListCore.ClampSelection(len(ms.filteredModels))
	}
	return ms
}
