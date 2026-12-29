package tools

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/chat"
)

func TestReadFull(t *testing.T) {
	tmpDir := t.TempDir()
	tmpFile := filepath.Join(tmpDir, "test.txt")
	content := "line1\nline2\nline3\n"
	if err := os.WriteFile(tmpFile, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	tool := NewReadTool()
	input := ReadInput{Path: tmpFile}
	inputJSON, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	result, err := tool.Execute(context.Background(), inputJSON)
	if err != nil {
		t.Fatal(err)
	}

	text := extractFirstText(result)
	if text != content {
		t.Errorf("expected %q, got %q", content, text)
	}
}

// TestReadFullLargerThanSniffBuffer verifies the full-read path on a
// text file larger than the 512-byte media sniff window: sniffMedia reads
// the first 512 bytes and must rewind the shared handle before the full
// read — otherwise the output would start at byte 512.
func TestReadFullLargerThanSniffBuffer(t *testing.T) {
	tmpDir := t.TempDir()
	tmpFile := filepath.Join(tmpDir, "big.txt")
	var content string
	for i := 0; i < 2000; i++ {
		content += "x"
	}
	content += "\nEND\n"
	if err := os.WriteFile(tmpFile, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	tool := NewReadTool()
	input := ReadInput{Path: tmpFile}
	inputJSON, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	result, err := tool.Execute(context.Background(), inputJSON)
	if err != nil {
		t.Fatal(err)
	}

	text := extractFirstText(result)
	if text != content {
		t.Fatalf("full read of a >512-byte file = %d bytes, want %d — the handle was not rewound after sniffing", len(text), len(content))
	}
	if !strings.HasPrefix(text, "x") || !strings.HasSuffix(text, "END\n") {
		t.Fatalf("output does not span the whole file: %.60q…", text)
	}
}

func TestReadWithLineRange(t *testing.T) {
	tmpDir := t.TempDir()
	tmpFile := filepath.Join(tmpDir, "test.txt")
	var content string
	for i := 1; i <= 100; i++ {
		content += "line" + itoa(i) + "\n"
	}
	if err := os.WriteFile(tmpFile, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	tool := NewReadTool()

	tests := []struct {
		name      string
		input     ReadInput
		wantLines []string
		wantError bool
		errorMsg  string
	}{
		{
			name:      "read 6 lines from line 5",
			input:     ReadInput{Path: tmpFile, StartLine: 5, NumLines: 6},
			wantLines: []string{"line5", "line6", "line7", "line8", "line9", "line10"},
		},
		{
			name:      "read first line",
			input:     ReadInput{Path: tmpFile, StartLine: 1, NumLines: 1},
			wantLines: []string{"line1"},
		},
		{
			name:      "read last line",
			input:     ReadInput{Path: tmpFile, StartLine: 100, NumLines: 1},
			wantLines: []string{"line100"},
		},
		{
			name:      "read from line to end",
			input:     ReadInput{Path: tmpFile, StartLine: 98},
			wantLines: []string{"line98", "line99", "line100"},
		},
		{
			name:      "read first 3 lines",
			input:     ReadInput{Path: tmpFile, NumLines: 3},
			wantLines: []string{"line1", "line2", "line3"},
		},
		{
			name:      "invalid negative start-line",
			input:     ReadInput{Path: tmpFile, StartLine: -1},
			wantError: true,
			errorMsg:  "start-line must be >= 0",
		},
		{
			name:      "invalid negative num-lines",
			input:     ReadInput{Path: tmpFile, NumLines: -1},
			wantError: true,
			errorMsg:  "num-lines must be >= 0",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inputJSON, err := json.Marshal(tt.input)
			if err != nil {
				t.Fatal(err)
			}
			result, err := tool.Execute(context.Background(), inputJSON)

			if tt.wantError {
				if err == nil {
					t.Errorf("expected error, got success: %v", result)
					return
				}
				if !strings.Contains(err.Error(), tt.errorMsg) {
					t.Errorf("expected error containing %q, got %q", tt.errorMsg, err.Error())
				}
				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			text := extractFirstText(result)
			expected := strings.Join(tt.wantLines, "\n")
			if text != expected {
				t.Errorf("expected %q, got %q", expected, text)
			}
		})
	}
}

func TestReadTooLarge(t *testing.T) {
	tmpDir := t.TempDir()
	tmpFile := filepath.Join(tmpDir, "large.txt")
	largeContent := make([]byte, maxToolTextBytes+1)
	for i := range largeContent {
		largeContent[i] = 'x'
	}
	if err := os.WriteFile(tmpFile, largeContent, 0644); err != nil {
		t.Fatal(err)
	}

	tool := NewReadTool()
	input := ReadInput{Path: tmpFile}
	inputJSON, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	result, err := tool.Execute(context.Background(), inputJSON)
	if err != nil {
		t.Fatal(err)
	}

	text := extractFirstText(result)
	if !strings.Contains(text, "[Lines 1-") {
		t.Errorf("expected truncation header, got %q", text[:100])
	}
	if !strings.Contains(text, "of ") {
		t.Errorf("expected 'of' in truncation header, got %q", text[:100])
	}
}

func TestReadMediaTooLarge(t *testing.T) {
	tmpDir := t.TempDir()
	tmpFile := filepath.Join(tmpDir, "big.jpg")
	// JPEG SOI magic bytes at the start so both extension and content
	// sniffing agree the file is media; the rest is binary filler.
	largeContent := make([]byte, MaxMediaBytes+1)
	copy(largeContent, []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10})
	for i := 6; i < len(largeContent); i++ {
		largeContent[i] = 0xFF
	}
	if err := os.WriteFile(tmpFile, largeContent, 0644); err != nil {
		t.Fatal(err)
	}

	tool := NewReadTool()
	input := ReadInput{Path: tmpFile}
	inputJSON, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	result, err := tool.Execute(context.Background(), inputJSON)
	if err != nil {
		t.Fatal(err)
	}

	// The oversized media file must not be loaded into memory; the caller
	// gets an informative text message instead.
	text := extractFirstText(result)
	for _, want := range []string{"media limit", "NOT delivered", "shell"} {
		if !strings.Contains(text, want) {
			t.Errorf("expected the size-limit message to say %q, got %q", want, text)
		}
	}
	// The path is the caller's own, so it is reported as given: a basename only
	// would leave the model unable to name the file it has to shrink, which is
	// the whole next step the message asks for.
	if !strings.Contains(text, tmpFile) {
		t.Errorf("size-limit message should name %q, got %q", tmpFile, text)
	}
	if len(result) != 1 {
		t.Errorf("expected a single text part, got %d parts", len(result))
	}
}

// TestReadMediaSmall pins what a media read returns: the media part and nothing
// else. No text part naming the path and size rides beside it — the path is in
// the call the model made, the mime type is in the data URI, and each layer that
// has to say something about the media (the terminal adapter's label, a
// provider's promotion note or not-delivered note) says it in its own words. See
// readMediaFile for the reasoning.
func TestReadMediaSmall(t *testing.T) {
	tmpDir := t.TempDir()
	tmpFile := filepath.Join(tmpDir, "small.jpg")
	// JPEG-ish signature bytes; small enough to embed as a data URI.
	content := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F'}
	if err := os.WriteFile(tmpFile, content, 0644); err != nil {
		t.Fatal(err)
	}

	tool := NewReadTool()
	input := ReadInput{Path: tmpFile}
	inputJSON, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	result, err := tool.Execute(context.Background(), inputJSON)
	if err != nil {
		t.Fatal(err)
	}

	if len(result) != 1 {
		t.Fatalf("expected the media part alone, got %d parts: %#v", len(result), result)
	}
	img, ok := result[0].(*chat.ImagePart)
	if !ok {
		t.Fatalf("expected ImagePart, got %T", result[0])
	}
	if !strings.HasPrefix(img.URI, "data:image/jpeg;base64,") {
		t.Errorf("expected JPEG data URI, got %q", img.URI)
	}
	if !strings.Contains(img.URI, base64.StdEncoding.EncodeToString(content)) {
		t.Errorf("the data URI does not carry the file's bytes: %q", img.URI)
	}
}

func TestReadLargeWithLineRange(t *testing.T) {
	tmpDir := t.TempDir()
	tmpFile := filepath.Join(tmpDir, "large.txt")

	f, err := os.Create(tmpFile)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("first line\n")
	for i := 0; i < 100000; i++ {
		_, _ = f.WriteString("x")
	}
	_, _ = f.WriteString("\nthird line\n")
	f.Close()

	tool := NewReadTool()

	input := ReadInput{Path: tmpFile, StartLine: 1, NumLines: 1}
	inputJSON, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	result, err := tool.Execute(context.Background(), inputJSON)
	if err != nil {
		t.Fatal(err)
	}

	text := extractFirstText(result)
	if text != "first line" {
		t.Errorf("expected 'first line', got %q", text)
	}

	input = ReadInput{Path: tmpFile, StartLine: 3, NumLines: 1}
	inputJSON, err = json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	result, err = tool.Execute(context.Background(), inputJSON)
	if err != nil {
		t.Fatal(err)
	}

	text = extractFirstText(result)
	if text != "third line" {
		t.Errorf("expected 'third line', got %q", text)
	}
}

// A range read is the documented way to read more of a file than one reply can
// hold, so it pages — it does not opt out of the text budget. Naming a start
// line used to be the cheapest way around it, and one mis-specified range put an
// arbitrarily large file into the context and into memory at once.
//
// The second half is what makes paging usable: the header names the next
// start-line, and reading from it continues exactly where the previous reply
// stopped — no gap and no second copy of a line. A header that named the wrong
// number would be the same bug in a quieter shape.
func TestReadRangePagesAtTheTextBudget(t *testing.T) {
	const lineCount = 6000 // 11 bytes each: over the budget, and two pages

	line := func(i int) string {
		s := itoa(i)
		return "line-" + strings.Repeat("0", 5-len(s)) + s
	}

	var content strings.Builder
	for i := 1; i <= lineCount; i++ {
		content.WriteString(line(i) + "\n")
	}
	if content.Len() <= maxToolTextBytes {
		t.Fatalf("fixture is %d bytes, not over the %d budget", content.Len(), maxToolTextBytes)
	}

	tmpFile := filepath.Join(t.TempDir(), "pages.txt")
	if err := os.WriteFile(tmpFile, []byte(content.String()), 0644); err != nil {
		t.Fatal(err)
	}

	first, err := readText(t, ReadInput{Path: tmpFile, StartLine: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(first) > maxToolTextBytes+512 {
		t.Errorf("a range read returned %d bytes for a %d byte budget", len(first), maxToolTextBytes)
	}

	const cutAt = "the read stopped at the 64KB text budget; pass start-line="
	idx := strings.Index(first, cutAt)
	if idx < 0 {
		t.Fatalf("range read did not say the budget cut it: %.200q…", first)
	}
	var next int
	if _, err := fmt.Sscanf(first[idx+len(cutAt):], "%d", &next); err != nil {
		t.Fatalf("the cut header names no usable start-line: %.200q…", first)
	}
	if next < 2 || next > lineCount {
		t.Fatalf("the cut header says start-line=%d, which is not a line of this file", next)
	}
	// The line before the cut is the last one shown, so nothing was skipped.
	// The joined text ends on that line without a trailing newline.
	if want := line(next - 1); !strings.HasSuffix(first, "\n"+want) {
		t.Errorf("page 1 does not end on %s, the line before the cut: %.60q…", want, first[max(0, len(first)-60):])
	}

	second, err := readText(t, ReadInput{Path: tmpFile, StartLine: next})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(second, line(next)+"\n") {
		t.Errorf("page 2 starts with %.40q, want %s — the header and the read disagree about where to continue", second, line(next))
	}
	if !strings.HasSuffix(second, line(lineCount)) {
		t.Errorf("page 2 does not reach the end of the file: %.40q…", second)
	}
}

func TestReadNotFound(t *testing.T) {
	tool := NewReadTool()
	input := ReadInput{Path: "/nonexistent/file.txt"}
	inputJSON, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	_, err = tool.Execute(context.Background(), inputJSON)
	if err == nil {
		t.Errorf("expected error for nonexistent file")
	}
}

func TestReadBinary(t *testing.T) {
	tmpDir := t.TempDir()

	tests := []struct {
		name    string
		content []byte
	}{
		{
			name:    "text file",
			content: []byte("Hello, world!\nThis is text.\n"),
		},
		{
			name:    "binary with null bytes",
			content: []byte{0x00, 0x01, 0x02, 0x03, 'H', 'e', 'l', 'l', 'o'},
		},
		{
			name:    "PNG header",
			content: []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A, 0x00, 0x00},
		},
		{
			name:    "UTF-8 text with special chars",
			content: []byte("Hello 世界\nПривет мир\n🎉\n"),
		},
		{
			name:    "empty file",
			content: []byte{},
		},
		{
			name:    "code file",
			content: []byte("package main\n\nfunc main() {\n\tprintln(\"hello\")\n}\n"),
		},
	}

	tool := NewReadTool()

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpFile := filepath.Join(tmpDir, tt.name+".bin")
			if err := os.WriteFile(tmpFile, tt.content, 0644); err != nil {
				t.Fatal(err)
			}

			input := ReadInput{Path: tmpFile}
			inputJSON, err := json.Marshal(input)
			if err != nil {
				t.Fatal(err)
			}
			result, err := tool.Execute(context.Background(), inputJSON)
			if err != nil {
				t.Fatal(err)
			}

			text := extractFirstText(result)
			if len(tt.content) == 0 && text != "" {
				t.Errorf("expected empty content for empty file, got %q", text)
			}
		})
	}
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var neg bool
	if i < 0 {
		neg = true
		i = -i
	}
	var b []byte
	for i > 0 {
		b = append([]byte{byte('0' + i%10)}, b...)
		i /= 10
	}
	if neg {
		b = append([]byte{'-'}, b...)
	}
	return string(b)
}

