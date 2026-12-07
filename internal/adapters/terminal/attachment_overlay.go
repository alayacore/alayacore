package terminal

// AttachmentOverlay is a file picker overlay for adding attachments to user input.
// It provides two modes:
//   - Local mode:  path input field with a filtered file list, similar to ModelSelector.
//   - URL mode:    URL input field for adding remote attachments.
// Users can toggle between modes with Ctrl+A.

import (
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

type attachmentMode int

const (
	modeLocal attachmentMode = iota
	modeURL
)

// AttachmentOverlay is an overlay for selecting file attachments.
//
// All fields are Elm UI state (value types, copied on every WithXxx).
// File system reads happen synchronously in the constructor or on directory
// navigation, not in Update.
type AttachmentOverlay struct {
	FilteredListCore

	entries    []fileEntry
	filtered   []fileEntry
	currentDir string
	mode       attachmentMode
	// lastDir is the directory the picker was last in, so the next open starts
	// there instead of walking the reader back down from the working directory.
	// Remembered for the life of the process: nothing here outlives it.
	lastDir string

	// savedLocalPath preserves the local-mode input value when switching to URL
	// mode, so it can be restored when switching back.
	savedLocalPath string
	// savedURLPath preserves the URL-mode input value when switching to local
	// mode, so it can be restored when switching back.
	savedURLPath string

	// selectedPath stores the path selected by the user when Enter is pressed.
	// It is set by handleEnter/handleSearchEnter/handleURLEntry before closing
	// the window, and read by handleSelectorOverlayKeys to add the attachment
	// using the current *Terminal (avoiding stale closure captures).
	selectedPath string
}

type fileEntry struct {
	name      string
	nameLower string
	isDir     bool
}

func NewAttachmentOverlay(styles *Styles) AttachmentOverlay {
	input := newFilterInput("Search files...")
	aw := AttachmentOverlay{
		entries:  []fileEntry{},
		filtered: []fileEntry{},
	}
	aw.Width = 60
	aw.Height = 20
	aw.HasFocus = true
	aw.FilterInput = input
	aw.lastFilterValue = "\x00"
	aw.Styles = styles
	return aw
}

func (aw AttachmentOverlay) WithSize(width, height int) AttachmentOverlay {
	aw.FilteredListCore = aw.FilteredListCore.WithSize(width, height)
	return aw
}

func (aw AttachmentOverlay) WithStyles(styles *Styles) AttachmentOverlay {
	aw.FilteredListCore = aw.FilteredListCore.WithStyles(styles)
	return aw
}

func (aw AttachmentOverlay) WithFocus(focused bool) AttachmentOverlay {
	aw.FilteredListCore = aw.FilteredListCore.WithFocus(focused)
	return aw
}

func (aw AttachmentOverlay) Open() AttachmentOverlay {
	aw.State = FilteredListOpen
	aw.mode = modeLocal
	aw.SelectionArmed = false
	aw.lastFilterValue = "\x00"
	aw.FilterInputFocused = true
	aw.FilterInput = aw.FilterInput.WithActive(true)
	aw.FilteredListCore = aw.FilteredListCore.updateFilterInputStyles()
	aw.ScrollIdx = 0
	aw.SelectedIdx = 0
	aw.selectedPath = ""
	aw.currentDir = aw.openDir()
	aw = aw.withListedDirValue()
	return aw.loadDir(aw.currentDir)
}

// openDir is where an opened picker starts: the directory it was in last time,
// while that directory is still there, so attaching a second file from the same
// place is not a walk back to it. Otherwise the working directory the program
// started in — a remembered path that has been removed falls back rather than
// leaving the picker listing nothing.
func (aw AttachmentOverlay) openDir() string {
	if aw.lastDir != "" {
		if info, err := os.Stat(aw.lastDir); err == nil && info.IsDir() {
			return aw.lastDir
		}
	}
	dir, _ := os.Getwd()
	return dir
}

// withListedDirValue writes the directory being listed into the input, with the
// separator that opens the segment the user is about to type.
func (aw AttachmentOverlay) withListedDirValue() AttachmentOverlay {
	aw.FilterInput = aw.FilterInput.WithValue(dirValue(aw.currentDir))
	return aw
}

func (aw AttachmentOverlay) loadDir(dir string) AttachmentOverlay {
	aw.lastDir = dir
	aw.entries = aw.readDir(dir)
	aw.filtered = make([]fileEntry, len(aw.entries))
	copy(aw.filtered, aw.entries)
	aw.SelectedIdx = firstContentRow(aw.entries)
	aw.ScrollIdx = 0
	aw.FilteredListCore = aw.FilteredListCore.ClampSelection(len(aw.filtered))
	aw.FilteredListCore = aw.FilteredListCore.EnsureVisible()
	return aw
}

func (aw AttachmentOverlay) readDir(dir string) []fileEntry {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	result := []fileEntry{}
	if isVolumeRoot(dir) {
		// The volumes first, and the row count is the reason: the list is eight
		// rows tall (SelectorListRows) and a volume's own entries are usually more
		// than that, so a row appended below them is one nobody scrolls to.
		result = append(result, volumeRows(dir)...)
	}
	for _, e := range entries {
		name := e.Name()
		result = append(result, fileEntry{
			name:      name,
			nameLower: strings.ToLower(name),
			isDir:     isDirEntry(dir, e),
		})
	}
	return result
}

// isDirEntry returns true if e is a directory or a symlink pointing to a directory.
// os.DirEntry.IsDir() returns false for symlinks even if the target is a directory,
// so we need to follow them explicitly.
func isDirEntry(dir string, e os.DirEntry) bool {
	if e.IsDir() {
		return true
	}
	if e.Type()&os.ModeSymlink != 0 {
		info, err := os.Stat(filepath.Join(dir, e.Name()))
		if err == nil && info.IsDir() {
			return true
		}
	}
	return false
}

// Update handles all messages for the attachment window: key events and paste.
func (aw AttachmentOverlay) Update(msg Msg) (AttachmentOverlay, []Result) {
	switch msg := msg.(type) {
	case KeyMsg:
		return aw.updateForKeyMsg(msg)
	case PasteMsg:
		var changed bool
		aw.FilteredListCore, changed = aw.InsertBlockText(msg.Content)
		if changed && aw.mode == modeLocal {
			aw = aw.updateFiltered()
		}
		return aw, nil
	}
	return aw, nil
}

//nolint:gocyclo // key dispatch over local/URL/autocomplete modes; each case is simple
func (aw AttachmentOverlay) updateForKeyMsg(msg KeyMsg) (AttachmentOverlay, []Result) {
	if aw.State == FilteredListClosed {
		return aw, nil
	}

	key := msg.Chord()

	if key == keyCtrlA {
		return aw.toggleMode(), nil
	}

	// Ctrl+W deletes a whole path segment; plain Backspace stays a character at a
	// time, on the root floor every delete in this box keeps (rootEnd). A control
	// byte is what the chord has to be: shift+backspace is a plain backspace on
	// most terminals, ctrl+backspace arrives as ctrl+h (the help window), and the
	// CSI-u forms that could carry either are ones key_parser.go does not read —
	// see docs/tui.md, "Why Shift+Enter is not the line break". This program binds
	// no Alt chords — and could not add one on these five bytes even if it
	// wanted to, since `key_parser.go` holds `ESC ]`/`ESC P`/`ESC X`/`ESC ^`/`ESC _`
	// as a terminal reply in progress rather than reading them as a chord. Local
	// mode only, and only while the path input has focus: URL text and the list
	// itself take the normal keys.
	if key == keyCtrlW && aw.mode == modeLocal && aw.FilterInputFocused {
		aw = aw.deletePathSegment()
		aw = aw.updateFiltered()
		return aw, nil
	}

	// Ctrl+U deletes further than ^W, so it keeps the same floor: a delete that
	// takes more cannot leave the box less anchored (deleteToRootEnd). A URL has
	// no root to keep, so URL mode falls through to the field's own line kill.
	if key == keyCtrlU && aw.mode == modeLocal && aw.FilterInputFocused {
		aw = aw.deleteToRootEnd()
		aw = aw.updateFiltered()
		return aw, nil
	}

	// Backspace, ^H and Delete answer one character at a time on that same floor.
	if next, handled := aw.deleteCharacter(key); handled {
		return next, nil
	}

	// Ctrl+C: do nothing in local mode (neither clear input nor reset directory).
	if key == keyCtrlC && aw.mode == modeLocal && aw.FilterInputFocused {
		return aw, nil
	}

	if aw.mode == modeURL && key == keyEnter {
		aw = aw.handleURLEntry()
		if aw.selectedPath != "" {
			path := aw.selectedPath
			return aw, []Result{AttachmentSelectedMsg{Path: path}}
		}
		return aw, nil
	}

	inputWasFocused := aw.FilterInputFocused

	fl, result := aw.FilteredListCore.HandleKey(msg)
	aw.FilteredListCore = fl

	if key == keyEnter && result.Handled && !fl.FilterInputFocused {
		aw = aw.handleEnter()
		fl = aw.FilteredListCore
	} else if key == keyEsc && result.Handled {
		fl = fl.Close()
	}
	aw.FilteredListCore = fl

	if result.Handled {
		if aw.mode == modeLocal {
			aw = aw.handleLocalModeKeys(result.FilterChanged, key, inputWasFocused)
		}
		// If a path was selected, send it as a message
		if aw.selectedPath != "" {
			path := aw.selectedPath
			return aw, []Result{AttachmentSelectedMsg{Path: path}}
		}
		return aw, result.Results
	}

	if aw.mode == modeLocal && !aw.FilterInputFocused {
		aw = aw.handleListKeys(key)
	}

	return aw, nil
}

func (aw AttachmentOverlay) handleLocalModeKeys(filterChanged bool, key Chord, inputWasFocused bool) AttachmentOverlay {
	if filterChanged && aw.FilterInputFocused {
		aw = aw.updateFiltered()
	}
	if !aw.FilterInputFocused {
		aw = aw.handleListKeys(key)
	}
	if aw.FilterInputFocused && key == keyEnter && aw.SelectionActive() && len(aw.filtered) > 0 && inputWasFocused {
		aw = aw.handleSearchEnter()
	}
	return aw
}

func (aw AttachmentOverlay) toggleMode() AttachmentOverlay {
	aw.lastFilterValue = "\x00"
	if aw.mode == modeLocal {
		return aw.switchToURL()
	}
	return aw.switchToLocal()
}

// switchToURL transitions from local mode to URL mode, saving the local path
// for later restoration and restoring any previously saved URL.
func (aw AttachmentOverlay) switchToURL() AttachmentOverlay {
	aw.savedLocalPath = aw.FilterInput.Value()
	aw.mode = modeURL
	// The box's value is replaced programmatically, so no selection carries over
	// from the mode the user left.
	aw.SelectionArmed = false
	savedURL := aw.savedURLPath
	aw.savedURLPath = ""
	if savedURL != "" {
		aw.FilterInput = aw.FilterInput.WithValue(savedURL)
	} else {
		aw.FilterInput = aw.FilterInput.WithValue("")
	}
	aw.FilterInput = aw.FilterInput.WithActive(true)
	aw.FilterInputFocused = true
	aw.FilteredListCore = aw.FilteredListCore.updateFilterInputStyles()
	return aw
}

// switchToLocal transitions from URL mode to local mode, saving the URL
// for later restoration and restoring the previously saved local path.
func (aw AttachmentOverlay) switchToLocal() AttachmentOverlay {
	aw.savedURLPath = aw.FilterInput.Value()
	aw.mode = modeLocal
	// The box's value is replaced programmatically, so no selection carries over
	// from the mode the user left.
	aw.SelectionArmed = false
	saved := aw.savedLocalPath
	aw.savedLocalPath = ""
	if saved != "" {
		aw.FilterInput = aw.FilterInput.WithValue(saved)
	} else {
		aw = aw.withListedDirValue()
	}
	aw = aw.updateFiltered()
	aw.FilterInput = aw.FilterInput.WithActive(true)
	aw.FilterInputFocused = true
	aw.FilteredListCore = aw.FilteredListCore.updateFilterInputStyles()
	return aw
}

func (aw AttachmentOverlay) handleURLEntry() AttachmentOverlay {
	url := strings.TrimSpace(aw.FilterInput.Value())
	if url == "" {
		return aw
	}
	aw.selectedPath = url
	aw.State = FilteredListClosed
	return aw
}

func (aw AttachmentOverlay) autocompleteDir(dirName string) AttachmentOverlay {
	// currentDir is the directory on screen, so the chosen entry is appended to
	// it rather than to whatever partial text is in the box. A volume row is the
	// exception: it is already a root of its own, and joining it would spell
	// `C:\D:\`.
	dir := dirName
	if !isVolumeRoot(dirName) {
		dir = filepath.Join(aw.currentDir, dirName)
	}
	aw.FilterInput = aw.FilterInput.WithValue(dirValue(dir))
	aw.lastFilterValue = "\x00"
	// Entering a directory replaces the listing under the selection. The next
	// Enter must be a fresh act, not the tail of the one that navigated here.
	aw.SelectionArmed = false
	return aw.updateFiltered()
}

func (aw AttachmentOverlay) handleEnter() AttachmentOverlay {
	if len(aw.filtered) == 0 || aw.SelectedIdx < 0 || aw.SelectedIdx >= len(aw.filtered) {
		return aw
	}
	entry := aw.filtered[aw.SelectedIdx]
	if entry.isDir {
		aw.selectedPath = ""
		aw.FilterInputFocused = true
		aw.FilterInput = aw.FilterInput.WithActive(true)
		aw.FilteredListCore = aw.FilteredListCore.updateFilterInputStyles()
		aw = aw.autocompleteDir(entry.name)
		return aw
	}
	fullPath := filepath.Join(aw.currentDir, entry.name)
	aw.selectedPath = fullPath
	aw.State = FilteredListClosed
	return aw
}

func (aw AttachmentOverlay) handleSearchEnter() AttachmentOverlay {
	if len(aw.filtered) == 0 || aw.SelectedIdx < 0 || aw.SelectedIdx >= len(aw.filtered) {
		return aw
	}
	entry := aw.filtered[aw.SelectedIdx]
	if entry.isDir {
		aw.selectedPath = ""
		return aw.autocompleteDir(entry.name)
	}
	fullPath := filepath.Join(aw.currentDir, entry.name)
	aw.selectedPath = fullPath
	aw.State = FilteredListClosed
	return aw
}

func (aw AttachmentOverlay) handleListKeys(key Chord) AttachmentOverlay {
	switch key {
	case keyJ:
		if aw.SelectedIdx < len(aw.filtered)-1 {
			aw.SelectedIdx++
		}
	case keyK:
		if aw.SelectedIdx > 0 {
			aw.SelectedIdx--
		}
	}
	aw.FilteredListCore = aw.FilteredListCore.EnsureVisible()
	aw.FilteredListCore = aw.FilteredListCore.ClampScroll(len(aw.filtered))
	return aw
}

// navigateByPath makes the directory named by the input the one being listed,
// and returns whatever is left to filter it with. The split is filepath's own,
// so a Windows path typed with either separator and a POSIX path behave the
// same way. Text that names no place — and a directory that does not exist —
// stays a filter term for the listing already on screen.
func (aw AttachmentOverlay) navigateByPath(search string) (AttachmentOverlay, string) {
	dir, filter := filepath.Split(search)
	if !isRooted(dir) {
		return aw, search
	}

	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return aw, search
	}

	// Clean, so currentDir is always in the shape dirValue expects: no trailing
	// separator unless it is a root, ".." resolved lexically.
	aw.currentDir = filepath.Clean(dir)
	aw = aw.loadDir(aw.currentDir)
	aw.lastFilterValue = "\x00"
	return aw, filter
}

