package terminal

// FilteredListCore provides shared filtering, navigation, and overlay rendering
// for selector-style UI components (ModelSelector, HelpOverlay, ThemeSelector,
// AttachmentOverlay).
//
// All components follow the same pattern:
//   - Text input for filtering
//   - Scrollable list of items below
//   - Tab toggles focus between filter and list
//   - `j`/`k` navigate the list
//   - `Esc` closes, from either focus
//   - Same scroll clamping, border styling, overlay positioning
//
// No arrow key is bound here, and that is not an oversight. A list has one
// degree of freedom: ScrollIdx is derived from SelectedIdx (EnsureVisible), so
// there is no viewport for an arrow to move — binding them would bind one state
// twice. And the arrows are the only form a mouse wheel reaches this program in
// (screen/screen.go asks for no mouse reports), so answering them here would hand the
// wheel a notch-by-notch selection walk through a list whose fast path is its
// filter box. The cost is accepted and stated: the wheel does nothing while one
// of these overlays is open. overlay_nav_test.go pins the contract for all four.
//
// Embedding types call the core methods and add their own item-specific
// filtering, rendering, and key handling.
//
// SINGLE-GOROUTINE: All methods of FilteredListCore are called exclusively
// from the event loop. No mutex is needed.

import (
	"image/color"

	"github.com/alayacore/alayacore/internal/adapters/terminal/elm"
	"github.com/alayacore/alayacore/internal/adapters/terminal/keys"
)

// FilteredListState represents the current state of a filtered list.
type FilteredListState int

const (
	FilteredListClosed FilteredListState = iota
	FilteredListOpen
)

// FilteredListCore holds shared state and methods for filtered list components.
type FilteredListCore struct {
	State       FilteredListState
	SelectedIdx int
	ScrollIdx   int
	Width       int
	Height      int
	Styles      *Styles
	HasFocus    bool

	// SelectionArmed records that the user has made the selection actionable:
	// they edited the filter (typing or a paste) or Tab moved the keyboard to
	// the list. It is false on Open, so Enter before either is a slip and does
	// nothing — the same disposition Enter on an empty prompt has.
	//
	// It is deliberately not derived from the filter's value: the attachment
	// picker opens with the directory path in its box (withListedDirValue), so
	// "non-empty" would arm it immediately, and programmatic navigation would
	// arm it again. What matters is that the user acted, not what the box holds.
	// A programmatic change that replaces what can be selected — an attachment
	// mode switch or entering a directory — clears it again.
	SelectionArmed bool

	FilterInput        InputField
	FilterInputFocused bool
	lastFilterValue    string
}

func (fl FilteredListCore) IsOpen() bool { return fl.State != FilteredListClosed }

// SelectionActive reports whether an open list's Enter has a target. A list
// whose filter is not the keyboard target is active — Tab moved there — and so
// is a list whose filter the user has edited. A list opened and left untouched
// is not.
func (fl FilteredListCore) SelectionActive() bool {
	return fl.State == FilteredListOpen && (fl.SelectionArmed || !fl.FilterInputFocused)
}

// EnterTarget returns the row Enter should act on in a list of n items. ok is
// false when the list is closed or has no active selection, when it is empty, or
// when SelectedIdx is outside it; callers then leave Enter a no-op.
func (fl FilteredListCore) EnterTarget(n int) (int, bool) {
	if !fl.SelectionActive() || n <= 0 || fl.SelectedIdx < 0 || fl.SelectedIdx >= n {
		return 0, false
	}
	return fl.SelectedIdx, true
}

// armSelection marks an open list's selection actionable. Called from the three
// ways the user can engage a selector: a filter edit, a paste, and Tab.
func (fl FilteredListCore) armSelection() FilteredListCore {
	if fl.State == FilteredListOpen {
		fl.SelectionArmed = true
	}
	return fl
}

// Close closes the filtered list.
func (fl FilteredListCore) Close() FilteredListCore {
	fl.State = FilteredListClosed
	return fl
}

// WithSize sizes the filtered list to the terminal: the overlay box spans
// the FULL terminal width by design (all overlay input boxes are as wide
// as the terminal), so the box width and the filter input follow the
// terminal width; only the height is clamped to keep the list bounded.
func (fl FilteredListCore) WithSize(width, height int) FilteredListCore {
	if width > 0 {
		fl.Width = width
		fl.FilterInput = fl.FilterInput.WithWidth(max(0, width))
	}
	fl.Height = min(height-LayoutGap, SelectorMaxHeight)
	return fl
}

