// Package providers implements LLM provider clients.
//
// This file contains the shared provider infrastructure used by every provider
// here. It handles:
//   - Common configuration (BaseConfig)
//   - Shared provider fields (baseProvider)
//   - HTTP request construction and response handling
//   - Joining the two system prompts for wires that take one text (joinSystemPrompts)
//
// Provider-specific wire formats (message conversion, event parsing, tool
// formatting, and SSE scanning) live one to a file: anthropic_messages.go,
// openai_chat_completions.go, openai_responses.go and google_generate_content.go.
package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/alayacore/alayacore/internal/httpx"
	"github.com/alayacore/alayacore/internal/llm"
)

// ============================================================================
// Shared Provider Boilerplate
// ============================================================================

// BaseConfig holds the common configuration shared by all LLM providers.
type BaseConfig struct {
	APIKey     string
	BaseURL    string
	Model      string
	HTTPClient *http.Client
	MaxTokens  int // 0 means use provider default

	// ReasoningLevel is where the level that selects the reasoning_* block comes
	// from. A session passes its own, so the level that :reasoning-level-set
	// changes and the level a request body is built from are one value, not two
	// copies to keep in step — see llm.ReasoningLevel.
	//
	// nil means this provider is on its own (a provider built outside a session,
	// a test): setBaseConfig gives it a level of its own, so it reads level 0 —
	// off — exactly as the zero value of the field this replaced did.
	ReasoningLevel *llm.ReasoningLevel

	// ReasoningConfigs is the user-supplied per-level provider wire-format
	// JSON merged into the request body. Keyed by reasoning level (0=off,
	// 1=normal, 2=max). Nil/empty entries mean "no fields added for this
	// level" so providers can short-circuit when nothing is configured.
	ReasoningConfigs map[int]json.RawMessage

	// ReasoningField names the key this endpoint uses for reasoning text
	// (model.conf `reasoning-field`) — for the delta it is read from AND for
	// the replayed assistant messages it is sent under. One endpoint, one
	// vocabulary; the two directions are never configured separately.
	// Empty means DefaultReasoningField. A lookup name, not a feature switch.
	ReasoningField string

	// SerialToolCalls comes straight from model.conf `serial-tool-calls`, which
	// spells the option the same negative way every layer does. This layer
	// carries only one of the two things it decides: the Chat Completions
	// request asks the server not to batch calls. The other — running the calls
	// it batches anyway one at a time — is llm.Agent's, from the same value.
	//
	// OpenAI only on the wire, since only Chat Completions has a field for it;
	// Anthropic gets the ordering and no request field, because there is none.
	SerialToolCalls bool
}

// DefaultReasoningField is the reasoning key used when ReasoningField is
// unset. DeepSeek introduced it and GLM/MiniMax/Qwen-family endpoints and
// Ollama follow (measured on a local Ollama), so it covers most servers; vLLM
// renamed it to "reasoning" and needs `reasoning-field: "reasoning"`.
const DefaultReasoningField = "reasoning_content"

// baseProvider holds the common fields shared by all LLM providers.
type baseProvider struct {
	apiKey           string
	baseURL          string
	client           *http.Client
	model            string
	maxTokens        int
	reasoningConfigs map[int]json.RawMessage // per-level raw provider JSON merged into request body; nil entries omitted
	reasoningField   string                  // response delta key carrying reasoning text; setBaseConfig applies the default when empty

	// reasoningLevel (0=off, 1=normal, 2=max) selects which reasoning_* block
	// mergeReasoningConfig merges. Never nil after setBaseConfig, and never a
	// copy: the session owns the value and hands us a pointer, because
	// :reasoning-level-set changes it while a request may be in flight. The map
	// below needs no such care — it is written once, by the model switch that
	// builds a whole new provider.
	reasoningLevel *llm.ReasoningLevel

	// serialToolCalls is model.conf `serial-tool-calls`, carried through without
	// inversion. The OpenAI protocols negate it into the request field; see
	// openai_chat_completions.go and openai_responses.go.
	serialToolCalls bool
}

// setBaseConfig applies the common config to a baseProvider.
func (b *baseProvider) setBaseConfig(cfg BaseConfig, defaultModel string) {
	b.apiKey = cfg.APIKey
	b.baseURL = strings.TrimSuffix(cfg.BaseURL, "/")
	b.model = cfg.Model
	if b.model == "" {
		b.model = defaultModel
	}
	b.client = cfg.HTTPClient
	if b.client == nil {
		// Not http.DefaultClient: this program reaches the network over HTTP/1.1
		// only (see internal/httpx), and this is the path a provider built
		// outside a session — a test's, say — would otherwise take.
		b.client = &http.Client{Transport: httpx.NewTransport()}
	}
	b.maxTokens = cfg.MaxTokens
	if b.maxTokens == 0 {
		b.maxTokens = llm.DefaultMaxTokens
	}
	b.reasoningField = strings.TrimSpace(cfg.ReasoningField)
	if b.reasoningField == "" {
		b.reasoningField = DefaultReasoningField
	}
	b.serialToolCalls = cfg.SerialToolCalls
	b.reasoningLevel = cfg.ReasoningLevel
	if b.reasoningLevel == nil {
		// No session to share with: this provider carries its own level, at the
		// zero value (off) it would have had as a plain field.
		b.reasoningLevel = llm.NewReasoningLevel(0)
	}
	if len(cfg.ReasoningConfigs) > 0 {
		b.reasoningConfigs = make(map[int]json.RawMessage, len(cfg.ReasoningConfigs))
		for k, v := range cfg.ReasoningConfigs {
			if len(v) > 0 {
				b.reasoningConfigs[k] = v
			}
		}
	}
}

