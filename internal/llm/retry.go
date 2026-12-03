package llm

// Retry policy for transient provider failures.
//
// An attempt is a step's request AND its stream, and it is re-sent only while it
// has delivered nothing: no event reached the adapter, no content or tool call
// was published, no history ID was minted. That is what makes re-sending
// idempotent — it cannot duplicate content, re-run a tool whose side effects
// already happened, or pollute history. Two failures meet the condition: a
// request that failed inside Provider.StreamMessages, and a stream that ended
// with an error before it recorded anything (streamBreakError).
//
// An error that arrives once a block has been opened may follow content the user
// already watched stream in, so it is never re-sent (streamCutError). It is not
// thrown away either: the step is *resumed* — the salvage stays in history, the
// caller's step boundary makes the next request well-formed, and the model is
// asked to carry on. That is the move `:continue` makes on the user's behalf, and
// the agent makes it automatically (see resumeStep in agent.go).
//
// One arrival is outside all of this: an error that comes *after* the step's
// terminal event is neither re-sent nor resumed. The step finished, so the error
// is its epilogue, and the step simply lands (see streamEvents).
//
// The agent drives both loops because it is the layer that can tell the adapter
// what is happening, through StreamCallbacks.OnRetry. A non-200 response
// contributes a typed *APIError; a transport failure is decided by whether the
// request reached the transport at all and whether a retry could change the
// answer. Either way the decision is structural, never a string match.

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"time"
)

// APIError is a provider response that was not 200 OK. It carries the HTTP
// status and the parsed Retry-After hint so a caller can decide structurally
// whether the request may be re-sent (see IsRetryable). Body is a bounded
// excerpt, so a proxy returning an HTML page cannot flood the context.
type APIError struct {
	StatusCode int
	Body       string
	RetryAfter time.Duration // from the Retry-After header; 0 = not given
}

func (e *APIError) Error() string {
	return fmt.Sprintf("API error (status %d): %s", e.StatusCode, e.Body)
}

// streamBreakError marks a provider stream that ended with an error before it
// recorded anything: a 200 whose body stopped, a gateway that answered with
// nothing usable, an in-band error as the opening message. No block was opened,
// so nothing reached the adapter, no history ID was minted and nothing entered
// history — which is why the attempt may be re-sent exactly like a request that
// never got a response, and why the type carries that fact to the retry loop
// instead of the error having to look transient: a stream failure never arrives
// inside a *url.Error.
//
// It prints as the error it wraps, so a broken stream that outlives the retry
// budget is reported in the provider's own words.
type streamBreakError struct{ err error }

func (e *streamBreakError) Error() string { return e.err.Error() }
func (e *streamBreakError) Unwrap() error { return e.err }

// streamCutError marks a provider stream that ended with an error *after* it had
// already recorded content: the block it was in the middle of, or the ones it
// delivered before that.
//
// It is streamBreakError's mirror, and the pair is the whole answer to "what can
// be done with this failure". A break recorded nothing, so the attempt is re-sent;
// a cut recorded content the user has already watched and history already holds,
// so nothing may be re-sent — the step is resumed instead, which is the user's own
// `:continue` without the human (Agent.resumeStep, and docs/error-handling.md →
// "A Cut Stream Is Resumed, Not Re-sent"). The type exists because that difference
// is a fact the record has and the error does not: a stream failure carries no
// status and never arrives inside a *url.Error, so no classifier could recover it.
//
// It prints as the error it wraps, so a step that outlives the resume budget is
// reported in the provider's own words.
type streamCutError struct{ err error }

func (e *streamCutError) Error() string { return e.err.Error() }
func (e *streamCutError) Unwrap() error { return e.err }

// RetryNotice describes one re-send that is about to happen. It exists so the
// adapter can show that a rate limit (or another transient failure) is being
// handled, instead of the task looking like a hang. It is informational: the
// task has not failed, and if every retry is exhausted the ordinary error path
// reports the final failure.
//
// A step that was cut mid-answer is announced through the same notice, because it
// is the same wait for the same reason; Reason is where the difference reaches the
// user (see reasonStreamCut).
type RetryNotice struct {
	Retry      int           // 1-based retry number — the attempt about to be made
	MaxRetries int           // total retries allowed for this step
	Wait       time.Duration // backoff before this retry
	Reason     string        // short, human-readable
}

// Retry policy. Package-level vars rather than consts so tests can shrink the
// delays; production values keep the total wait small and bounded.
var (
	maxRetries     = 3
	retryBaseDelay = time.Second
	retryMaxDelay  = 30 * time.Second
)

