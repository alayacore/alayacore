package terminal

import (
	"strings"
	"testing"
)

// TestUnfoldedToolBodyNameLine pins the unfolded tool body's first line: the
// muted tool name plus its single-line parameters (read/write/edit inline the
// block's first line; generic tools inline the JSON; shell puts its workdir
// annotation beside the name and keeps the command below). The window's own
// line carries the label column and the timestamp, not the tool name.
func TestUnfoldedToolBodyNameLine(t *testing.T) {
	styles := DefaultStyles()
	open := func(name, args string) string {
		display := GetHandler(name).FormatCall([]byte(args))
		wb := NewWindowBuffer(100, styles)
		wb.handleToolCall("t1", name, display, 0)
		wb.ToggleFold(0) // arrive folded; open
		pinCreatedAt(wb)
		return wb.GetAll(-1, false)
	}

	cases := []struct {
		name   string
		args   string
		head   string
		body   []string // rows after the head, when exact and short
		styled []string // rows expected to carry diff colors
		plain  []string // rows expected plain (no SGR)
	}{
		{
			name: "shell", args: `{"command":"ls -la"}`,
			head: "shell", body: []string{"ls -la"}, plain: []string{"ls -la"},
		},
		{
			name: "shell", args: `{"command":"ls -la","workdir":"/tmp"}`,
			head: "shell workdir = /tmp", body: []string{"ls -la"}, plain: []string{"ls -la"},
		},
		{
			name: "read", args: `{"path":"/tmp/x.go","start-line":1,"num-lines":20}`,
			head: "read /tmp/x.go, start = 1, count = 20",
		},
		{
			name: "write", args: `{"path":"/tmp/x.md","content":"hello\nworld"}`,
			head: "write /tmp/x.md", body: []string{"hello", "world"}, plain: []string{"hello", "world"},
		},
		{
			name: "edit", args: `{"path":"/tmp/x.go","old-string":"a\nb","new-string":"a\nc"}`,
			head: "edit /tmp/x.go", styled: []string{"- b", "+ c"},
		},
		{
			name: "mcp_tool", args: `{"foo":1}`,
			head: `mcp_tool {"foo":1}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name+"/"+tc.head, func(t *testing.T) {
			rendered := open(tc.name, tc.args)
			plain := stripANSI(rendered)
			rows := strings.Split(plain, "\n")
			if len(rows) == 0 {
				t.Fatal("no rows rendered")
			}
			// The header is the shared label-column + timestamp row; no name.
			if strings.Contains(rows[0], tc.name) {
				t.Errorf("header must not carry the tool name: %q", rows[0])
			}
			headRow, ok := rowFor(rendered, tc.head)
			if !ok {
				t.Fatalf("no row holding the name line %q:\n%q", tc.head, plain)
			}
			if want := styles.System.Render(tc.head); headRow != want {
				t.Errorf("name line should be muted:\n  got:  %q\n  want: %q", headRow, want)
			}
			for _, want := range tc.body {
				if _, ok := rowFor(plain, want); !ok {
					t.Errorf("missing body row %q in:\n%q", want, plain)
				}
			}
			for _, want := range tc.plain {
				row, ok := rowFor(rendered, want)
				if !ok {
					t.Fatalf("missing body row %q in:\n%q", want, plain)
				}
				if strings.Contains(row, "\x1b[") {
					t.Errorf("body row %q should be plain, got %q", want, row)
				}
			}
			for _, want := range tc.styled {
				row, ok := rowFor(rendered, want)
				if !ok {
					t.Fatalf("missing diff row %q in:\n%q", want, plain)
				}
				if !strings.Contains(row, "\x1b[") {
					t.Errorf("diff row %q should carry its color, got %q", want, row)
				}
			}
		})
	}
}