// WithStyles updates the styles and re-applies them to the filter input.
func (fl FilteredListCore) WithStyles(styles *Styles) FilteredListCore {
	fl.Styles = styles
	return fl.updateFilterInputStyles()
}

// WithFocus records the terminal window's OS-level focus for this list: an
// unfocused window draws the filter input in its blurred register (dim rule,
// text and placeholder) and gives up the real caret, because IME anchors on
// it. It is not a routing state — which box takes text is
// Terminal.keyboardTarget, and a list that looks blurred still filters as the
// user types (AttachmentOverlay and the other selectors would otherwise stop
// answering to a menu that stole the focus).
func (fl FilteredListCore) WithFocus(hasFocus bool) FilteredListCore {
	fl.HasFocus = hasFocus
	return fl.updateFilterInputStyles()
}

// CaretPosition returns the screen position of the filter input's real
// terminal caret for an overlay rendered via renderOverlay with the given
// box content. ok is false when the list is closed, the app is unfocused,
// or the list (not the filter) has focus — the real caret should be hidden
// in those states.
//
// Box layout: the filter box's top rule (line 0), the filter input's own row
// (line 1), that box's bottom rule (line 2) — the overlay draws no title row above
// it — and overlays have no left border or padding, so content starts at column 0.
func (fl FilteredListCore) CaretPosition(box string, screenWidth, screenHeight int) (x, y int, ok bool) {
	if fl.State == FilteredListClosed || !fl.HasFocus || !fl.FilterInputFocused {
		return 0, 0, false
	}
	x0, y0 := overlayOrigin(box, screenWidth, screenHeight)
	cell := fl.FilterInput.CaretCell()
	// Prompt width from the same source as CaretCell (runesWidth), so the
	// real caret lands exactly after the rendered prompt + filter text.
	x = x0 + runesWidth([]rune(fl.FilterInput.Prompt)) + cell
	y = y0 + 1 // the input's row: one below the box's top rule
	return x, y, true
}

// updateFilterInputStyles applies current styles to the filter input and sets
// its active flag: the field is live only when the filter is the focus of the
// overlay (not its list) and the terminal window has focus — the same rule
// PromptInput follows. Everything else is the blurred register the prompt box
// takes: a dim rule with dim text and placeholder.
func (fl FilteredListCore) updateFilterInputStyles() FilteredListCore {
	fl.FilterInput = fl.FilterInput.WithActive(fl.FilterInputFocused && fl.HasFocus)
	fl.FilterInput = fl.FilterInput.WithStyles(
		inputFieldStyle{
			Prompt: NewStyle().Foreground(fl.Styles.ColorAccent).Bold(true),
			// The typed filter is user text, so it is plain like the prompt
			// box's draft: the border carries the focus, and bold belongs to
			// the rows and keys that name a selection.
			Text:        NewStyle(),
			Placeholder: fl.Styles.System,
		},
		inputFieldStyle{
			Prompt:      NewStyle().Foreground(fl.Styles.ColorDim).Bold(true),
			Text:        NewStyle().Foreground(fl.Styles.ColorDim),
			Placeholder: NewStyle().Foreground(fl.Styles.ColorDim),
		},
	)
	return fl
}

// InsertBlockText puts a block of text — a bracketed paste — into the filter
// box, and reports whether the value changed so the owner can re-run its own
// filtering, the same way its key path reacts to FilterChanged. A paste that
// changes the value arms the selection, like typing does.
//
// It is on the core rather than on each overlay because all four owe the user the
// same answer, and three of them had quietly not given it: an overlay's Update
// read only KeyMsg, so a paste into the model, theme or help filter vanished.
// Whether this box is the target at all is not asked here — the caller resolved
// that once (Terminal.keyboardTarget), which is the whole point of the split.
func (fl FilteredListCore) InsertBlockText(content string) (FilteredListCore, bool) {
	before := fl.FilterInput.Value()
	fl.FilterInput = fl.FilterInput.handlePaste(elm.PasteMsg{Content: content})
	changed := before != fl.FilterInput.Value()
	if changed {
		fl = fl.armSelection()
	}
	return fl, changed
}

// HandleTabKey toggles focus between the filter input and the list, and arms the
// selection: moving the keyboard to the list is the user saying which row Enter
// should act on. updateFilterInputStyles derives the field's active state from
// the toggle.
func (fl FilteredListCore) HandleTabKey() FilteredListCore {
	fl = fl.armSelection()
	fl.FilterInputFocused = !fl.FilterInputFocused
	return fl.updateFilterInputStyles()
}