func (aw AttachmentOverlay) updateFiltered() AttachmentOverlay {
	search := aw.FilterInput.Value()
	if search == aw.lastFilterValue {
		return aw
	}

	var prevSelectedIdx int
	if aw.SelectedIdx >= 0 && aw.SelectedIdx < len(aw.filtered) {
		prevSelectedIdx = aw.SelectedIdx
	}

	aw.lastFilterValue = search

	dirBefore := aw.currentDir
	var filter string
	aw, filter = aw.navigateByPath(search)

	if filter == "" {
		aw.filtered = make([]fileEntry, len(aw.entries))
		copy(aw.filtered, aw.entries)
	} else {
		term := strings.ToLower(filter)
		aw.filtered = aw.filtered[:0]
		for _, e := range aw.entries {
			if FuzzyMatch(term, e.nameLower) {
				aw.filtered = append(aw.filtered, e)
			}
		}
	}

	// A directory that changed hands drops the row number with it: an index into
	// the old listing means nothing in the new one, whose landing row loadDir has
	// already chosen (firstContentRow). Within one directory the number still
	// means something — typing narrows the list around the row the reader was on.
	if aw.currentDir == dirBefore {
		if prevSelectedIdx >= 0 && prevSelectedIdx < len(aw.filtered) {
			aw.SelectedIdx = prevSelectedIdx
		} else {
			aw.SelectedIdx = 0
		}
	}
	aw.FilteredListCore = aw.FilteredListCore.ClampSelection(len(aw.filtered))
	aw.FilteredListCore = aw.FilteredListCore.EnsureVisible()
	aw.FilteredListCore = aw.FilteredListCore.ClampScroll(len(aw.filtered))
	return aw
}

