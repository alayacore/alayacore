// Package atomicfile commits a file's new content with a rename, so a reader
// sees either the old version or the new one and never a partial write — except
// on WriteBestEffort's in-place fallback, described below.
//
// Replacing a file in place — open, truncate, write — has two windows that a
// reader can catch: one where the file is empty and one where it holds a prefix.
// A crash inside either leaves that state on disk, and a full disk leaves it
// too. A second writer makes it worse than a window: its bytes land in the same
// range, so the file ends up holding a mix of both contents rather than one of
// them.
//
// Two writers is the case that matters here. AlayaCore's config files
// (runtime.conf, model.conf, the theme defaults, MCP token files) live in a
// per-user directory, and two instances started from the same --config-path
// write that directory independently. internal/tools/fileMutationMu serializes
// writers inside one process only; the files in this package's care are outside
// its reach.
//
// There are two entry points, differing only in what they do when the *directory*
// cannot hold a temp file: Write (atomic or an error) and WriteBestEffort (which
// falls back to the in-place write described above). See their docs for which
// callers get which, and why. Both end in Commit, which is also how
// internal/tools/edit_tool.go lands its edit.
package atomicfile

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Write replaces the contents of path with data, atomically, or reports why it
// could not.
//
// perm is the mode for a file that does not exist yet, narrowed by the process
// umask exactly as os.WriteFile would narrow it; an existing file keeps its own
// mode, so a rewrite cannot drop bits the user deliberately set (a 0755 script
// would stop running under a 0077 umask). That includes setuid, setgid and sticky:
// a rewrite that silently stripped them would leave a program that runs as the
// wrong user, or not at all. Ownership is not kept — the temp file is the writer's,
// so the rename gives the target the writer's owner and group. Because a rename
// needs permission on the directory rather than on the file, an existing file is
// replaced even when it is read-only — the same trade most editors make.
//
// A symlink is written through rather than replaced: the temp file is created
// beside the link's target, so the link still points at the file it named (see
// Resolve). A link that cannot be followed is an error rather than a rename over
// the link — Resolve says why. A hard link is not handled either way: the rename
// replaces one directory entry, and the other names keep the old content.
//
// Write is safe to call concurrently, from this process or others: each call
// commits a temp file of its own, and last writer wins on the target. It does not
// create the parent directory — callers that own a fresh config directory create
// it first, and a write that failed for a missing directory would otherwise look
// like it had somewhere to go. internal/tools/write_tool.go creates the parent
// itself before calling WriteBestEffort, for the reason its comment gives — the
// decision is that tool's, and this package's default stays the strict one.
//
// A directory that cannot hold a temp file is an error here, not a reason to
// write in place: this is the call for files AlayaCore owns, and for them a
// non-atomic write is the defect rather than the fallback. WriteBestEffort is the
// variant for a caller that must succeed.
func Write(path string, data []byte, perm os.FileMode) error {
	_, err := write(path, data, perm, false)
	return err
}

// WriteBestEffort is Write with a weaker fallback: when the directory cannot hold
// a temp file, it truncates the target and writes into it instead of failing, and
// reports that it did (inPlace).
//
// That write is NOT atomic — a reader can catch the file empty or half-written,
// and two writers can interleave their bytes in the same range. inPlace exists so
// the caller can say so: a weaker guarantee is acceptable only when it is stated,
// not when the caller believes it got the atomic one. It is for callers whose
// promise is "write the file the user named" — internal/tools/write_tool.go, where
// the alternative is refusing to touch a writable file that sits in a read-only
// directory (a real layout: a vendored tree, or a service config owned by root
// with a group-writable file), and where refusal would only push the write into a
// shell command. AlayaCore's own config files call Write instead: for them,
// reporting the failure is better than a file another process can read
// half-written.
//
// The cost is not only a weaker guarantee on success: a write that fails on this
// route has already truncated the target, so unlike a failure of Write it
// destroys the previous content, and writeInPlace's error says so.
func WriteBestEffort(path string, data []byte, perm os.FileMode) (inPlace bool, err error) {
	return write(path, data, perm, true)
}

