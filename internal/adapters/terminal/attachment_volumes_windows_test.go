//go:build windows

package terminal

// The volume rows are Windows' answer to a floor: a POSIX path has one root, so
// stopping every delete at it costs nothing, while a Windows path has one per
// volume and the picker has to be able to cross between them. These cases run in
// the job that tests this package for GOOS=windows
// (.github/workflows/test.yml); elsewhere isVolumeRoot is false by construction
// and there is no volume row to assert.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/adapters/terminal/elm"
	"github.com/alayacore/alayacore/internal/adapters/terminal/keys"
)

// currentVolume is the volume a temp directory sits on, spelled as a root: `C:\`.
func currentVolume(t *testing.T) string {
	t.Helper()
	return filepath.VolumeName(t.TempDir()) + string(filepath.Separator)
}

// TestVolumeRowsNameRootsThatAreThere pins what a row claims to be: a root, a
// directory that exists, not the volume already being listed, in letter order.
func TestVolumeRowsNameRootsThatAreThere(t *testing.T) {
	current := currentVolume(t)
	rows := volumeRows(current)
	if len(rows) == 0 {
		t.Skip("this machine has one volume: there is no row to check")
	}

	var prev string
	for _, r := range rows {
		if !isVolumeRoot(r.name) {
			t.Errorf("row %q is not a volume root", r.name)
		}
		if !r.isDir {
			t.Errorf("row %q is not a directory entry", r.name)
		}
		if strings.EqualFold(r.name, current) {
			t.Errorf("row %q is the volume being listed", r.name)
		}
		if info, err := os.Stat(r.name); err != nil || !info.IsDir() {
			t.Errorf("row %q does not stat to a directory", r.name)
		}
		if r.name <= prev {
			t.Errorf("rows are not in letter order: %q after %q", r.name, prev)
		}
		prev = r.name
	}
}

// TestVolumeRowsComeFirstAtARoot pins the placement and the selection that goes
// with it. The list is eight rows tall (SelectorListRows) and a volume's own
// entries are usually more than that, so the volumes go above them; the selection
// stays on the first real entry, so Enter after ^U still opens content.
func TestVolumeRowsComeFirstAtARoot(t *testing.T) {
	root := currentVolume(t)

	aw := NewAttachmentOverlay(DefaultStyles()).Open()
	aw.FilterInput = aw.FilterInput.WithValue(dirValue(root))
	aw = aw.updateFiltered()

	rows := volumeRows(root)
	if len(aw.entries) < len(rows) {
		t.Fatalf("listing of %q holds %d entries, fewer than its %d volume rows", root, len(aw.entries), len(rows))
	}
	for i, r := range rows {
		if got := aw.entries[i].name; got != r.name {
			t.Errorf("entry %d is %q, want volume row %q", i, got, r.name)
		}
	}
	if len(aw.entries) > len(rows) && isVolumeRoot(aw.entries[aw.SelectedIdx].name) {
		t.Errorf("selection is on volume row %q, want the first real entry", aw.entries[aw.SelectedIdx].name)
	}
}

// TestChoosingAVolumeNavigatesInsteadOfJoining pins the branch a root needs: a
// volume row names its own root, so the picker goes there rather than joining it
// onto the listing's directory (`C:\D:\`). The volume being listed stands in for
// the chosen one, so a machine with a single drive can still pin it.
func TestChoosingAVolumeNavigatesInsteadOfJoining(t *testing.T) {
	root := currentVolume(t)

	aw := NewAttachmentOverlay(DefaultStyles()).Open()
	aw.FilterInput = aw.FilterInput.WithValue(dirValue(root))
	aw = aw.updateFiltered()

	// The stand-in: a listing whose only entry is the volume the picker is in.
	aw.entries = []fileEntry{{name: root, nameLower: strings.ToLower(root), isDir: true}}
	aw.filtered = aw.entries
	aw.SelectedIdx = 0
	aw.SelectionArmed = true

	aw, _ = aw.Update(elm.KeyPressMsg{Code: keys.KeyEnter})

	if got, want := aw.FilterInput.Value(), dirValue(root); got != want {
		t.Errorf("choosing %q left %q in the box, want %q: a volume row is not joined", root, got, want)
	}
	if got, want := filepath.Clean(aw.currentDir), filepath.Clean(root); got != want {
		t.Errorf("choosing %q lists %q, want %q", root, got, want)
	}
}

// TestChoosingAnotherVolumeLandsOnIt is the same walk over a real second volume.
// With one drive on the machine there is nothing to cross to, and the case above
// is the whole of what can be pinned.
func TestChoosingAnotherVolumeLandsOnIt(t *testing.T) {
	root := currentVolume(t)
	rows := volumeRows(root)
	if len(rows) == 0 {
		t.Skip("this machine has one volume: crossing to another needs a second drive")
	}

	aw := NewAttachmentOverlay(DefaultStyles()).Open()
	aw.FilterInput = aw.FilterInput.WithValue(dirValue(root))
	aw = aw.updateFiltered()

	other := rows[0].name
	aw.entries = []fileEntry{{name: other, nameLower: strings.ToLower(other), isDir: true}}
	aw.filtered = aw.entries
	aw.SelectedIdx = 0
	aw.SelectionArmed = true

	aw, _ = aw.Update(elm.KeyPressMsg{Code: keys.KeyEnter})

	if got, want := aw.FilterInput.Value(), dirValue(other); got != want {
		t.Errorf("choosing %q left %q in the box, want %q", other, got, want)
	}
	if got, want := filepath.Clean(aw.currentDir), filepath.Clean(other); got != want {
		t.Errorf("choosing %q lists %q, want %q", other, got, want)
	}
}
