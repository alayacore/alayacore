package chat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strings"
	"testing"
	"time"
)

// retryScriptProvider fails the first len(failures) calls with the given errors,
// then succeeds with a minimal text answer. It records every call and every
// RetryNotice it was handed.
type retryScriptProvider struct {
	failures []error
	calls    int
	notices  []RetryNotice

	// cancelOnCall, when set, cancels the request's context at the start of
	// that 1-based call — a user giving up while the attempt is in flight.
	cancelOnCall int
	cancel       context.CancelFunc
}

func (p *retryScriptProvider) StreamMessages(_ context.Context, _ []ContentPart, _ []ToolDefinition, _, _ string) (Stream, error) {
	call := p.calls
	p.calls++
	if p.cancelOnCall > 0 && call+1 == p.cancelOnCall {
		p.cancel()
	}
	if call < len(p.failures) {
		return nil, p.failures[call]
	}
	return Events(TextDeltaEvent{Delta: "hello", Key: "text"}, TextCompleteEvent{Key: "text"}, StepCompleteEvent{}), nil
}

func (p *retryScriptProvider) SetReasoningConfigs(_ map[int]json.RawMessage) {}

// eventsOf returns one handler that runs each fn for every event, in order.
//
// The loop reports one stream, so a test that cares about two things about it
// registers one handler rather than two fields of the same name.
func eventsOf(fns ...func(Event) error) func(Event) error {
	return func(ev Event) error {
		for _, fn := range fns {
			if err := fn(ev); err != nil {
				return err
			}
		}
		return nil
	}
}

func (p *retryScriptProvider) onRetry(ev Event) error {
	if r, ok := ev.(Retrying); ok {
		p.notices = append(p.notices, r.Notice)
	}
	return nil
}

// streamScript is what one call's stream delivers before the error it ends with.
type streamScript struct {
	events []StreamEvent
	err    error
}

// streamScriptProvider scripts each call's stream. A call past the end of the
// script succeeds with a minimal text answer, so a test can assert that a retry
// recovered; stepStarts counts the step boundaries the loop announced, and
// requests holds the history each call was sent on, so a test can see what a
// resumed request actually carried.
type streamScriptProvider struct {
	script     []streamScript
	calls      int
	stepStarts int
	notices    []RetryNotice
	requests   [][]ContentPart
}

func (p *streamScriptProvider) StreamMessages(_ context.Context, contents []ContentPart, _ []ToolDefinition, _, _ string) (Stream, error) {
	call := p.calls
	p.calls++
	p.requests = append(p.requests, append([]ContentPart(nil), contents...))
	sc := streamScript{events: []StreamEvent{
		TextDeltaEvent{Delta: "hello", Key: "text"},
		TextCompleteEvent{Key: "text"},
		StepCompleteEvent{},
	}}
	if call < len(p.script) {
		sc = p.script[call]
	}
	if sc.err != nil {
		return eventsThenErr(sc.err, sc.events...), nil
	}
	return Events(sc.events...), nil
}

func (p *streamScriptProvider) SetReasoningConfigs(_ map[int]json.RawMessage) {}

func (p *streamScriptProvider) onRetry(ev Event) error {
	if r, ok := ev.(Retrying); ok {
		p.notices = append(p.notices, r.Notice)
	}
	return nil
}

func (p *streamScriptProvider) onStepStart(ev Event) error {
	if _, ok := ev.(StepOpen); ok {
		p.stepStarts++
	}
	return nil
}

// errBareStreamFailure is a stream failure no classifier recognizes: not a
// *url.Error, not a timeout, not a status. A retry of it can only come from the
// record being empty, which is what makes it the right sentinel for pinning that.
var errBareStreamFailure = errors.New("stream failed")

// fastRetries shrinks the retry delays for the duration of a test.
func fastRetries(t *testing.T) {
	t.Helper()
	base, max := retryBaseDelay, maxRetries
	retryBaseDelay = time.Millisecond
	maxRetries = 3
	t.Cleanup(func() { retryBaseDelay = base; maxRetries = max })
}

func userText() []ContentPart {
	return []ContentPart{&TextPart{Text: "hi", ContentPartMeta: ContentPartMeta{Role: RoleUser}}}
}

// countText returns how many TextParts carry exactly the given text.
func countText(parts []ContentPart, want string) int {
	n := 0
	for _, p := range parts {
		if tp, ok := p.(*TextPart); ok && tp.Text == want {
			n++
		}
	}
	return n
}

// textsOf renders a history's text parts, for a failure message.
func textsOf(parts []ContentPart) []string {
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if tp, ok := p.(*TextPart); ok {
			out = append(out, string(p.GetRole())+":"+tp.Text)
		}
	}
	return out
}