// write is the implementation both entry points share. Its bool reports that the
// in-place fallback was taken, which only WriteBestEffort allows.
func write(path string, data []byte, perm os.FileMode, inPlaceFallback bool) (bool, error) {
	target, resolveErr := Resolve(path)
	if resolveErr != nil {
		return false, fmt.Errorf("cannot write %s: %w", path, resolveErr)
	}

	// One Stat decides both the mode and whether the in-place fallback below is
	// allowed. A second Stat would only look like it validated the target, while
	// the file could change between the two calls.
	var existing bool
	if info, err := os.Stat(target); err == nil {
		switch {
		case info.IsDir():
			return false, fmt.Errorf("cannot write to %s: it is a directory", path)
		case info.Mode().IsRegular():
			existing = true
			// The whole mode, not .Perm(): setuid/setgid/sticky are bits the user
			// set deliberately, and Commit's chmod ignores the type bits, so passing
			// them as found is what "keeps its own mode" means.
			perm = info.Mode()
		}
	}

	dir, base := filepath.Split(target)
	if dir == "" {
		dir = "."
	}

	// The temp file is a sibling: renaming across filesystems fails, and a
	// sibling is the only location guaranteed to be on the destination's device.
	tmp, err := os.CreateTemp(dir, base+".tmp-*")
	if err != nil {
		// A rename needs write permission on the *directory*; an in-place write
		// never did, it only needed the file itself to be writable. WriteBestEffort
		// keeps such a write reachable — degraded, not denied — and Write refuses
		// it, so that its callers never get a non-atomic write they did not ask
		// for.
		if inPlaceFallback && existing {
			return true, writeInPlace(target, data)
		}
		// Names the directory, because that is what this is about: the failure is
		// not that the target cannot be written, it is that nothing could be
		// staged beside it. A reader who checks the file's own permissions finds
		// them fine and is left guessing. Why a temp file is needed at all is the
		// package comment's, not this line's.
		return false, fmt.Errorf("cannot write %s: cannot create a temporary file in its directory: %w", target, err)
	}
	tmpPath := tmp.Name()

	// chmod bypasses the umask, so a new file's mode has to be narrowed here.
	// Applying the literal perm would silently WIDEN permissions for anyone
	// running under a restrictive umask.
	if !existing {
		perm &^= currentUmask()
	}

	if _, writeErr := tmp.Write(data); writeErr != nil {
		// Close before removing: on Windows a file with an open handle cannot be
		// deleted, so removing first would leak both the temp file and the handle.
		tmp.Close()
		os.Remove(tmpPath)
		return false, fmt.Errorf("write temp file: %w", writeErr)
	}

	if err := Commit(tmp, target, perm); err != nil {
		return false, err
	}

	return false, nil
}

// Commit replaces target with the temp file f, atomically, and removes f when it
// cannot. perm is applied to f first; chmod ignores the type bits in it, so a
// caller may pass an os.FileInfo mode as it found it.
//
// f must be a sibling of target — a caller creates it in the target's own
// directory — because a rename across filesystems fails, and a sibling is the only
// location guaranteed to be on the destination's device.
//
// The order is the guarantee: everything that can fail — the chmod, the flush, the
// close — happens before the rename, and nothing fallible may follow it. A chmod
// after the rename would report failure for a file the caller had already been
// told was replaced. The flush is what makes the rename mean "complete": a rename
// is atomic but does not order the data write behind it, so without it a power cut
// leaves the file present and empty. It is best effort, because some filesystems
// reject fsync and the data is already written.
//
// What that flush does not reach is the rename's own directory entry. Making the
// rename itself survive a power cut needs an fsync on the parent directory after
// it, and this does not do one: without it a power cut can lose the rename and
// bring the previous content back. That is a lost update rather than corruption,
// and it is where the atomicity claim stops — readers still never see a partial
// file, and a process crash costs nothing because the kernel holds the bytes —
// but a power loss can undo the rename. Windows cannot fsync a directory at all,
// so there the gap is not closable in any case.
//
// The content is written by the caller, not here: write has it in memory and
// edit streams into f, and the step the two share is the commit, not the bytes.
func Commit(f *os.File, target string, perm os.FileMode) error {
	tmpPath := f.Name()

	if err := f.Chmod(perm); err != nil {
		removeTemp(f, tmpPath)
		return fmt.Errorf("set mode of temp file: %w", err)
	}
	_ = f.Sync()
	if err := f.Close(); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("close temp file: %w", err)
	}

	// Commits the new content or leaves the old file untouched. On Windows a
	// target held open without delete sharing makes the rename fail with the old
	// version still in place: an error the caller reports, not a corrupt file it
	// does not.
	if err := os.Rename(tmpPath, target); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("replace %s: %w", target, err)
	}

	return nil
}

// removeTemp discards a temp file whose handle is still open: it closes the handle
// first, because on Windows a file cannot be deleted while one is held.
func removeTemp(f *os.File, path string) {
	f.Close()
	os.Remove(path)
}