// mergeReasoningConfig copies the top-level keys from the configured
// per-level reasoning JSON into body. Returns body unchanged when no
// reasoning config is registered for the current reasoning level.
//
// The user's JSON must be a flat object whose top-level keys are
// top-level request-body keys (e.g. {"thinking":{...},"output_config":{...}}
// for Anthropic). Keys are merged as parsed values, so nested objects
// become map[string]any — matching the rest of the body shape built by
// the provider. Unknown top-level keys pass through unchanged, so
// non-standard provider extensions don't need provider changes.
//
// Empty/whitespace-only JSON is treated as "no config for this level"
// and yields no merge — keeping model.conf backward compatible: missing
// reasoning_N fields never inject any wire fields.
func (b *baseProvider) mergeReasoningConfig(body map[string]any) map[string]any {
	raw, ok := b.reasoningConfigs[b.reasoningLevel.Get()]
	if !ok || len(raw) == 0 {
		return body
	}
	var overrides map[string]json.RawMessage
	if err := json.Unmarshal(raw, &overrides); err != nil {
		// Malformed JSON — leave body untouched. Providers don't
		// have a clean error channel during body construction, so
		// silent skip is safer than aborting the request. The
		// config parser should have caught obvious errors at
		// load time; this only triggers on genuinely invalid
		// JSON bytes (rare/impossible via config parser).
		return body
	}
	for k, v := range overrides {
		var parsed any
		if err := json.Unmarshal(v, &parsed); err != nil {
			continue
		}
		// An object on both sides merges rather than replaces. A provider whose
		// knob lives inside an object the body also fills — Gemini's
		// generationConfig, where the thinking config shares the object with
		// maxOutputTokens — would otherwise lose what the body put there, and
		// the user's JSON describes one key, not the whole object. Scalars and
		// arrays still replace: that is what overwriting means for them.
		if merged, ok := mergeObjects(body[k], parsed); ok {
			body[k] = merged
			continue
		}
		body[k] = parsed
	}
	return body
}

// mergeObjects merges override into base when both are JSON objects, returning
// the merged map and true. Anything else — either side not an object — reports
// false, and the caller replaces the key.
func mergeObjects(base, override any) (map[string]any, bool) {
	b, ok := base.(map[string]any)
	if !ok {
		return nil, false
	}
	o, ok := override.(map[string]any)
	if !ok {
		return nil, false
	}
	merged := make(map[string]any, len(b)+len(o))
	for k, v := range b {
		merged[k] = v
	}
	for k, v := range o {
		if nested, ok := mergeObjects(merged[k], v); ok {
			merged[k] = nested
			continue
		}
		merged[k] = v
	}
	return merged, true
}

// buildRequest creates an HTTP POST request with common headers.
func (b *baseProvider) buildRequest(ctx context.Context, urlSuffix string, body any) (*http.Request, error) {
	bodyBytes, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, "POST", b.baseURL+urlSuffix, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	return req, nil
}

// maxErrorBodyBytes bounds how much of a non-200 response body is read;
// errorSnippetMaxBytes bounds how much of it is shown. Provider error bodies
// are a few hundred bytes, so both are invisible in normal use — they exist so
// that a misbehaving endpoint (or a proxy returning an HTML error page) cannot
// allocate unbounded memory or flood the model's context through an error
// message.
const (
	maxErrorBodyBytes    = 1 << 20 // 1MB
	errorSnippetMaxBytes = 2048
)

// errorBodySnippet renders a bounded, single-line-ish excerpt of an error body.
func errorBodySnippet(body []byte) string {
	if len(body) <= errorSnippetMaxBytes {
		return string(body)
	}
	return string(body[:errorSnippetMaxBytes]) + "…[error body truncated]"
}

// parseRetryAfter parses an HTTP Retry-After header value, which is either
// delay-seconds or an HTTP-date (RFC 7231 §7.1.3). Returns 0 when the header is
// absent, unparseable, or already in the past, so the caller falls back to its
// own backoff. The value is not capped here — retryDelay caps it — so this stays
// a faithful parse of what the server said.
func parseRetryAfter(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil {
		if secs <= 0 {
			return 0
		}
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

// doRequest sends the request and handles non-200 responses.
// Returns the response body reader (caller must close).
//
// A non-200 response becomes an *llm.APIError rather than a plain error: its
// status and Retry-After are what let llm.Agent decide, structurally, whether a
// transient failure may be re-sent (see llm.IsRetryable). The Error() text is
// unchanged from the previous fmt.Errorf, so logs and user-facing messages read
// the same.
func (b *baseProvider) doRequest(req *http.Request) (io.ReadCloser, error) {
	resp, err := b.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to send request: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		// Bound the read: a proxy, captive portal, or compromised endpoint
		// returning a giant body used to be allocated in full and then
		// interpolated verbatim into an error string that reaches both the
		// terminal and the model's context.
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
		retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"))
		resp.Body.Close()
		if readErr != nil {
			return nil, &llm.APIError{
				StatusCode: resp.StatusCode,
				Body:       "failed to read error body: " + readErr.Error(),
				RetryAfter: retryAfter,
			}
		}
		return nil, &llm.APIError{
			StatusCode: resp.StatusCode,
			Body:       errorBodySnippet(body),
			RetryAfter: retryAfter,
		}
	}

	return resp.Body, nil
}

// joinSystemPrompts joins the default and extra system prompts with a blank
// line when both are non-empty, for wires that accept a single system text
// (`openai-chat-completions` and `openai-responses`).
func joinSystemPrompts(systemPrompt, extraSystemPrompt string) string {
	switch {
	case systemPrompt == "":
		return extraSystemPrompt
	case extraSystemPrompt == "":
		return systemPrompt
	default:
		return systemPrompt + "\n\n" + extraSystemPrompt
	}
}