// pathSeps are the characters that separate path segments in the picker's
// input. '/' separates on every platform — Windows accepts it alongside its own
// '\' — while a backslash counts only where the operating system is the one
// that produces it, because on Unix it is an ordinary character inside a file
// name. The platform half is filepath's own constant, so the segmentation here
// cannot drift from the filepath calls this file also makes.
const pathSeps = "/" + string(filepath.Separator)

// isPathSep reports whether a byte of a path or a rune of the input's decoded
// text separates segments. Accepting both keeps one definition of the rule; the
// conversion is safe in each direction because both separators are ASCII.
func isPathSep[T byte | rune](c T) bool {
	return strings.ContainsRune(pathSeps, rune(c))
}

// isRooted reports whether a path names a place to look, rather than a term to
// match against the directory already being listed: it begins with a separator
// ("/usr", and on Windows the "\Users" of the current drive), or carries a
// volume that a separator follows (`C:\Users`, a UNC `\\server\share`).
//
// This is filepath.IsAbs plus one case: on Windows IsAbs answers false for a
// path that is rooted on the current drive, and the picker has to accept what
// os.Stat accepts. It deliberately excludes the drive-relative form ("C:file"),
// which names no directory this program could list.
func isRooted(path string) bool {
	if path == "" {
		return false
	}
	if isPathSep(path[0]) {
		return true
	}
	vol := filepath.VolumeName(path)
	return len(path) > len(vol) && isPathSep(path[len(vol)])
}

