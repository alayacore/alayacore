package tools

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/alayacore/alayacore/internal/atomicfile"
	"github.com/alayacore/alayacore/internal/chat"
)

// EditInput represents the input for the edit tool
type EditInput struct {
	Path      string `json:"path" jsonschema:"required" jsonschema_desc:"File path to edit"`
	OldString string `json:"old-string" jsonschema:"required" jsonschema_desc:"Text to find and replace. Matched exactly, byte for byte, including all whitespace and indentation."`
	NewString string `json:"new-string" jsonschema:"required" jsonschema_desc:"Replacement text"`
}

// NewEditTool creates a tool for editing files using search/replace
func NewEditTool() chat.Tool {
	return chat.NewTool(
		"edit",
		`Apply a string replacement to a file (not regex). old-string is matched exactly, byte for byte, including all whitespace and indentation. If old-string appears multiple times, the edit fails. A symlink is followed to its target, so editing a link updates the file it points at rather than replacing the link.`,
	).
		WithSchema(chat.MustGenerateSchema(EditInput{})).
		WithExecute(chat.TypedExecute(executeEdit)).
		Build()
}

// ============================================================================
// editSession — atomic file edit lifecycle
// ============================================================================

// editSession manages the lifecycle of an atomic search-and-replace edit.
// It owns the source file handle and the temporary file, ensuring cleanup
// via a single Close() call regardless of success or failure.
//
// Usage:
//
//	session, err := newEditSession(path)
//	if err != nil { ... }
//	defer session.Close()
//
//	editor := newStreamEditor(oldStr, newStr)
//	for { _, err := editor.processChunk(session, session); err != nil { ... } }
//	if err = editor.flushRemaining(session); err != nil { ... }
//
//	return session.commit()  // renames temp → source; Close() skips removal
type editSession struct {
	srcPath   string
	srcFile   *os.File
	tempFile  *os.File
	tempPath  string
	fileInfo  os.FileInfo
	committed bool // set by commit() to preserve temp file through Close()
}

// newEditSession opens the source file and creates a temp file in the same
// directory (to avoid cross-device rename errors). The rename target is the
// resolved path, so editing a symlinked file updates the file rather than
// replacing the link (see atomicfile.Resolve).
//
// The target is made absolute: the temp file beside it is a path this tool
// chose, and its name reaches the model inside the IO errors commit() reports,
// where a relative form would be the one path in the tool that does not say
// where it is. Pinning both paths to one form also means the read-rewrite-rename
// cycle cannot have them reinterpreted between steps.
func newEditSession(path string) (*editSession, error) {
	target, err := atomicfile.Resolve(path)
	if err != nil {
		// A link that cannot be followed arrives here as that condition, not as a
		// missing path: the link is there, and edit has nothing to fall back
		// to — it can only edit what exists, where write would create the
		// target. Saying "not found" about a path the model can see would send it
		// back to the same path.
		return nil, fmt.Errorf("cannot edit %s: %w", path, err)
	}
	if abs, absErr := filepath.Abs(target); absErr == nil {
		target = abs
	}

	srcFile, err := os.Open(target)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("file not found: %s", path)
		}
		return nil, err
	}

	fileInfo, err := srcFile.Stat()
	if err != nil {
		srcFile.Close()
		return nil, fmt.Errorf("failed to get file info: %w", err)
	}

	dir := filepath.Dir(target)
	tempFile, err := os.CreateTemp(dir, tempFilePattern(filepath.Base(target), "edit"))
	if err != nil {
		srcFile.Close()
		// Same shape as atomicfile's: the directory is what this is about. The
		// source file is open and readable — the edit cannot be staged beside it,
		// and none of it has been applied.
		return nil, fmt.Errorf("cannot edit %s: cannot create a temporary file in its directory: %w; the file is unchanged", target, err)
	}

	return &editSession{
		srcPath:  target,
		srcFile:  srcFile,
		tempFile: tempFile,
		tempPath: tempFile.Name(),
		fileInfo: fileInfo,
	}, nil
}

// Close releases all resources. If the edit was not committed (via
// commit), the temporary file is removed. Idempotent — safe to call
// multiple times.
func (s *editSession) Close() {
	if s.srcFile != nil {
		s.srcFile.Close()
		s.srcFile = nil
	}
	if s.tempFile != nil {
		s.tempFile.Close()
		s.tempFile = nil
	}
	if !s.committed && s.tempPath != "" {
		os.Remove(s.tempPath)
		s.tempPath = ""
	}
}

func (s *editSession) Read(p []byte) (int, error) {
	return s.srcFile.Read(p)
}

func (s *editSession) Write(p []byte) (int, error) {
	if s.tempFile == nil {
		return 0, fmt.Errorf("temp file already closed")
	}
	return s.tempFile.Write(p)
}

// commit finalizes the edit by atomically renaming the temp file over the
// source. After a successful commit, Close() will not remove the temp file
// (it no longer exists at its original path).
//
// The commit itself — the source's mode, the flush, the close, the rename, and
// the order they must keep — is atomicfile.Commit's, which write goes
// through as well. Only the source's own handle is this tool's business: on
// Windows the rename fails if the target still has one open, and everything that
// had to be read has been read by now.
func (s *editSession) commit() error {
	if err := s.srcFile.Close(); err != nil {
		return fmt.Errorf("failed to close source file: %w", err)
	}
	s.srcFile = nil

	// The mode on the temp file is the source's, not CreateTemp's 0600: the edit
	// must not be the thing that makes a script stop running.
	err := atomicfile.Commit(s.tempFile, s.srcPath, s.fileInfo.Mode())
	s.tempFile = nil // Commit closed it, or closed it before reporting
	if err != nil {
		return err
	}
	s.committed = true

	return nil
}

