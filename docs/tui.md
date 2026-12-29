# Terminal UI

AlayaCore's terminal UI is built on a self-hosted minimal TUI stack (own
event loop, key parser, terminal management, and style layer) and uses
vi-like keybindings throughout. See `docs/tui-architecture.md` for the
architecture.

## Navigation

| Key | Action |
|-----|--------|
| `N` | Count prefix: the next motion repeats N times (see below) |
| `Tab` | Switch focus between display and input window |
| `j` | Move window cursor down |
| `k` | Move window cursor up |
| `↓` / `Ctrl+E` | Scroll down one line |
| `↑` / `Ctrl+Y` | Scroll up one line |
| `Ctrl+D` / `PgDn` | Scroll down half screen |
| `Ctrl+U` / `PgUp` | Scroll up half screen |
| `Home` / `<` | Scroll to the top of the transcript |
| `End` / `>` | Scroll to the bottom (and re-attach auto-follow) |
| `G` | Go to the last window |
| `1G` … `NG` | Go to the N-th visible window, in document order |
| `H` | Move cursor to top window in visible area |
| `M` | Move cursor to middle window in visible area |
| `L` | Move cursor to bottom window in visible area |
| `f` | Jump to next user prompt and put it at the top; leaves the view alone when there is none |
| `b` | Jump to previous user prompt and put it at the top; leaves the view alone when there is none |

Two families, and they do not overlap: **the keys that move the pointer**
(`j`/`k`, the vi names `H`/`M`/`L`, `f`/`b` for prompts, and `G` with its count),
**the arrows and the coarse keys move the viewport** (`↑`/`↓` one line;
`Ctrl+U`/`Ctrl+D` and `PgUp`/`PgDn` half a screen — all four share one handler,
so a Page key moves by half a screen here, which is what its table row says —
and `Home`/`<` and `End`/`>` to the transcript's two ends, which name no window
either).
`Ctrl+E`/`Ctrl+Y` are the line motion in vi's own spelling: the arrows are also
what a mouse wheel writes into the input stream, so they are the one spelling of
that motion that a wheel notch cannot produce.

The split is not the one vi draws, because vi has **one** object and this display
has two. In vi every key here acts on the cursor: `j`/`k` move it a line,
`<C-e>`/`<C-y>` scroll the window under it, and `<C-d>`/`<C-u>` scroll the window
*and take the cursor with them* — the cursor ends half a screen further into the
file. Here `<C-e>`/`<C-y>` and `<C-d>`/`<C-u>` move the **scroll** and leave the
pointer where it is: that is vi's `<C-e>`/`<C-y>` motion in both cases, half a
screen at a time for the coarse pair. The pointer has its own motions, and they
are the ones that answer "which window am I on" (`j`/`k`, `H`/`M`/`L`, `f`/`b`,
`G`). So a vi hand gets vi's *count* on `<C-d>` and vi's *key*, but not vi's
cursor; the two things it would reach for instead are `j`/`k` and `M`.