// dirValue renders a directory as the picker's input value: the directory plus
// the separator that opens the segment about to be typed. Roots that already
// carry their own separator — which is what filepath.Clean leaves "/" and `C:\`
// as — are left alone, so no "//" or `C:\\` is ever put in the box.
func dirValue(dir string) string {
	if dir == "" || isPathSep(dir[len(dir)-1]) {
		return dir
	}
	return dir + string(filepath.Separator)
}

// rootEnd is where the root of value ends, counted in runes: the volume and the
// separators after it (`C:` → `C:\`), or a leading separator where no volume
// owns the path. No delete reaches before it, so the box always keeps a directory
// to list. Text with no root at all — a relative path, which the picker only holds
// if os.Getwd failed — has an end of 0 and deletes down to its start, as it always
// did.
func rootEnd(value string) int {
	n := len(filepath.VolumeName(value))
	for n < len(value) && isPathSep(value[n]) {
		n++
	}
	return utf8.RuneCountInString(value[:n])
}

// deletePathSegment deletes the path segment before the caret, back to the
// separator that starts it, and never past the root of the path. The character
// immediately before the caret is skipped when looking for that separator, so
// a trailing separator goes with the segment in front of it:
//
//	"/abc/def/"   (caret at end)  →  "/abc/"
//	"/abc/def"    (caret at end)  →  "/abc/"
//	"/abc/"       (caret at end)  →  "/"
//	"abc/def/"    (caret at end)  →  "abc/"
//	`C:\abc\def\` (caret at end)  →  `C:\abc\`    (Windows)
//	"/"           (caret at end)  →  "/"          (rootEnd protects the root)
func (aw AttachmentOverlay) deletePathSegment() AttachmentOverlay {
	val := aw.FilterInput.Value()
	runes := []rune(val)
	pos := aw.FilterInput.CaretPos()

	// At or before the end of the root there is no segment left to delete.
	floor := rootEnd(val)
	if pos <= floor {
		return aw
	}

	// Delete back to just after the separator that starts the segment; where
	// the segment begins at the root itself, rootEnd is already that index.
	deleteFrom := floor
	for i := pos - 2; i >= floor; i-- {
		if isPathSep(runes[i]) {
			deleteFrom = i + 1
			break
		}
	}

	aw = aw.deletePathRange(deleteFrom, pos)
	return aw
}

