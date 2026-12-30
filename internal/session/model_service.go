package session

// Model service: model management, provider/loop creation, reasoning level.
//
// Owns modelManager, runtimeManager, and the loop/provider pair. The run() goroutine owns the service; the task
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

	"github.com/alayacore/alayacore/internal/chat"
	"github.com/alayacore/alayacore/internal/chat/factory"
	"github.com/alayacore/alayacore/internal/chat/providers"
	"github.com/alayacore/alayacore/internal/config"
	"github.com/alayacore/alayacore/internal/protocol"
)

// modelRuntime is one model's live runtime as a task sees it: the loop that
// runs the steps, the context window they are measured against, and the model's
// name.
type modelRuntime struct {
	loop         *chat.Loop
	contextLimit int64

	// modelName is the display name of the model this runtime belongs to. A
	// mid-task summarize writes a backup of the conversation
	// (saveContentToFileWithContext) and the file's active-model is this name;
	// it rides the snapshot so the task goroutine never reads modelManager,
	// which run() is allowed to rewrite while a task runs (:model-set,
	// :model-load). Reading the manager there instead would be a data race.
	modelName string
}

// modelService manages model configuration, provider/loop lifecycle, and
// reasoning/video settings.
//
// run() owns all of it. What a running task reads leaves by one of three routes,
// and which one a setting takes depends on who else reads it: the snapshot
// (runtime — taken once per task, so a switch cannot land mid-task), an atomic
// (videoDefault, contextLimit — swapped wholesale, no invariant to hold), or a
// question (the reasoning level — run() answers, because the task must see the
// value in force now rather than one taken earlier).
type modelService struct {
	manager    *modelManager
	runtimeMgr *runtimeManager

	// Model resolution state
	sessionMetaModel string // model name from session file frontmatter
	overrideModel    string // --model CLI flag override
	initError        error  // set if --model refers to a non-existent model

	// Provider — written and read by run() only. The task goroutine never
	// touches it; it reaches the model through the published runtime below.
	provider chat.Provider

	// runtime is what a task reads, and it is one snapshot rather than two
	// fields because a step belongs to one model: the loop it runs on and the
	// context limit its auto-summarize threshold is measured against have to be
	// the same model's. Two independent atomics would let a switch land between
	// the loads and pair a new, smaller window with the old threshold — which
	// does not merely mis-report, it withholds a summarize the new model needs.
	//
	// Written by run() (and by the lazy first build, which runs before a task
	// exists), read once per task by processPrompt.
	runtime atomic.Pointer[modelRuntime]

	// What every loop this service builds is configured with. See loopDeps.
	deps loopDeps

	// Settings read by a task while it runs.
	//
	// Both change while a task may be running (:reasoning-level-set,
	// :video-config-set): the task keeps going, and the change has to be visible
	// to it from its next request on.
	//
	// They get there by different routes because they have different second
	// readers. videoDefault has none — nothing pushes it anywhere — so it is a
	// plain swapped snapshot, and the pair travels together because
	// applyVideoDefault sets fps and res at once (see videoConfig). The level is
	// read from the task goroutine, so it is not a field the task can see at all:
	// it asks, and run() answers.
	reasoningLevel int

	// askReasoningLevel is how the providers this service builds reach that level.
	// A function rather than a pointer to the field because the caller is the task
	// goroutine and the field belongs to run().
	askReasoningLevel func() int

	videoDefault atomic.Pointer[videoConfig]

	// Context limit derived from active model config. Atomic because two
	// directions reach it: run() stores it while resolving and publishing, and
	// Session.contextLimit() reads it as the fallback for a session whose runtime
	// is not published yet — a function the task goroutine also calls, and from
	// which it cannot tell that the fallback is unreachable once a task is
	// running. The number a task actually measures against is the snapshot's.
	contextLimit atomic.Int64

	// Configuration passed through from Session for loop creation
	debugDir string
	proxyURL string
}

// loopDeps is what every loop a model service builds is configured with.
//
// It is a parameter rather than fields set afterwards because the alternative
// fails quietly, and quietly is the worst available outcome here. A loop with
// no Clock reads the wall clock, so a test that pins times has to say so; an
// loop with no IDs numbers from a counter of its own, which is right for a
// caller that keeps no conversation and wrong for one that persists — its
// numbers would not continue past the ones a reopened session file holds.
// Neither case crashes and neither complains: they produce frames and parts
// that disagree about when a block appeared, or IDs a reopened record cannot
// resolve, and the disagreement surfaces much later as a display bug someone has
// to go and chase.
//
// A parameter means the caller states what it wants at the one place the service
// is built, and the compiler is what says so when it does not.
type loopDeps struct {
	confirmer chat.Confirmer
	ids       func() uint64
	clock     func() time.Time
}

