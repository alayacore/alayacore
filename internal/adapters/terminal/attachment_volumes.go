package terminal

// Volumes: the filesystem's other roots.
//
// A POSIX path has one root, "/", and rootEnd is where every delete in the path
// box stops. A Windows path has one root per volume, so a box floored at `C:\`
// could not reach `D:\` at all: nothing in the picker listed another drive, and the
// floor forbids spelling one by deleting the first. These functions are the answer
// — at a volume root the other volumes are listed above the directory's own
// entries (readDir), the selection lands on that content (firstContentRow), and
// choosing a volume navigates to it (autocompleteDir).

import (
	"os"
	"path/filepath"
	"strings"
)

// isVolumeRoot reports whether name is a root with a volume in front of it —
// `C:\`, `\\server\share\`, and nothing shorter. A POSIX root has no volume, so
// this is false there by construction, which is what keeps the volume rows off
// every other platform.
func isVolumeRoot(name string) bool {
	return filepath.VolumeName(name) != "" && rootEnd(name) == len([]rune(name))
}

// volumeRows lists the volumes other than current as directory rows, in letter
// order. A letter is listed only when the volume is there to read: an empty card
// reader is not a place to navigate to.
func volumeRows(current string) []fileEntry {
	var rows []fileEntry
	for c := 'A'; c <= 'Z'; c++ {
		root := string(c) + ":" + string(filepath.Separator)
		if !isVolumeRoot(root) || strings.EqualFold(root, current) {
			continue
		}
		if info, err := os.Stat(root); err != nil || !info.IsDir() {
			continue
		}
		rows = append(rows, fileEntry{name: root, nameLower: strings.ToLower(root), isDir: true})
	}
	return rows
}

// firstContentRow is where the selection lands when a directory is loaded: the
// first entry below the volume rows. Arriving at a volume root therefore selects
// its content, and Enter still opens a real entry — the volumes are there to be
// reached for, not to be fallen into.
func firstContentRow(entries []fileEntry) int {
	for i, e := range entries {
		if !isVolumeRoot(e.name) {
			return i
		}
	}
	return 0
}

// hasTrailingSep reports whether name already ends in a path separator, either
// spelling. A volume row's name is a root and carries one; a directory row drawn
// with a second would read `C:\/`.
func hasTrailingSep(name string) bool {
	return name != "" && isPathSep(name[len(name)-1])
}
