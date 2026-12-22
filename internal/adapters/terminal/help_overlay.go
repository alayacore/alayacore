package terminal

import (
	"strings"

	"github.com/alayacore/alayacore/internal/adapters/terminal/elm"
	"github.com/alayacore/alayacore/internal/adapters/terminal/text"
	"github.com/alayacore/alayacore/internal/commands"
)

// HelpItemType classifies a HelpItem as either a command or a key binding.
type HelpItemType int

const (
	HelpItemKey HelpItemType = iota
	HelpItemCommand
)

// HelpItem represents a single help entry with a key and description.
type HelpItem struct {
	ID          int
	Key         string
	Description string
	IsSection   bool
	Type        HelpItemType
	searchStr   string
}

// HelpOverlay is an overlay showing keybindings and commands, following the
// same pattern as ModelSelector: a filter input searches the items.
//
// All fields are Elm UI state (value types, copied on every WithXxx). No
// external dependencies — help items are built from static definitions
// (commandHelpItems).
type HelpOverlay struct {
	FilteredListCore

	items          []HelpItem
	filteredItems  []HelpItem
	keyColumnWidth int
}

// NewHelpOverlay creates a new help window.
func NewHelpOverlay(styles *Styles) HelpOverlay {
	input := newFilterInput("Filter command or key...")
	hw := HelpOverlay{
		items: buildHelpItems(),
	}
	hw.Width = 72
	hw.Height = 20
	hw.HasFocus = true
	hw.FilterInput = input
	hw.lastFilterValue = "\x00"
	hw.Styles = styles
	hw = hw.recalculateColumnWidths()
	hw = hw.updateFilteredItems()
	return hw
}

// commandHelpItems is the Commands section of the help list, derived from the
// tables rather than written out here: a hand-kept copy is how this list came to
// disagree with the registry about `:tool-confirm`'s argument and to miss the
// short forms. The session's vocabulary comes first (commands.Defs), then the
// controls only this adapter has (localCommands) — one table each, so the list
// cannot advertise a command the TUI does not have, and a command that has a
// short form shows it.
func commandHelpItems(nextID func() int) []HelpItem {
	// The table holds one short form per command — a second would need a
	// separator here — and TestShortFormsResolveToDispatchedCommands pins that.
	shortFor := map[string]string{}
	for short, name := range commands.ShortForms() {
		shortFor[name] = short
	}

	items := make([]HelpItem, 0, len(commands.Defs)+len(localCommands))
	for _, def := range commands.Defs {
		key := ":" + def.Name
		if sig := def.Signature(); sig != "" {
			key += " " + sig
		}
		description := def.Description
		if short := shortFor[def.Name]; short != "" {
			description += " (or :" + short + ")"
		}
		items = append(items, HelpItem{ID: nextID(), Key: key, Description: description, Type: HelpItemCommand})
	}
	// A local command that wraps a session command is already in the list above,
	// with the shape the session enforces; only the ones that carry help text of
	// their own — the controls with no session command behind them — are added
	// here.
	for _, lc := range localCommands {
		if lc.help == "" {
			continue
		}
		items = append(items, HelpItem{ID: nextID(), Key: ":" + lc.name, Description: lc.help, Type: HelpItemCommand})
	}
	return items
}

