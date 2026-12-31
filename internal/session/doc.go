// Package session provides the core session management for AlayaCore: the
// session layer between the adapters and the model provider.
//
// Conversation history is a flat, ordered slice of ContentPart, each with a
// stable ID matching the frame history ID sent to the adapter, so an adapter
// can reference one block by ID (":save 5") with no secondary index. Each part
// carries its own Role, so provider conversion groups consecutive same-role
// parts into API messages on the fly.
//
// A prompt that arrives while a task runs is spliced into that task at its next
// step boundary instead of being refused (session_steering.go).
//
// Which goroutine owns which state, how the active model is resolved, and the
// frame vocabulary are documented where the adapters and the CLI can see them
// too, so they are not restated here: docs/architecture.md ("Session Layer",
// "Session Persistence"), docs/configuration.md ("Model Selection Priority")
// and docs/development-principles.md.
//
// One thing that is this package's own: frame history IDs are a stream concern
// only. The session file stores none, and loading re-issues them 1..N in file
// order.
package session