// IsRetryable reports whether err is a provider failure that may be safely
// re-sent. Only a failure raised before anything streamed can be, so a
// streamCutError — the marker for a step that already delivered content — is
// refused by name rather than by luck: a cut wrapped in a *url.Error would
// otherwise pass the transport rule below and duplicate what the user watched.
//
// A status is decided by its class, and only the exceptions are written down.
// The class is the server's verdict on the request as a whole (RFC 9110 §15.5),
// which is the most a status can be trusted to say: 4xx is the request's own
// fault — an identical request is rejected identically — and 5xx is the server
// failing to fulfill a valid one, which a retry can change. Within each class the
// exceptions are the codes that argue the other way: 408, 425 and 429 ask for
// the request again in so many words, while 501 and 505 are permanent and
// 525/526 are a TLS misconfiguration no retry turns into a good certificate. An
// unregistered code is retried as its class's x00, which §15 requires anyway, so
// a gateway's own 5xx — Cloudflare's 520–524 among them — needs no line here.
// 529 is Anthropic's non-standard "overloaded".
//
// A transport failure carries no decision at all — only the absence of one — so
// it is decided by the one question that matters: could a second attempt get a
// different answer? There the default is yes (transportFailed, below). Retrying
// is not free of ambiguity — the provider may have generated, and billed, the
// answer before the response was lost — but withholding it does not buy those
// tokens back: the user's only alternative is `:continue`, which re-sends the
// identical request, the same tokens plus a human. See docs/error-handling.md,
// "Automatic Retry of Transient Failures".
func IsRetryable(err error) bool {
	// A cancel is a decision rather than a transport answer, whichever layer made
	// it: net's own "operation was canceled" satisfies Is(context.Canceled) too.
	//
	// A deadline is absent from this guard on purpose. net's errTimeout — the
	// `i/o timeout` of a connect nobody answered — reports
	// Is(context.DeadlineExceeded) whatever set the deadline, so refusing the name
	// refuses the dialer's own deadline as well: the field's `dial tcp …: i/o
	// timeout` was read as "the caller gave up". Whose deadline it was is a fact
	// about the context, so the caller asks its own — sendWithRetry checks ctx.Err()
	// before it calls this — and a bare context.DeadlineExceeded is still refused
	// below, because it never reached the transport.
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	// A cut stream already delivered content. Re-sending it would duplicate what
	// the user watched, whatever the wrapped error looks like — the step is
	// resumed instead (Agent.resumeStep).
	var cut *streamCutError
	if errors.As(err, &cut) {
		return false
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		// 5xx is the server failing to fulfill a valid request, so the class is
		// the default and only its permanent members are named: a second
		// identical request meets each of them identically.
		switch apiErr.StatusCode {
		case http.StatusNotImplemented, // 501
			http.StatusHTTPVersionNotSupported, // 505
			525, 526:                           // TLS misconfiguration
			return false
		}
		if apiErr.StatusCode >= 500 && apiErr.StatusCode < 600 {
			return true
		}
		// 4xx is the request's own fault, so the default is the other way round:
		// only the codes that themselves say "ask again".
		switch apiErr.StatusCode {
		case http.StatusRequestTimeout, // 408
			http.StatusTooEarly,        // 425 — "ask me again later"
			http.StatusTooManyRequests: // 429
			return true
		}
		return false
	}
	return transportFailed(err)
}

// transportFailed reports whether a request that reached the transport came back
// without an answer: the connection died mid-request, or was never made.
//
// The default is to retry, deliberately. The vocabulary for "the answer is not
// here" is open — kernels, resolvers, proxies and gateways each have their own —
// and the last three fixes each added a shape the previous
// classification had not anticipated: io.EOF, then net.ErrClosed, then
// ECONNREFUSED. Enumerating that set is a treadmill. What a retry cannot
// change is closed and small, so that is the list that gets written down
// (unchangedByRetry), and everything else is retried.
//
// "Reached the transport" is structural: http.Client.Do wraps everything it
// returns in *url.Error, so an error without one never left this process — a
// body that could not be marshaled, a URL that could not be parsed — and is
// reported at once.
func transportFailed(err error) bool {
	var urlErr *url.Error
	if !errors.As(err, &urlErr) {
		return false
	}
	return !unchangedByRetry(err)
}

