package tools

import "sync"

// fileMutationMu serializes every in-process access to file bytes: edit and
// write take the write lock around their whole mutation, read the read lock
// around its whole read. Why each side takes what it takes — the lost update
// between two edits, the one read-side tear a lock can prevent, and why an
// RWMutex rather than a Mutex — is docs/tool-execution.md → "Writes Exclude All
// Access, and Order Nothing".
//
// It is NOT reentrant: nothing that takes this lock may call anything else that
// takes it, in either mode.
//
// Scope is this process only. Writers outside it — another instance, an editor,
// git, a sync client — are not detected.
var fileMutationMu sync.RWMutex