// deletePathRange removes value[from:to] from the path input and leaves the caret
// at from. All four deletes this box floors are ranges — a character either side of
// the caret, a segment, the prefix — so the arithmetic that keeps the caret with
// the text lives here, where the floor is, and not in the field, which has no path
// to keep.
func (aw AttachmentOverlay) deletePathRange(from, to int) AttachmentOverlay {
	runes := []rune(aw.FilterInput.Value())
	if from < 0 || from >= to || to > len(runes) {
		return aw
	}
	aw.FilterInput = aw.FilterInput.WithValue(string(runes[:from]) + string(runes[to:]))
	aw.FilterInput = aw.FilterInput.WithCaretPos(from)
	return aw
}

// deleteToRootEnd removes everything between the root of the path and the caret,
// and keeps the root — the floor rootEnd names:
//
//	"/abc/def/"   (caret at end)  →  "/"
//	`C:\abc\def\` (caret at end)  →  `C:\`    (Windows)
func (aw AttachmentOverlay) deleteToRootEnd() AttachmentOverlay {
	return aw.deletePathRange(rootEnd(aw.FilterInput.Value()), aw.FilterInput.CaretPos())
}

// deleteCharacter answers Backspace, ^H and Delete while the path input has focus,
// one character at a time and never one of the root's (rootEnd). At the floor the
// chord is answered rather than handed on: the field below has no floor of its own.
func (aw AttachmentOverlay) deleteCharacter(key Chord) (AttachmentOverlay, bool) {
	if aw.mode != modeLocal || !aw.FilterInputFocused {
		return aw, false
	}
	pos := aw.FilterInput.CaretPos()
	floor := rootEnd(aw.FilterInput.Value())
	switch key {
	case keyBackspace, keyCtrlH:
		if pos > floor {
			aw = aw.deletePathRange(pos-1, pos)
		}
	case keyDelete:
		if pos >= floor {
			aw = aw.deletePathRange(pos, pos+1)
		}
	default:
		return aw, false
	}
	return aw.updateFiltered(), true
}