// unchangedByRetry reports whether err is one of the failures a second attempt
// answers identically. Each is decided before a byte of the response could
// arrive: the certificate, the protocol, or the name.
func unchangedByRetry(err error) bool {
	// An https:// URL answered by a plain-HTTP server, or by something whose
	// first bytes are not a TLS record at all.
	if errors.Is(err, http.ErrSchemeMismatch) {
		return true
	}
	var recordErr tls.RecordHeaderError
	if errors.As(err, &recordErr) {
		return true
	}
	// A certificate that does not verify, whatever reason tls reports.
	var verifyErr *tls.CertificateVerificationError
	if errors.As(err, &verifyErr) {
		return true
	}
	// A name that does not resolve — as opposed to a resolver that could not
	// answer *this second*, which is retried like any other transport answer.
	var dnsErr *net.DNSError
	return errors.As(err, &dnsErr) && dnsErr.IsNotFound
}

// retryDelay returns how long to wait before the given retry (1-based). A
// server-supplied Retry-After wins; otherwise exponential backoff. Both are
// capped by retryMaxDelay so a hostile or broken value cannot stall the
// process. The doubling stops at the cap, so no shift can overflow.
func retryDelay(retry int, err error) time.Duration {
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.RetryAfter > 0 {
		return min(apiErr.RetryAfter, retryMaxDelay)
	}
	d := retryBaseDelay
	for i := 1; i < retry && d < retryMaxDelay; i++ {
		d *= 2
	}
	return min(d, retryMaxDelay)
}

// reasonStreamEndedEarly is the notice wording for an attempt that recorded
// nothing before its stream broke. Like every notice reason it is user-facing
// text quoted in docs/error-handling.md, and pinned there by TestRetryReason.
const reasonStreamEndedEarly = "provider stream ended early"

// reasonStreamCut is the notice wording for a step that recorded something before
// its stream broke and is being resumed. "Ended" says the stream ran out; "was cut
// off" says something else ended it, which is what the user is being told: what
// they watched stays, and the task carries on from it.
const reasonStreamCut = "provider stream was cut off"

// reasonNoAnswer is the notice for a step that finished with no answer, and the
// message of ErrNoAnswer, so the user sees one sentence either way.
const reasonNoAnswer = "provider answered nothing"

// retryReason renders a short, user-facing reason for a retry notice.
func retryReason(err error) string {
	// A stream that died before delivering anything. Not "connection failed":
	// what ended it may be an error the provider sent as its opening message,
	// and no wording about the transport would be true of that.
	var broke *streamBreakError
	if errors.As(err, &broke) {
		return reasonStreamEndedEarly
	}
	// The same event after content arrived, where the response is a continuation
	// rather than a re-send (Agent.resumeStep).
	var cut *streamCutError
	if errors.As(err, &cut) {
		return reasonStreamCut
	}
	if errors.Is(err, ErrNoAnswer) {
		return reasonNoAnswer
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		switch apiErr.StatusCode {
		case http.StatusTooEarly:
			return "provider was not ready for the request (status 425)"
		case http.StatusTooManyRequests:
			return "provider rate limited the request (status 429)"
		case 520, 521, 522, 523, 524:
			return fmt.Sprintf("provider's gateway could not reach the origin (status %d)", apiErr.StatusCode)
		case 529:
			return "provider is overloaded (status 529)"
		default:
			// Not "transient": the class rule re-sends codes this program has
			// never seen, and the status is all we know about them.
			return fmt.Sprintf("provider returned a server error (status %d)", apiErr.StatusCode)
		}
	}
	// One message for every transport-level failure before the response: they
	// are the same event to the user, and the retry they are about to see is
	// the same retry.
	return "provider connection failed"
}

// sleepCtx waits for d, returning early (with the context error) if ctx is
// canceled — so :cancel interrupts a backoff immediately.
func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// announceAndWait tells the adapter that the n-th re-attempt of a step is about to
// happen, then waits out its backoff. It is the whole of what the two places that
// make an attempt again agree on — sendWithRetry's re-send and resumeStep's
// continuation — so neither can announce one wait and then take another.
//
// The callback error (a broken adapter) and the context error (:cancel during the
// wait) both come back as the step's failure: there is nothing left to attempt.
func announceAndWait(ctx context.Context, n int, err error, callbacks StreamCallbacks) error {
	wait := retryDelay(n, err)
	if callbacks.OnRetry != nil {
		if cbErr := callbacks.OnRetry(RetryNotice{
			Retry:      n,
			MaxRetries: maxRetries,
			Wait:       wait,
			Reason:     retryReason(err),
		}); cbErr != nil {
			return cbErr
		}
	}
	return sleepCtx(ctx, wait)
}