func TestLoopRetriesTransientThenSucceeds(t *testing.T) {
	fastRetries(t)
	p := &retryScriptProvider{failures: []error{
		&APIError{StatusCode: 429},
		&APIError{StatusCode: 503},
	}}
	loop := NewLoop(LoopConfig{MaxSteps: 3})

	result, err := loop.Run(context.Background(), Model{Provider: p}, userText(), p.onRetry, nil)
	if err != nil {
		t.Fatalf("Run error = %v, want nil", err)
	}
	if p.calls != 3 {
		t.Fatalf("provider calls = %d, want 3", p.calls)
	}
	if len(p.notices) != 2 {
		t.Fatalf("retry notices = %d, want 2", len(p.notices))
	}
	if p.notices[0].Retry != 1 || p.notices[1].Retry != 2 {
		t.Errorf("notice retry numbers = %d,%d, want 1,2", p.notices[0].Retry, p.notices[1].Retry)
	}
	if p.notices[0].MaxRetries != 3 {
		t.Errorf("MaxRetries = %d, want 3", p.notices[0].MaxRetries)
	}
	if p.notices[0].Reason == "" || p.notices[0].Wait <= 0 {
		t.Errorf("notice = %+v, want non-empty Reason and positive Wait", p.notices[0])
	}
	if result == nil || len(result.Contents) == 0 {
		t.Fatal("expected a non-empty result after retries")
	}
}

func TestLoopRetriesExhausted(t *testing.T) {
	fastRetries(t)
	always := &APIError{StatusCode: 429}
	p := &retryScriptProvider{failures: []error{always, always, always, always, always, always}}
	loop := NewLoop(LoopConfig{MaxSteps: 3})

	_, err := loop.Run(context.Background(), Model{Provider: p}, userText(), p.onRetry, nil)

	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != 429 {
		t.Fatalf("error = %v, want *APIError 429", err)
	}
	if p.calls != maxRetries+1 {
		t.Fatalf("provider calls = %d, want %d (1 + %d retries)", p.calls, maxRetries+1, maxRetries)
	}
	if len(p.notices) != maxRetries {
		t.Fatalf("retry notices = %d, want %d", len(p.notices), maxRetries)
	}
}

func TestLoopDoesNotRetryPermanentError(t *testing.T) {
	fastRetries(t)
	p := &retryScriptProvider{failures: []error{&APIError{StatusCode: 401}}}
	loop := NewLoop(LoopConfig{MaxSteps: 3})

	_, err := loop.Run(context.Background(), Model{Provider: p}, userText(), p.onRetry, nil)
	if err == nil {
		t.Fatal("expected an error")
	}
	if p.calls != 1 {
		t.Fatalf("provider calls = %d, want 1 (permanent errors are not retried)", p.calls)
	}
	if len(p.notices) != 0 {
		t.Fatalf("retry notices = %d, want 0", len(p.notices))
	}
}

