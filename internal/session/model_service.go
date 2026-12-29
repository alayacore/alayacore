package session

// Model service: model management, provider/agent creation, reasoning level.
//
// Owns modelManager, runtimeManager, and the agent/provider pair. The run() goroutine owns the service; the task
// goroutine reaches the model through the published runtime snapshot, which is
// the one piece of state a switch and a running step share — see the field's
// comment in the struct.
//
// The two settings a running task must see change (:reasoning-level-set,
// :video-config-set) are held atomically too — see the fields below.

import (
	"fmt"
	"sync/atomic"
	"time"

	"github.com/alayacore/alayacore/internal/config"
	"github.com/alayacore/alayacore/internal/llm"
	"github.com/alayacore/alayacore/internal/llm/factory"
	"github.com/alayacore/alayacore/internal/llm/providers"
	"github.com/alayacore/alayacore/internal/protocol"
)

// modelRuntime is one model's live runtime as a task sees it: the agent that
// runs the steps, the context window they are measured against, and the model's
// name.
type modelRuntime struct {
	agent        *llm.Agent
	contextLimit int64

	// modelName is the display name of the model this runtime belongs to. A
	// mid-task summarize writes a backup of the conversation
	// (saveContentToFileWithContext) and the file's active-model is this name;
	// it rides the snapshot so the task goroutine never reads modelManager,
	// which run() is allowed to rewrite while a task runs (:model-set,
	// :model-load). Reading the manager there instead would be a data race.
	modelName string
}

// modelService manages model configuration, provider/agent lifecycle, and
// reasoning/video settings. All owned by the run() goroutine, except the two
// atomically held settings a running task reads.
type modelService struct {
	manager    *modelManager
	runtimeMgr *runtimeManager

	// Model resolution state
	sessionMetaModel string // model name from session file frontmatter
	overrideModel    string // --model CLI flag override
	initError        error  // set if --model refers to a non-existent model

	// Provider — written and read by run() only. The task goroutine never
	// touches it; it reaches the model through the published runtime below.
	provider llm.Provider

	// runtime is what a task reads, and it is one snapshot rather than two
	// fields because a step belongs to one model: the agent it runs on and the
	// context limit its auto-summarize threshold is measured against have to be
	// the same model's. Two independent atomics would let a switch land between
	// the loads and pair a new, smaller window with the old threshold — which
	// does not merely mis-report, it withholds a summarize the new model needs.
	//
	// Written by run() (and by the lazy first build, which runs before a task
	// exists), read once per task by processPrompt.
	runtime atomic.Pointer[modelRuntime]

	// What every agent this service builds is configured with. See agentDeps.
	deps agentDeps

	// Settings read by a task while it runs.
	//
	// These two are written while a task may be running
	// (:reasoning-level-set, :video-config-set): the task keeps going, and the change
	// has to be visible to it from its next request on.
	//
	// reasoningLevel is shared, not copied: this is the one instance, and the
	// provider reads through a pointer to it (llm.ReasoningLevel) instead of
	// holding a second copy that every provider construction had to be told about.
	// videoDefault has no second reader — nothing pushes it anywhere — so it is a
	// plain swapped snapshot; the pair travels together because applyVideoDefault
	// sets fps and res at once (see videoConfig).
	reasoningLevel llm.ReasoningLevel
	videoDefault   atomic.Pointer[videoConfig]

	// Context limit derived from active model config. Atomic because two
	// directions reach it: run() stores it while resolving and publishing, and
	// Session.contextLimit() reads it as the fallback for a session whose runtime
	// is not published yet — a function the task goroutine also calls, and from
	// which it cannot tell that the fallback is unreachable once a task is
	// running. The number a task actually measures against is the snapshot's.
	contextLimit atomic.Int64

	// Configuration passed through from Session for agent creation
	debugDir string
	proxyURL string
}

