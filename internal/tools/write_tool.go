package tools

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/alayacore/alayacore/internal/atomicfile"
	"github.com/alayacore/alayacore/internal/chat"
)

// defaultWriteMode is the mode a file this tool creates asks for, before the
// process umask narrows it — the same 0644 os.WriteFile used.
const defaultWriteMode = os.FileMode(0o644)

// defaultDirMode is the mode for a directory this tool has to create, before the
// umask narrows it — the mode `mkdir -p` would have made.
const defaultDirMode = os.FileMode(0o755)

// WriteInput represents the input for the write tool
type WriteInput struct {
	Path    string `json:"path" jsonschema:"required" jsonschema_desc:"File path to write"`
	Content string `json:"content" jsonschema:"required" jsonschema_desc:"Content to write to the file"`
}

func NewWriteTool() chat.Tool {
	return chat.NewTool(
		"write",
		"Create a new file or replace the entire content of an existing file. Missing parent directories are created. Writing an empty content truncates the file to zero length. For surgical edits to existing files, prefer edit instead. A symlink is followed to its target, so writing to a link updates the file it points at rather than replacing the link.",
	).
		WithSchema(chat.MustGenerateSchema(WriteInput{})).
		WithExecute(chat.TypedExecute(executeWrite)).
		Build()
}

// executeWrite writes a file, creating it and any missing parent directory
// when they are not there.
//
// The write itself is internal/atomicfile's: the new content goes to a sibling
// temp file that is renamed over the target, so a failed or interrupted write on
// that route cannot leave a half-written file where a complete one used to be,
// and a reader outside this process cannot catch the file truncated. os.WriteFile
// truncated the target up front, which meant a crash or a full disk destroyed the
// original — the very risk edit guards against.
//
// That package also owns the rules this tool used to spell out here: an existing
// file keeps its exact mode while a new one is narrowed by the umask, a writable
// file inside a read-only directory still gets written, and a symlink that can be
// followed is written through instead of replaced. The second one is why this tool
// calls WriteBestEffort rather than Write: the tool's promise is "write the file
// the model named", and refusing because the *directory* is read-only would remove
// a capability the user already had (their alternative is a shell command, not a
// safer write). The fallback it uses is not atomic, which is what
// internal/atomicfile documents; AlayaCore's own config files call Write and fail
// loudly instead.
func executeWrite(ctx context.Context, args WriteInput) ([]chat.ContentPart, error) {
	if args.Path == "" {
		return nil, fmt.Errorf("path is required")
	}

	// The deadline this call runs under, and the limit that is in force.
	callCtx, releaseDeadline, limit := BoundCall(ctx)
	defer releaseDeadline()

	// A canceled call writes nothing: the tool is one write, and the caller
	// asked for it to stop. Checked before anything is resolved or created, and
	// again once the mutation lock is held — waiting for it is the only step
	// here that can take long enough for a cancel to arrive in between (an
	// edit holds it while it does its own read-rewrite-rename).
	if err := stoppedBy(callCtx, limit); err != nil {
		return nil, err
	}

	// Serialize against other in-process file mutations (notably edit) so
	// a concurrent write cannot interleave with an edit's read-rewrite-rename.
	// See fileMutationMu.
	fileMutationMu.Lock()
	defer fileMutationMu.Unlock()
	if err := stoppedBy(callCtx, limit); err != nil {
		return nil, err
	}

	// Made absolute rather than left as the caller wrote it: the temp file this
	// tool picks is a path the tool chose, and its name reaches the model inside
	// the IO errors atomicfile.WriteBestEffort returns. One form across the whole
	// create-write-rename also means nothing can reinterpret the path
	// mid-operation. Writing through a symlink to the file it points at is
	// atomicfile's doing (see atomicfile.Resolve); a link that cannot be followed
	// is refused before anything is written.
	target := args.Path
	if abs, absErr := filepath.Abs(target); absErr == nil {
		target = abs
	}

	// The path is resolved here as well as inside the write, for the diagnosis: a
	// path below a link that points nowhere would otherwise fail inside MkdirAll as
	// "mkdir …: file exists" — a collision that is not happening, naming the wrong
	// thing. The write resolves again because its own temp file has to be the
	// target's sibling; this call is only to refuse early with the right reason.
	if _, resolveErr := atomicfile.Resolve(target); resolveErr != nil {
		return nil, fmt.Errorf("cannot write %s: %w", target, resolveErr)
	}

	// The model names a file, not the tree above it, so a directory that does not
	// exist yet is a normal request here — not the caller bug internal/atomicfile
	// reports to the writers that own their directory. MkdirAll is a no-op when it
	// is already there and tolerates a concurrent creation, so nothing is checked
	// first; the accepted cost is that a typo'd path grows a tree instead of
	// failing, which is why the tool description says directories are created.
	if mkErr := os.MkdirAll(filepath.Dir(target), defaultDirMode); mkErr != nil {
		return nil, fmt.Errorf("cannot write %s: %w", target, mkErr)
	}

	inPlace, err := atomicfile.WriteBestEffort(target, []byte(args.Content), defaultWriteMode)
	if err != nil {
		return nil, err
	}

	// Say when the write was not atomic. The fallback is taken only when the
	// directory cannot hold a temp file, and the caller — the model, and the user
	// reading the transcript — must not believe it got the guarantee it did not.
	msg := "File written successfully"
	if inPlace {
		msg += " (in place: the directory is not writable, so this write was not atomic)"
	}
	return []chat.ContentPart{&chat.TextPart{Text: msg}}, nil
}
