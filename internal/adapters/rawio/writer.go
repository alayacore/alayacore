package rawio

import (
	"io"
	"sync"
)

// lockedWriter serializes writes so each frame reaches stdout atomically.
//
// A single write on a pipe is only atomic up to PIPE_BUF (4096 bytes), and a
// frame larger than that — base64 media, a large tool result — can be split
// mid-frame, which leaves the controlling process a frame neither side can
// parse.
//
// The session does not need this today: it has one writer once started (its
// writeLoop), so nothing else reaches the writer this wraps. What the mutex
// buys is that the guarantee does not depend on that staying true — the cost of
// being wrong here is a corrupted stream, and the cost of the mutex is one
// uncontended lock per frame.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

// Write writes p to the underlying writer under lock.
func (lw *lockedWriter) Write(p []byte) (int, error) {
	lw.mu.Lock()
	defer lw.mu.Unlock()
	return lw.w.Write(p)
}