// agentDeps is what every agent a model service builds is configured with.
//
// It is a parameter rather than fields set afterwards because the alternative
// fails quietly, and quietly is the worst available outcome here. An agent with
// no Clock reads the wall clock, so a test that pins times has to say so; an
// agent with no IDs numbers from a counter of its own, which is right for a
// caller that keeps no conversation and wrong for one that persists — its
// numbers would not continue past the ones a reopened session file holds.
// Neither case crashes and neither complains: they produce frames and parts
// that disagree about when a block appeared, or IDs a reopened record cannot
// resolve, and the disagreement surfaces much later as a display bug someone has
// to go and chase.
//
// A parameter means the caller states what it wants at the one place the service
// is built, and the compiler is what says so when it does not.
type agentDeps struct {
	confirmer llm.Confirmer
	ids       func() uint64
	clock     func() time.Time
}

// newModelService creates a modelService with the given managers and the
// dependencies every agent it builds will carry.
func newModelService(manager *modelManager, runtimeMgr *runtimeManager, deps agentDeps) *modelService {
	ms := &modelService{
		manager:    manager,
		runtimeMgr: runtimeMgr,
		deps:       deps,
	}
	ms.reasoningLevel.Set(config.DefaultReasoningLevel)
	return ms
}

// ============================================================================
// Accessors (safe from task goroutine — written before task starts)
// ============================================================================

// ActiveModelName returns the active model's display name, or "".
func (ms *modelService) ActiveModelName() string {
	if ms.manager == nil {
		return ""
	}
	if model := ms.manager.getActive(); model != nil {
		return model.Name
	}
	return ""
}

// ActiveModel returns the active model config, or nil.
func (ms *modelService) ActiveModel() *modelConfig {
	if ms.manager == nil {
		return nil
	}
	return ms.manager.getActive()
}

// ActiveModelID returns the active model's ID.
func (ms *modelService) ActiveModelID() int {
	if ms.manager == nil {
		return 0
	}
	return ms.manager.getActiveID()
}

// HasModels returns true if at least one model is configured.
func (ms *modelService) HasModels() bool {
	return ms.manager != nil && ms.manager.hasModels()
}

// ModelConfigPath returns the path to the model config file.
func (ms *modelService) ModelConfigPath() string {
	if ms.manager == nil {
		return ""
	}
	return ms.manager.getFilePath()
}

// GetLoadErrors returns model config parse/validation errors.
func (ms *modelService) GetLoadErrors() []string {
	if ms.manager == nil {
		return nil
	}
	return ms.manager.getLoadErrors()
}

// HasRejected returns true if model configs were present but ALL were
// rejected (no usable models remain).
func (ms *modelService) HasRejected() bool {
	return ms.manager != nil && ms.manager.hasRejected()
}

// GetModels returns all configured models.
func (ms *modelService) GetModels() []modelConfig {
	if ms.manager == nil {
		return nil
	}
	return ms.manager.getModels()
}

// ============================================================================
// Model Resolution (priority chain)
// ============================================================================

// ResolveActiveModel applies the standard priority chain:
// runtime.conf → session file frontmatter → --model CLI flag.
// It also syncs the derived context limit from the resolved model so
// the startup model broadcast (sendSystemInfo(systemInfoAll)) carries
// the correct limit before SwitchModel runs — agent creation is lazy
// (first task), so SwitchModel alone would leave the limit at 0 for the
// entire startup broadcast and break the status bar's "tokens/limit".
func (ms *modelService) ResolveActiveModel() {
	ms.setActiveFromRuntimeConfig()
	ms.setActiveFromSessionMeta()
	ms.setActiveFromCliFlag()
	if model := ms.ActiveModel(); model != nil {
		ms.contextLimit.Store(int64(model.ContextLimit))
	}
}

func (ms *modelService) setActiveFromRuntimeConfig() {
	if ms.manager == nil || ms.runtimeMgr == nil {
		return
	}
	activeModelName := ms.runtimeMgr.getActiveModel()
	if activeModelName != "" {
		if err := ms.manager.setActiveByName(activeModelName); err == nil {
			return
		}
	}
	ms.manager.setActiveToFirst()
}

