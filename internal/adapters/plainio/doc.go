// Package plainio provides a plain stdin/stdout adapter for AlayaCore: prompts
// arrive as lines on stdin, and the session transcript leaves on stdout.
// Activate with the --plainio flag.
//
// No terminal feature is used — no ANSI, no alternate screen, no TUI. stdin's
// TTY-ness is consulted for exactly one decision, the MCP OAuth fallback: a
// terminal can still answer a server by hand with :mcp-authorize, a pipe cannot,
// so on a pipe the server is declined and initialization settles without it.
//
// The contract this mode promises — input rules, the output layout, exit codes,
// Ctrl-C, and the MCP flow — is docs/plainio.md's subject, stated once there.
// This mode is a sibling of terseio, not a variant of it: see
// docs/internal/adapter-architecture.md → "Siblings, not variants".
package plainio