func extractFirstText(parts []chat.ContentPart) string {
	for _, p := range parts {
		if tp, ok := p.(*chat.TextPart); ok {
			return tp.Text
		}
	}
	return ""
}

// A dangling symlink is not a missing path: the link is there, and what is missing
// is the file it names. The OS's own "no such file or directory" about a path the
// model can see sends it back to the same path, so the condition is named — in the
// words write and edit use, since it is one condition.
func TestReadNamesADanglingSymlink(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "dangling.txt")
	target := filepath.Join(dir, "gone", "real.txt")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	_, err := executeRead(context.Background(), ReadInput{Path: link})
	if err == nil {
		t.Fatal("read accepted a link whose target does not exist")
	}
	msg := err.Error()
	if !strings.Contains(msg, "symlink") || !strings.Contains(msg, target) {
		t.Errorf("error = %q, want the condition and where it points (%q)", msg, target)
	}
}

// The diagnosis is for links only. An ordinary missing file keeps the OS's own
// words, which is what a model recovering from a wrong path needs to see.
func TestReadLeavesAPlainMissingFileToTheOS(t *testing.T) {
	_, err := executeRead(context.Background(), ReadInput{Path: filepath.Join(t.TempDir(), "gone.txt")})
	if err == nil {
		t.Fatal("read read a file that is not there")
	}
	if strings.Contains(err.Error(), "symlink") {
		t.Errorf("error = %q, want the OS's own words for a missing file", err)
	}
}

// A sniff consumes the first 512 bytes of the handle; if the handle cannot be
// rewound, continuing would read the file from the middle. The read fails with
// the reason instead (the old code dropped the seek error and returned the
// tail as if it were the whole file).
func TestSniffMediaReportsARewindFailure(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	go func() { _, _ = w.Write([]byte("hello")) }()

	if _, _, err := sniffMedia(r, "note.txt"); err == nil {
		t.Fatal("sniffMedia succeeded on a handle it could not rewind")
	} else if !strings.Contains(err.Error(), "rewind") {
		t.Errorf("err = %v, want it to name the rewind", err)
	}
}