func (ms *modelService) setActiveFromSessionMeta() {
	if ms.sessionMetaModel == "" || ms.manager == nil {
		return
	}
	_ = ms.manager.setActiveByName(ms.sessionMetaModel)
}

func (ms *modelService) setActiveFromCliFlag() {
	if ms.overrideModel == "" || ms.manager == nil {
		return
	}
	if err := ms.manager.setActiveByName(ms.overrideModel); err != nil {
		ms.initError = err
	}
}

// ============================================================================
// Model Switching
// ============================================================================

// SwitchModel creates a new provider and agent for the given model config.
func (ms *modelService) SwitchModel(modelConfig *modelConfig, baseTools []llm.Tool, systemPrompt, extraSystemPrompt string, maxSteps int) error {
	provider, agent, err := ms.createProviderAndAgent(modelConfig, baseTools, systemPrompt, extraSystemPrompt, maxSteps)
	if err != nil {
		return err
	}
	ms.provider = provider
	ms.contextLimit.Store(int64(modelConfig.ContextLimit))
	if ms.provider != nil {
		ms.provider.SetReasoningConfigs(modelConfig.ReasoningConfigs())
	}
	ms.publishRuntimeFor(agent, modelConfig.Name)
	return nil
}

// publishRuntime swaps in an agent together with the context limit in force for
// it, naming the active model. The limit lives on the service — run() stores it
// while resolving the active model, before any agent exists — so this is where
// the two are married into the one value a task reads.
func (ms *modelService) publishRuntime(agent *llm.Agent) {
	ms.publishRuntimeFor(agent, ms.ActiveModelName())
}

// publishRuntimeFor is publishRuntime with the model's name stated by the
// caller: SwitchModel knows which model it just built, and must not depend on
// the manager already naming it as active.
func (ms *modelService) publishRuntimeFor(agent *llm.Agent, modelName string) {
	ms.runtime.Store(&modelRuntime{
		agent:        agent,
		contextLimit: ms.contextLimit.Load(),
		modelName:    modelName,
	})
}

// currentRuntime is the snapshot a task works from, or nil before the first
// agent is built.
func (ms *modelService) currentRuntime() *modelRuntime { return ms.runtime.Load() }

// EnsureInitialized checks if agent/provider are ready; if not, creates them
// from the active model. Safe to call multiple times — fast path when ready.
//
// Each failure carries the code a client acts on: nothing configured, nothing
// initialized, or the model subsystem refusing to build. Returning them bare
// would put the command plane's internal-unclassified fallback on the wire, which tells
// a caller nothing about whether to fix its config or its provider.
func (ms *modelService) EnsureInitialized(baseTools []llm.Tool, systemPrompt, extraSystemPrompt string, maxSteps int) error {
	if rt := ms.currentRuntime(); rt != nil && rt.agent != nil && ms.provider != nil {
		return nil
	}
	if ms.manager == nil {
		return &cmdErr{Code: protocol.ErrCodeInternalNotInitialized, Message: "model manager not initialized"}
	}
	activeModel := ms.manager.getActive()
	if activeModel == nil {
		return &cmdErr{Code: protocol.ErrCodeConfigMissing, Message: "no model configured; please add a model to model.conf"}
	}
	if err := ms.SwitchModel(activeModel, baseTools, systemPrompt, extraSystemPrompt, maxSteps); err != nil {
		return &cmdErr{Code: protocol.ErrCodeConfigModelFailed, Message: err.Error()}
	}
	return nil
}

// Reset clears the agent and provider (e.g. after MCP init updates tools/prompt).
func (ms *modelService) Reset() {
	ms.publishRuntime(nil)
	ms.provider = nil
}

// ============================================================================
// Settings
// ============================================================================

// SetReasoningLevel sets the reasoning level.
//
// Callable from run() while a task runs (:reasoning-level-set can arrive mid-task). One
// store reaches every reader: the provider, which builds the next request body
// from this object, and the session's own consumers — the SM reasoning frame and
// the session file's metadata, the latter written from the task goroutine. A
// request already being built keeps the level it started with; the next one picks
// this up.
func (ms *modelService) SetReasoningLevel(level int) {
	ms.reasoningLevel.Set(level)
}