// ============================================================================
// streamEditor — streaming search and replace
// ============================================================================

// streamEditor handles streaming search and replace on a file.
// It reads from an io.Reader and writes to an io.Writer, making it
// testable without real files.
type streamEditor struct {
	oldBytes    []byte
	newBytes    []byte
	buffer      []byte
	chunk       []byte
	occurrences int
}

// maxEditBufferCapacity caps the stream editor's initial buffer
// pre-allocation. The capacity is only a hint — append grows the buffer as
// needed, so correctness is unaffected by the cap — but without it a huge
// LLM-supplied old-string would allocate 2× its length up front (a
// proportional allocation, a minor DoS surface).
const maxEditBufferCapacity = 1 << 20 // 1MB

func newStreamEditor(oldString, newString string) *streamEditor {
	const chunkSize = 4096
	oldBytes := []byte(oldString)
	capacity := len(oldBytes)*2 + chunkSize
	if capacity > maxEditBufferCapacity {
		capacity = maxEditBufferCapacity
	}
	return &streamEditor{
		oldBytes: oldBytes,
		newBytes: []byte(newString),
		buffer:   make([]byte, 0, capacity),
		chunk:    make([]byte, chunkSize),
	}
}

// processChunk reads and processes a chunk, writing to dst.
// Returns (done, error). done is true when the source is fully consumed.
func (se *streamEditor) processChunk(src io.Reader, dst io.Writer) (bool, error) {
	n, err := src.Read(se.chunk)
	if err != nil && !errors.Is(err, io.EOF) {
		return false, fmt.Errorf("failed to read file: %w", err)
	}

	se.buffer = append(se.buffer, se.chunk[:n]...)

	// Search for old-string in buffer
	for {
		idx := bytes.Index(se.buffer, se.oldBytes)
		if idx == -1 {
			break
		}

		se.occurrences++
		if se.occurrences > 1 {
			return false, fmt.Errorf("old-string found multiple times in file. Include more surrounding context to make it unique, or use a different portion of text")
		}

		if _, err = dst.Write(se.buffer[:idx]); err != nil {
			return false, fmt.Errorf("failed to write to temp file: %w", err)
		}
		if _, err = dst.Write(se.newBytes); err != nil {
			return false, fmt.Errorf("failed to write to temp file: %w", err)
		}
		se.buffer = se.buffer[idx+len(se.oldBytes):]
	}

	// Keep enough data in buffer to handle matches spanning chunks
	if len(se.buffer) > len(se.oldBytes) {
		writeLen := len(se.buffer) - len(se.oldBytes)
		if _, err = dst.Write(se.buffer[:writeLen]); err != nil {
			return false, fmt.Errorf("failed to write to temp file: %w", err)
		}
		se.buffer = se.buffer[writeLen:]
	}

	return errors.Is(err, io.EOF), nil
}

// flushRemaining writes any remaining buffer content.
func (se *streamEditor) flushRemaining(dst io.Writer) error {
	if len(se.buffer) > 0 {
		if _, err := dst.Write(se.buffer); err != nil {
			return fmt.Errorf("failed to write to temp file: %w", err)
		}
	}
	return nil
}

// hasOccurrences returns true if the old-string was found (exactly once).
func (se *streamEditor) hasOccurrences() bool {
	return se.occurrences > 0
}

// ============================================================================
// executeEdit — tool entry point
// ============================================================================

func validateEditInput(args EditInput) (string, error) {
	if args.Path == "" {
		return "", fmt.Errorf("path is required")
	}
	if args.OldString == "" {
		return "", fmt.Errorf("old-string is required")
	}
	if args.OldString == args.NewString {
		return "", fmt.Errorf("old-string and new-string are identical — no changes would be made. If you intended to modify the file, make sure new-string is different from old-string")
	}
	return args.Path, nil
}

func executeEdit(ctx context.Context, args EditInput) ([]chat.ContentPart, error) {
	path, err := validateEditInput(args)
	if err != nil {
		return nil, err
	}

	// The deadline this call runs under, and the limit that is in force.
	callCtx, releaseDeadline, limit := BoundCall(ctx)
	defer releaseDeadline()

	// Serialize against other in-process file mutations so a model that emits
	// two edits for the same file in one step cannot lose one to the other's
	// rename. Held from before the read to after the commit — see
	// fileMutationMu.
	fileMutationMu.Lock()
	defer fileMutationMu.Unlock()

	session, err := newEditSession(path)
	if err != nil {
		return nil, err
	}
	defer session.Close()

	editor := newStreamEditor(args.OldString, args.NewString)

	for {
		select {
		case <-callCtx.Done():
			return nil, stoppedBy(callCtx, limit)
		default:
		}

		done, pErr := editor.processChunk(session, session)
		if pErr != nil {
			return nil, pErr
		}
		if done {
			break
		}
	}

	if err = editor.flushRemaining(session); err != nil {
		return nil, err
	}

	if !editor.hasOccurrences() {
		return nil, fmt.Errorf(
			"old-string not found in the file. It must match exactly, every byte including whitespace — read the file and copy the text from what the read returned")
	}

	if err := session.commit(); err != nil {
		return nil, err
	}

	return []chat.ContentPart{&chat.TextPart{Text: "File edited successfully"}}, nil
}