// buildHelpItems assembles the window: the Commands section generated from the
// vocabulary (commandHelpItems), then three key sections written out here.
//
// The three are hand-kept, and that is the decision rather than a shortcut. A
// command can be generated because a command is a row in a table; a keybinding
// is not — its body is the behavior (a count consumed, a viewport clamped, an
// editor opened), so there is nothing to generate from. Building that table
// would mean rewriting the three handlers into closures for a list that has
// changed six times in this project's life, and it would not even leave one
// copy: a {key, description} table read by a switch still has two.
//
// The drift this risks is one missing row, which is what Esc was — Display Mode
// listed the count prefix `N` and not the key that drops an armed count, for
// months, with nothing in the UI actually wrong. So: when a binding is added,
// removed or moved in keybinds.go or display.go, re-read these three sections
// before committing.
func buildHelpItems() []HelpItem {
	id := 0
	nextID := func() int {
		id++
		return id
	}
	items := []HelpItem{
		{ID: nextID(), IsSection: true, Description: "Commands"},
	}
	items = append(items, commandHelpItems(nextID)...)
	items = append(items,
		HelpItem{ID: nextID(), IsSection: true, Description: "Global Shortcuts"},
		HelpItem{ID: nextID(), Key: "Tab", Description: "Toggle focus display/input", Type: HelpItemKey},
		HelpItem{ID: nextID(), Key: "Enter", Description: "Submit prompt or command", Type: HelpItemKey},
		HelpItem{ID: nextID(), Key: "F1", Description: "Open help window (or :help)", Type: HelpItemKey},
		HelpItem{ID: nextID(), Key: "Ctrl+G", Description: "Cancel current task", Type: HelpItemKey},
		HelpItem{ID: nextID(), Key: "Ctrl+S", Description: "Save session", Type: HelpItemKey},
		HelpItem{ID: nextID(), Key: "Ctrl+O", Description: "Open in editor (draft / window)", Type: HelpItemKey},
		HelpItem{ID: nextID(), Key: "Ctrl+A", Description: "Open attachment picker", Type: HelpItemKey},
		HelpItem{ID: nextID(), Key: "Ctrl+P", Description: "Open model selector", Type: HelpItemKey},
		HelpItem{ID: nextID(), Key: "Ctrl+T", Description: "Open theme selector", Type: HelpItemKey},
		HelpItem{ID: nextID(), Key: "Ctrl+L", Description: "Force redraw screen", Type: HelpItemKey},
		HelpItem{ID: nextID(), Key: "Ctrl+Z", Description: "Suspend process", Type: HelpItemKey},
		HelpItem{ID: nextID(), IsSection: true, Description: "Prompt"},
		HelpItem{ID: nextID(), Key: "Ctrl+J", Description: "Insert a line break", Type: HelpItemKey},
		HelpItem{ID: nextID(), Key: "Ctrl+H", Description: "Delete the character before the cursor", Type: HelpItemKey},
		HelpItem{ID: nextID(), Key: "Ctrl+W", Description: "Delete the word before the cursor", Type: HelpItemKey},
		HelpItem{ID: nextID(), Key: "Ctrl+U", Description: "Delete back to the start of the line", Type: HelpItemKey},
		HelpItem{ID: nextID(), Key: "Ctrl+C", Description: "Clear text", Type: HelpItemKey},
		HelpItem{ID: nextID(), IsSection: true, Description: "Display Mode"},
		HelpItem{ID: nextID(), Key: "N", Description: "Count prefix: repeat the next motion", Type: HelpItemKey},
		HelpItem{ID: nextID(), Key: "Esc", Description: "Drop an armed count", Type: HelpItemKey},
		HelpItem{ID: nextID(), Key: "j/k", Description: "Move window cursor", Type: HelpItemKey},
		HelpItem{ID: nextID(), Key: "Down/Up, Ctrl+E/Y", Description: "Scroll one line (wheel too)", Type: HelpItemKey},
		HelpItem{ID: nextID(), Key: "Ctrl+D/U, PgDn/PgUp", Description: "Scroll half screen", Type: HelpItemKey},
		HelpItem{ID: nextID(), Key: "Home/End, < >", Description: "Scroll to top / bottom", Type: HelpItemKey},
		HelpItem{ID: nextID(), Key: "G/1G", Description: "Go to last / N-th window", Type: HelpItemKey},
		HelpItem{ID: nextID(), Key: "H/M/L", Description: "Window cursor top/mid/btm", Type: HelpItemKey},
		HelpItem{ID: nextID(), Key: "f/b", Description: "Next/prev prompt", Type: HelpItemKey},
		HelpItem{ID: nextID(), Key: ":", Description: "Enter command mode", Type: HelpItemKey},
		HelpItem{ID: nextID(), Key: "Space", Description: "Toggle window fold", Type: HelpItemKey},
		HelpItem{ID: nextID(), Key: "r", Description: "Toggle markdown rendering", Type: HelpItemKey},
		HelpItem{ID: nextID(), Key: "Ctrl+X", Description: "Fork session from cursor", Type: HelpItemKey},
	)
	for i := range items {
		if !items[i].IsSection {
			items[i].searchStr = strings.ToLower(items[i].Key + " " + items[i].Description)
		}
	}
	return items
}

