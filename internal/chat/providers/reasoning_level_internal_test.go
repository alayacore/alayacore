package providers

// The reasoning level is asked for once per request, not held.
//
// :reasoning-level-set is an immediate command, so the session's run() goroutine
// can store a new level while the task goroutine is inside StreamMessages. The
// provider does not hold the value — it calls a function each time it builds a
// body, and the session answers from the field run() owns. So what these tests
// pin is the provider's half: that the question is asked per request rather than
// answered once at construction.
//
// The other half — that the answer is race-free — is not this package's to
// prove. The field is written and read by one goroutine, and the task goroutine
// reaches it by asking; there is no shared value here to race over.

import (
	"encoding/json"
	"testing"

	"github.com/alayacore/alayacore/internal/config"
)

func TestReasoningLevelIsAskedPerRequest(t *testing.T) {
	level := 1
	p, err := NewOpenAIChatCompletions(BaseConfig{
		APIKey:         "test-key",
		ReasoningLevel: func() int { return level },
	})
	if err != nil {
		t.Fatalf("NewOpenAIChatCompletions: %v", err)
	}
	p.SetReasoningConfigs(map[int]json.RawMessage{
		// A distinct top-level key per level, so a body says which level it was
		// built from without having to trust the level itself.
		0: json.RawMessage(`{"lvl0":true}`),
		1: json.RawMessage(`{"lvl1":true}`),
		2: json.RawMessage(`{"lvl2":true}`),
	})

	merge := func() map[string]any {
		body := p.mergeReasoningConfig(map[string]any{})
		found := 0
		for _, key := range []string{"lvl0", "lvl1", "lvl2"} {
			if _, ok := body[key]; ok {
				found++
			}
		}
		if found != 1 {
			t.Fatalf("one merge saw %d levels of %v: %v", found,
				[]string{"lvl0", "lvl1", "lvl2"}, body)
		}
		return body
	}

	if _, ok := merge()["lvl1"]; !ok {
		t.Fatal("the first merge did not use the level the provider was built with")
	}

	// The level moves between the two merges, and nothing told the provider.
	level = 2
	if _, ok := merge()["lvl2"]; !ok {
		t.Fatal("the second merge still used the old level — the question is " +
			"answered once at construction instead of per request")
	}
}

func TestSetReasoningLevelTakesEffectOnTheNextBody(t *testing.T) {
	level := 1
	p, err := NewAnthropicMessages(BaseConfig{
		APIKey:         "test-key",
		ReasoningLevel: func() int { return level },
	})
	if err != nil {
		t.Fatalf("NewAnthropicMessages: %v", err)
	}
	p.SetReasoningConfigs(map[int]json.RawMessage{
		1: json.RawMessage(`{"thinking":{"type":"enabled"}}`),
		2: json.RawMessage(`{"thinking":{"type":"max"}}`),
	})

	first := p.mergeReasoningConfig(map[string]any{})
	if got := first["thinking"].(map[string]any)["type"]; got != "enabled" {
		t.Fatalf("level 1 merged thinking.type = %v, want enabled", got)
	}

	level = config.ReasoningLevelMax
	second := p.mergeReasoningConfig(map[string]any{})
	if got := second["thinking"].(map[string]any)["type"]; got != "max" {
		t.Fatalf("level 2 merged thinking.type = %v, want max — the new level did not reach the body", got)
	}
}

// TestProviderWithoutALevelSourceAnswersOff: a provider built outside a session
// (a test, a one-off) must behave exactly as a plain int field would — level 0,
// no fields merged — instead of panicking on a nil the caller never knew about.
func TestProviderWithoutALevelSourceAnswersOff(t *testing.T) {
	p, err := NewAnthropicMessages(BaseConfig{APIKey: "test-key"})
	if err != nil {
		t.Fatalf("NewAnthropicMessages: %v", err)
	}
	p.SetReasoningConfigs(map[int]json.RawMessage{
		0: json.RawMessage(`{"thinking":{"type":"disabled"}}`),
	})
	if got := p.reasoningLevel(); got != 0 {
		t.Fatalf("a provider with no level source answers %d, want 0 (off)", got)
	}
	body := p.mergeReasoningConfig(map[string]any{})
	if _, ok := body["thinking"]; !ok {
		t.Error("level 0's reasoning-0 config was not merged")
	}
}