func (aw AttachmentOverlay) View() View {
	if aw.State == FilteredListClosed {
		return NewView("")
	}
	return NewView(aw.render())
}

func (aw AttachmentOverlay) render() string {
	var sb strings.Builder

	searchBox := aw.Styles.RenderOpenBox(aw.FilterInput.View(), aw.Width, aw.FilterBorderColor())
	sb.WriteString(searchBox)
	sb.WriteString("\n")

	boxWidth := Width(searchBox)

	if aw.mode == modeURL {
		aw.renderURLBody(&sb, boxWidth)
	} else {
		aw.renderLocalBody(&sb, boxWidth)
	}

	var hints []helpHint
	// Each state lists only what that state can do — which is also why the two
	// paths through local mode differ — and they are ordered by how often a reader
	// wants them, since the bar drops from the tail what does not fit.
	// TestOverlayHelpBarsFit pins what each state renders.
	switch {
	case aw.mode == modeURL:
		hints = []helpHint{{"enter", "add URL"}, {"ctrl+a", "switch to local"}, {"esc", "close"}}
	case aw.FilterInputFocused:
		if aw.SelectionActive() {
			hints = append(hints, helpHint{"enter", "pick"})
		}
		hints = append(hints, helpHint{"tab", "list"}, helpHint{"ctrl+w", "up a level"}, helpHint{"ctrl+a", "url"})
	default:
		hints = []helpHint{{"j/k", "navigate"}, {"enter", "pick"}, {"tab", "search"}, {"esc", "close"}}
	}
	sb.WriteString("\n")
	sb.WriteString(renderHelpBar(hints, boxWidth, aw.Styles))

	return sb.String()
}