// ReasoningLevel returns the current reasoning level.
//
// Safe from the task goroutine.
func (ms *modelService) ReasoningLevel() int {
	return ms.reasoningLevel.Get()
}

// videoConfig is one snapshot of the session's video default.
//
// A struct rather than two fields because fps and res are read together — by
// applyVideoDefault, which fills them in on a VideoPart — and two independent
// reads could pair the new fps with the old res, a setting that never existed.
// One pointer, swapped whole, makes the pair indivisible.
type videoConfig struct {
	FPS float64
	Res int
}

// SetVideoConfig sets the default video FPS and resolution applied to videos
// that enter a session. It is a session-level *default*: each VideoPart
// snapshots the value when it is ingested, so changing the default never
// rewrites a message already in the record. Nothing is pushed to the provider —
// there is no global video state to push (see llm.VideoPart).
//
// Callable from run() while a task runs (:video-config-set can arrive mid-task): the task
// goroutine fills the video it is producing from whichever snapshot it loads,
// and the next video gets this one.
func (ms *modelService) SetVideoConfig(fps float64, resolution int) {
	ms.videoDefault.Store(&videoConfig{FPS: fps, Res: resolution})
}

// VideoConfig returns the video default as it was at one instant.
//
// Safe from the task goroutine. Unset (never configured) and 0/0 are the same
// thing: a part with no settings of its own carries 0/0, which is how "let
// the provider decide" travels (see llm.VideoPart).
func (ms *modelService) VideoConfig() videoConfig {
	if d := ms.videoDefault.Load(); d != nil {
		return *d
	}
	return videoConfig{}
}

// ============================================================================
// Provider/Agent Creation
// ============================================================================

func (ms *modelService) createProviderAndAgent(
	modelConfig *modelConfig,
	baseTools []llm.Tool,
	systemPrompt, extraSystemPrompt string,
	maxSteps int,
) (llm.Provider, *llm.Agent, error) {
	provider, err := ms.createProviderFromConfig(modelConfig)
	if err != nil {
		return nil, nil, err
	}
	agent := llm.NewAgent(llm.AgentConfig{
		Provider:          provider,
		Tools:             baseTools,
		SystemPrompt:      systemPrompt,
		ExtraSystemPrompt: extraSystemPrompt,
		MaxSteps:          maxSteps,
		// nil stays nil: "not declared" must reach the agent as the zero value
		// it already treats as "the protocol decides", and an empty declaration
		// ("no media") must not be confused with it.
		InputModalities: modelConfig.InputModalities,
		Confirmer:       ms.deps.confirmer,
		IDs:             ms.deps.ids,
		Clock:           ms.deps.clock,
	})
	return provider, agent, nil
}

// ============================================================================
// Package-level helper
// ============================================================================

// createProviderFromConfig builds one provider for modelCfg.
//
// A method rather than a package function because the provider needs one piece of
// session state at construction: the reasoning level object it will read on every
// request. Handing over the address of ms.reasoningLevel is what makes the level
// one value instead of a copy each side has to keep in step.
func (ms *modelService) createProviderFromConfig(modelCfg *modelConfig) (llm.Provider, error) {
	client, err := providers.NewHTTPClient(ms.proxyURL, ms.debugDir)
	if err != nil {
		return nil, fmt.Errorf("provider: failed to create HTTP client: %w", err)
	}

	return factory.NewProvider(factory.ProviderConfig{
		Type:             modelCfg.ProtocolType,
		APIKey:           modelCfg.APIKey,
		BaseURL:          modelCfg.BaseURL,
		Model:            modelCfg.ModelID,
		HTTPClient:       client,
		MaxTokens:        modelCfg.MaxTokens,
		ReasoningLevel:   &ms.reasoningLevel,
		ReasoningConfigs: modelCfg.ReasoningConfigs(),
		ReasoningField:   modelCfg.ReasoningField,
	})
}
