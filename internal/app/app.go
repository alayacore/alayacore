package app

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/alayacore/alayacore/internal/config"
	"github.com/alayacore/alayacore/internal/llm"
	"github.com/alayacore/alayacore/internal/mcp"
	"github.com/alayacore/alayacore/internal/mcp/auth"
	"github.com/alayacore/alayacore/internal/skills"
	"github.com/alayacore/alayacore/internal/tools"
	"github.com/alayacore/alayacore/internal/tools/shell"
)

// systemPromptBase is the part of the prompt that holds on every machine and
// for every tool set: the rules. It names no specific tool and no execution
// mode — the tests pin both — and nothing that depends on the machine or on
// --builtin-tools belongs here: the rg sentence is baseSystemPrompt's to add,
// the skills section's workdir clause is systemPromptSkills's.
const systemPromptBase = `Verify with tools before you claim: read the file, run the command, check the result; if you did not, say so.

Search before reading: locate code and patterns with whatever tools or commands you have, then read files for detailed inspection.

Tool calls you make together may run concurrently and in any order. Batch independent calls; put a call that needs another call's result in a later step.`

// systemPromptSkills is the skills section: what the <available_skills> block
// below is, and how to act on it. The workdir clause names the shell tool's
// argument, so it is said only when that tool is enabled — the same rule the
// rg sentence follows. The folder is still named without the tool: it is what
// a relative path in a skill resolves against, however the command is run.
func systemPromptSkills(shellTool bool) string {
	const head = `Check <available_skills> below; read the <location> file to load relevant skill instructions. Skill instructions may use relative paths (scripts/, references/)`
	if shellTool {
		return head + ` - run them with the shell tool's workdir set to the skill's own directory, which is the folder containing <location>.`
	}
	return head + ` - run them with the working directory set to the folder containing <location>.`
}

// systemPromptRgHint is added to the base prompt only when ripgrep is on PATH
// and the shell tool is enabled: the model already knows rg, and what it
// cannot see is whether this machine has it. Naming a binary that is not
// installed would buy a failed command and a wasted step; with no rg, saying
// nothing is the statement. It carries the machine's fact and how to reach
// it, and nothing else — the rule it serves is stated once, in
// systemPromptBase.
const systemPromptRgHint = `rg (ripgrep) is on PATH: use the shell tool with rg to search.`

// systemPromptCWD is the working-directory line that ends System Message 1.
// The directory anchors absolute paths for every path-taking tool (see
// docs/architecture.md for the placement rationale). When the shell tool is
// enabled the line also carries the half a directory alone leaves the model to
// infer: that a command already starts there.
//
// The clause is not decoration. Told only the directory, a model can read the
// line as the place to move to and answer it with a `cd <dir> && ...` — paying
// tokens and a quoting hazard for a directory it was already in. Smaller local
// models do this even on a fresh context; "already start here" is what closes
// that reading. The forbidding half — do not prepend cd — is stated once, in
// the shell tool's own description, where the call is written; this line
// states the fact and leaves the rule to that one home. The clause is gated on
// the shell tool like the rg sentence and the skills workdir clause: with no
// shell tool it would name a tool that is not in the request.
func systemPromptCWD(cwd string, shellTool bool) string {
	line := "Current working directory: " + cwd
	if shellTool {
		line += " (shell commands already start here)"
	}
	return line
}

// baseSystemPrompt is systemPromptBase plus the one piece of it that depends
// on the machine and the enabled tools rather than on the source: the rg
// sentence, which only makes sense when rg is installed and the shell tool
// can run it.
func baseSystemPrompt(rgOnPath, shellTool bool) string {
	if rgOnPath && shellTool {
		return systemPromptBase + "\n\n" + systemPromptRgHint
	}
	return systemPromptBase
}

// ripgrepOnPath reports whether rg is executable from PATH.
func ripgrepOnPath() bool {
	_, err := exec.LookPath("rg")
	return err == nil
}

// hasShellTool reports whether the shell tool is among the enabled built-ins
// — the rg sentence and the skills section's workdir clause both name it, so
// both would be wrong without it.
func hasShellTool(list []llm.Tool) bool {
	for _, t := range list {
		if t.Definition.Name == "shell" {
			return true
		}
	}
	return false
}