func (hw HelpOverlay) recalculateColumnWidths() HelpOverlay {
	maxKeyLen := 0
	maxDescLen := 0
	for _, item := range hw.items {
		if !item.IsSection {
			if w := Width(item.Key); w > maxKeyLen {
				maxKeyLen = w
			}
			if w := Width(item.Description); w > maxDescLen {
				maxDescLen = w
			}
		}
	}
	innerWidth := max(0, hw.Width)
	idealKeyWidth := innerWidth - 1 - maxDescLen
	hw.keyColumnWidth = min(
		max(maxKeyLen, idealKeyWidth),
		max(1, innerWidth-1),
	)
	// The description needs its gap and a cell. When the key leaves neither,
	// the description is dropped and the key takes the whole width: reserving
	// the gap anyway would end every row one cell short, leaving a stray cell
	// after a truncated key's ellipsis.
	if innerWidth-1-hw.keyColumnWidth < 1 {
		hw.keyColumnWidth = innerWidth
	}
	return hw
}

func (hw HelpOverlay) WithSize(width, height int) HelpOverlay {
	hw.FilteredListCore = hw.FilteredListCore.WithSize(width, height)
	return hw.recalculateColumnWidths()
}

func (hw HelpOverlay) WithStyles(styles *Styles) HelpOverlay {
	hw.FilteredListCore = hw.FilteredListCore.WithStyles(styles)
	return hw.recalculateColumnWidths()
}

func (hw HelpOverlay) WithFocus(focused bool) HelpOverlay {
	hw.FilteredListCore = hw.FilteredListCore.WithFocus(focused)
	return hw
}

func (hw HelpOverlay) Open() HelpOverlay {
	hw.State = FilteredListOpen
	hw.SelectionArmed = false
	hw.FilterInput = hw.FilterInput.WithValue("")
	hw.lastFilterValue = "\x00"
	hw.FilterInputFocused = true
	hw.FilteredListCore = hw.FilteredListCore.updateFilterInputStyles()
	hw.ScrollIdx = 0
	hw = hw.updateFilteredItems()
	hw.SelectedIdx = hw.firstSelectableIdx()
	hw.ScrollIdx = 0
	return hw
}

func (hw HelpOverlay) Close() HelpOverlay {
	hw.FilteredListCore = hw.FilteredListCore.Close()
	return hw
}

func (hw HelpOverlay) updateFilteredItems() HelpOverlay {
	filter := strings.ToLower(hw.FilterInput.Value())
	if filter == hw.lastFilterValue {
		return hw
	}
	hw.lastFilterValue = filter

	if filter == "" {
		hw.filteredItems = hw.items
	} else {
		var result []HelpItem
		var currentSection []HelpItem
		var sectionHeader *HelpItem

		flushSection := func() {
			if sectionHeader != nil && len(currentSection) > 0 {
				result = append(result, *sectionHeader)
				result = append(result, currentSection...)
			}
			sectionHeader = nil
			currentSection = nil
		}

		for _, item := range hw.items {
			if item.IsSection {
				flushSection()
				h := item
				sectionHeader = &h
				continue
			}
			if FuzzyMatch(filter, item.searchStr) {
				currentSection = append(currentSection, item)
			}
		}
		flushSection()
		hw.filteredItems = result
	}

	hw.SelectedIdx = 0
	hw = hw.clampSelection()
	return hw
}

func (hw HelpOverlay) filteredLen() int {
	return len(hw.filteredItems)
}