// A request that never produced a stream is reported in the loop's own words, and
// the failure behind it is still that failure.
//
// Both halves matter and a test for either alone would miss the other. The prefix
// is what a log reader matches on, and dropping it changes nothing observable
// except the sentence. The wrap is %w, and a %v would print the same sentence
// while losing the status — which is what IsRetryable reads, so the retry
// classification would quietly stop working on every provider error.
func TestLoopReportsARequestThatNeverStreamed(t *testing.T) {
	fastRetries(t)
	p := &retryScriptProvider{failures: []error{&APIError{StatusCode: 401}}}
	loop := NewLoop(LoopConfig{MaxSteps: 3})

	_, err := loop.Run(context.Background(), Model{Provider: p}, userText(), p.onRetry, nil)
	if err == nil {
		t.Fatal("Run error = nil, want the failure reported")
	}
	if !strings.Contains(err.Error(), "provider stream failed") {
		t.Errorf("error = %q, want it to name the request that never streamed", err)
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != 401 {
		t.Errorf("error = %v, want the provider's own *APIError 401 reachable through the wrap", err)
	}
	if p.calls != 1 {
		t.Errorf("provider calls = %d, want 1 (a permanent failure is not re-sent)", p.calls)
	}
}

// The class rule reaches the loop: an unregistered 5xx spends the budget
// instead of ending the task on its first answer. This is the field's
// `API error (status 550)` — a code no registry names, from a gateway the
// message cannot identify, and therefore one no list could have anticipated.
func TestLoopRetriesUnregisteredServerError(t *testing.T) {
	fastRetries(t)
	p := &retryScriptProvider{failures: []error{&APIError{StatusCode: 550}}}
	loop := NewLoop(LoopConfig{MaxSteps: 3})

	if _, err := loop.Run(context.Background(), Model{Provider: p}, userText(), p.onRetry, nil); err != nil {
		t.Fatalf("Run error = %v, want the retry to recover", err)
	}
	if p.calls != 2 {
		t.Fatalf("provider calls = %d, want 2 (1 + 1 retry)", p.calls)
	}
	if len(p.notices) != 1 {
		t.Fatalf("retry notices = %d, want 1", len(p.notices))
	}
	if got := p.notices[0].Reason; got != "provider returned a server error (status 550)" {
		t.Errorf("notice reason = %q", got)
	}
}

// A connection that died before any response is retried like a 5xx. Nothing
// streamed, so re-sending is safe, and withholding it would only move the same
// request to the user's own `:continue`.
//
// Both costumes of that one event are exercised: the bare EOF a request whose
// body fit in the socket leaves behind, and the local close net/http reports
// when the body was still going out and its read half noticed the peer first
// (`readfrom ...: write ...: use of closed network connection`, reported from
// the field on a summarize).
func TestLoopRetriesConnectionFailure(t *testing.T) {
	t.Run("eof", func(t *testing.T) {
		testLoopRetriesConnectionFailure(t, &url.Error{
			Op:  "Post",
			URL: "http://127.0.0.1:9999/v1/chat/completions",
			Err: io.EOF,
		})
	})
	t.Run("closed under the write", func(t *testing.T) {
		testLoopRetriesConnectionFailure(t, &url.Error{
			Op:  "Post",
			URL: "http://127.0.0.1:9999/v1/chat/completions",
			Err: &net.OpError{Op: "readfrom", Net: "tcp", Err: &net.OpError{Op: "write", Net: "tcp", Err: net.ErrClosed}},
		})
	})
	// The third costume: nothing answers at all, so the dialer's own deadline
	// expires.
	t.Run("dial timeout", func(t *testing.T) {
		testLoopRetriesConnectionFailure(t, &url.Error{
			Op:  "Post",
			URL: "http://192.168.3.233:9999/v1/chat/completions",
			Err: &net.OpError{Op: "dial", Net: "tcp", Err: timeoutErr{}},
		})
	})
}

func testLoopRetriesConnectionFailure(t *testing.T, shape error) {
	t.Helper()
	fastRetries(t)
	failure := fmt.Errorf("failed to send request: %w", shape)
	p := &retryScriptProvider{failures: []error{failure}}
	loop := NewLoop(LoopConfig{MaxSteps: 3})

	result, err := loop.Run(context.Background(), Model{Provider: p}, userText(), p.onRetry, nil)
	if err != nil {
		t.Fatalf("Run error = %v, want nil", err)
	}
	if p.calls != 2 {
		t.Fatalf("provider calls = %d, want 2 (1 + 1 retry)", p.calls)
	}
	if len(p.notices) != 1 {
		t.Fatalf("retry notices = %d, want 1", len(p.notices))
	}
	if got := p.notices[0].Reason; got != "provider connection failed" {
		t.Errorf("notice Reason = %q, want %q", got, "provider connection failed")
	}
	if result == nil || len(result.Contents) == 0 {
		t.Fatal("expected a non-empty result after the retry")
	}
}

// A cancel that beats its own connection error must not announce a retry: the
// next request would refuse it, and the user is owed the cancellation, not a
// notice about a backoff that will never run.
func TestLoopCanceledConnectionFailureIsNotRetried(t *testing.T) {
	fastRetries(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	eof := &url.Error{Op: "Post", URL: "http://x/v1", Err: io.EOF}
	p := &retryScriptProvider{failures: []error{eof, eof}}
	loop := NewLoop(LoopConfig{MaxSteps: 3})

	_, err := loop.Run(ctx, Model{Provider: p}, userText(), p.onRetry, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if p.calls != 1 {
		t.Fatalf("provider calls = %d, want 1 (no re-send after cancel)", p.calls)
	}
	if len(p.notices) != 0 {
		t.Fatalf("retry notices = %d, want 0", len(p.notices))
	}
}

// The other half of the deadline rule, which the classifier cannot answer: the
// same dial timeout with a caller whose deadline has passed is the caller's
// decision, so it is reported as one — one call, no notice.
func TestLoopCallerDeadlineIsNotRetried(t *testing.T) {
	fastRetries(t)
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()

	dialTimeout := fmt.Errorf("failed to send request: %w", &url.Error{
		Op:  "Post",
		URL: "http://192.168.3.233:9999/v1/chat/completions",
		Err: &net.OpError{Op: "dial", Net: "tcp", Err: timeoutErr{}},
	})
	p := &retryScriptProvider{failures: []error{dialTimeout, dialTimeout}}
	loop := NewLoop(LoopConfig{MaxSteps: 3})

	_, err := loop.Run(ctx, Model{Provider: p}, userText(), p.onRetry, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v, want context.DeadlineExceeded", err)
	}
	if p.calls != 1 {
		t.Fatalf("provider calls = %d, want 1 (no re-send after the caller's deadline)", p.calls)
	}
	if len(p.notices) != 0 {
		t.Fatalf("retry notices = %d, want 0", len(p.notices))
	}
}

// A cancel that lands on the last attempt is still the cancellation: the budget
// being spent does not turn the user's decision into a connection failure. A loop
// that checked the budget first would report whatever the transport said when the
// context died.
func TestLoopCancelOnLastAttemptReportsCancellation(t *testing.T) {
	fastRetries(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	closed := &url.Error{Op: "Post", URL: "http://x/v1", Err: net.ErrClosed}
	p := &retryScriptProvider{
		failures:     []error{closed, closed, closed, closed},
		cancelOnCall: maxRetries + 1,
		cancel:       cancel,
	}
	loop := NewLoop(LoopConfig{MaxSteps: 3})

	_, err := loop.Run(ctx, Model{Provider: p}, userText(), p.onRetry, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if p.calls != maxRetries+1 {
		t.Fatalf("provider calls = %d, want %d (the last attempt)", p.calls, maxRetries+1)
	}
	if len(p.notices) != maxRetries {
		t.Fatalf("retry notices = %d, want %d (every attempt before the last)", len(p.notices), maxRetries)
	}
}

// A cancel during the backoff wait must stop the loop before the next request.
func TestLoopRetryCanceledDuringBackoff(t *testing.T) {
	old := retryBaseDelay
	retryBaseDelay = time.Hour // long enough that only cancellation ends the wait
	t.Cleanup(func() { retryBaseDelay = old })

	ctx, cancel := context.WithCancel(context.Background())
	p := &retryScriptProvider{failures: []error{&APIError{StatusCode: 429}, &APIError{StatusCode: 429}}}
	loop := NewLoop(LoopConfig{MaxSteps: 3})

	_, err := loop.Run(ctx, Model{Provider: p}, userText(), func(ev Event) error {
		if _, ok := ev.(Retrying); !ok {
			return nil
		}

		cancel()
		return nil
	}, nil)

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if p.calls != 1 {
		t.Fatalf("provider calls = %d, want 1 (no re-send after cancel)", p.calls)
	}
}

// A stream that ends with an error before recording anything is the same event as
// a request that never got a response: the step's record is empty and the adapter
// saw nothing, so the attempt is re-sent. The error here is a bare one that the
// *classifier* rejects — a stream failure never arrives inside a *url.Error, and
// io.EOF is not it either, since a stream ends by being exhausted rather than by
// failing — so the retry comes from the marker, not from the shape.
func TestLoopRetriesStreamThatRecordedNothing(t *testing.T) {
	fastRetries(t)
	p := &streamScriptProvider{script: []streamScript{{err: errBareStreamFailure}}}
	loop := NewLoop(LoopConfig{MaxSteps: 3})

	result, err := loop.Run(context.Background(), Model{Provider: p}, userText(), eventsOf(p.onRetry, p.onStepStart), nil)
	if err != nil {
		t.Fatalf("Run error = %v, want the retry to recover", err)
	}
	if p.calls != 2 {
		t.Fatalf("provider calls = %d, want 2 (1 + 1 retry)", p.calls)
	}
	if len(p.notices) != 1 {
		t.Fatalf("retry notices = %d, want 1", len(p.notices))
	}
	if got := p.notices[0].Reason; got != "provider stream ended early" {
		t.Errorf("notice Reason = %q, want %q", got, "provider stream ended early")
	}
	if p.stepStarts != 1 {
		t.Errorf("step starts = %d, want 1: a retry is not a new step", p.stepStarts)
	}
	if result == nil || len(result.Contents) == 0 {
		t.Fatal("expected a non-empty result after the retry")
	}
}

// A provider may close the blocks it never opened before reporting the error —
// OpenAI closes all three, because a body that stops must not be mistaken for a
// step that finished. Those boundaries open no block, mint no history ID and
// reach no callback, so the attempt recorded nothing and is still re-sent. The
// gate therefore asks the record, not whether an event arrived; counting events
// looked right and failed on this exact shape.
func TestLoopRetriesStreamWithBoundariesForUnopenedBlocks(t *testing.T) {
	fastRetries(t)
	p := &streamScriptProvider{script: []streamScript{{
		events: []StreamEvent{
			ReasoningCompleteEvent{Key: "reasoning", Position: 0},
			TextCompleteEvent{Key: "text", Position: 1},
		},
		err: errBareStreamFailure,
	}}}
	loop := NewLoop(LoopConfig{MaxSteps: 3})

	result, err := loop.Run(context.Background(), Model{Provider: p}, userText(), p.onRetry, nil)
	if err != nil {
		t.Fatalf("Run error = %v, want the retry to recover", err)
	}
	if p.calls != 2 {
		t.Fatalf("provider calls = %d, want 2 (1 + 1 retry)", p.calls)
	}
	if len(p.notices) != 1 || p.notices[0].Reason != "provider stream ended early" {
		t.Fatalf("notices = %+v, want one %q", p.notices, "provider stream ended early")
	}
	if result == nil || len(result.Contents) == 0 {
		t.Fatal("expected a non-empty result after the retry")
	}
}

// An empty step is continued by the caller's own rule, which adds nothing when the
// history does not end on an assistant part: the continuation is the same request.
func TestLoopResumesEmptyStep(t *testing.T) {
	fastRetries(t)
	p := &streamScriptProvider{script: []streamScript{{events: []StreamEvent{StepCompleteEvent{}}}}}
	loop := NewLoop(LoopConfig{MaxSteps: 3})

	result, err := runResuming(context.Background(), loop, Model{Provider: p}, userText(), eventsOf(p.onRetry, p.onStepStart))
	if err != nil {
		t.Fatalf("Run error = %v, want the continuation to recover", err)
	}
	if p.calls != 2 {
		t.Fatalf("provider calls = %d, want 2 (the empty step, then its continuation)", p.calls)
	}
	if len(p.notices) != 1 {
		t.Fatalf("retry notices = %d, want 1", len(p.notices))
	}
	if got := p.notices[0].Reason; got != "provider answered nothing" {
		t.Errorf("notice Reason = %q, want %q", got, "provider answered nothing")
	}
	first, second := p.requests[0], p.requests[1]
	if len(first) != len(second) {
		t.Fatalf("continuation request has %d parts, want the original %d", len(second), len(first))
	}
	if result == nil || len(result.Contents) == 0 {
		t.Fatal("expected the answer the continuation produced")
	}
}

// A model that never answers spends the budget and is reported.
func TestLoopEmptyStepBudgetEndsTheTask(t *testing.T) {
	fastRetries(t)
	empty := streamScript{events: []StreamEvent{StepCompleteEvent{}}}
	p := &streamScriptProvider{script: []streamScript{empty, empty, empty, empty, empty}}
	// A continuation is a step, so the step bound caps resumes too.
	loop := NewLoop(LoopConfig{MaxSteps: 5})

	_, err := runResuming(context.Background(), loop, Model{Provider: p}, userText(), p.onRetry)
	if !errors.Is(err, ErrNoAnswer) {
		t.Fatalf("Run error = %v, want ErrNoAnswer", err)
	}
	if p.calls != 4 {
		t.Fatalf("provider calls = %d, want 4 (1 attempt + 3 resumes)", p.calls)
	}
	if len(p.notices) != 3 {
		t.Fatalf("retry notices = %d, want 3", len(p.notices))
	}
	if got := err.Error(); got != "provider answered nothing" {
		t.Errorf("reported error = %q, want the notice wording", got)
	}
}

// Reasoning with no answer: resumed through the caller's boundary, thinking kept once.
func TestLoopResumesStepThatOnlyReasoned(t *testing.T) {
	fastRetries(t)
	thought := streamScript{events: []StreamEvent{
		ReasoningDeltaEvent{Delta: "thinking it over", Key: "reasoning"},
		ReasoningCompleteEvent{Key: "reasoning"},
		StepCompleteEvent{},
	}}
	p := &streamScriptProvider{script: []streamScript{thought}}
	loop := NewLoop(LoopConfig{MaxSteps: 3})

	result, err := runResuming(context.Background(), loop, Model{Provider: p}, userText(), eventsOf(p.onRetry, p.onStepStart))
	if err != nil {
		t.Fatalf("Run error = %v, want the continuation to finish the task", err)
	}
	if p.calls != 2 || p.stepStarts != 2 {
		t.Fatalf("calls = %d, step starts = %d; want 2 and 2 (the thought-only step, then its continuation)", p.calls, p.stepStarts)
	}
	// What the loop guarantees about a continuation is that it is sent: the
	// request goes out again. Ending it on something the model will answer is the
	// caller's rule (Session.stepUserParts appends the "Continue"), and this loop
	// has no caller to ask — so the shape is asserted where it is decided.
	if len(p.requests[1]) == 0 {
		t.Fatal("the continuation was sent on an empty history")
	}
	reasoning := 0
	text := false
	for _, part := range result.Contents {
		switch v := part.(type) {
		case *ReasoningPart:
			reasoning++
			if v.Text != "thinking it over" {
				t.Errorf("reasoning = %q, want the one that streamed", v.Text)
			}
		case *TextPart:
			if v.Text == "hello" {
				text = true
			}
		}
	}
	if reasoning != 1 || !text {
		t.Fatalf("record must hold the thinking once and the answer beside it; reasoning=%d answer=%v", reasoning, text)
	}
}

// Truncation outranks having no answer.
func TestTruncatedStepWithNothingInItReportsTheLimit(t *testing.T) {
	fastRetries(t)
	p := &streamScriptProvider{script: []streamScript{{events: []StreamEvent{
		StepCompleteEvent{StopReason: "length"},
	}}}}
	loop := NewLoop(LoopConfig{MaxSteps: 3})

	_, err := loop.Run(context.Background(), Model{Provider: p}, userText(), nil, nil)
	if !errors.Is(err, ErrResponseTruncated) {
		t.Fatalf("Run error = %v, want ErrResponseTruncated", err)
	}
	if p.calls != 1 {
		t.Fatalf("provider calls = %d, want 1: a truncated reply is resumed from nothing, not re-sent", p.calls)
	}
}

// A stream that dies after delivering content cannot be re-sent — what streamed
// is on the adapter's screen and in history — so it is resumed instead: the
// salvage stays, the caller's boundary ends the next request on a user part, and
// the model is asked to carry on. That is the user's own `:continue` performed for
// them, which is why it needs no classification of the error: a stream failure
// carries no status and never arrives inside a *url.Error.
func TestLoopResumesStreamThatDiedAfterContent(t *testing.T) {
	fastRetries(t)
	died := errors.New("stream vanished mid-answer")
	p := &streamScriptProvider{script: []streamScript{{
		events: []StreamEvent{TextDeltaEvent{Delta: "partial", Key: "text"}},
		err:    died,
	}}}
	loop := NewLoop(LoopConfig{MaxSteps: 3})

	result, err := runResuming(context.Background(), loop, Model{Provider: p}, userText(), eventsOf(p.onRetry, p.onStepStart))
	if err != nil {
		t.Fatalf("Run error = %v, want the continuation to finish the task", err)
	}
	if p.calls != 2 {
		t.Fatalf("provider calls = %d, want 2 (the cut step, then its continuation)", p.calls)
	}
	if p.stepStarts != 2 {
		t.Errorf("step starts = %d, want 2: a continuation is a step of its own", p.stepStarts)
	}
	if len(p.notices) != 1 {
		t.Fatalf("retry notices = %d, want 1", len(p.notices))
	}
	if got := p.notices[0].Reason; got != "provider stream was cut off" {
		t.Errorf("notice Reason = %q, want %q", got, "provider stream was cut off")
	}
	if got := p.notices[0].Retry; got != 1 {
		t.Errorf("notice retry number = %d, want 1", got)
	}

	// The continuation was sent carrying the salvage — what the cut step's tool
	// already did — so the model is told what happened rather than asked again.
	// The trailing user part that keeps the request well-formed is the caller's
	// to add (Session.stepUserParts), and this loop has no caller to ask.
	second := p.requests[1]
	if len(second) < 2 {
		t.Fatalf("continuation carried %d parts, want the prompt and the salvage", len(second))
	}
	// The salvage is in there: the step's partial text, which a continuation that
	// dropped it would lose.
	sawSalvage := false
	for _, part := range second {
		if tp, ok := part.(*TextPart); ok && tp.Text == "partial" {
			sawSalvage = true
		}
	}
	if !sawSalvage {
		t.Errorf("the continuation dropped the cut step's salvage: %v", second)
	}

	// Nothing was duplicated: the partial answer is in the history once.
	var partials int
	for _, part := range result.Contents {
		if tp, ok := part.(*TextPart); ok && tp.Text == "partial" {
			partials++
		}
	}
	if partials != 1 {
		t.Errorf("the partial answer appears %d times in the result, want 1", partials)
	}
	if len(result.Contents) == 0 {
		t.Fatal("expected a non-empty result after the continuation")
	}
}

// The continuation needs a caller that can make the next request well-formed, and
// that is what the walk's Prepare boundary is: the hook that owns the history the next request is
// built from. A caller without one (a summarize call) is not resumed — it gets the
// provider's error in the provider's own words, with no notice and no second
// The loop's half of the resume rule.
//
// Whether a caller may act on it is the other half, and it needs somewhere to put
// a continuation: a request has to end on something the model will answer, and
// inventing that is the caller's business (Session.stepUserParts). What this pins
// is the part the loop owns — which failures are worth continuing at all, and
// that the budget bounds them.
func TestResumableNamesTheFailuresWorthContinuing(t *testing.T) {
	loop := NewLoop(LoopConfig{MaxSteps: 3})

	if !loop.resumable(1, 0, &streamCutError{err: errors.New("cut")}) {
		t.Error("a stream cut after it delivered content is resumable")
	}
	if !loop.resumable(1, 0, ErrNoAnswer) {
		t.Error("a reply with nothing in it is resumable")
	}
	if loop.resumable(1, 0, errors.New("permanent")) {
		t.Error("a permanent failure is not resumable")
	}
	if loop.resumable(1, maxRetries, &streamCutError{err: errors.New("cut")}) {
		t.Error("the resume budget must bound a broken connection")
	}
	if loop.resumable(3, 0, &streamCutError{err: errors.New("cut")}) {
		t.Error("a step at the limit cannot be resumed")
	}
}

// A tool call whose block was opened and whose arguments never completed: the
// adapter has already drawn the call, so the attempt delivered something and must
// not be re-sent — a second attempt would show it a second call under a new
// history ID. The resume keeps it out of history instead, because an unfinished
// call has no part and a tool_use without its tool_result is a request the next
// step cannot build.
func TestLoopResumeLeavesAnUnfinishedToolCallOut(t *testing.T) {
	fastRetries(t)
	died := errors.New("stream vanished mid-call")
	p := &streamScriptProvider{script: []streamScript{{
		events: []StreamEvent{
			ToolInputStartEvent{ID: "call-1", Name: "read", Key: "call-1", Position: 0},
			ToolInputDeltaEvent{ID: "call-1", Delta: `{"pa`, Key: "call-1", Position: 0},
		},
		err: died,
	}}}
	loop := NewLoop(LoopConfig{MaxSteps: 3})

	starts := 0
	result, err := runResuming(context.Background(), loop, Model{Provider: p}, userText(), eventsOf(p.onRetry, func(ev Event) error {
		if o, ok := ev.(BlockOpen); ok && o.Kind == BlockToolInput {
			starts++
		}
		return nil
	}))
	if err != nil {
		t.Fatalf("Run error = %v, want the continuation to finish the task", err)
	}
	if starts == 0 {
		t.Fatal("the tool start never reached the adapter, so the case did not run")
	}
	if p.calls != 2 {
		t.Fatalf("provider calls = %d, want 2 (the cut step, then its continuation)", p.calls)
	}
	for _, part := range p.requests[1] {
		if tc, ok := part.(*ToolInputPart); ok {
			t.Errorf("the continuation re-sent the unfinished call %q", tc.ID)
		}
	}
	for _, part := range result.Contents {
		if tc, ok := part.(*ToolInputPart); ok {
			t.Errorf("the unfinished call %q reached history", tc.ID)
		}
	}
}

// A step that keeps being cut spends the resume budget and then reports the
// provider's error exactly as it arrived — the marker prints as what it wraps.
func TestLoopResumeStopsWhenTheBudgetIsSpent(t *testing.T) {
	fastRetries(t)
	died := errors.New("stream vanished mid-answer")
	script := make([]streamScript, maxRetries+2)
	for i := range script {
		script[i] = streamScript{
			events: []StreamEvent{TextDeltaEvent{Delta: "partial", Key: "text"}},
			err:    died,
		}
	}
	p := &streamScriptProvider{script: script}
	// Steps are not the bound here; the resume budget is.
	loop := NewLoop(LoopConfig{MaxSteps: 10})

	_, err := runResuming(context.Background(), loop, Model{Provider: p}, userText(), p.onRetry)
	if err == nil {
		t.Fatal("Run error = nil, want the stream failure surfaced")
	}
	if got := err.Error(); got != died.Error() {
		t.Errorf("error = %q, want exactly %q", got, died.Error())
	}
	if p.calls != maxRetries+1 {
		t.Errorf("provider calls = %d, want %d", p.calls, maxRetries+1)
	}
	if len(p.notices) != maxRetries {
		t.Errorf("retry notices = %d, want %d", len(p.notices), maxRetries)
	}
}

// A continuation is a request, so it spends the step budget as one. A task on its
// last step has none left to spend, and it reports the stream's own error — not a
// step maximum it never ran out of by looping.
func TestLoopResumeCannotOutrunTheStepBudget(t *testing.T) {
	fastRetries(t)
	died := errors.New("stream vanished mid-answer")
	cut := streamScript{
		events: []StreamEvent{TextDeltaEvent{Delta: "partial", Key: "text"}},
		err:    died,
	}
	p := &streamScriptProvider{script: []streamScript{cut, cut, cut}}
	loop := NewLoop(LoopConfig{MaxSteps: 2})

	_, err := runResuming(context.Background(), loop, Model{Provider: p}, userText(), p.onRetry)
	if err == nil || !strings.Contains(err.Error(), died.Error()) {
		t.Fatalf("error = %v, want the provider's own wording, not a step maximum", err)
	}
	if errors.Is(err, ErrMaxStepsExceeded) {
		t.Errorf("error = %v, want the stream failure that ended the task", err)
	}
	if p.calls != 2 {
		t.Errorf("provider calls = %d, want 2 (the step budget)", p.calls)
	}
	if len(p.notices) != 1 {
		t.Errorf("retry notices = %d, want 1", len(p.notices))
	}
}

// The resume's wait is interruptible, like the retry's: a :cancel during it stops
// the loop before the next request rather than after it.
func TestLoopResumeCanceledDuringBackoff(t *testing.T) {
	old := retryBaseDelay
	retryBaseDelay = time.Hour // long enough that only cancellation ends the wait
	t.Cleanup(func() { retryBaseDelay = old })

	ctx, cancel := context.WithCancel(context.Background())
	cut := streamScript{
		events: []StreamEvent{TextDeltaEvent{Delta: "partial", Key: "text"}},
		err:    errors.New("stream vanished mid-answer"),
	}
	p := &streamScriptProvider{script: []streamScript{cut, cut}}
	loop := NewLoop(LoopConfig{MaxSteps: 3})

	_, err := runResuming(ctx, loop, Model{Provider: p}, userText(), func(ev Event) error {
		if _, ok := ev.(Retrying); ok {
			cancel()
		}
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if p.calls != 1 {
		t.Errorf("provider calls = %d, want 1 (no continuation after cancel)", p.calls)
	}
}

// The gate is the marker, not "content was delivered": an adapter whose write
// failed has not lost the provider, and asking the model again would only produce
// content that adapter still cannot take.
func TestLoopDoesNotResumeAfterACallbackFailure(t *testing.T) {
	fastRetries(t)
	broken := errors.New("adapter write failed")
	p := &streamScriptProvider{}
	loop := NewLoop(LoopConfig{MaxSteps: 3})

	_, err := loop.Run(context.Background(), Model{Provider: p}, userText(), eventsOf(p.onRetry, func(ev Event) error {
		if _, ok := ev.(BlockDelta); ok {
			return broken
		}
		return nil
	}), nil)
	if err == nil || !strings.Contains(err.Error(), broken.Error()) {
		t.Fatalf("error = %v, want the callback's failure", err)
	}
	if p.calls != 1 {
		t.Errorf("provider calls = %d, want 1", p.calls)
	}
	if len(p.notices) != 0 {
		t.Errorf("retry notices = %d, want 0", len(p.notices))
	}
}

// The loop never invents the trailing part a continuation may need: the caller
// owns that (see chat.Prepare). When the salvage already ends on the tool result the
// model asked for, the boundary appends nothing and the continuation is sent as it
// stands — the ordinary shape of a step, which is why no request in this tree ends
// on an assistant message by the loop's own doing.
func TestLoopResumeSendsWhatTheCallerAllows(t *testing.T) {
	fastRetries(t)
	executed := make(chan struct{})
	died := errors.New("stream vanished after the tool result")
	calls := 0
	var i int
	provider := &salvageProvider{seq: func() Stream {
		calls++
		if calls > 1 {
			return Events(
				TextDeltaEvent{Delta: "done", Key: "block:0"},
				TextCompleteEvent{Key: "block:0"},
				StepCompleteEvent{Usage: Usage{InputTokens: 10, OutputTokens: 5}},
			)
		}
		return StreamFunc(func() (StreamEvent, error) {
			switch i {
			case 0:
				i++
				return ToolInputStartEvent{ID: "c1", Name: "fast_tool", Key: "block:0"}, nil
			case 1:
				i++
				return ToolInputDeltaEvent{ID: "c1", Delta: "{}", Key: "block:0"}, nil
			case 2:
				i++
				return ToolInputCompleteEvent{ID: "c1", Key: "block:0"}, nil
			}
			<-executed // the result is collected before the stream dies
			return nil, died
		})
	}}
	loop := NewLoop(LoopConfig{

		Tools:    []Tool{fastTool(executed)},
		MaxSteps: 3,
	})

	if _, err := runResuming(context.Background(), loop, Model{Provider: provider}, userText(), nil); err != nil {
		t.Fatalf("Run error = %v, want the continuation to finish the task", err)
	}
	if calls != 2 {
		t.Fatalf("provider calls = %d, want 2 (the cut step, then its continuation)", calls)
	}
	// The salvage is the point: the continuation goes out carrying the result the
	// cut step's tool produced, so the model is told what actually happened rather
	// than being asked again.
	if calls != 2 {
		t.Fatalf("provider calls = %d, want 2", calls)
	}
}

// A step whose terminal event arrived is over, whatever the socket does next: the
// error after it is the stream's epilogue, not its verdict. So the step is not
// resumed — resuming it would append the boundary's `Continue` after a finished
// answer and ask the model to answer again. This is the one shape where "content
// was delivered" does *not* mean "cut".
func TestLoopDoesNotResumeAStepThatCompleted(t *testing.T) {
	fastRetries(t)
	epilogue := errors.New("stream vanished after the step completed")
	p := &streamScriptProvider{script: []streamScript{{
		events: []StreamEvent{
			TextDeltaEvent{Delta: "the answer", Key: "text"},
			TextCompleteEvent{Key: "text"},
			StepCompleteEvent{Usage: Usage{InputTokens: 10, OutputTokens: 5}},
		},
		err: epilogue,
	}}}
	loop := NewLoop(LoopConfig{MaxSteps: 3})

	result, err := loop.Run(context.Background(), Model{Provider: p}, userText(), p.onRetry, nil)
	if err != nil {
		t.Fatalf("Run error = %v, want the completed step to land", err)
	}
	if p.calls != 1 {
		t.Errorf("provider calls = %d, want 1 (a completed step needs no continuation)", p.calls)
	}
	if len(p.notices) != 0 {
		t.Errorf("retry notices = %v, want none", p.notices)
	}
	if countText(result.Contents, "the answer") != 1 {
		t.Errorf("contents = %v, want the answer exactly once", textsOf(result.Contents))
	}
	if countText(result.Contents, "Continue") != 0 {
		t.Errorf("contents = %v, want no Continue after a finished answer", textsOf(result.Contents))
	}
}

// A stream that keeps dying before its first event spends the budget and then
// reports the provider's error as it arrived — the marker prints as what it
// wraps, so no internal type name reaches the user.
func TestLoopRetriesStreamBreakUntilTheBudgetIsSpent(t *testing.T) {
	fastRetries(t)
	died := errors.New("stream vanished before any content")
	script := make([]streamScript, maxRetries+1)
	for i := range script {
		script[i] = streamScript{err: died}
	}
	p := &streamScriptProvider{script: script}
	loop := NewLoop(LoopConfig{MaxSteps: 3})

	_, err := loop.Run(context.Background(), Model{Provider: p}, userText(), p.onRetry, nil)
	if err == nil {
		t.Fatal("Run error = nil, want the stream failure surfaced")
	}
	if got := err.Error(); got != died.Error() {
		t.Errorf("error = %q, want exactly %q", got, died.Error())
	}
	if p.calls != maxRetries+1 {
		t.Errorf("provider calls = %d, want %d", p.calls, maxRetries+1)
	}
	if len(p.notices) != maxRetries {
		t.Errorf("retry notices = %d, want %d", len(p.notices), maxRetries)
	}
}