// newModelService creates a modelService with the given managers and the
// dependencies every loop it builds will carry.
//
// askReasoningLevel is how the providers it builds ask for the reasoning level: the
// task goroutine reaches it through here, and only run() touches the field it
// answers from. A nil leaves a provider unable to ask, which setBaseConfig
// covers by answering 0 itself.
func newModelService(manager *modelManager, runtimeMgr *runtimeManager, deps loopDeps, askReasoningLevel func() int) *modelService {
	ms := &modelService{
		manager:           manager,
		runtimeMgr:        runtimeMgr,
		deps:              deps,
		askReasoningLevel: askReasoningLevel,
	}
	ms.reasoningLevel = config.DefaultReasoningLevel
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
// the correct limit before SwitchModel runs — loop creation is lazy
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

// SwitchModel creates a new provider and loop for the given model config.
func (ms *modelService) SwitchModel(modelConfig *modelConfig, baseTools []chat.Tool, systemPrompt, extraSystemPrompt string, maxSteps int) error {
	provider, loop, err := ms.createProviderAndLoop(modelConfig, baseTools, systemPrompt, extraSystemPrompt, maxSteps)
	if err != nil {
		return err
	}
	ms.provider = provider
	ms.contextLimit.Store(int64(modelConfig.ContextLimit))
	if ms.provider != nil {
		ms.provider.SetReasoningConfigs(modelConfig.ReasoningConfigs())
	}
	ms.publishRuntimeFor(loop, modelConfig.Name)
	return nil
}

// publishRuntime swaps in a loop together with the context limit in force for
// it, naming the active model. The limit lives on the service — run() stores it
// while resolving the active model, before any loop exists — so this is where
// the two are married into the one value a task reads.
func (ms *modelService) publishRuntime(loop *chat.Loop) {
	ms.publishRuntimeFor(loop, ms.ActiveModelName())
}

// publishRuntimeFor is publishRuntime with the model's name stated by the
// caller: SwitchModel knows which model it just built, and must not depend on
// the manager already naming it as active.
func (ms *modelService) publishRuntimeFor(loop *chat.Loop, modelName string) {
	ms.runtime.Store(&modelRuntime{
		loop:         loop,
		contextLimit: ms.contextLimit.Load(),
		modelName:    modelName,
	})
}

// currentRuntime is the snapshot a task works from, or nil before the first
// loop is built.
func (ms *modelService) currentRuntime() *modelRuntime { return ms.runtime.Load() }

// EnsureInitialized checks if loop/provider are ready; if not, creates them
// from the active model. Safe to call multiple times — fast path when ready.
//
// Each failure carries the code a client acts on: nothing configured, nothing
// initialized, or the model subsystem refusing to build. Returning them bare
// would put the command plane's internal-unclassified fallback on the wire, which tells
// a caller nothing about whether to fix its config or its provider.
func (ms *modelService) EnsureInitialized(baseTools []chat.Tool, systemPrompt, extraSystemPrompt string, maxSteps int) error {
	if rt := ms.currentRuntime(); rt != nil && rt.loop != nil && ms.provider != nil {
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

// Reset clears the loop and provider (e.g. after MCP init updates tools/prompt).
func (ms *modelService) Reset() {
	ms.publishRuntime(nil)
	ms.provider = nil
}

// ============================================================================
// Settings
// ============================================================================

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
// there is no global video state to push (see chat.VideoPart).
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
// the provider decide" travels (see chat.VideoPart).
func (ms *modelService) VideoConfig() videoConfig {
	if d := ms.videoDefault.Load(); d != nil {
		return *d
	}
	return videoConfig{}
}

// ============================================================================
// Provider/Loop Creation
// ============================================================================

func (ms *modelService) createProviderAndLoop(
	modelConfig *modelConfig,
	baseTools []chat.Tool,
	systemPrompt, extraSystemPrompt string,
	maxSteps int,
) (chat.Provider, *chat.Loop, error) {
	provider, err := ms.createProviderFromConfig(modelConfig)
	if err != nil {
		return nil, nil, err
	}
	loop := chat.NewLoop(chat.LoopConfig{
		Provider:          provider,
		Tools:             baseTools,
		SystemPrompt:      systemPrompt,
		ExtraSystemPrompt: extraSystemPrompt,
		MaxSteps:          maxSteps,
		// nil stays nil: "not declared" must reach the loop as the zero value
		// it already treats as "the protocol decides", and an empty declaration
		// ("no media") must not be confused with it.
		InputModalities: modelConfig.InputModalities,
		Confirmer:       ms.deps.confirmer,
		IDs:             ms.deps.ids,
		Clock:           ms.deps.clock,
	})
	return provider, loop, nil
}

// ============================================================================
// Package-level helper
// ============================================================================

// createProviderFromConfig builds one provider for modelCfg.
//
// A method rather than a package function because the provider needs one piece of
// session state at construction: how to ask for the reasoning level it reads on
// every request. What it gets is ms.askReasoningLevel, which reaches the field
// run() answers from — not the field, which belongs to a goroutine the provider
// is not on.
func (ms *modelService) createProviderFromConfig(modelCfg *modelConfig) (chat.Provider, error) {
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
		ReasoningLevel:   ms.askReasoningLevel,
		ReasoningConfigs: modelCfg.ReasoningConfigs(),
		ReasoningField:   modelCfg.ReasoningField,
	})
}