//nolint:gocyclo // key dispatch over filter/list/focus states; each case is simple
func (hw HelpOverlay) Update(msg elm.Msg) (HelpOverlay, []Result) {
	// A paste is text for the filter box; the re-filter matches typing.
	if pmsg, isPaste := msg.(elm.PasteMsg); isPaste {
		var changed bool
		hw.FilteredListCore, changed = hw.InsertBlockText(pmsg.Content)
		if changed {
			hw = hw.updateFilteredItems()
		}
		return hw, nil
	}

	keyMsg, ok := msg.(elm.KeyMsg)
	if !ok {
		return hw, nil
	}
	key := keyMsg.Chord()

	fl, result := hw.FilteredListCore.HandleKey(keyMsg)
	hw.FilteredListCore = fl

	var pendingCmd string
	if key == keyEnter && result.Handled {
		if idx, ok := fl.EnterTarget(hw.filteredLen()); ok {
			pendingCmd = helpItemCommand(hw.filteredItems[idx])
		}
	}

	if pendingCmd != "" {
		fl = fl.Close()
	}
	hw.FilteredListCore = fl

	if result.Handled {
		if result.FilterChanged {
			hw = hw.updateFilteredItems()
		}
		if !hw.FilterInputFocused {
			switch {
			case key == keyJ:
				hw = hw.moveDown()
			case key == keyK:
				hw = hw.moveUp()
			}
		}
		if pendingCmd != "" {
			return hw, []Result{HelpCmdMsg{Command: pendingCmd}}
		}
		return hw, result.Results
	}
	return hw, nil
}

// helpItemCommand returns the command a help row copies, or "" when the row is
// not a command: a key binding and a section header have nothing to put in the
// prompt, so Enter on one stays a no-op.
func helpItemCommand(item HelpItem) string {
	if item.IsSection || item.Type != HelpItemCommand {
		return ""
	}
	if parts := strings.Fields(item.Key); len(parts) > 0 {
		return parts[0]
	}
	return item.Key
}

func (hw HelpOverlay) moveDown() HelpOverlay {
	for i := hw.SelectedIdx + 1; i < hw.filteredLen(); i++ {
		if !hw.filteredItems[i].IsSection {
			hw.SelectedIdx = i
			return hw.ensureVisible()
		}
	}
	return hw
}

func (hw HelpOverlay) moveUp() HelpOverlay {
	for i := hw.SelectedIdx - 1; i >= 0; i-- {
		if !hw.filteredItems[i].IsSection {
			hw.SelectedIdx = i
			return hw.ensureVisible()
		}
	}
	return hw
}

func (hw HelpOverlay) firstSelectableIdx() int {
	for i, item := range hw.filteredItems {
		if !item.IsSection {
			return i
		}
	}
	return 0
}

func (hw HelpOverlay) skipSectionHeaders() HelpOverlay {
	if hw.SelectedIdx < 0 || hw.SelectedIdx >= hw.filteredLen() {
		return hw
	}
	if !hw.filteredItems[hw.SelectedIdx].IsSection {
		return hw
	}
	for i := hw.SelectedIdx; i < hw.filteredLen(); i++ {
		if !hw.filteredItems[i].IsSection {
			hw.SelectedIdx = i
			return hw
		}
	}
	for i := hw.SelectedIdx - 1; i >= 0; i-- {
		if !hw.filteredItems[i].IsSection {
			hw.SelectedIdx = i
			return hw
		}
	}
	return hw
}

func (hw HelpOverlay) clampSelection() HelpOverlay {
	hw.FilteredListCore = hw.FilteredListCore.ClampSelection(hw.filteredLen())
	hw = hw.skipSectionHeaders()
	return hw.ensureVisible()
}

func (hw HelpOverlay) ensureVisible() HelpOverlay {
	listHeight := SelectorListRows
	if hw.SelectedIdx <= hw.ScrollIdx {
		hw.ScrollIdx = max(0, hw.SelectedIdx-1)
	} else if hw.SelectedIdx >= hw.ScrollIdx+listHeight {
		hw.ScrollIdx = hw.SelectedIdx - listHeight + 1
	}
	return hw
}

