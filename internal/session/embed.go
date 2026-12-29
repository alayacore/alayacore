package session

import _ "embed"

// summarizePrompt is the prompt sent to the LLM to summarize the
// conversation for continuation. Shared by every summarize path — the
// task-start auto-summarize, the between-steps compaction, and the
// :summarize command — so behavior stays consistent.
//
//go:embed summarize_prompt.md
var summarizePrompt string

// defaultModelConfig is the default model configuration written when config
// file is empty, and the example NoModelsErrorMessage shows. The text lives in
// model.conf beside this file — the same file a user gets at ~/.alayacore, as a
// config file, so it is edited as one, without Go string escaping in the way.
//
// It holds one entry per wire protocol this build speaks —
// openai-chat-completions, openai-responses, anthropic-messages and
// google-generate-content — each with the reasoning-0/1/2 blocks that
// protocol's provider takes, so a first run shows every protocol's shape to
// edit rather than only the endpoint the author happened to use.
//
// The API keys are placeholders: the file is a template, and nothing answers
// until a real key replaces one.
//
// No max-tokens here on purpose: context-limit is 1M and the built-in 131072
// default is calibrated for exactly that window (an eighth of it) — this is the
// one size that does not have to name its own cap. A window of 262144 or less
// would (docs/context-tracking.md).
//
//go:embed model.conf
var defaultModelConfig string
