package providers

// The wire vocabulary these providers share. The domain's own names live in
// chat and protocol; these three are what the APIs call the same things, spelled
// once because all four providers say them and a second spelling of one of them
// is a second thing to keep in step.
const (
	// wireRoleUser is the user role on every one of these wires — Anthropic also
	// remaps a tool result onto it, and Gemini has only this and model.
	wireRoleUser = "user"

	// stopReasonMaxTokens is the truncation stop reason, in the spelling
	// chat.Loop reads (it checks for max_tokens or length).
	stopReasonMaxTokens = "max_tokens"

	// stopReasonStop is a completed answer that did not ask for work.
	stopReasonStop = "stop"

	// stopReasonToolUse is a step whose model asked for tool calls.
	stopReasonToolUse = "tool_use"
)
