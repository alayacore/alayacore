package chat

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"
)

// TestACutStepLeavesNoPreviewAfterTheSettlement: a step that ends on a cancel
// does not wait for its calls, so a call can still be running when the step
// settles it. Its result is then dropped by the emitter's claim; this is the
// same rule for its previews.
//
// Without it the two operations drift apart, and the drift is visible: a preview
// arriving after the settlement overwrites the sentence that answered the call
// with a fragment of the output the step had given up on. The screen ends up
// showing a tool marked as stopped, explaining itself with a line of whatever it
// was printing last — which is neither the reason it stopped nor what it
// produced.
//
// The tool below is the shape the shell tool really has: executeShellStreaming
// flushes its final preview after cmd.Wait() returns, and on a cancel that is
// after the process was killed but while the call's goroutine is still running.
// It ignores the context because a command being killed is not interruptible at
// the point where the flush happens.
func TestACutStepLeavesNoPreviewAfterTheSettlement(t *testing.T) {
	release := make(chan struct{})
	working := make(chan struct{})

	var mu sync.Mutex
	var order []string
	record := func(s string) {
		mu.Lock()
		defer mu.Unlock()
		order = append(order, s)
	}

	tool := Tool{
		Definition: ToolDefinition{Name: "stuck", Schema: json.RawMessage(`{"type":"object"}`)},
		ExecuteStreaming: func(_ context.Context, _ json.RawMessage, onDelta func(string)) ([]ContentPart, error) {
			onDelta("working")
			close(working)
			<-release // the step is settled by now
			onDelta("LATE-PREVIEW")
			return []ContentPart{&TextPart{Text: "done"}}, nil
		},
	}

	loop := NewLoop(LoopConfig{
		// emits call_1 → "stuck", then hangs
		Tools:    []Tool{tool},
		MaxSteps: 3,
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := loop.Run(ctx, Model{Provider: &callThenHangProvider{}}, []ContentPart{
			&TextPart{Text: "go", ContentPartMeta: ContentPartMeta{Role: RoleUser}},
		}, func(ev Event) error {
			switch e := ev.(type) {
			case ToolPreview:
				record("preview:" + e.Text)
			case ToolResult:
				record("result:" + e.CallID)
			}
			return nil
		}, nil)
		done <- err
	}()

	select {
	case <-working:
	case <-time.After(5 * time.Second):
		t.Fatal("the call never reported a preview — the test would prove nothing")
	}

	cancel()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after the cancel")
	}

	// The settlement is what answered the call. Without it the assertion below
	// would pass for the wrong reason — nothing raised at all.
	mu.Lock()
	settled := false
	for _, s := range order {
		if s == "result:call_1" {
			settled = true
		}
	}
	mu.Unlock()

	if !settled {
		t.Fatalf("the step never settled call_1; events so far: %v", order)
	}

	// Let the call finish anyway, as a killed command does. Everything it raises
	// from here on is read back out of order afterwards, not out of a snapshot
	// taken before this point — a snapshot would miss the very frames under test.
	close(release)
	time.Sleep(300 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	recorded := append([]string(nil), order...)

	// The late preview specifically, named rather than left to a sweep: it is
	// the frame that overwrites the settlement on screen.
	for _, s := range recorded {
		if s == "preview:LATE-PREVIEW" {
			t.Errorf("the late preview was raised — a step that settled a call must have the last word on its window (events: %v)", recorded)
		}
	}

	// And nothing at all after the settlement, whichever operation raised it.
	for i, s := range recorded {
		if s != "result:call_1" {
			continue
		}
		if len(recorded) > i+1 {
			t.Errorf("frames were raised after the settlement answered call_1: %v (events: %v)", recorded[i+1:], recorded)
		}
		break
	}
}