// Config holds the common app configuration
type Config struct {
	Cfg               *config.Settings
	AgentTools        []llm.Tool
	SystemPrompt      string   // Default system prompt (always present)
	ExtraSystemPrompt string   // User-provided extra system prompt via --system flag
	MaxSteps          int      // Maximum agent loop steps
	ToolConfirmTools  []string // Tool names requiring user confirmation

	// MCPInit provides asynchronous MCP initialization.
	// If non-nil, MCP servers are configured and initialization is
	// running in the background. The session manages init results
	// internally — the adapter receives progress via system messages.
	MCPInit *mcp.Initializer

	// StartupErrors contains errors from skills loading and MCP config
	// parsing. These are emitted as frame system messages during session
	// startup so the user sees them even in TUI mode.
	StartupErrors []string

	// Notices contains what startup decided that the user cannot otherwise
	// see — the outcome of skill discovery, including the case where it
	// discovered nothing.
	Notices []string
}

// Setup initializes the common app components.
//
// Fast path: skills, built-in tools, MCP config parsing (no connections).
// MCP initialization (connect, discover) runs asynchronously via cfg.AsyncMCP.
// The session manages init results internally — the adapter only needs
// AsyncMCP for TUI lifecycle checks (e.g. init overlay).
func Setup(cfg *config.Settings) (*Config, error) {
	skillsManager := skills.NewManager(cfg.Skills)

	// Apply command timeout before tools are created, so that
	// NewShellTool() picks up the correct value for its
	// LLM-facing description.
	shell.DefaultCommandTimeout = time.Duration(cfg.CommandTimeout) * time.Second

	agentTools, err := tools.DefaultTools(cfg.BuiltinTools)
	if err != nil {
		return nil, fmt.Errorf("invalid --builtin-tools: %w", err)
	}

	var startupErrors []string
	startupErrors = append(startupErrors, skillsManager.GetLoadErrors()...)

	// What discovery ended up doing, including the case where it did nothing.
	notices := skillsManager.GetNotices()

	// ========================================================================
	// MCP (Model Context Protocol) — async initialization
	// ========================================================================
	mcpInit, mcpErrors := initMCPAsync(cfg)
	startupErrors = append(startupErrors, mcpErrors...)

	// ========================================================================
	// System Prompt Construction (base — without MCP sections)
	// ========================================================================

	shellTool := hasShellTool(agentTools)
	systemPrompt := baseSystemPrompt(ripgrepOnPath(), shellTool)

	// Only include SKILLS section when skills are actually available
	skillsFragment := skillsManager.GenerateSystemPromptFragment()
	if skillsFragment != "" {
		systemPrompt = systemPrompt + "\n\n" + systemPromptSkills(shellTool) + "\n\n" + skillsFragment
	}

	// Append CWD at the end so the LLM constructs correct absolute paths
	// from the first tool call — and, with the shell tool, so it knows the
	// shell already starts there (systemPromptCWD). Placed last for API
	// cache reuse — stable portion stays cached, only the suffix changes
	// per project. See docs/architecture.md for rationale.
	cwd, err := os.Getwd()
	if err == nil && cwd != "" {
		systemPrompt = systemPrompt + "\n\n" + systemPromptCWD(cwd, shellTool)
	}

	// Note: MCP sections (instructions, resources, prompts) are NOT added here.
	// They'll be appended dynamically when async MCP init completes —
	// the session applies them internally via applyMCPUpdate.

	return &Config{
		Cfg:               cfg,
		AgentTools:        agentTools, // no MCP tools yet
		SystemPrompt:      systemPrompt,
		ExtraSystemPrompt: cfg.SystemPrompt,
		MaxSteps:          cfg.MaxSteps,
		ToolConfirmTools:  cfg.ToolConfirm,
		MCPInit:           mcpInit,
		StartupErrors:     startupErrors,
		Notices:           notices,
	}, nil
}

// initMCPAsync starts asynchronous MCP initialization.
// Returns an Init (nil if no MCP servers configured) and any config
// parsing errors. The Init is NOT started yet — the session starts
// it when the main event loop begins.
func initMCPAsync(cfg *config.Settings) (*mcp.Initializer, []string) {
	mcpConfigs, startupErrors := mcp.LoadConfigs(cfg)
	if len(mcpConfigs) == 0 {
		return nil, startupErrors
	}

	for i := range mcpConfigs {
		mcpConfigs[i].DebugDir = cfg.DebugLogDir
	}

	if tokenStore := createTokenStore(cfg); tokenStore != nil {
		for i := range mcpConfigs {
			mcpConfigs[i].TokenStore = tokenStore
		}
	}

	mcpInit := mcp.NewInitializer(mcpConfigs)
	return mcpInit, startupErrors
}

// createTokenStore creates a FileTokenStore for persisting MCP OAuth tokens.
// Returns nil if the config directory cannot be determined.
func createTokenStore(cfg *config.Settings) *auth.FileTokenStore {
	// Derive token directory from the config path directory (parent of mcp.conf).
	tokenDir := filepath.Join(filepath.Dir(cfg.MCPConfigPath), "mcp-cache")
	return auth.NewFileTokenStore(tokenDir)
}