func (hw HelpOverlay) View() elm.View {
	if hw.State == FilteredListClosed {
		return elm.NewView("")
	}

	listHeight := SelectorListRows
	hw.FilteredListCore = hw.FilteredListCore.ClampScroll(hw.filteredLen())

	filterBox := hw.Styles.RenderOpenBox(hw.FilterInput.View(), hw.Width, hw.FilterBorderColor())

	var lines []string
	if hw.filteredLen() == 0 {
		lines = append(lines, hw.Styles.System.Render("No matching commands or keys."))
	} else {
		endIdx := min(hw.ScrollIdx+listHeight, hw.filteredLen())
		for i := hw.ScrollIdx; i < endIdx; i++ {
			lines = append(lines, hw.renderItem(hw.filteredItems[i], hw.SelectionActive() && i == hw.SelectedIdx))
		}
	}

	for len(lines) < listHeight {
		lines = append(lines, "")
	}

	content := strings.Join(lines, "\n")
	listBody := hw.Styles.RenderListBody(content, listHeight)

	var hints []helpHint
	if hw.FilterInputFocused {
		hints = []helpHint{{"tab", "list"}, {"esc", "close"}}
	} else {
		hints = []helpHint{{"tab", "filter"}, {"j/k", "navigate"}}
		if hw.SelectedIdx >= 0 && hw.SelectedIdx < hw.filteredLen() &&
			hw.filteredItems[hw.SelectedIdx].Type == HelpItemCommand {
			hints = append(hints, helpHint{"enter", "copy to input"})
		}
		hints = append(hints, helpHint{"esc", "close"})
	}
	helpBar := renderHelpBar(hints, hw.Width, hw.Styles)

	return elm.NewView(filterBox + "\n" + listBody + "\n" + helpBar)
}

func (hw HelpOverlay) renderItem(item HelpItem, selected bool) string {
	innerWidth := max(0, hw.Width)

	if item.IsSection {
		content := "── " + item.Description
		content, cut := text.TruncateWithSuffix(content, innerWidth)
		return renderCut(content, cut, hw.Styles.System.Bold(true), hw.Styles)
	}

	keyMaxWidth := hw.keyColumnWidth
	descMaxWidth := max(0, innerWidth-1-keyMaxWidth)

	var cuts []int
	key := item.Key
	keyCut := false
	if keyMaxWidth > 0 {
		key, keyCut = text.TruncateWithSuffix(key, keyMaxWidth)
	}

	desc := item.Description
	descCut := false
	if descMaxWidth > 0 {
		desc, descCut = text.TruncateWithSuffix(desc, descMaxWidth)
	}

	padding := max(0, keyMaxWidth-Width(key))
	line := key
	if keyCut {
		cuts = append(cuts, len(key)-len(text.CutMarker))
	}
	line += strings.Repeat(" ", padding)
	descFrom := 0
	if descMaxWidth > 0 {
		line += " "
		descFrom = len(line)
		line += desc
		if descCut {
			cuts = append(cuts, len(line)-len(text.CutMarker))
		}
	}

	// Rows are the terminal's own foreground, and the selected one underlines and
	// bolds each field it shows, while the padding between them stays plain; rows
	// are flush left with no indent (model_selector.go says why a selection marks
	// the text and not the blanks).
	base := hw.Styles.Body
	if !selected {
		return renderCuts(line, base, hw.Styles, cuts...)
	}
	marked := base.Bold(true).Underline(true)
	runs := []styledSpan{{from: 0, to: len(key), style: marked}}
	if descMaxWidth > 0 {
		runs = append(runs, styledSpan{from: descFrom, to: len(line), style: marked})
	}
	return renderSpans(line, base, runs, hw.Styles, cuts...)
}

func (hw HelpOverlay) RenderOverlay(baseContent string, screenWidth, screenHeight int) string {
	if hw.State == FilteredListClosed {
		return baseContent
	}
	return renderOverlay(baseContent, hw.View().Content, screenWidth, screenHeight, 0)
}

// CaretPosition returns the screen position of the filter input's real
// screen cursor when the overlay is open and the filter has focus.
func (hw HelpOverlay) CaretPosition(screenWidth, screenHeight int) (x, y int, ok bool) {
	return hw.FilteredListCore.CaretPosition(hw.View().Content, screenWidth, screenHeight)
}
