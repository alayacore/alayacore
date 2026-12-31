package chat

// What a panic inside the step's own loop means.
//
// loop_toolpanic_test.go covers the other recover, and says why it has to be a
// separate one: a tool call runs on a goroutine of its own, where callTool is the
// only recover between the panic and the process. This is streamEvents' own, and
// until now nothing asserted it — the recover making a bug in the loop the step's
// error, so the content the user watched is not taken with it.
//
// The way in is a sink that panics. The loop calls it for every block, and a
// consumer that falls over is the same event as a bug here: the step ends, the
// record keeps what streamed, and the process lives.

import (
	"context"
	"strings"
	"testing"
)

const streamedBeforeThePanic = "the answer that was being written"

// A panic in the loop must end the step, not the process, and must not take the
// fragment the consumer already has. Both halves matter and neither is implied by
// the other: without the recover the unwinding reaches the task goroutine, which
// has none, and the process dies holding nothing; with the recover but without
// the salvage the step contributes no contents, so an answer that was on screen
// is missing from the record and from every later request.
func TestStepPanicEndsTheStepNotTheProcess(t *testing.T) {
	var (
		streamed []string
		finished []ContentPart
	)
	loop := NewLoop(LoopConfig{

		MaxSteps: 3,
	})

	_, err := loop.Run(context.Background(), Model{Provider: &mockProviderWithTextAndTools{responses: []mockResponse{
		{text: streamedBeforeThePanic},
	}}}, userText(), func(ev Event) error {
		switch e := ev.(type) {
		case BlockDelta:
			streamed = append(streamed, e.Text)
		case BlockClose:
			// The fragment went out first, so this is the moment the consumer
			// already holds it and the record has not been written yet.
			panic("adapter fell over")
		case StepDone:
			finished = e.Parts
		}
		return nil
	}, nil)

	if err == nil {
		t.Fatal("Run error = nil, want the panic reported as the step's failure")
	}
	// The value says what broke and the stack says where; the stack is in the
	// error because recovering is what would otherwise hide it.
	for _, want := range []string{"panic while streaming the step", "adapter fell over", "goroutine"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %v, want it to contain %q", err, want)
		}
	}

	if len(streamed) != 1 || streamed[0] != streamedBeforeThePanic {
		t.Fatalf("streamed = %q, want the fragment that preceded the panic", streamed)
	}
	// The salvage is what makes the fragment more than a frame: the step's record
	// is built from the assembler on the way out, so what was on screen is what
	// history keeps.
	if countText(finished, streamedBeforeThePanic) != 1 {
		t.Errorf("finished history = %v, want what streamed before the panic kept", finished)
	}
}