One consequence, stated rather than papered over: **moving the viewport can leave
the pointer off screen**, which vi never does. It stays where it was put, so `Space`,
`r` and `Ctrl+O` act on a window the reader cannot see. `Space` and `r` reveal it
when the viewport is the reader's: `DisplayModel.anchorWindowCursor` pulls the
offset back to the window's own line, the same rule a fold uses. Under
[auto-follow](#auto-follow) that reveal does not happen — the live edge wins and
the viewport re-seats to the bottom, so the fold or the re-render lands on a
window still off screen ([Fold Mode](#fold-mode) states the same rule from the
fold's side). `Ctrl+O` shows the window's content in the editor either way, so
that target is evident in every case. What is not offered is a
scrolling pointer: a view motion that retargeted the pointer would be a second
`H`/`M`/`L` with a different step, and the selection would move without being
asked. `Tab` is the one motion that places a pointer without naming a window: a
pane with no pointer has nothing for those keys to act on, so it gets the
bottom-most window the viewport shows — where the reader is looking — and
neither the viewport nor the follow state moves. A pointer that is already set is
left alone, out of sight or not: the follow gestures move the view and say nothing
about the pointer ([Auto-Follow](#auto-follow)), so a stale one is the reader's to
use — and using it is what reveals it, as above.

Uppercase keys are bound only where vi spells the same gesture with the same
letter: `H`/`M`/`L` are vi's own top/middle/bottom of the screen, and `G` is its
address. `J`/`K` were the exception — the viewport motion spelled on the home row
— and they are gone because neither is a scroll in the editors this one sits
beside: `J` joins lines in vi, and `K` is vim's keyword lookup — traditional vi
has no such command.

Every motion in the table takes a **count**: `12j` moves twelve windows, `3<C-e>`
scrolls three lines, `2f` jumps to the second prompt below. `N<key>` means
N presses of that key, and that definition is what decides the edge cases — a
count past the last window stops on it, and `9b` with three prompts above stops on
the first of them, exactly as pressing `b` nine times would. The digits are shown
in the status bar (`12x`, right after the indicator) until the key they belong to
spends them — drawn even on a bar busy enough to truncate its segments, because
the count is the one thing on that row that is live input rather than telemetry,
and its cells come off the telemetry's tail; `Esc` cancels, and so does any key
that is not a motion. Three things are not counted: `M` (the middle of the screen
has no ordinal), the absolute viewport ends `Home`/`<` and `End`/`>` (pressing one
N times is still the same row, so the count is spent and dropped), and the keys
that do not move.

One family counts something other than presses, because vi counts **lines** on
these keys: `<C-d>`/`<C-u>` take vi's `[count]` as a line count, with the
un-counted default coming from the `scroll` setting — half a screen here. So
`3<C-d>` moves three lines and can move *less* than a bare `<C-d>`; that asymmetry
is vi's, kept rather than smoothed over. The **count** is what these two borrow
from vi; the object they move is the scroll, as the paragraph above says.
`↑`/`↓` and `<C-e>`/`<C-y>` are line motions whose count is lines too, which is
what vi's `[count]` on `<C-e>`/`<C-y>` already means.

`H`/`L` are the mirror case, and the count unit is where it shows: theirs is a
**window**. vi's `[count]H` puts the cursor `count` lines below the screen's top
line, which this display cannot do — the pointer selects a window and has no line
position inside one (the same two objects). So `3H` is the third window down from
the viewport's top edge and `3L` the third up from its bottom, each clamping to
the window the other key starts at (`999H` lands where `L` does). Counting lines
instead would put `1H` through `10H` on the same window whenever that window is
taller than the screen: a count that visibly does nothing, which is the one
failure mode a count must not have.

`G` is the one absolute pointer motion: bare it is the last window, counted it is
window N of the visible ones, resolved from the top of the transcript rather than
from the cursor (`1G` the first). Neither turns following on — a jump that names a
window is not a request to watch ([Auto-Follow](#auto-follow)). It also completes
the pointer's two ends: `G` and `1G` are the same two places in vi's spelling, one
key family instead of two, and `0G` is `G` because a leading zero is not a count.
(`<`/`>` sat beside them once as the pointer's other spelling; they are the
viewport's ends now — with `Home`/`End` — because the pointer's ends are `G`'s
alone and a viewport needs ends that name no window.) That pair is the
viewport's absolute motion: `Home`/`<` lands on the document's first row even
when the first message is taller than the screen (the case where `1G` shows its
tail, by the pointer placement rule below), and `End`/`>` lands on the last row
and re-attaches following — it arrives at the live edge, the same position rule
that makes a downward scroll attach.

A counted `G` reads the same way: it counts messages down from the first one and
stops where the count runs out — `10G` is the tenth, and `999G` in a
hundred-window session is the hundredth. Clamping is the rule for every motion in
this table, and it is the rule that needs no error channel: "there is no window
999" would have to be said out loud to be useful, vi says it with a bell, and this
UI has neither a bell nor any display of the transcript's length. Landing at the
end is an answer; a silent refusal is indistinguishable from a broken key.

Where a counted `G` leaves the viewport is the rule the other pointer motions
use, not a rule of its own: `1G` shows the document's first row whenever the
first message fits the screen, and a first message taller than the viewport lands
with its tail on screen and its [pinned line](#sticky-window-line) counting the
rows that are hidden.

The arrows are bound to the viewport rather than copied onto `j`/`k` because of
the mouse wheel. While this program owns the alternate screen it asks for no
mouse reports (`screen/screen.go` → `MouseReportingOff`), which is also what leaves
click-and-drag text selection with the terminal — the trade this UI refuses to
make. A host that lets the wheel reach the application at all in that state does
it by writing the arrow keys' own bytes, `ESC [ A` and `ESC [ B`, into the input
stream: gesture and keystroke are then literally the same message, there is no
second thing to bind, and whatever the arrows do *is* the wheel's behavior — one
line per arrow a host produces for a notch, releasing auto-follow on the way up
and re-attaching it on the notch that arrives back at the bottom (see
[Auto-Follow](#auto-follow)). Bound to the cursor instead,
that same stream steps whole windows at a time (rolling up jumps) and does
nothing at all at the live edge, where there is no window below the last one: the
feel this replaced.

Where a host synthesizes nothing for the wheel, nothing here changed for it: it
still sends no wheel input, and `Ctrl+U`/`Ctrl+D` and `PgUp`/`PgDn` remain the
coarse (half-screen) motions. Taking the wheel as a report instead (`key_parser.go` decodes
`CSI < Cb;Cx;Cy M` today in order to drop it) would reach more hosts and would
cost the terminal's own selection, so it is not on the table.

One consequence for the table above: `shift+up`/`shift+down` are now decoded and
bound nowhere, so no binding in this UI asks a terminal to report a *modified*
arrow — which is not what a wheel synthesizes anyway.

A list overlay takes no arrows at all, and that is the same rule, not an
exception: a picker's only degree of freedom is its selection — `ScrollIdx` is
derived from it (`filtered_list.go` → `EnsureVisible`), so there is no viewport
an arrow could move, and binding the arrows there would bind one state twice.
`j`/`k` navigate, `Enter` selects, `Esc` closes, `Tab` swaps between the filter
input and the list. A freshly opened list has no selection: `Enter` does nothing
until the filter has been edited (typing or a paste) or `Tab` has moved the
keyboard to the list. That is the same disposition the empty prompt's `Enter`
already has — a key pressed before there is anything to act on is a slip, and
silence is the answer. Two consequences are wanted rather than tolerated: the wheel
is inert while an overlay is open (it arrives as the arrows, and the arrows
answer to nothing here), and `q` no longer closes a picker — it was a convention
stacked on top of `Esc`, and one key per job is why `Esc` is the only way out.

### Keys borrowed from other programs

Most keys above are this program's own. The ones that are not were borrowed, and
the habit a borrowed key breaks is not always vi's: the display pane is a pager,
the prompt is a line editor, and the session keys answer to nothing outside.
Recording which habit each one displaces is what keeps a collision from being
re-litigated by the next reader who notices it.

- **`f` / `b` — next / previous user prompt.** vi finds a character on the line,
  which needs a cursor sitting in the text; this display has a pointer over
  windows instead. `less` pages forward and back one screen, and that is the
  motion this UI declined on purpose: the coarse keys here are `Ctrl+D`/`PgDn` at
  half a screen, and a transcript is navigated by message. The collision left
  standing is a `less` hand meaning to page forward and landing on the next
  prompt.
- **`r` — toggle markdown rendering.** vi replaces one character, which needs the
  same cursor; `less` repaints, which is `Ctrl+L` here, as it is in every lineage
  involved. Nothing is displaced.
- **`Space` — fold or unfold the cursor window.** vi moves right one column, and
  that needs the cursor again. `less` pages forward — the one real cost in this
  list: a reader pressing `Space` to keep going folds a message instead. It stays
  because folding is the pane's most frequent single-window action and has no
  other home, while the coarse motion already has three spellings (`Ctrl+D`,
  `PgDn`, and the arrows a wheel writes).
- **`Ctrl+A` — attachment picker, prompt only.** Not a traditional vi command:
  vim's `Ctrl+A` increments the number under the cursor and its word search is
  `*`/`#`. The habit it breaks is readline's beginning-of-line, which fires with
  the caret mid-line — `Home` is that motion here.
- **`Ctrl+P` — model selector.** vi spells one line up `Ctrl+P`, which is the
  motion `k` already owns; readline recalls the previous history entry, and this
  prompt keeps no history to recall.
- **`Ctrl+G` — cancel the running task.** vi shows file information; readline and
  emacs abort whatever is running. This is the one entry that is a match rather
  than a displacement — abort and cancel are the same word.
- **`Ctrl+T` — theme selector.** readline transposes two characters and vi's
  insert mode shifts the line; neither is a motion this prompt has.
- **`Ctrl+X` — fork the session from the cursor window.** An ex-mode prefix in vi
  and a number decrement in vim; both need a number under the cursor, which this
  display does not have, and X reads as a fork.

Two blanks are deliberate rather than forgotten. `q` is unbound in the pane as
it is in a picker: it is the pager's quit key, and a stray keystroke must not end
a session — `:q` is the spelling that cannot be typed by accident. `g` is unbound
because the pointer's two ends are `G` and `1G`: one action, one spelling. (The
viewport's ends are `Home`/`End` and `<`/`>`; they name no window.)

The prompt keeps readline's keys where the two already agree — `Ctrl+H`,
`Ctrl+W`, `Ctrl+U` for the three kills, `Ctrl+L` to redraw, `Ctrl+C` to clear —
so the borrowings above are the exceptions, not the rule.

## Input & Actions

| Key | Action |
|-----|--------|
| `Enter` | Submit prompt (returns the view to the live edge) |
| `Ctrl+J` | Insert a line break in the prompt |
| `Ctrl+S` | Save session |
| `Ctrl+O` | Open in `$EDITOR`: the draft when the prompt has focus, the window under the pointer in the display. What the file holds on save becomes the prompt, and saving it empty clears the prompt |
| `Ctrl+P` | Open model selector (P for provider) |
| `Ctrl+T` | Open theme selector |
| `Ctrl+L` | Force redraw screen (vi's refresh key) |
| `F1` / `:help` | Open help overlay |
| `Ctrl+G` | Cancel current task (with confirmation; when steering is queued, a second dialog asks whether those words go too) |
| `Ctrl+Z` | Suspend process |
| `Ctrl+H` | Delete the character before the cursor (what a terminal's Delete-backwards sends; vi's insert-mode `^H`) |
| `Ctrl+W` | Delete the word before the cursor, back to the start of its line |
| `Ctrl+U` | Delete back to the start of the line |
| `Ctrl+C` | Clear text |
| `Ctrl+X` | Fork session from cursor position (pre-fills `:fork` with the window's history ID) |
| `Ctrl+A` | Open attachment picker for multi-modal input |
| `:` | Switch to input with `:` prefix (command mode) |
| `Space` | Toggle window fold (fold/unfold) |
| `r` | Toggle markdown rendering (unfolded assistant text/reasoning) |

`Ctrl+J`, `Ctrl+A` and `Ctrl+X` act only while the **prompt** has focus: they
need a draft to break, a picker to open, a history position to fork from. The
three kills — `Ctrl+H`, `Ctrl+W`, `Ctrl+U` — belong to the text field every box is
built from (`InputField`), so they edit whichever box has focus: the draft at the
prompt box, the filter at a selector's. `Ctrl+U` is therefore two keys in one —
the line kill in a box, the viewport's half-screen scroll in the display — the
same split `Ctrl+O` makes between the draft and the window under the pointer.
`Ctrl+C` clears that box too: the draft and its attachments at the prompt box, the
filter at a selector's. The attachment picker's path box is the exception — it holds
a path, so every delete stops at the root and `Ctrl+W` takes a segment rather than a
word, and `Ctrl+C` there is inert; [its keys](#attachment-picker) have the rest.

`$EDITOR` (`Ctrl+O`) is a command line, not only a program name. A value in one
pair of quotes is what the quotes hold; a value that names a program as it
stands — a path with spaces (`C:\Program Files\Vim\vim91\vim.exe`), quoted or
not — is that program; anything else splits at whitespace outside quotes, the
program first and its arguments after (`open -a "Visual Studio Code"`), a
quoted run staying one argument. With `$EDITOR` unset, the first editor it finds
from `vim`, `notepad` (Windows) or `editor`, `vi`, `nvi`, `vim` (elsewhere) is
run. On Windows a value that resolves to a `.cmd`/`.bat` shim — VS Code's `code`
is one — is refused with an error naming the shim: the OS cannot start a batch
file directly, so point `$EDITOR` at the executable it runs instead.

Indentation in a draft is **spaces** when it is typed, and no key inserts a tab:
`Tab` is the focus toggle, and there is no second byte to bind to inserting one —
`Ctrl+I` *is* 0x09, and the parser reads it as the same key (`key_parser.go` →
`KeyTab`). A tab reaches a draft the two ways text does, a pasted block and
`$EDITOR` (`Ctrl+O`), and both keep it
([Paste and terminal capability](#paste-and-terminal-capability)): `Ctrl+O` is
the door for a draft that wants real indentation, since a paste is bounded by
what the clipboard holds. A draft keeps its own leading whitespace either way:
`parseSubmission` strips the trailing line endings and spaces a draft collects at
its end and nothing else, so an indented first line survives the submit — the
rule `plainio` and `terseio` follow too, and the window that echoes the prompt
then draws it as it was sent (`user_renderer.go`: its body trims nothing and skips
nothing, so what a reader sees is what the model was given). A folded window is the
one case that is not the body — its one-line summary is cut to fit
([Folded Summary Truncation](#folded-summary-truncation)) and is otherwise the content
as it arrived, indentation included.

Two nothings, told apart at `Enter`. An empty box is a no-op: the key was pressed
by accident and nothing is what was meant. A draft that holds only whitespace —
spaces, tabs, a blank line — is not that, and it is not content either
(`parseSubmission` empties it): it is refused with an error row saying so, and the
box is cleared, because silence there reads as a key that did not work. A draft
carrying an attachment sends with no text and is neither of these.

### Why `Shift+Enter` is not the line break

`Enter` is CR. On most terminals `Shift+Enter` is *also* CR: the modifier never
reaches the program, so there is no second thing to bind — binding it would name a
key that never arrives.

A terminal can report the difference, but only in an encoding the program has to
understand and, usually, ask for:

| Where the state exists | What it looks like |
|---|---|
| xterm with `modifyOtherKeys` | `ESC [ 27 ; 2 ; 13 ~` |
| kitty / WezTerm / Ghostty (kitty keyboard protocol) | `ESC [ 13 ; 2 u` |
| A Windows console read as *events* (`console_events.go`) | `VK_RETURN` with `SHIFT_PRESSED` — the legacy host reports it; the pseudo console hands over bytes, so under Windows Terminal the state arrives only if that host's richer input mode is on |

`key_parser.go` discards both wire forms today — the `27` parameter is explicitly
`not supported`, and `u` is not a final byte it knows — so a `shift+enter` binding
added on top of the current parser would do nothing even on a terminal that reports
the key. Supporting it means parsing those two forms and (for the protocol ones)
requesting the capability in `Screen.Start` with the matching reset, the way
bracketed paste is handled: a capability that degrades silently where the host
lacks it.

`Ctrl+J` asks for nothing of the kind. LF is a byte, the Enter key never produces
it, and it is already what a pasted line break is — which is why it is the line
break, and `Ctrl+O` (a real editor) the answer for anything long enough to want
one.

### Input Cursor & IME

The prompt box (and overlay filter boxes) render the **real terminal cursor** (the emulator's default steady block — themes do not configure cursor color, since the `cursor` field was dropped from `Theme` when body content rendering stopped carrying an explicit foreground color). This keeps input behavior identical to a shell prompt: Chinese/Japanese IME composition draws its inline preedit directly in the input field and the candidate window anchors to the input line.

The caret is a cell of its own on that row. When the caret is at the end of a line that exactly fills the field, the field does not show the line from its first cell: the caret would fall at cell width, one past the box's last cell, and the terminal would clamp the screen cursor onto the last character. What the field shows scrolls far enough to give the caret a cell of its own, so the caret always sits right of the last visible character.

The preedit is drawn at wherever that cursor is **when the host paints**, and a frame has to move the cursor through the rows it writes. A host that implements DECSET 2026 paints the frame in one pass, so the preedit never sees it move ([Line Wrapping](#line-wrapping)); a host that drops the mode may paint mid-frame, and the composing text is then drawn for that paint at the row the frame had reached, before the frame's closing cursor position brings it back — the preedit flicker reported while output streams. No arrangement of the frame prevents it: writing a row requires the cursor on that row. The program's part is the single write and the mode; a host that drops the mode owns the rest.

### Paste and terminal capability

Bracketed paste (DEC private mode 2004) is a **terminal capability**, not a
program feature: the app opts in when it starts the screen
(`screen/screen.go` → `SetModeBracketedPaste`), and a terminal that implements it
wraps clipboard content in `ESC [ 200~` … `ESC [ 201~`. The parser reads
whatever sits between those markers as data instead of as keystrokes
(`key_parser.go` → `PasteMsg`), and the input field normalizes `\r\n`/`\r`/`\n`
to `\n`, drops control characters other than the newlines and the tab, and
trims trailing newlines (`input_field.go` → `blockText`). Windows Terminal, and
xterm / VTE / alacritty / kitty and friends on Unix, all take this path.

The tab is the control character a block keeps, because a block is usually code
and indentation is content: a draft is the text the user pasted, and what leaves
the prompt for the session is that text, tabs and all. Drawing is where the tab
is spent. The width table bills it as zero cells (a tab draws to the next stop,
which is a question about the column it starts in, not about the character), so
`walkLineClusters` reports one at its distance to the next `TabWidth` stop
([8 cells](#glyphs-and-terminal-width)) and the field paints that many spaces —
one place, so the caret, the horizontal scroll and the painted row agree instead
of each unfolding a tab for itself. Dropping the character at the boundary
instead is what flattened every pasted tab-indented block against the left
margin, which reads as a paste that lost its tabs *and* its spaces.

`blockText` is the rule for any text that arrives as a *block* rather than as
keystrokes, so the finished buffer of an external editor goes through it too
(`input_field.go` → `WithBlockValue`, reached from `tui.go` →
`handleEditorFinished`). That matters most on Windows, where both
sources use CRLF: notepad always, and any editor configured for DOS line endings.
Before the rule was shared, a prompt composed in `notepad` came back carrying
CRs, which the terminal reads as "column 0" — the frame painted over itself.

A field is one line or many, and the rule in `blockText` is only half of it: a
field that cannot hold a line break strips the ones a block carries
(`input_field.go` → `stripLineBreaks`), so a multi-line paste into an overlay
filter cannot leave a newline in a value that matches no item, and the
attachment box — which uses its value as a path — cannot store one either. The
prompt is the one multi-line field (`NewMultilineInputField`); every other text
box is single line by construction, which is why the prompt is the only box whose
border turns to the warning color when a draft spans more than one line.

A paste is bounded by its markers and by nothing else, so those two sequences have
to survive the shape the bytes arrive in. A read stops where the platform stops it
(`inputReadSize` bytes on Unix, `consoleEventsPerRead` events on Windows), so a
block longer than that is cut at an offset nobody chose, and the cut can land
inside the closing marker. Paste content is read without looking for structure in
it, so the head of a split marker is indistinguishable from the text in front of
it — and text is where it used to go, which is a paste that never closes: the
parser stays in paste mode and takes every keystroke that follows as pasted text.
The head is now held for the next read (`key_parser.go` → `takePaste`) and
completed by it, exactly as any other sequence a boundary splits, and the input
loop's silence timeout resolves the marker that never does arrive — the paste
delivered, the head dropped as the unknown sequence it is, paste mode left. That
timeout arms on *any* unfinished input (`KeyParser.MidSequence`), not only on a
held marker head: a paste whose body never resembles the closing marker is
unfinished just the same, and only the state test covers it. The sweep over every
cut offset and every read size is `key_parser_paste_cut_test.go`; the loop's half
is a row in `program_keys_cut_test.go`.

The same boundary falls inside a *character*. A bracketed paste accumulates bytes
and decodes once at the end, so no cut inside one can split a character; typed text
has no such buffer, and a burst longer than `inputReadSize` puts a boundary inside a
multi-byte encoding as a matter of course — an IME committing a sentence, or a host
with no bracketed paste that sends one as keystrokes. `utf8.DecodeRune` reports an
incomplete encoding and an invalid byte the same way, `(RuneError, 1)`, and the
printable fast path read that as "invalid byte" and emitted a keypress for it, so
each byte of one character became its own U+FFFD in the field: three for a CJK
character, four for an emoji. `utf8.FullRune` is what tells them apart, and it
counts an invalid encoding as full because one converts as a width-1 error rune —
so what it reports incomplete is genuinely still arriving. The fast path holds it in
the same `pending` an incomplete escape sequence is held in, and the same silence
timeout resolves it: completed by the next read, or dropped rather than drawn as a
replacement character for text that was merely on its way.
`key_parser_read_invariance_test.go` states this as the property it is, and its
streams now include text with no paste around it, so every read size from one byte
up has to deliver what the same bytes deliver read at once. Case 5 of
`tty_e2e_test.go` is that claim against the built binary over a real pty, sent one
byte at a time so that no read size the program chooses can dodge the split.

Where a paste lands is decided by the pane the user focused, not by the terminal
window's OS-level focus. That focus is reported too (DEC mode 1004, enabled by
`Screen.Start`, arriving as `FocusMsg`/`BlurMsg`), and it is a fact about drawing:
the real caret goes away (IME anchors on it) and the box takes its blurred colors.
It is not a fact about who arriving text is for, and the program cannot tell the
two apart. Where they disagree is the terminal's own **context menu**: a host that
reports that menu as a focus change has already said "unfocused" by the time the
menu hands the clipboard back, and the paste lands inside the blur. Which hosts
report it is a property of the terminal, not of this program, and is recorded as
unverified in [windows-console.md](internal/windows-console.md) rather than
asserted here — the gate below is removed on the general rule that input arriving
on this program's own pty is input addressed to it, whatever the window's
painting state says. Gating the input path on the blur made "Paste" from that menu
delete the block silently, while a middle-click paste — no menu, no blur — worked,
and the same menu paste worked in the attachment overlay's URL box, whose filter
gated on the pane only.

So the routing answer lives in exactly one place, derived from state the user
changed and nothing else: `Terminal.keyboardTarget` (`tui_focus.go`) resolves
prompt / display / overlay filter / overlay list / modal / loading, and every text
message is dispatched once against it. No box carries a flag that both routes its
input and paints its frame — that pair of jobs on one bool is what let a
cosmetic event (the commit that added focus handling said "to dim UI") delete a
paste for two years. The window's focus is now worth painting only: the blurred
register — a dim rule with dim text and placeholder — and the real caret
(`View` derives `PromptInput.WithActive` from target and focus each frame, and a
selector's filter box derives its active state the same way from its filter/list
focus and the window's, so painting and focus can never drift). Which means
`input_routing_test.go` can hold the whole model as a table:
ten states × paste and typed text × window focused and unfocused, and the states
that take nothing are discarded because that is a decision the table records, not
because a box happened to be looking inactive.

A terminal that does not implement mode 2004 gives the program no markers, and
there is no way to ask for them: `GetConsoleMode` succeeds on every Windows
console host whether or not it implements paste, and the standard query
(DECRQM mode reporting) is unanswered by the ones that do not — inferring the
answer from a missing reply means guessing on a timer. So pasted bytes arrive
as ordinary keystrokes, and what happens depends on which byte that terminal
uses for line endings:

- **LF line endings** (every non-Windows host): LF *is* Ctrl+J, which the
  prompt binds to "insert a line break". A pasted block therefore lands in the
  input with its line structure intact and **nothing submits** — press `Enter`
  to send the whole block as one prompt.
- **CRLF line endings** (legacy Windows console host — `cmd.exe`, Windows
  PowerShell, and `pwsh` in a plain console window): Windows clipboard text
  ends its lines with `\r\n`, and CR *is* the Enter key. Each line in a pasted
  block submits in turn: the first line starts the task, and the rest are
  spliced into it as **steering** at the next step boundary
  (`session/session_steering.go`). So the model receives the block's lines as one
  or two user tasks rather than as the single message that was pasted — and no
  line is left in the prompt box to be sent a second time. Past the steering
  queue's bound (`maxSteeringParts`) the extra lines are refused (a `steering`
  message with phase `refused`) and are lost with that message; the three options
  below are what to use instead.

That last case is not fixable from inside the program without inferring intent
from the timing of incoming bytes — there, the same CR is genuinely both
content and command, and the app does not guess which one the user meant. Three
options that work regardless of host, in order of preference:

| Option | Why it is terminal-independent |
|---|---|
| Run in **Windows Terminal** | implements bracketed paste, truecolor, and the rest of the VT set; it is the default host on Windows 11 |
| `Ctrl+O` — compose in `$EDITOR` | the editor owns the text; only the finished buffer is read back |
| `Ctrl+A` — attach as a file | the content travels as an attachment frame, never as keystrokes |

On a host without the markers, pasted text is processed one keystroke at a
time, so a large block arrives as many key messages: correct, but slower than
the bracketed path.

## Windows Consoles

The TUI writes ANSI escape sequences, and on Windows that is a negotiated
capability, not a given: a console screen buffer ignores them until the
application asks, so AlayaCore asks on entry
(`console_windows.go` → `enterVT`, from `TTY.MakeRaw`):

| What it does | Why |
|---|---|
| Sets `ENABLE_VIRTUAL_TERMINAL_PROCESSING` on the output handle | without it the alternate-screen, cursor-positioning, and color sequences are written to the screen as visible text |
| Sets `DISABLE_NEWLINE_AUTO_RETURN` | the renderer emits `\r\n` and expects a bare LF to move down without returning to column 0, as on every other terminal |
| Clears `ENABLE_QUICK_EDIT_MODE` (with `ENABLE_EXTENDED_FLAGS`) | QuickEdit is on by default in `cmd` and PowerShell, and a single click inside the window enters select mode, which suspends the program's writes: the UI freezes mid-frame |
| Turns every mouse-tracking mode off (`screen/screen.go` → `Start`/`Stop`) | the UI has no mouse handling, so the terminal must not *report* the mouse. The mode belongs to the session rather than to this process: any program that ran earlier in the same terminal can leave one set, so the reset makes the program independent of what it inherited. It is also the only answer for a report whose introducer is stripped *before* this program sees it — `Cb;Cx;CyM` on its own cannot be told from typing — and it gives the terminal's click-and-drag selection back to the user. The reported symptom's other half was the reader, not the terminal: a read boundary cut the report and the old flush dropped its head, which [the input loop's note](internal/windows-console.md) records; the parser's share (consuming a reassembled report, and the OSC/DCS/SOS/PM/APC string controls, whose introducers are *held* rather than resolved to an Alt chord so that a cut cannot leak a body) is pinned case by case by `key_parser_reports_test.go` and as a property by `key_parser_read_invariance_test.go` — every stream parsed in reads of every length must deliver what the same bytes deliver parsed at once |
| Puts all of it back on exit | the shell keeps using that screen buffer; leaving `DISABLE_NEWLINE_AUTO_RETURN` set would corrupt *its* output afterwards |
| Reads the console as *events* and turns them into the byte sequences a terminal sends (`console_events.go`) | a byte read on a console handle waits for a whole line in cooked mode and cannot reliably be canceled, so it is the one thing that must not be pending while a child owns the keyboard — see [the editor handoff](internal/windows-console.md#what-the-two-reports-were) |
| Saves the cursor before entering the alternate screen, and restores it after leaving (`screen/screen.go` → `Start`/`Stop`) | not Windows-specific, but it is why quitting cannot leave the caret in the middle of the shell's screen. The teardown moves to the last row, erases the screen it is leaving, switches back, then restores — so the shell is never left repainting from "caret mid-screen in an un-erased alternate buffer" |

Because the console reports keys as structured events, the key names this
application binds are produced by a table in `console_events.go` rather than by the
console's own VT translation. That table is xterm's vocabulary — the same one
`key_parser.go` reads from every Unix terminal — so `Ctrl+O`, `shift+up`, `home`,
`backspace`, and a CJK or emoji commit mean the same thing on both platforms, and
the agreement is asserted end to end (encoder → parser → key string) in
`console_events_test.go`, which runs on every platform rather than only on Windows.
Bracketed paste is unaffected by the change: where a terminal frames clipboard
content with the two markers, they reach this program as characters, and the
encoder passes characters through untouched (pinned by the same test file).

Because it is the same `MakeRaw`/`Restore` pair that enters and leaves raw
mode, re-acquisition (returning from `$EDITOR`, `Ctrl+O`) re-negotiates the
mode: a child that owned the console restores it to its own default, which has
no ANSI bit in it.

What that means per host:

| Host | Behavior |
|---|---|
| **Windows Terminal** (`wt`, default on Windows 11) | Nothing to enable — sequences are always processed. Bracketed paste, truecolor, and cursor-shape control all work |
| **Legacy console host** (`cmd.exe`, Windows PowerShell, `pwsh` in a plain console window) | Alternate screen, cursor addressing, erase, colors, and resize work. Two things that host does not implement at all: cursor *shape* control (`DECSCUSR`) is ignored, and pasted multi-line text submits per line — see [Paste and terminal capability](#paste-and-terminal-capability) |
| **No console at all** (service, detached process, redirected output with no `CONOUT$`) | Startup fails with an error naming `--plainio`, rather than painting escape codes onto a stream that will not read them |

On color: the style layer emits 24-bit truecolor (`38;2;r;g;b`), byte-pinned by
`style_test.go`, and there is deliberately no color-profile ladder — no
downgrade to 256 or 16 colors, no terminal-capability negotiation. What a
legacy console host does with a `38;2` sequence it does on its own: rendering
it, or substituting from its own palette. Which of those happens on which
Windows build is on the unverified list in
[windows-console.md](internal/windows-console.md), not a promise this document
makes.

`TERM` is not consulted anywhere: it is absent on Windows and uninformative on
the rest, and the checks above are made against the handle, not the
environment.

## Multi-Modal Attachments

AlayaCore supports multi-modal input — attaching images, audio, video, or documents alongside text. Attaching is not the same as delivering: the picker offers every kind, and a model that declares less in `model.conf`'s `input-modalities` receives a note saying the content was not delivered instead (see [configuration.md](configuration.md#input-modalities-input-modalities)). Attachments are sent as frames **before** the text frame, all within a single `TagUserEnd`-delimited message:

```
[UX frames (image/audio/video/document, then text)] + [UE]
```

A local file is read and embedded as a base64 data URI, so it is bounded by the
media limit (`tools.MaxMediaBytes`, 16MB): the whole file is loaded, base64 costs a
third more again, and the frame it becomes has to fit a frame. The file is opened
once and both questions are asked of that handle — the size the limit is checked
against and the bytes that are read are the same file — and the read is capped at
the limit, so a file whose reported size says nothing (a character device, a pipe)
is bounded too. Media cannot be
truncated, so a file above the limit is refused with a message saying so — and the
route for media that large is the picker's **URL mode** (its own size is then the
provider's to bound, since the provider fetches it), or a tool the model can drive
(`shell`) for a smaller form of the same thing. For images the limit
rarely bites: an image over 4096 pixels on a side is shrunk for the request rather
than refused.

### Attachment Picker

Press `Ctrl+A` to open and toggle the attachment picker overlay. Two modes are available:

**Local Mode** (default):
Browse and select local files via a file browser with fuzzy search.
The input field shows the directory being listed, ending in the separator that
opens the segment being typed — `/` on Unix, `\` on Windows, where either
separator is accepted when read.
Type a path fragment to filter files, or type a new absolute path to navigate.

The picker reopens in the directory it was last in — while that directory still
exists — so attaching a second file from the same place does not mean walking back to
it. The memory lasts for the process, not across runs, and a directory that has been
removed falls back to the working directory the program started in.

The root is not deletable: `Backspace`, `Ctrl+H`, `Delete` and both kills stop at
it, so no delete leaves the box without a directory to list.

On Windows a path's root is a volume, so a box floored at `C:\` could never name
`D:\` by deleting. At a volume root the other volumes are therefore listed above the
directory's own entries (`D:\`, …) and choosing one navigates there; the floor stops
deletes, not the reader.

| Key | Action |
|-----|--------|
| `Tab` | Toggle focus between path input and file list |
| `j` | Move selection down |
| `k` | Move selection up |
| `Backspace` (`Ctrl+H`) | Delete one character |
| `Delete` | Delete one character forward |
| `Ctrl+W` | Delete the last path segment (`/abc/def/` → `/abc/`, `C:\a\b\` → `C:\a\`) |
| `Ctrl+U` | Delete back to the root (`/abc/def/` → `/`, `C:\a\b\` → `C:\`) |
| `Enter` on dir | Append directory name to path input |
| `Enter` on file | Add file as attachment and close |
| `Ctrl+A` | Switch to URL mode |
| `Esc` | Close picker without adding |

`Enter` acts only once the picker has a selection: type or paste a filter
fragment, or `Tab` to the file list. Opening the picker and pressing `Enter`
does nothing — the box already holds the directory path, so "empty box" cannot
be the signal here. Entering a directory starts the new listing with no
selection again, and switching between local and URL mode does the same: the
Enter that navigated or switched does not double as the Enter that picks from
the new state.

**URL Mode**:
Enter a remote URL to attach as an attachment.

| Key | Action |
|-----|--------|
| `Enter` | Add the URL as attachment and close |
| `Ctrl+A` | Switch to local mode |
| `Esc` | Close picker without adding |

`Ctrl+W` — not a modified Backspace — carries the segment delete, because a
control byte is the only kind of chord that reliably reaches a program:
`Shift+Backspace` *is* a plain Backspace on most terminals, `Ctrl+Backspace`
arrives as `Ctrl+H` (which deletes one character here, like Backspace), and the encodings that
could tell them apart — the kitty keyboard protocol's `ESC [ 127 ; 2 u`, xterm's
`modifyOtherKeys` — are the ones [documented
below](#why-shiftenter-is-not-the-line-break) as not read by `key_parser.go`.
An Alt-prefixed key does survive the trip — as `ESC` plus the character — for every character that cannot begin a terminal reply, and for nothing else (`key_parser.go` holds `ESC ]`, `ESC P`, `ESC X`, `ESC ^`, `ESC _` as replies in progress, which is affordable precisely because no Alt chord is bound). `Ctrl+W`
is what readline uses to kill the word before the cursor, and in a path box the
word is the segment. The prompt's `Ctrl+W` is the same key on the same field, so
it deletes the same way; what this picker adds is the path box's *segment* rule —
a URL has no blanks, so there the word is the whole URL.

The path input is a bare input like every other overlay filter — no prompt prefix (the old `F`/`U` markers were removed). The current mode is discoverable from the help bar (`ctrl+a url` / `ctrl+a switch to local`). File list rows render flush left, no `> ` marker. Every row takes the terminal's own foreground — a list is content rather than the chrome around it — and no selection adds a third color to the box. A model row is underlined and bold across every field it shows — index, name, context limit, protocol: the underline is the mark that says which row the keyboard is on (a mark that stopped at the name would leave the context limit and the protocol looking like a second row). The blanks that align the columns are not text and are not marked; a mark over them would be ruling a line under what the row does not say. A help row is marked the same way — key and description underlined and bold — and the blank cells between the two columns are left unmarked. This is the underline rule [Cursor highlight](#cursor-highlight) states.

### Attachment Types

The attachment type is determined by file extension (or URL path extension):

| Type | Icon | Content type | Extensions |
|------|------|--------------|------------|
| Image | 📷 | `image` | `.jpg`, `.jpeg`, `.png`, `.gif`, `.webp`, `.bmp`, `.svg` |
| Video | 🎬 | `video` | `.mp4`, `.mpeg`, `.mpg`, `.avi`, `.mov`, `.webm`, `.mkv` |
| Audio | 🎵 | `audio` | `.mp3`, `.wav`, `.ogg`, `.flac`, `.aac`, `.m4a`, `.wma` |
| Document | 📄 | `document` | `.pdf`, `.txt`, `.md`, others / unknown |

### Display

Attachments render above the text — the media block first, the text directly
under it — beneath the window's own line (marker + label; see
[Window Container](#window-container)):

```
- USER PROMPT                  09/14 16:32:07
📷 Image  🎵 Audio
what are these?
```

Nothing divides those two rows. The media block is header material — the
terminal's default color, bold, a label per kind and, for a video, the settings
that video was read with — and the text under
it is plain body: same color, told apart by weight. So the boundary is already
drawn; the `───` rule is reserved
for the joins that would otherwise read as one continuous run, which is two
text parts of one message and a tool window's arguments versus its result. The
prompt box works the same
way, and grows upward rather than downward: its top rule is anchored from the
bottom of the screen, so attaching a file costs the transcript a row and never
moves the caret.

A video's badge carries its `fps`/`res` in a parenthesis after the label —
`🎬 Video (5 fps, max)`. They are the part's own: the session sets them when the
video enters the record, so two videos in one message can differ, and
`:video-config-set` — a default for videos ingested after it — never changes
what an earlier badge says. A fractional rate prints as written (`0.5 fps`),
never rounded. The resolution is named as the provider's wire
names it (`default`/`max`), not by its number. A video the record holds no
settings for (0/0) draws the bare label: what the provider falls back to then
is the provider's, not the video's. The prompt box's pending attachments stay
bare for the same reason — the settings are decided when the message is
ingested, not when the file is picked.

Folded (`Space`), the same window keeps the attachments as a compact badge
summary and shows the text tail after it — two images and one audio here. The
badges keep the register they hold unfolded (bold, in the terminal's default
color — deliberately not the window line's muted color, which would make them
read as part of the tag): folding a window restyles nothing. The summary counts
kinds, so a video's settings unfold with its badge. When the row is
too narrow and truncation
cuts into the summary itself, the whole thing stays in the plain content color
rather than painting half a bold badge:

```
+ USER PROMPT   📷2 🎵1 analyze this                              09/14 16:32:07
```

The label column is padded to `FoldedLabelWidth` by `padLabel`, the fold
marker is prefixed by the window layer, and the tail is cut by
`cellwidth.Tail`/`tailParts` (see
[Folded Summary Truncation](#folded-summary-truncation)). Unfold the
window (`Space`) to see the full attachment labels and content — the marker
becomes `-`, and the content follows; the timestamp stays at the right edge in
both states.

### Sending

When you press `Enter`:
- Local files are read, base64-encoded into `data:` URIs, and sent as frames
- URLs are sent as-is (no fetching)
- Text is sent as a `UX` frame carrying a text content item
- A `TagUserEnd` frame finalizes the message

Attachments are cleared after sending. Use `Ctrl+C` to discard both text and pending attachments without sending.

## Session Commands

See [commands.md](commands.md) for the full list of session commands (`:save`, `:cancel`, `:fork`, etc.).

Note: `:quit` / `:q`, `:cancel`, `:help`, and `:suspend` are intercepted by each adapter where supported — see [commands.md](commands.md#adapter-specific-commands) for the per-adapter table. In the terminal, `:quit`/`:q` and `:cancel` open a confirmation dialog: confirming quit sends the session's `quit` command, and the terminal exits when the session announces that it is over — a task that is already running is allowed to finish first, and while it does a wait window shows the task's step and `c` cancels it (after that the window reports the task being stopped, and Esc never takes the quit back: it has already been sent); the session owns the exit on every path, so a terminal whose reader has ended is not an exit either — the keystrokes are gone, but a task may be steps into work the user asked for, and with no keyboard there is no `c` to stop it. The terminal cancels that task and releases the input pipe; canceling is what keeps the work, because a task that unwinds hands the steps it already ran back and the save at its end writes them, and it is what ends the process instead of leaving one nobody can reach; confirming cancel forwards `:cancel` to the session; `:help` (opens the help overlay) and `:suspend` (suspends the process) are handled locally and never reach the session. Elsewhere: plainio and terseio send `quit` the same way and then exit with code 0 — `:help` and `:suspend` are not adapter-handled, so `:help` is sent to the session as a regular command; rawio passes all commands through as raw CI frames since it doesn't interpret frame payloads.

## Signals and Exit Code

The terminal runs in raw mode, so Ctrl-C is a byte the key parser sees — it
clears the prompt box, and it is never a SIGINT. Every signal this process
receives therefore came from outside it, and each is answered by canceling the
task in flight and ending the input, so the session winds down and writes itself
rather than being killed mid-step. The status reports what `kill` answers to:
`130` for SIGINT, `143` for SIGTERM, `1` when the reader ended on its own and
nobody asked for the exit, and `0` for `:quit` and for a task that ran to its
end.

Canceling rather than waiting is what a signal asks for: whoever sent it is
usually waiting for the process to be gone, and the wait window `:quit` offers
answers a question nobody asked.

## Window Container

The display area organizes content into separate windows — one per message or tool call. Windows have synchronized widths and can be navigated independently.

Every window spends exactly ONE row of chrome — its own line — and it never draws a border. That line opens with the fold marker (`+` folded, `-` unfolded), then the label in the fixed `FoldedLabelWidth` column, so the label sits at the same cell in both states and folding never moves it. Marker, space and label column come to 16 cells — two tab stops (`TabWidth` × 2) — so the content that follows a tag starts on the terminal's own tab grid, and the cells a short label does not use are gutter. What follows the label is what tells the two states apart: the content summary when folded, the content when unfolded — and both carry the timestamp right-aligned to the window edge whenever the label leaves room for it, with the message's hidden-line count beside it while that row is pinned to the screen top ([Sticky Window Line](#sticky-window-line), [The timestamp](#the-timestamp)). Nothing delimits a window's end: the next window's own line does, and the last one is closed by the live-edge row and the prompt box under it. A *floating* surface instead brackets its content with top and bottom rules — the prompt box around the draft (and, when files are attached, the badge rows above it), a selector overlay around its filter box. In a selector, that box's closing rule is the only divider between the search and the bare list under it, and the help bar closes the overlay below.

That help bar is the overlay's bottom rule with the hints inset at its left: `─ tab list - enter select - esc close ──────`. Two registers — keys in bold, their actions in the same muted color, the rule and the separators dim — because weight is enough to say which half is the key: one flat color for both read as a single gray sentence, and the accent spent on a row of hints made the quietest row of the box the loudest thing on the screen. The separator is an ASCII `-`: a `·` would read better but it is East_Asian_Width=A, so a terminal that draws ambiguous glyphs double-width would charge it two cells and push the row past the box (the [glyph policy](#glyphs-and-terminal-width) explains why the rule itself is the one ambiguous glyph this row cannot avoid). The hints are listed per state (what that state can do) in the order they matter, and a row too narrow to hold them ends in the marker and then rule: a terminal is a resizable window, so the marker is the useful instruction — make it wider — and the row cannot make room for itself. A filter-focused overlay omits `enter select` until the filter has been edited or `Tab` has armed a selection.

### Window Order

A window's position in the list is fixed at creation time: `WindowBuffer` only ever appends, and `HistoryID` is stored for navigation, never used to re-sort. So the display order is the order in which windows were *first created*.

A content window is created by the block's opening `AX` — the empty start frame, which carries the history id, the kind and the block's time (see [message-versions.md](message-versions.md), v26) — so the display order is the order the stream opens its blocks: a reasoning block and the answer that follows it are two start frames, in the order the model streamed them. Streaming text deltas (`Ax`) do not touch the buffer as they arrive — they accumulate in `pendingTextDeltas` and are written in one batch by `flushPendingDeltas`, which runs when an authoritative frame arrives or on a UI tick — and they only append to the window their history id names; a fragment whose window does not exist is dropped, because a fragment never creates one. `flushPendingDeltas` still sorts the pending entries by `historyID` first, tool deltas included, so a flush writes its windows in one deterministic order, though the windows the fragments name already exist by then. `delta_flush_order_test.go` pins both halves: the start frames decide the order, the fragments land in their own windows.

The order is *arrival* order, not a ranking of block kinds: `historyID` is handed out on first touch of a block (the first delta event, when the start frame is written), so a provider that genuinely streams its answer before its reasoning numbers the answer lower and renders it first. It is not "reasoning always above text". Elsewhere in the tree `historyID` is never compared across records — the numeric uses are per-window max-tracking and a `> 0` validity guard, and `handleFork` resolves an ID to an index and slices positionally — so the flush's sort is the only place treating ID magnitude as an ordering signal, and it depends on providers numbering blocks in the order they are persisted. That obligation, and the one arrival-order case no provider-side ordering can satisfy, are in [providers.md](providers.md) → "Complete-event order".

### Tool Status Indicator

Every tool window's line carries a status indicator right after the `TOOL CALL` label (`TOOL CALL ⠋`, `TOOL CALL ✓`, `TOOL CALL ✗`), separated by one space. The folded row then continues with the tool name and its argument summary (`+ TOOL CALL ⠋   shell uname -a`); the unfolded line stops at the label column and the timestamp — the tool name moves into the body's first line, muted, with its single-line parameters (`read /path, start = 1, count = 80`, `edit /path`, `write /path`, `shell workdir = /path`, or plain `shell` when there is no workdir). At rest the folded row's label takes the line's single style, the indicator the chrome register (dim, bold — the register the fold marker takes), the folded name the tool-content color (bold), and the argument block is plain content, with one exception ([Tool Result Separator](#tool-result-separator) below describes it). While arguments are still streaming in and while the tool is executing, the indicator is the same braille dot-segment spinner used by the session-loading screen and drawn by the status bar's indicator column (whose idle cell is the still braille cell `⠿`, the union of those frames — see [Glyphs and Terminal Width](#glyphs-and-terminal-width)). The glyph is a pure wall-clock function (10 frames × 150ms), so it advances with every header re-render; re-renders come from two sources — incoming deltas (`Af` argument chunks, `Uf` execution previews) and, while a tool executes with no output, a tick-driven invalidation that keeps the spinner rotating even during silent commands (see `WindowBuffer.InvalidateRunningToolSpinners` and [tool-spinner-refresh.md](internal/tool-spinner-refresh.md)). There is no dedicated animation timer. When the tool finishes, the spinner is replaced by a check mark (`✓` on success) or cross (`✗` on error). A call that ends with no result is settled too, and the animation stops with it: the step that opened the window answers it before returning, so a call cut off mid-arguments, canceled while awaiting confirmation, or whose tool panicked turns `✗` with a line naming the cause (`chat.settleUnansweredToolCalls`; [tool-execution.md](tool-execution.md#four-results-side-by-side) lists the four results and which layer writes each). The settlement is the step's, not each path's, which is why no failed path can leave a spinner turning. Left over from all of those is a second, coarser net: any tool window still running when the task ends is settled to `✗` as well (`WindowBuffer.SettleUnfinishedTools`), which catches a result frame that was never written at all. It sets the mark and no words — a window there carries no record of what the missing frame would have said ([tool-execution.md](tool-execution.md#four-results-side-by-side) for what each kind of missing result does say, and who is allowed to say it). A tool still running when the step went has already had its call answered by that settlement, so the frame it writes afterwards is dropped rather than shown over it — one frame per call ([tool-execution.md](tool-execution.md#four-results-side-by-side)). The indicator is drawn with `chromeStyle` — the dim, bold register the fold marker and the pinned row's count take — because it is a mark about the row's state rather than text naming the tool: so `TOOL CALL` + indicator + tool name is a name, a mark and a payload, and the glyph carries no semantic color of its own. Under the cursor only the `TOOL CALL` label and timestamp change: the indicator keeps the chrome register and the folded name the content color; the unfolded body (the name line included) is not part of the cursor register ([Fold Mode](#fold-mode)).

### Tool Result Separator

Tool windows separate the tool call's arguments from their result with a muted `───` rule. An unfolded tool window's own line is the shared label column and timestamp (`- TOOL CALL ⠋ … 09/14 16:32:07`); the body opens with a muted line naming the tool and its single-line parameters, then the argument block, `───`, result. A result draws every content item it carries, in the order the tool produced them: a text item gets a line of its own, and a run of media items shares one line the way a user message's attachments do (`📷 Image  🎬 Video (5 fps, max)  🎵 Audio`, wrapping when the window is too narrow for the run) — so order reads down the lines and, inside a run, left to right. The badge is the one a user message's attachment is drawn with: the kind's label plus the settings the item carries of its own (`📷 Image` has no parenthesis because an image carries none), in the attachment register (bold against the plain body, [Attachment Types](#attachment-types)). The two windows build that badge from one place, so an item attached and the same item returned by a tool draw alike. Which items are media comes from the frame's content items, not from a row's text, so a result that prints those words is plain. `read` inlines its path and range (`read /path, start = 1, count = 80`), `edit` and `write` inline their path (`edit /path`, `write /path`), a generic tool inlines the first line of its JSON (`name {"foo":1}`), and `shell` keeps its command in the body — it may span lines — putting its `workdir` annotation beside its name instead (`shell workdir = /home/me/skills/weather`; plain `shell` when there is none). The block is `lscpu | grep …` — the call's own command text, so a command written over several lines is shown over several lines when the window is unfolded — and the workdir annotation is not command text but the parameter the call named — the directory as the model sent it, which may be relative — so it is drawn muted with the name line (the register the `───` rule below it and the `… N lines hidden` rows already take) while the command stays plain, and it dims with the body under an overlay. It is the handler's own field of the display, not a line the renderer has to find in the block: nothing is matched in the text, so a command that merely contains the same `workdir = …` text (an `echo` of those words, say) is never taken for the annotation, and a multi-line command cannot push the annotation off its row. `write` shows the raw file content being written below the name line — plain, never diff-colored (`- `/`+ ` lines there are literal content). Only `edit`'s body is a real diff: below the `edit /path` name line, the removed rows (`- `) render in the theme's removed color and the added rows (`+ `) in the added color (each wrapped continuation row stays self-contained); context rows stay plain; a hunk keeps three rows of context on either side of a change, and every longer stretch of unchanged lines is drawn as one row that counts itself (`… 412 lines hidden`) in the muted color the `───` rule above it uses, because a row that stands in for lines has to say how many. That is also what an argument pair too large to diff gets: one such row saying so (`… 3512 lines hidden, too large to diff`) instead of every line being drawn as removed and added, which would claim a change nobody compared. A blank line is a row like any other, and only its marker can say what happened to it: a removed blank line and an unchanged one are the same text, so the `- ` (or `+ `) with nothing after the marker is the whole evidence that a change happened — which is why the block's own rows are never trimmed away. A folded window summarizes the tool name and argument block without the annotation — for shell, the command flattened to one line with its breaks written `\n` and its tabs `\t` — so the `workdir = …` annotation and `edit`'s diff rows appear when the window is unfolded. While an overlay (model selector, help overlay, confirm dialog, …) is open, all this body text dims to the theme's `dim` color — see [configuration.md](configuration.md).

#### Malformed tool frames

The call/result order is a protocol invariant, not a display convention: the session writes AF before running the tool, and a session file whose result has no earlier call is rejected on load (`invalidToolPair`). If a broken frame stream nevertheless delivers a UF with no AF, the adapter does not invent a tool window whose `✓` would claim a call that never arrived: it appends a `SYS ERROR` row reading `tool result "<call-id>" answers no tool call`, and the orphan result is not shown. `Af` argument deltas and `Uf` previews have no window to attach to in that state and are dropped — the complete AF frame carries the arguments, and the authoritative UF is where the error is reported.

### Auto-Follow

Auto-follow is enabled by default at startup. When enabled, the viewport
automatically scrolls to keep the newest content visible as it arrives.

Auto-follow is disabled by navigation that moves the viewport away from the last
line, and by any pointer motion that moves the pointer: a window the reader
selected is not the live edge, whatever row it lands on. Three things turn it
back on, all meaning "take me to what is happening now":

- **Submitting a prompt.** A send is a request to watch the answer: the prompt the
  session echoes back and everything streamed after it must not land below a
  viewport left parked in the transcript, where a silent `Enter` reads as a
  prompt that never went. Sending while a task runs (steering) counts too — that
  one crosses no task edge, so the send itself is all there is to go on. The view
  only; the pointer does not move.
- **A task starting.** `:continue` and `:summarize` start one without a prompt.
  The view follows the session's own idle → in-progress edge rather than a list
  of command names, so a task-starting command added later is covered without
  teaching the TUI what a command means. Again the view only.
- **Catching up with the bottom by moving down.** The downward scroll keys
  (`↓`/`Ctrl+E` one line, `Ctrl+D`/`PgDn` half a screen — and every mouse wheel
  notch, which arrives as `↓`'s own bytes) re-attach following when their scroll
  arrives on the transcript's last line, and `End`/`>` — the viewport's absolute
  bottom, naming no window — arrives there in one jump: a reader parked at the
  live edge *is* asking to watch what lands there, and nothing has to be pressed
  after the scroll. Leaving the bottom releases following and arriving at it
  restores it — one rule, two edges.

  This is also why no pointer key is on this list: a motion that ends on a
  **window** is not an arrival at the document's edge, and `j` on the last window
  has nowhere left to go.

None of the three moves the window cursor. A submit and a task starting are
requests to **see**, not to **select**: a pointer they moved would be a selection
the reader never made — invisible, too, since the highlight is painted only while
the display owns the keyboard and `Enter` only submits while the prompt does. A
scroll names no window either.

`G` is the other side of that rule: it names a window and never touches
following. Bare, it puts the pointer on the last window there is at that moment
and takes the viewport to the bottom. At the live edge that changes nothing;
from a scrolled-back viewport the reader arrives at the bottom with following
still off, and the next downward notch attaches it. Nothing advances the pointer
afterwards: no frame and no tick moves it, so `G` names the last window as it is
then, not as whatever arrives next.

An empty prompt box, and a command that appends no transcript (`:save`,
`:cancel`, `:tool-confirm`, …), move nothing.

While auto-follow is active:
| Key | Behavior | What it does to following |
|-----|----------|---------------------------|
| `G` | Go to the last window: pointer there, viewport to the bottom | Leaves it alone — a jump is not a request to watch |
| `NG` | Jump to the N-th window (`1G` is the first) | Turns it off — a jump is not a request to watch |
| `Enter` | Submit prompt | Turns it on for the view, leaving the pointer (empty box: nothing) |
| `:continue` / `:summarize` | Start a task | Turns it on for the view, leaving the pointer |
| `j` | Move cursor down | Turns it off if the pointer moves |
| `L` | Move cursor to bottom | Turns it off if the pointer moves |
| `↓` / `Ctrl+E` | Scroll down one line | Nothing at the bottom; the notch that arrives re-attaches it |
| `Ctrl+D` / `PgDn` | Scroll down half screen | Nothing at the bottom; the scroll that arrives re-attaches it |
| `End` / `>` | Scroll to the bottom (viewport only) | Nothing at the bottom; the arrival is the live edge |
| `k` | Move cursor up | Turns it off if the pointer moves |
| `H` | Move to top of visible area | Turns it off if the pointer moves |
| `M` | Move to center of visible area | Turns it off if the pointer moves |
| `f` | Jump to next user prompt | Turns it off if the pointer moves |
| `b` | Jump to previous user prompt | Turns it off if the pointer moves |
| `↑` / `Ctrl+Y` | Scroll up one line | Turns it off |
| `Ctrl+U` / `PgUp` | Scroll up half screen | Turns it off |
| `Home` / `<` | Scroll to the top (viewport only) | Turns it off when it moves |
| `Ctrl+O` | Open in editor | Turns it off when the pointer holds content |
| `Space` | Toggle window fold | Leaves it alone |
| `r` | Toggle markdown rendering | Leaves it alone |
| `Tab` | Toggle focus | Leaves it alone |

### Sticky Window Line

While a window taller than the viewport is scrolled through, its own line —
marker, label, timestamp, and a count of the rows of that message that are not
on screen — stays pinned to the **top row of the screen** for as long as any of
its body is still visible below. Reading the middle of a long answer, you keep
seeing whose answer it is, and how far into it you are:

```
- ASSISTANT                       14 lines hidden | 09/14 16:32:07   ← pinned
…the part of the answer you have scrolled to…
```

The count is the **window's own**, never the session's: it says "there are 14
rows of this message you cannot see", which is the question the pin raises. It
counts exactly the body rows the frame does not draw — those between the
message's own line and the fragment's first row, **including the row the pin
displaced** at the top edge — so it is 1 at the first row that scrolls off and
grows as you descend. Nothing about how much transcript is above the message can
change it.

The word is *hidden* rather than *above* because of that displaced row: it is off
screen, but it is not above the screen — the pin is in its place. The message's
own row is not in the count either: the pin draws it, at screen row 0. So the
number is "rows of this message that are not drawn anywhere", and it is the same
number as the rows to scroll up to see the message from its first row.

`lineCountText` spells it (and the live edge's "N lines hidden") out, so the two
phrasings cannot drift. They count different things — the live edge counts
document lines under the viewport (any window), this counts one window's own rows
that are off screen — but both words are true, and which lines they are is the
row's own context.

Its own field is separated from the timestamp by ` | `, which is how this UI
separates fields on a chrome row: the status bar (`renderStatusSegments`) and
the help bars are joined the same way, and the glyph policy lists that ASCII
`|` with them (status bar, help bars — one cell, no waiver). The separator
takes the chrome register — the dim color, bold — like the fold marker and the
count beside it: they are structure and measurement, not text, so they keep the
color they have on an unhighlighted row while the timestamp takes the cursor's
register ([Cursor highlight](#cursor-highlight)). The fields read apart by the
two spaces that bracket the bar, not by a color of their own.

Like the timestamp, the count is metadata: it is drawn only when the label
leaves room for it *and* for the timestamp, and it yields first — the timestamp
is the anchor it needs, and a row too narrow for both keeps the timestamp, while
a row too narrow for the timestamp keeps the label. See
[the timestamp](#the-timestamp) for the widths.

The pin appears the moment the line is cut off (`windowStart < yOffset`) and
stays until the window is entirely above the viewport. There is no offset in
between where it gives way: at the last one, where the pin has displaced the
window's **last** body row, it is the whole of the window on screen — its count
then covers every body row the window has — and the next window's own line
opens the window below it. That is also the one scroll position where the pin is
the only row the cursor can appear on (the highlight is drawn on a window's own
line, and that line is exactly what the viewport top scrolled past), so letting a
lone body row stand there would leave it both unnamed and unselected.

**The pinned row displaces the body row that would have been at screen row 0**
— it is the top row's content that gives way, not a row of the frame, so the
frame still spends exactly `viewportHeight` rows and the newest content stays
visible at the bottom. The row that scrolls off the top and the row that
arrives at the bottom are still exactly one line apart.

**It is a screen-space composite and nothing else.** `lineHeights`,
`totalLines`, the caches keyed on them and `ScrollView` are untouched: the
document geometry must not depend on the scroll position, or clamping and
cursor visibility would depend on themselves.

The pinned row is the one row on screen whose text depends on where the viewport
is, so it is not the cached `lines[0]`: it is memoized on the count it carries,
in the window's render cache, and cleared with it. A frame that does not move the
viewport therefore re-reads it — the pin adds no allocation over the same frame
without it, `TestStickyPinAddsNoAllocations` — while a frame that moves the
viewport by a row rebuilds that one row and nothing else.
`TestStickyPinCostIsIndependentOfTheWindowSize` holds a 400-row message to the
same 55 allocations / 1,712 bytes per scroll step as a 40-row one, and
`BenchmarkStickyLineViewportRender` measures the four frames of that contract
over one session: `unpinned`, `pinned`, `pinned-cursor-on-it`, and
`pinned-scrolling` (one row rebuilt per row scrolled). Run the benchmark on the
machine whose timings matter; the contract is the comparison, not a number in
this page. `sticky_line_test.go` pins the behavior, the boundaries and the
cost.

### Live Edge

The state reads on the **live edge** — the one row between the last message
and the prompt box's top rule, which is where the newest line arrives. It says
`- following -` while auto-follow is on, counts what the viewport hides
otherwise (`- 12 lines hidden -`), and stays blank when it has nothing to say:
the whole transcript is on screen and following is off, which is the state the
pointer keys leave behind — `k` on the live edge releases following and keeps
the viewport where it is (moving back down to the bottom — scrolling, or
`End`/`>` — re-attaches it; see [Auto-Follow](#auto-follow)). Nothing is hidden
and nothing there is being followed, so the row states neither.

It carries a second fact while a prompt is waiting: **`steering queued`**. The
words a user typed mid-task are accepted the moment they are sent but reach the
model at the task's next step boundary — a whole tool call away, or behind a
compaction — so without this the gesture has no acknowledgement until the echo
lands. The row says the fact, the session clears it
when it splices or drops the batch, and the words themselves then appear in the
transcript: "waiting" is followed by them arriving, and nothing in between.

Why a word and not a count: the session takes the
whole queue in one take — one splice or one drop, never piecemeal — so "how many"
is not a fact a reader can act on, and a number suggests a queue that drains a
prompt at a time. The one question the count might answer is already answered
better by `Ctrl+G`, which offers to *keep* the words instead of dropping them with
the task, and only when there are any (see [Input & Actions](#input--actions)).

The two facts are comma-joined (`- following, steering queued -`,
`- 5 lines hidden, steering queued -`) and either stands alone when the other is
silent — the waiting fact alone is all there is to say in the one state with no
position to report. A comma, not the ` | ` a chrome row lists fields with (see
[Sticky Window Line](#sticky-window-line)): this row is a lowercase phrase framed
by two hyphens, and `, ` reads as one. Like the frame, the comma is ASCII, so it
is one cell in every terminal.

What the row says must not be a function of how the user sized their window —
otherwise a resize takes a word out of the label with nothing scrolled and the
next resize brings it back. A terminal too narrow for the phrase cuts it between
the hyphens (`- 5 lines hid… -`), keeping the frame; the cut comes off the end, so
a very narrow row loses the waiting fact first, and a row too narrow for the frame
and one cell of label draws nothing at all
(`TestLiveEdgeWidthNeverChangesTheFacts`).

It counts **document** lines under the viewport, whatever window they belong to
— a total, not a per-message figure; the pinned row's `N lines hidden` is the
other kind, counting one message's own hidden lines (see
[Sticky Window Line](#sticky-window-line)). Both are spelled by
`lineCountText`, so "1 line hidden" cannot be written two ways.

The row belongs to the layout whether or not it carries text.
`updateDisplayHeight` reserves it (`liveEdgeRows`), because a row that appeared
and disappeared with the state would shift the viewport by a line on every flip
and take the frame's height with it — the content must soft-wrap to exactly the
screen height. The label is lowercase and dim: uppercase is this UI's block
heading (`USER PROMPT`, `TOOL CALL`, padded to `FoldedLabelWidth`) and a
heading here would be read as one more window title; dim is what the rules and
borders are drawn with, so on the row directly above the prompt box's rule the
marker recedes into the frame rather than competing with it — deliberately the
quietest thing on screen, since it is on most of the time. The frame is an ASCII
hyphen, so the row is one cell in every terminal. No bold either: the running
task is marked by the spinner's motion, not by a color. `live_edge.go` renders it, `live_edge_test.go`
pins it.

It used to be a `F↓` segment at the start of the status bar — and that row is
*below* the prompt box, so the arrow pointed down at the prompt while the fact it
reported was above it, and the `F` asked the reader to already know it meant
follow. Its glyph, U+2193, was also the only entry on the width-waiver list
carrying its own "candidate for an ASCII replacement" note (see
[Fold Mode](#fold-mode)); the frame is now ASCII too, so the whole row draws no
waived glyph. Reading the state while rendering, instead of baking it into the
cached status string, retired a staleness patch along with it: navigation moves
no session status version, so the segment kept showing the previous state until
the next session event (`TestLiveEdgeReadsStateAtRenderTime`).

### Fold Mode

Windows arrive unfolded when they are the conversation (assistant answers and the user's own prompts) and folded when they are the machinery around it (reasoning steps, tool calls, system messages), so a step's scaffolding does not push the conversation off the screen.

Press `Space` on any window to fold it — the window becomes one line: the fold marker `+`, the label (`TOOL CALL` + status indicator, `REASONING`, `ASSISTANT`, `USER PROMPT`, `SYS NOTICE` for system notifications, or `SYS ERROR`), a content summary, and — when the label leaves room for it — the timestamp right-aligned at the window edge. Labels are left-justified to a fixed column so summaries align across window types (tool windows show `TOOL CALL` + indicator followed by the tool name + arguments — the name and arguments are the summary, not part of the label). The label comes first, then the timestamp, then the summary: the summary gets only the cells left past the label column and the timestamp, and a pane narrower than 31 cells shows the label column plus the widen marker instead ([The timestamp](#the-timestamp)). The marker marks the state — `+` folded, `-` unfolded — and the label lands in the same column either way, so folding never shifts the text the eye is scanning down. An unrecognized frame tag still gets a window, labeled `UNKNOWN <tag>` (the tag is the two ASCII letters the frame carried), so a row always names itself even when this adapter does not know the type.

**Folding does not move the viewport.** A fold changes only a window's body, so the line that names it — the row the cursor highlight sits on — keeps its document position, and the window reads as folding in place. Only a line above the viewport top moves: the [sticky window line](#sticky-window-line) — a message taller than the viewport, scrolled until its own line is pinned to the screen top — would otherwise fold to the viewport's bottom edge, and `DisplayModel.anchorWindowCursor` instead pulls the offset up to the window's own line so the header, and the cursor on it, return to row 0 (the same rule applies to a window scrolled entirely past the top). At or below the top the offset is untouched; near the transcript's end its own clamp still decides how high the header can settle; and under [auto-follow](#auto-follow) the live edge wins — the viewport re-seats to the new bottom. `r` uses the same anchor, because a markdown table's cell padding can shrink a pinned message the same way ([Markdown Rendering](#markdown-rendering)). `fold_anchor_test.go` pins the cases.

**The line's text is one style at rest**, with one color exception. The label and
the timestamp — what names the window — are painted with a single `Style`:
`lineStyleForTag`'s, bold, in the label color (muted) for **every** window type,
because a user's task, a reasoning step, an answer, a tool call and a system
notification are all the same kind of thing — conversation — and none of them
earns its line an accent. The exception is `SYS ERROR`, which keeps the error
color because an error has to be recognizable at a glance and from the far end of
the transcript — focused or not: the cursor's register underlines an error row and
leaves its color alone ([Cursor highlight](#cursor-highlight)). The fold marker in
front of them takes no part in that: it is
drawn in the **chrome** register — the dim color, in the line's bold weight
(`chromeStyle`), the same register the pinned row's ` | ` and its `N lines hidden`
take. A marker says the state of a row (folded, or its content follows), which is
the same fact on an error row as on an answer, and it sits in the gutter where
the eye scans for labels: so no window type's color — the error red included — and
no accent reaches column 0, while the weight it keeps is what holds the head of
every row at one strength. (The accent in this UI belongs to the prompt box at the
bottom of the screen — the one live surface — and, transiently, to the cursor's
own line: the highlight is the only thing that borrows it, and no window *type*
carries it. Every line above the prompt is a record.)

The style exception is a tool window's **name**, which is payload rather than chrome: in the folded row it takes `toolNameStyle` (the tool-content color, bold), and in the unfolded body's first line it is muted (`System`) along with the parameters beside it. In the normal register the folded name is the same color the line is drawn in; it parts company with it only under the cursor, where the highlight covers the `TOOL CALL` label and leaves the name and the arguments in the content color. The **status indicator** beside it is a mark, not text: it takes the chrome register (`chromeStyle`) in both fold states, like the fold marker. The other thing on the line that is *not* chrome is a folded window's content summary: it stays muted, and stays muted under the cursor too. The cursor register is the same object with the label's color swapped for the accent color and an underline put on the name styles (`Styles.Selected()`), which is why the text's highlight needs no per-glyph logic; the marker, the pinned row's ` | ` and its `N lines hidden` are structure and measurement rather than text, and take the chrome register instead ([Cursor highlight](#cursor-highlight)).

```
+ REASONING     The user says "my os" — unclear. Perhaps they w… running.        09/14 16:32:07
- REASONING                                                                      09/14 16:32:07
The user says "my os" — unclear. Perhaps they want to know what OS they are on.
```

**The markers are ASCII**, and that is the argument for them: a glyph that sits at column 0 of every window row must measure one cell in every terminal and must exist in every font, and only ASCII guarantees both. They replaced the triangles `▸`/`▾` (U+25B8/U+25BE), which were chosen for width alone (East-Asian Neutral, outside Extended_Pictographic — see the glyph policy in `constants.go`): a good reason, and a weaker guarantee than the character set itself. Nothing in the frame depends on a symbol block any more; every glyph the window layer draws is either ASCII or a box-drawing rule, and box drawing is a class-wide waiver the frame has always paid for.

An unfolded window's line is `- LABEL`, the timestamp right-aligned to the window edge — and, while that line is pinned to the screen top, the count of the window's own lines hidden above it — and then the content. There is **no rule above and none below**: a window is opened by its own line, and closed by the next window's own line (the prompt box closes the last one). A *floating* surface brackets its content with rules instead — the prompt box around the draft, with the attachment badge rows above it when files are attached, and a selector overlay around its filter box — and in a selector the bare list hangs under that box's closing rule, with the help bar closing the overlay below.

#### The timestamp

Every window's own line carries `09/14 16:32:07` at its right edge — folded
and unfolded alike. It is the block's time: the `time` field of the frame
that opened the window — the `AX` that starts a text or reasoning block, the
`AF` that starts a tool call, the `UX` echo — which is the moment the session
opened the block, the same value it persists on the block's part in the
session file (RFC 3339, in whatever offset the writing process had). Each
block has its own time: a reasoning block, the text after it and a tool call
in one step show when each appeared, which can be minutes apart, and a tool
result is its own part timestamped when the tool ended (its `UF` frame's time;
the call's row keeps the call's time — a window's timestamp is set once, by
the frame that opened it, and later frames of the same window never move it).
The adapter never reads a clock of its own for it: a frame without a time (a
part from an older file, a system notice) leaves the window with none, and
the row draws no timestamp. The instant is set onto `Window.CreatedAt` and
never read again while rendering: rendering stays a pure function of the
window's state (cacheable, testable), and nothing in the renderer touches the
clock. A block's opening and closing `AX` frames carry the same time, so the
row's timestamp never changes once the row exists.

It is rendered in the reader's local zone with **no zone suffix**: the machine
opening the session is in the zone the header is read in, so an offset would
spend six cells on every row repeating what the clock already implies. It
carries **no year** either: the transcript is read top to bottom, so the
order of the rows is the ordering, and a session that crosses New Year
still reads in order (`12/31 23:59`, then `01/01 00:00`). Nothing here
looks a row up by its year, so the four digits and their slash spend five
cells of every row on a fact no one reads — five cells back to the
summary, and five cells off `minTimedRowWidth`. The column is a fixed 14
cells (`timestampLayout`, one form only — there is no shorter fallback)
and right-aligned. The priority is the **label column, then
the timestamp, then the payload** — the folded summary or the pinned row's
`N lines hidden`. (An unfolded tool window's name is body content, not part
of its own line.) The label is the fixed
label column (for a tool window, `TOOL CALL` plus its status indicator); the
tool name and argument preview are payload, not part of it. The label column and
the timestamp are never shortened to fit: a summary gets only the cells left
past them, so **narrowing a row never makes a summary appear** — and the payload
is the first thing sacrificed.

A window line needs at least `minTimedRowWidth` cells — 31 — to hold the label
column and the timestamp together: the marker and its space (2), the label
column (14), one separating cell, and the timestamp column (14). On a narrower
pane there is no juggling: a window that has a timestamp to show draws its
label column and then the truncation marker at the right edge — the same
"drag it wider" instruction every truncated chrome row gives — and neither the
timestamp nor a summary is drawn. A window with no time known has no timestamp
to prioritize and keeps its ordinary summary at any width. Folding a window
never moves its label and never loses the timestamp: both states use the same
label column and the same threshold.

The pinned row's `N lines hidden` sits left of the timestamp and yields first,
because the timestamp is the anchor that places it: a label too wide leaves
room for the timestamp alone, and the count then drops out (a count without its
timestamp would be unanchored chrome). Label, then timestamp, then count: the
count costs 16 cells at its narrowest (`1 line hidden` plus its ` | ` separator)
and grows with the number, so it first fits at width 42 on an `ASSISTANT` row
(2 + 9 + 1 + 16 + 14) and at 47 on a tool row (2 + 14 + 1 + 16 + 14) —
comfortable at 80 columns, out of reach on a 40-column terminal, which keeps
the label and the timestamp.

Seconds, not minutes: a minute is shorter than the gaps this transcript is read
for — a command that ran 40 seconds and the answer after it land in the same
minute — while everything one delta flush delivers still shares one second (400
windows are created, timestamped and rendered in a couple of milliseconds), so the
finer resolution separates what a reader is looking at without fragmenting what
arrived together. The format is the wall-clock shape the UI already used (`/`
and `:` separators), so this is not RFC 3339 and a strict parser will reject it;
a machine-readable column, if one is ever wanted, is a separate decision.

#### Cursor highlight

The cursor highlight covers the window's own line, and never its content: the label and, when it is shown, the timestamp at the far end — in both fold states. What stays out of it: the fold marker (`+`/`-`) and the pinned row's ` | ` bar, which are structure rather than text; the pinned row's `N lines hidden`, which is a measurement rather than a name; a tool window's status indicator (`chromeStyle` in both fold states) and its folded-row name (`toolNameStyle`, payload rather than chrome; unfolded, the name is in the body and the cursor never touches it); and a folded row's summary, which keeps the muted color. All of them keep the color they have on an unhighlighted row and take no underline: the marker, the tool status indicator, the bar and the count take the **chrome** register — the dim color, bold (`chromeStyle`) — which `Styles.Selected()` does not swap, the name and the summary because their style is not the line's. That is why the label and the summary are separate styles (`Styles.Label` vs `Styles.System`), and why the name is a third one.

The count is the one of those that matters when the cursor **moves**. The mark's two ends are the label and the timestamp column, so every window row highlights the same shape — and the pinned row is a window row like the others. A count inside the register would add a third underlined chunk between those ends (`1 line hidden` plus its ` | ` is 16 cells at its narrowest, and its start moves left as the number grows a digit while the reader scrolls), on the one row that is pinned and on no other. The right side of the mark would then change shape as the cursor stepped onto that row, and again at every digit the count turned over. Resting, the count sits in the unstyled gap: the mark is the label at one end and the timestamp at the other, on the pinned row as on every row above it.

Mechanically this is a derived styles set — `Styles.Selected()` recolors the label style (what every window line's text is drawn in) to the accent color (the theme's primary) and puts an **underline** on both name styles, and the renderers paint the row's text from whatever styles they are handed, so "who is the window cursor" needs no extra parameter. The error style is underlined alone: `SYS ERROR` keeps its red while focused, because the error color says what the row is and the underline says where the cursor is — one channel each, so focusing an error is not what makes it stop reading as one. The underline is the mark, not the color: some terminals draw no color but do draw underline, so the underline has to carry the state on its own, and the accent is optional reinforcement for a terminal or theme that can show it. The rule holds everywhere the UI underlines text: every underlined field is bold as well — the window rows through `lineStyleForTag`'s line weight, the overlay selections by their selected-row style — so underline and weight are the two non-color channels, and the mark survives a monochrome theme or a remapped palette at no cost in cells. Being an attribute of the same style, it lands on exactly the cells the text does and on no others: the gap between the label and the metadata block is unstyled, so the mark stops at each field instead of ruling the row. The highlighted row is built on first request rather than by `Window.Render`, because the folded variant costs a second `BuildFolded`: `Render` runs for every window on every content change, while exactly one window at a time is under the cursor. Under an overlay (`Styles.Dimmed()`) the accent color *is* the dim color and the underline is dropped with it — `Styles.Selected()` reads the dimmed marker rather than comparing colors — so the highlight disappears while a modal owns the screen.

The marker glyph is fixed by the terminal layout (`foldArrow`/`unfoldArrow` in `internal/adapters/terminal/constants.go`), not by the theme: the line reserves exactly one cell for it, so the glyph is a geometry decision and switching color schemes must not change it. Its color is fixed too, and by the glyph rather than the row (`chromeStyle`): the dim color in the line's bold weight, in every window type and both registers. The spinner frames `⠋…⠏` and the tool markers `✓ ✗` are Neutral and were never part of the problem. See [performance analysis](internal/virtual-rendering-performance.md) for the rendering rationale — with one distinction that document benchmarks rather than asserts: a folded window's line *count* is O(1) to track, while drawing its summary row is O(1) for a tool window (the input's summary, never the output) and one pass over the message for a text window (head + "…" + tail of it), which is why a folded reasoning window that streams is measured against the same content unfolded.

### Folded Summary Truncation

Folded window summaries use **head + "…" + tail** (the head filling the first ~40% of the content width, then the marker's one cell, then the tail filling the rest) for all one-shot content, so the user sees both the topic phrase and the latest content. What is cut is the content as it arrived — a folded row trims nothing, so a message that opens indented opens indented here too, and the gap after the label is that indentation (see [Input & Actions](#input--actions)) — e.g. a long ASSISTANT message becomes `beginning of answer begi…er  and then some more content ending` rather than just the tail.

Each part fills its column exactly, because a cut keeps whole grapheme clusters and can spend a cell less than its column: a two-cell CJK character that straddles the boundary is dropped whole, and that cell is drawn as a space beside the marker. So two facts hold on every folded row rather than on the rows whose characters happen to fit — the "…" sits in the same column, and the summary ends at its budget's right edge: the window's right edge when no timestamp is drawn, otherwise the cell before the separating gap and the timestamp.

**The arithmetic**, for a row whose summary width is N cells — the terminal width less the fold marker, its space, the label column, and (when the window has a time) the separating cell and the timestamp column:

| Column | Cells | Note |
|---|---|---|
| the marker `…` | 1 | taken first: a row that cut its content always says so |
| head | min(⌊0.4 · N⌋, N − 1) | floor of 1 |
| tail | N − ⌊0.4 · N⌋ − 1 | may be empty: at N = 2 the head and the marker are the row, at N = 1 the marker is |

At N = 63 that is 25 + 1 + 37, and the marker occupies the 26th cell of the summary on every such row. Every truncated row adds up to exactly N, marker included, which is why the marker's column and the summary's right edge hold on every row. What a column loses to a whole-cluster cut is drawn as spaces — at the END of the head and at the START of the tail, so both pads land beside the marker rather than at the summary's end, which is what keeps the summary's right edge fixed instead of leaving it short. That loss is 0 cells on ASCII text and at most 1 on text of two-cell characters such as CJK and emoji, a cluster being drawn whole or not at all, so a row shows at most two spaces of padding.

For a window with a time, a summary exists only on a pane at least
`minTimedRowWidth` wide, and only in the cells past the fixed label column and
the timestamp: `width − 31` for the built-in rows (the marker, its space, the
label column, the separating cell and the timestamp column take the first 31).
That remainder is the N in the table above; below 31 the row is the degraded
label column plus the widen marker ([The timestamp](#the-timestamp)), not a
summary. A window with no time known has no timestamp to reserve and keeps its
ordinary summary at any width. On a narrower pane still the label column itself
is what gets cut — the marker on such a row is that cut's.

**The only exception is streaming delta content** — tool argument deltas (`Af`) and the UF execution preview (`Uf` while `ToolStatusPending`). For these, the head is "what already happened" and the tail is "what just arrived", so a **leading `…`** is more useful: `…"content":"hello"}`. It holds the same rule from the other end: the marker is drawn whenever the content did not fit, even in a row too narrow to hold any of it. The user just wants to see the latest chunk, not the start of the stream.

This gives a clean rule: **only delta → leading `…`; everything else → head+tail.**

The truncation marker (`…`) is rendered with the **dim** color (`t.Dim`) wherever it appears — between head and tail, leading a delta preview, trailing the row of a tool window that ran out of width, inside a status-bar segment, a selector column, a help row, the confirm dialog's title, a window's own label, and the label column of a folded row on a pane too narrow for the column itself — while the text around it keeps that row's muted, bold or accent color. One glyph with one meaning takes one treatment: the marker is a mark about the text rather than a part of it, so it takes neither that text's color nor its weight or underline. It comes from `styles.Status` everywhere — `renderCut`/`renderCuts` for a row whose marker a `text.TruncateWithSuffix` cut appended, and the summary paths' own renders for the middle and leading forms.

A row filled with a surface of its own keeps that surface under the mark, and the one fill the register cannot serve is the dim color itself — the mark would be its own background, so there it keeps the row's own foreground (`markerStyle`, guarded by a test rather than exercised by a surface: an overlay's help bar is a rule with the hints inset, not a band). This creates a clear visual hierarchy: actual content vs. truncation marker. The dim color is lighter than muted on a light background, so the `…` recedes — appropriate because it's metadata, not content. The truncation is grapheme-cluster-aware: ZWJ emoji (👨‍👩‍👧‍👦), combining marks (é), and wide CJK characters are never split mid-cluster. On a `USER PROMPT` row the content may open with the attachment badge summary; that run keeps the register (default foreground, **bold**) it holds unfolded — but only while the cut leaves it whole, since half a badge is not worth two registers (`foldedRow.style`).

### Markdown Rendering

Rendering is **on by default** for assistant text (`ASSISTANT`) and reasoning
(`REASONING`) windows; `--no-markdown` starts new windows raw instead. Press `r`
on an **unfolded** window to toggle raw ↔ rendered per window; folded windows
always show their raw one-line summary.

When enabled, GFM-style tables are re-laid out as an aligned unicode grid. A
table wider than the window is re-flowed rather than truncated — cells hard-wrap
and a record may span several rows — and where a frame can no longer be drawn
the layout falls back to a record form. No content character is ever cut. Tables
inside fenced code blocks are never transformed.

The layouts, the exact widths where each applies (with rendered examples), what
was deliberately not done, and the guarantees tests hold:
[markdown-rendering.md](markdown-rendering.md).

### Virtual Scrolling

The display uses virtual scrolling to handle large outputs efficiently. The
viewport clips the window buffer to the visible **visual lines** and renders
only the windows that overlap them — typically 1-3 windows per frame, down
from the buffered window range of the old model. A fragment costs what it draws
and nothing else: the rows come from the window's cache without being joined
into a string, and each row carries the display width it was made with, so
nothing in a frame measures a row. A viewport render of 100 windows costs
1.56μs and 6,064 B/op (`BenchmarkWindowBufferGetAll`). See
[performance analysis](internal/virtual-rendering-performance.md) for details.

### Sentinel values

`WindowBuffer.dirtyIndex` uses a sentinel (`dirtyFullRebuild = -2`) to signal that all windows need recalculation. State transitions must check whether the sentinel is already set before overwriting — an `else` branch that blindly assigns a new index can downgrade a full-rebuild to a single-window update, silently dropping windows from the display. See `window.go` → `markDirty`.

### ANSI escape sequences are not recursive

When styling text with the style layer, each segment must be rendered
individually before concatenation. You cannot render a string that already
contains ANSI codes with a new style and expect it to work.


## Glyphs and Terminal Width

Cell arithmetic lives in one file. `internal/cellwidth/cellwidth.go`
owns all three questions — "how many cells does this occupy", "cut this
string at N cells", "break this string into rows of at most N cells" — and
answers them from one width table (displaywidth's, with the options
constructed there). No breaker or cutter is delegated to a library, so "no
row exceeds its budget" is a property of the code rather than an assumption
about somebody else's cluster walk.

That took three rounds, and each round is written down once, where the code
is: `cellwidth.go`'s header lists the three disagreements it exists to prevent
(two width tables measuring against each other, then cutting against
measuring, then breaking against measuring) and what each one cost on screen.
The tests are `cellwidth_test.go` (every string in a corpus of the disputed
clusters, cut and wrapped at every budget and re-measured),
`TestViewAlwaysFillsScreen` and `screen_repaint_invariant_test.go` (the
frame-level consequence: a frame that does not fill the screen exactly is a
frame whose rows the diff renderer will place wrongly).

Everything the TUI draws is then chosen against one constraint: the layout
reserves exactly one cell for it, and a character whose `East_Asian_Width`
is **Ambiguous** is drawn one cell wide by default and two cells wide by a
terminal configured for CJK (`xterm -cjkwidth`, mlterm's setting, some font
configurations) — a configuration nobody reaches by accident, and one no
runtime query reveals (the adapter issues no capability probe; see
[Paste and terminal capability](#paste-and-terminal-capability)). So the
guard is the choice of codepoint: the status indicator is the still braille
cell `⠿` when idle and the shared spinner (`⠋…⠏`) when running — both from the
same Neutral braille block, so the column cannot move between states; the
fold markers are ASCII (`+`/`-`) and not the triangles pair it replaced; and
the help bars separate key hints with an ASCII `|` rather than `│`. Lines the
app draws are one family: the frame rules, the
markdown table grid and the in-content divider (`───`, `Separator`) are all
box drawing, so a divider can never be confused with a markdown rule, a
unified-diff file header, or the `---` frontmatter and config-block
delimiters of this product's own file formats.

Two classes are accepted as limitations instead of being worked around,
because no Neutral alternative exists: **box drawing** (`─ │` and the
markdown table grid — the whole range `U+2500-U+257F` is Ambiguous, so
every rule and table frame in the app shares the same exposure), and a few
**typographic marks** (`…`, `—`, `∞`). Program-owned symbols stay
single codepoints throughout, now for a host-side reason: a glyph followed
by U+FE0F asks the terminal for emoji presentation, and a terminal that
ignores the request draws one cell where the table reserves two, and a ZWJ
family is one cluster here and several there.

That is a measured fact about hosts, not a worry, and it applies to content
the app does not own — a model's keycap list, a user's paste. `cellwidth.go`
bills `1️⃣` two cells, which is what UAX #29 and #11 say and what tmux 3.7c
draws; the tmux 3.4 that `ubuntu-latest` ships came back with a 2-cell
`1`+VS16 followed by a separate combining keycap, three cells, so on that
build the app's rows land a cell off wherever such a cluster appears. And in
this frame a cell is not a cell: the row is padded to the frame width and the
terminal wraps it, so a row the layout counted as one terminal row is wrapped
onto the row below it by a host that disagrees, and the rows under it move.
That consequence is contained rather than fixed (see
[Line Wrapping](#line-wrapping) → "When the host wraps differently") — the
cluster's own cell count is the part no table can settle, because the host's
table is the host's. There is no table that satisfies both hosts — answering
it needs a capability probe, which the adapter does not issue (see
[Paste and terminal capability](#paste-and-terminal-capability)) — so it is
recorded as an exposure with the same shape as waiver 2, and
`TestScreenMatchesATerminalUnderTmux` reports rather than fails on the rows
where a host and the table disagree, over the classes measured with
`misc/probe-tmux-widths.sh` (the list is `hostMayBillDifferently`, in
`host_width_test.go`).

One environment variable is worth naming, because it looks like support and
is not: `RUNEWIDTH_EASTASIAN` is read by `x/ansi` at init and makes it charge
Ambiguous glyphs two cells. Nothing in the adapter reads `x/ansi`'s copy of the
options any more — `cellwidth.go` holds its own, and every breaker and cutter is
`cellwidth.go`'s too — so the variable cannot move a row. **Double-width-ambiguous is
not a supported mode**; the assumption is
written down here rather than left to a library default. Making it a real mode
means either a capability probe for what the terminal actually does, or an
ASCII glyph set for rules and grids — both product decisions, not bug fixes.

The rule, the waiver list with its reasons, and the enforcement live in
`internal/adapters/terminal/constants.go` (glyph policy) and
`glyphs_test.go`, which scans the package's own string literals and fails
on an unclassified glyph, a stale entry, or a measured width that
contradicts its class.

## Tool Confirm Dialog

When a tool requires confirmation (configured via `--tool-confirm`), a dialog overlay appears:

| Key | Action |
|-----|--------|
| `y` | Allow the tool to run |
| `n`, `Esc` | Reject the tool |
| `Ctrl+O` | Open full tool input in external editor (view-only) |

The dialog shows the tool name in the title and a 2-row preview of the tool's
input arguments. The preview wraps like a message window: rows of the same
long command line are emitted as one continuous soft-wrap run (no hard
newlines inside the command, so a selection copies it without fake line
breaks), and when the input does not fit, the last visible row ends with `…`
so a cut never looks like the real end of the arguments. The Screen row diff
tracks the run's wrapped span, so live updates and the dialog close repaint
every row it covered. When the dialog carries tool input, a hint row under
the `y / n` line says `Press Ctrl+O to view the full input.` — the title itself
stays clean, so a long tool name never pushes the hint off. Press `Ctrl+O` to
inspect the complete input in `$EDITOR` without closing the dialog.

## Line Wrapping

Content in each window is wrapped to the available width using the
**terminal's own soft-wrap** (see
`docs/internal/virtual-rendering-performance.md`). The viewport renders each
window as a **continuous fragment** — the visual rows are joined without
hard newlines, and every row except the last is padded with trailing
spaces to the full window width, so the terminal soft-wraps exactly at
the simulated breakpoints. Newlines appear only **between** windows
(preventing windows from merging into one soft-wrap run).

Consequences:

- **Copy fidelity**: selecting a window's content and pasting restores the
  original text — the layout newlines are soft wraps, not `\n` characters.
  (Layout padding — trailing spaces per row — is the visible trade-off of
  terminal soft-wrap; terminal selection includes them.)
  **Tabs are the other exception, and they cannot be fixed here.** `HT` is a
  control function (ECMA-48): it moves the active position to the next
  tabulation stop and draws nothing, so the cells it crosses are whatever the
  screen already held. A renderer that overwrites rows instead of clearing them
  must therefore write those cells itself (that is what `text.ExpandTabs` is for), and
  the cells a selection copies back are spaces, and no frame can change that. What
  keeps a tab is the value, not the picture: the draft and the wire carry theirs
  (`blockText`), and `$EDITOR` hands the original back — see
  [Paste and terminal capability](#paste-and-terminal-capability).
- **Terminal continuation works**: soft-wrapped rows are one logical line,
  so features like cross-row URL recognition behave normally.
- **ANSI styles survive clipping**: every visual row is styled
  self-contained (styles re-applied per row), so scrolling into the middle
  of a colored diff keeps `-`/`+` colors correct.

This requires a **raw passthrough renderer**: cell-buffer renderers
truncate lines wider than the screen and re-materialize wrapped rows as
hard rows, which breaks both the display and copy fidelity. The self-built
TUI stack renders directly — `screen/screen.go` writes the view content verbatim
to the terminal (a full frame is `ED2` + home + content; a steady frame
rewrites only the rows that changed) and leaves it to the terminal to
soft-wrap. Every frame is one **synchronized update** — `ESC[?2026h` opened
before it, `ESC[?2026l` closed after it, both markers in the frame's own
write — so a terminal that implements DECSET 2026 paints the whole frame in
a single pass instead of showing a changed row's base content for the
instant before its overlay layers land on it. A terminal that does not
implement the mode ignores the two markers. That single write can still be split
by the kernel at any byte, so `Screen.Start` and `Screen.Stop` reset the mode as
well: a run killed mid-write would otherwise leave the terminal holding an
update, with the teardown's own bytes sitting behind the marker that never
arrived. Overlays are drawn with
absolute cursor-position sequences instead of line compositing (see
`docs/tui-architecture.md`).

The program runs the terminal in **raw mode** (`x/term` MakeRaw clears
OPOST/ONLCR), so the renderer emits `\r\n` for every `\n` in the view
content: a bare LF would only move the cursor down without returning it
to column 0, spiraling every line after the first. The conversion is
output-only — the view content itself keeps plain `\n`, so terminal
selection still copies the original text.

The wrapping breakpoints are **character-boundary** — a word wider than
the line width is broken mid-word, matching how a typical terminal
behaves.

Width calculation is **Unicode-aware**:

Measuring and cutting both go through `cellwidth.go`, against one table
(`displaywidth`'s, options pinned there — see
[Glyphs and Terminal Width](#glyphs-and-terminal-width)):

- ASCII / Latin characters occupy **1 cell**
- East-Asian **Neutral** single-codepoint marks occupy **1 cell**, in every
  configuration: the fold markers `+`/`-`, the tool markers `✓ ✗`, the spinner
  frames `⠋…⠏` (which the status bar's indicator draws while a task runs; its
  idle cell is the still braille cell `⠿`, the union of those six dots). These
  are the glyphs the layout reserves
  exactly one column for, which is why the help bars use an ASCII `|` — one cell in
  every terminal — and no box-drawing bar. The heavier `▶ ▼` are Ambiguous too (`▶` Extended_Pictographic as
  well). All of it is the glyph policy in `constants.go`.
- East-Asian **Ambiguous** glyphs (`─ │ ├ ┼ →`, and the marks `… — ∞`) also
  occupy **1 cell** — the app-wide assumption behind every width calculation:
  the prompt box's rules are literally `strings.Repeat("─", width)`, and table
  rules and the truncation marker charge one cell per glyph. Box drawing has no
  Neutral alternative, so this is the accepted exposure (waiver 2), not an
  oversight.
- CJK characters (中文、日本語、한국어) occupy **2 cells**
- Emoji occupy **2 cells** (grapheme clusters per Unicode UAX #29), and are
  drawn from a single codepoint on purpose: a trailing U+FE0F asks the
  terminal for emoji presentation, and a terminal that ignores the request
  draws one cell where this table reserves two
- ANSI escape codes (colors, bold, etc.) occupy **0 cells**
- Tabs are unfolded to the **next 8-cell stop** (`TabWidth`) via `text.ExpandTabs`
  **before** any width-sensitive operation (truncation, wrapping), because the
  table in `cellwidth.go` counts a tab as 0 cells while a terminal renders it at the
  tab stop — expanding first keeps truncation budgets and the final render
  consistent. The column it advances by is measured in **cells, not runes**: a
  wide character before a tab spends two of them, so a line of CJK text needs two
  fewer spaces than its rune count would ask for.

`RUNEWIDTH_EASTASIAN=1` is worth naming precisely, because it is not a
terminal setting: it changes what the Go width libraries report, not what the
terminal draws. `cellwidth.go` ignores it by construction, and so does every
breaker and cutter, which are all `cellwidth.go`'s (`cellwidth.Hardwrap`,
`cellwidth.Keep`/`cellwidth.Drop`/`cellwidth.Cut`). Double-width Ambiguous is therefore
**not a supported mode**, and setting the variable on an ordinary terminal
changes nothing the layout depends on.

### When the host wraps differently

The breakpoints above are this package's; the row **boundary** is the host's. A
row is padded to the frame width and the terminal wraps it, so a host whose width
table disagrees with `cellwidth.go`'s wraps the row somewhere else than the layout
counted. The disagreement is measured, not hypothetical
(`misc/probe-tmux-widths.sh`, tmux 3.7c): a cluster carrying a spacing mark the
host does not combine onto its base (the vowel signs of the Indic and South-East
Asian scripts), the soft hyphen and the Arabic number sign are one cell wider to
the host than to the table; a ZWJ sequence is one cluster here and
several to a host that does not cluster; and a lone regional indicator and the
Hangul fillers (U+3164, U+1160) are narrower. Emoji presentation is **not** in that
list: this table applies the rule itself (the bullet above is what a host that
ignores the request does), and the measured pairs agree. The glyphs the app draws
are none of those classes — ASCII, box drawing, braille — and the table and tmux
agree on every one of them.

What that costs, and what the frame does about it: a row the layout counted as
one terminal row is one cell wider to such a host, which wraps it onto the row
below. The frame cannot prevent that — the host's table is the host's — so it is
**contained** instead, by two rules in `screen/screen.go` → `DiffFrameRows` that are
properties of a write rather than guesses at the host's table. The write set
reaches the terminal row below every row it writes (a write's footprint can reach
exactly there: the cell that does not fit, and the EL that ends the write, land
on it), and every row the frame owns from column 0 below a written transcript row
— the live edge, the prompt box, the status bar, any dialog layered over the
transcript — is re-established in the same frame. The chrome rows end with an EL,
the live edge row is written whether or not the marker has anything to say, and
the status row is laid out against what a host may charge its own text
(`host_width.go` → `hostMaxCells`; the model name in it comes from the session):
the bottom row is the one place a mis-fitting cell has nowhere to go, and a cell
written past it scrolls the terminal (`screen_tmux_join_test.go` measures it),
which moves rows that no diff will ever rewrite. That reservation is exactly the
disagreement and nothing more — a name no host can bill differently still fills
the window — and `TestTheStatusRowReservesOnlyWhereAHostMayBillWider` pins both
halves.

The bound, stated rather than implied: a host that disagrees by more than one
row's width can still push a row's tail past the row the frame re-establishes.
The damage then stays inside the transcript region — the rows the frame owns are
re-established above it — and any redraw (`Ctrl+L`, a resize) repairs it.
`host_width_test.go` is the check: a screen model with the measured host
arithmetic, the contract asserted after every frame of a session built from
exactly those classes, and one test per rule, each mutation-checked against the
rule it pins.

One write is aimed rather than bounded, and it has its own rule: the **tail
erase** — the closing `ED0` that wipes what the frame's last base row no longer
covers — never names a cell outside the screen. `screen/screen.go` → `tailErase` starts
on the first cell after that row's text, and when the row fills the width there is
no such cell on it: the rows below are cleared from the next row's first column
instead, and nothing is cleared at all when there is no next row. Naming
`width+1` is not the harmless no-op it reads as — a host that clamps the
out-of-range column (conhost does; tmux 3.7c does,
`screen_tmux_tail_erase_test.go` measures it) lands the cursor ON the last cell,
and the `ED0` that follows erases it. On the status bar, whose right-hand group is
right-aligned flush to the edge, that cell is a character: the trailing `R1` of
the reasoning level came back as `R` on a Windows console while the same bytes
erased nothing on xterm/VTE, which ignore an out-of-range position instead of
clamping it — so the row was laid out right, checked out right on Unix, and was
still a character short on Windows. `tail_erase_test.go` pins the invariant on the
emitted bytes (no CUP past the width or the height) and its consequence (a
full-width last row survives being repainted with one character different).

The same rule reaches the other erase the frame writes, from the other side: an
**`EL` that ends a written row** erases from the *cursor*, and after a row that
fills the width the cursor is not past the text — it is on the row's last cell,
held there by the deferred wrap. So `screen/screen.go` → `FillsLastColumn` /
`EraseTailAfter` write that `EL` only when the row has a tail to erase, and a row
that already reaches the last column gets none. This one is not theoretical
either: on the same Windows console the prompt box's bottom rule (a row of
`─`) came back with its last cell blank while the box's top rule — no `EL` after
it — kept every one, and the status row lost the `1` of `R1` the same way. The
hosts disagree here as well (tmux and xterm/VTE erase nothing at that position,
conhost erases the cell), so the frame does not ask: residue_simulation_test.go's
terminal model takes the strict side, which is what makes a frame that leans on
the lenient one fail in `tail_erase_test.go` instead of on a user's screen.

Window rendering produces **visual line arrays** (`Window.cache.lines`) — one
element per terminal row. The viewport clips that array; it does not ask for the
joined string `Window.Render` returns, which is built only when something reads
it. A row's display width is measured where the frame pads it for a soft wrap,
and nowhere else — an earlier design cached every row's width per render, which
meant measuring all ~2,600 rows of a 128 KB message to draw the 40 on screen.
`lineHeights` are the visual line counts, so cursor navigation (j/k/H/M/L) and
`EnsureWindowCursorVisible` operate on terminal rows exactly as before.

Incremental updates avoid re-wrapping the entire content on every token. Only the last line is combined with the new delta and re-wrapped, keeping per-token cost proportional to the delta size rather than total content.

## Help Window

Press `F1` or type `:help` to open a help overlay listing all keybindings and commands. The filter input at the top lets you fuzzy-search for specific keys or commands (e.g. typing `gt` matches `:theme-set`):

| Key | Action |
|-----|--------|
| `Tab` | Toggle focus between filter input and list |
| `Esc` | Close help overlay |
| `j` | Move selection down |
| `k` | Move selection up |
| `Enter` | Copy the highlighted command to input (commands only). Does nothing until the filter has been edited or `Tab` moves the keyboard to the list |
| `Ctrl+C` | Clear the filter (filter focused) |

The help overlay is organized into four sections:

- **Commands** — colon commands available in the input field. Generated from the
  command vocabulary (`commands.Defs`), the same table the session dispatches
  from, so the list cannot disagree with what a command is called or what
  arguments it takes; the adapter's own controls are appended from its own table
  (`localCommands`) — those with no session command behind them, `:help` and
  `:suspend`, since the rest are already listed with the shape the session
  enforces
- **Global Shortcuts** — keybindings that work from any context
- **Prompt** — the keys that edit the draft: line break, the three kills, clear
- **Display Mode** — navigation and editing keys for the display area

The help overlay uses the same size, position, and overlay pattern as the model selector and theme selector.