// HandleFilterCtrlC clears the filter input value.
func (fl FilteredListCore) HandleFilterCtrlC() FilteredListCore {
	fl.FilterInput = fl.FilterInput.WithValue("")
	return fl
}

// FilteredListResult describes what happened during HandleKey.
type FilteredListResult struct {
	// Handled is true if the key was consumed.
	Handled bool
	// FilterChanged is true if the filter value changed.
	FilterChanged bool
	// Results are the facts the inner InputField produced (empty today — a text
	// buffer reports nothing the list must act on — but carried so the core does
	// not have to know that).
	Results []Result
}

// HandleKey processes a key event for the filtered list.
func (fl FilteredListCore) HandleKey(msg elm.KeyMsg) (FilteredListCore, FilteredListResult) {
	keyStr := msg.Chord()

	if keyStr == keyTab {
		return fl.HandleTabKey(), FilteredListResult{Handled: true}
	}

	if fl.FilterInputFocused {
		return fl.handleFilterFocusedKey(msg, keyStr)
	}

	return fl.handleListFocusedKey(keyStr)
}

// handleFilterFocusedKey handles keys when the filter input is focused.
func (fl FilteredListCore) handleFilterFocusedKey(msg elm.KeyMsg, key keys.Chord) (FilteredListCore, FilteredListResult) {
	if key == keyEsc {
		fl.State = FilteredListClosed
		return fl, FilteredListResult{Handled: true}
	}

	if key == keyCtrlC {
		fl = fl.HandleFilterCtrlC()
		return fl, FilteredListResult{Handled: true, FilterChanged: true}
	}

	oldValue := fl.FilterInput.Value()
	var results []Result
	fl.FilterInput, results = fl.FilterInput.Update(msg)
	changed := oldValue != fl.FilterInput.Value()
	if changed {
		fl = fl.armSelection()
	}
	return fl, FilteredListResult{Handled: true, FilterChanged: changed, Results: results}
}

// handleListFocusedKey handles keys when the list is focused.
func (fl FilteredListCore) handleListFocusedKey(key keys.Chord) (FilteredListCore, FilteredListResult) {
	switch key {
	case keyEsc:
		fl.State = FilteredListClosed
		return fl, FilteredListResult{Handled: true}
	case keyJ:
		return fl, FilteredListResult{Handled: true}
	case keyK:
		return fl, FilteredListResult{Handled: true}
	case keyEnter:
		return fl, FilteredListResult{Handled: true}
	}
	return fl, FilteredListResult{}
}

// ClampSelection clamps the selected index to valid bounds.
func (fl FilteredListCore) ClampSelection(filteredLen int) FilteredListCore {
	if filteredLen == 0 {
		fl.SelectedIdx = 0
		fl.ScrollIdx = 0
		return fl
	}
	if fl.SelectedIdx >= filteredLen {
		fl.SelectedIdx = filteredLen - 1
	}
	return fl
}

// EnsureVisible adjusts ScrollIdx so the selected item is visible.
func (fl FilteredListCore) EnsureVisible() FilteredListCore {
	listHeight := SelectorListRows
	if fl.SelectedIdx < fl.ScrollIdx {
		fl.ScrollIdx = fl.SelectedIdx
	} else if fl.SelectedIdx >= fl.ScrollIdx+listHeight {
		fl.ScrollIdx = fl.SelectedIdx - listHeight + 1
	}
	return fl
}

// ClampScroll ensures ScrollIdx is valid for the given filtered length.
func (fl FilteredListCore) ClampScroll(filteredLen int) FilteredListCore {
	maxScroll := max(0, filteredLen-SelectorListRows)
	if fl.ScrollIdx > maxScroll {
		fl.ScrollIdx = maxScroll
	}
	if fl.ScrollIdx < 0 {
		fl.ScrollIdx = 0
	}
	return fl
}

// RenderOverlay renders the filtered list as an overlay on top of base content.
func (fl FilteredListCore) RenderOverlay(baseContent, renderedList string, screenWidth, screenHeight int) string {
	if fl.State == FilteredListClosed {
		return baseContent
	}
	return renderOverlay(baseContent, renderedList, screenWidth, screenHeight, 0)
}

// FilterBorderColor returns the border color for the filter input based on focus state.
func (fl FilteredListCore) FilterBorderColor() color.Color {
	if !fl.HasFocus || !fl.FilterInputFocused {
		return fl.Styles.BorderBlurred
	}
	return fl.Styles.BorderFocused
}