func (aw AttachmentOverlay) renderURLBody(sb *strings.Builder, _ int) {
	sb.WriteString(aw.Styles.System.Render("Enter a URL to attach (e.g. https://example.com/image.jpg)"))
	// Pad to the local list's height (SelectorListRows rows), so switching
	// modes with Ctrl+A does not resize the overlay and shift it vertically.
	sb.WriteString(strings.Repeat("\n", SelectorListRows-1))
}

func (aw AttachmentOverlay) renderLocalBody(sb *strings.Builder, boxWidth int) {
	listHeight := SelectorListRows
	innerWidth := max(0, boxWidth)

	var content strings.Builder
	for i := aw.ScrollIdx; i < min(aw.ScrollIdx+listHeight, len(aw.filtered)); i++ {
		e := aw.filtered[i]
		isSelected := aw.SelectionActive() && i == aw.SelectedIdx

		name := e.name
		if e.isDir && !hasTrailingSep(name) {
			name += "/"
		}

		name, cut := truncateWithSuffix(name, max(1, innerWidth))
		// Rows are flush left like every other overlay list — no "> "
		// marker, no indent. Selected row is bold; a cut's marker stays dim
		// either way (renderCut).
		rowStyle := aw.Styles.Body
		if isSelected {
			rowStyle = aw.Styles.Body.Bold(true).Underline(true)
		}
		content.WriteString(renderCut(name, cut, rowStyle, aw.Styles))
		if i < min(aw.ScrollIdx+listHeight, len(aw.filtered))-1 {
			content.WriteString("\n")
		}
	}

	fileBody := aw.Styles.RenderListBody(content.String(), listHeight)
	sb.WriteString(fileBody)
}

func (aw AttachmentOverlay) RenderOverlay(baseContent string, screenWidth, screenHeight int) string {
	if aw.State == FilteredListClosed {
		return baseContent
	}
	return renderOverlay(baseContent, aw.View().Content, screenWidth, screenHeight, 0)
}

// CaretPosition returns the screen position of the filter input's real
// screen cursor when the overlay is open and the filter has focus.
func (aw AttachmentOverlay) CaretPosition(screenWidth, screenHeight int) (x, y int, ok bool) {
	return aw.FilteredListCore.CaretPosition(aw.View().Content, screenWidth, screenHeight)
}