// writeInPlace replaces an existing file's content without a rename. It is the
// fallback for a directory that cannot hold a temp file, and keeps the behavior
// such a layout had before this package existed.
//
// Weaker guarantee — a reader can catch the truncation, and a crash mid-write can
// leave a partial file — but on those layouts the alternative is refusing the
// write, not a safer one. The inode is reused, so the file keeps its own mode
// and ownership without a chmod.
func writeInPlace(target string, data []byte) error {
	f, err := os.OpenFile(target, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		// Two branches that look alike and are not: the loss is stated here
		// because the truncation is already done and nothing was staged to
		// restore it from, while the Close failure below leaves the content whole.
		return fmt.Errorf("write %s: %w (the file was truncated first, so its previous content is lost)", target, err)
	}
	_ = f.Sync() // best effort; see Commit
	if err := f.Close(); err != nil {
		return fmt.Errorf("close %s: %w", target, err)
	}
	return nil
}

// Resolve returns the file a path really names, following a symlink to its target
// so that a caller replacing the file replaces the target rather than the link: a
// config file symlinked out of a dotfiles repository must stay a symlink.
//
// A link that cannot be followed is an error naming the link and where it points.
// Both alternatives are worse — renaming a temp file over the link destroys the
// layout the user built, and writing where it points puts the bytes somewhere the
// caller never named while the result reports the path it was given. The error
// leaves that choice with the caller, who can name the target directly.
//
// A path that is not a link is returned as given, because it may be a file that
// does not exist yet: that is what a write creates. What is checked is whether the
// path can be *reached*, so a link above it that points nowhere is named too,
// rather than reported as a missing file.
func Resolve(path string) (string, error) {
	info, err := os.Lstat(path)
	switch {
	case err == nil && info.Mode()&os.ModeSymlink == 0:
		return path, nil
	case err == nil:
		resolved, resolveErr := filepath.EvalSymlinks(path)
		if resolveErr != nil {
			return "", symlinkError(path, resolveErr)
		}
		return resolved, nil
	}

	if link, ok := danglingAncestor(path); ok {
		_, resolveErr := filepath.EvalSymlinks(link)
		return "", symlinkError(link, resolveErr)
	}
	return path, nil
}

// symlinkError describes a link that cannot be followed. A target that is simply
// not there says so; a loop or a permission failure is not "does not exist", and
// saying it was would send the caller looking for a missing file that is really a
// cycle.
func symlinkError(link string, resolveErr error) error {
	target := linkTarget(link)
	switch {
	case target == "":
		return fmt.Errorf("it is a symlink that cannot be resolved: %s", osCause(resolveErr))
	case errors.Is(resolveErr, fs.ErrNotExist):
		return fmt.Errorf("it is a symlink to %s, which does not exist", target)
	default:
		return fmt.Errorf("it is a symlink to %s, which cannot be resolved: %s", target, osCause(resolveErr))
	}
}

// osCause is the OS's reason without the operation name filepath.EvalSymlinks puts
// in front of it: "EvalSymlinks: too many links" names the Go function that noticed
// the cycle, where the reader can act on "too many links". A failure that arrives as
// a *fs.PathError is unwrapped to its Err for the same reason — the path is already
// in the message, once.
//
// Both shapes have to be handled: a cycle comes back as a bare
// errors.New (filepath's own literal, not a PathError), so the prefix is its text
// and has to be named here to be trimmed.
func osCause(err error) string {
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) && pathErr.Err != nil {
		return pathErr.Err.Error()
	}
	return strings.TrimPrefix(err.Error(), "EvalSymlinks: ")
}

// linkTarget returns where a link points, as an absolute path, or "" when it
// cannot be read. A link stores its target relative to its own directory, so the
// raw text names a path that resolves from nowhere: "../missing.md" in a message
// is not the file anyone looked for.
func linkTarget(link string) string {
	raw, err := os.Readlink(link)
	if err != nil {
		return ""
	}
	if !filepath.IsAbs(raw) {
		raw = filepath.Join(filepath.Dir(link), raw)
	}
	if abs, absErr := filepath.Abs(raw); absErr == nil {
		return abs
	}
	return raw
}

// danglingAncestor walks up from path to the deepest component Lstat can still
// see, and reports it when that component is a link that does not resolve: such a
// link is exactly what stops the walk, and naming it is the difference between
// "mkdir …: file exists" — a collision that is not happening — and the thing that
// is actually wrong.
//
// The walk starts at the parent, because a path Lstat cannot even see is not a
// link itself: it cannot be reached at all, so whatever is at fault is at or above
// it. A link that does resolve is walked past, since the components below it are
// then simply missing — which is a normal write — and anything that exists and is
// not a link ends the walk.
func danglingAncestor(path string) (string, bool) {
	for p := filepath.Dir(path); ; {
		info, err := os.Lstat(p)
		if err == nil {
			if info.Mode()&os.ModeSymlink == 0 {
				return "", false
			}
			if _, resolveErr := filepath.EvalSymlinks(p); resolveErr != nil {
				return p, true
			}
		}
		parent := filepath.Dir(p)
		if parent == p {
			return "", false
		}
		p = parent
	}
}
