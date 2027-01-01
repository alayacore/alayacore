package session

// Model service: model management, the session's loop, reasoning and video.
//
// Owns modelManager, runtimeManager, and the model in force. The run() goroutine
// owns all of it; a running task reaches it by asking — see modelService.

import (
	"fmt"
	"io"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/alayacore/alayacore/internal/chat"
	"github.com/alayacore/alayacore/internal/chat/factory"
	"github.com/alayacore/alayacore/internal/chat/providers"
	"github.com/alayacore/alayacore/internal/config"
	"github.com/alayacore/alayacore/internal/debug"
	"github.com/alayacore/alayacore/internal/protocol"
)

// modelRuntime is what a task needs to run a step: the loop that walks it, the
// model the request goes to, the window the request is measured against, and
// the model's name.
type modelRuntime struct {
	// loop is here because a walk needs one to be started. It is the session's
	// rather than the model's — see SwitchModel.
	loop *chat.Loop

	// model is what a step runs on: the provider and the modalities it accepts.
	model chat.Model

	contextLimit int64

	// modelName is the display name of the model in force, and a mid-task
	// summarize writes it into the backup's session file
	// (saveContentToFileWithContext). It is asked for along with the rest,
	// because the manager it would otherwise be read from is run()'s, and run()
	// rewrites it while a task runs (:model-set, :model-load).
	modelName string
}

// modelService manages model configuration, the session's loop, and the
// reasoning/video settings.
//
// run() owns all of it. A setting a running task must see leaves by one of two
// routes, and which one it takes depends on who else reads it: a question, when
// the reader is the task goroutine (the model in force, the reasoning level), or
// an atomic when nothing else reads it and so there is no one to ask
// (videoDefault). Everything else on this service is run()'s alone.
type modelService struct {
	manager    *modelManager
	runtimeMgr *runtimeManager

	// Model resolution state
	sessionMetaModel string // model name from session file frontmatter
	overrideModel    string // --model CLI flag override
	initError        error  // set if --model refers to a non-existent model

	// runtime is reached by a task through Session.askRuntime, never by reading
	// the field.
	runtime modelRuntime

	// What every loop this service builds is configured with. See loopDeps.
	deps loopDeps

	// reasoningLevel changes while a task may be running
	// (:reasoning-level-set): the task keeps going and sees the new level from
	// its next request on.
	reasoningLevel int

	// askReasoningLevel is how the providers this service builds reach that
	// level. The caller is the task goroutine and the field belongs to run().
	askReasoningLevel func() int

	videoDefault atomic.Pointer[videoConfig]

	// What the run's HTTP client is built from. Both are fixed at construction:
	// a proxy is a setting of the program and a debug log is a setting of the run.
	debugDir string
	proxyURL string

	// client is that client, built once — see httpClient.
	client *http.Client

	// debugLog is the file that client writes its request log to, held so the run
	// can close it. It is the same writer httpClient hands the client; keeping it
	// here is what lets the descriptor out at the end rather than at process exit.
	debugLog io.WriteCloser
}

// loopDeps is what every loop a model service builds is configured with.
//
// All three have to be stated here, because leaving one out fails quietly. A
// loop with no Clock reads the wall clock, so a test that pins times has to say
// so; a loop with no IDs numbers from a counter of its own, which is right for a
// caller that keeps no conversation and wrong for one that persists — its
// numbers would not continue past the ones a reopened session file holds.
// Neither case crashes and neither complains: they produce frames and parts
// that disagree about when a block appeared, or IDs a reopened record cannot
// resolve, and the disagreement surfaces much later as a display bug someone has
// to go and chase.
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
// Accessors (run()'s goroutine)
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

// ActiveModelContextLimit returns the active model's context window, 0 when no
// model is configured.
func (ms *modelService) ActiveModelContextLimit() int64 {
	if model := ms.ActiveModel(); model != nil {
		return int64(model.ContextLimit)
	}
	return 0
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
//
// It publishes nothing: the resolved model's own context limit is what the
// startup model broadcast (sendSystemInfo(systemInfoAll)) reports, read from the
// manager rather than copied into a field of its own, so the status bar carries
// a real "tokens/limit" before any loop exists.
func (ms *modelService) ResolveActiveModel() {
	ms.setActiveFromRuntimeConfig()
	ms.setActiveFromSessionMeta()
	ms.setActiveFromCliFlag()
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

// SwitchModel makes modelConfig the model in force. It writes state and nothing
// else.
//
// It does not rebuild the loop, and it cannot reach a step in flight: that step
// was handed the provider it is streaming from, so replacing the state leaves it
// serving on the one it holds. The next step asks for the state and gets this
// one, which is what lets a caller switching models land on the next step rather
// than waiting for the next task.
//
// The loop is the session's machinery — tools, system prompt, step budget — and
// a model has no part in any of it, so ensureLoop owns it and nothing here
// touches it.
func (ms *modelService) SwitchModel(modelConfig *modelConfig) error {
	provider, err := ms.createProviderFromConfig(modelConfig)
	if err != nil {
		return err
	}
	provider.SetReasoningConfigs(modelConfig.ReasoningConfigs())
	// nil stays nil: "not declared" must reach the step as the zero value
	// FitInputModalities treats as "the protocol decides", and an empty
	// declaration ("no media") must not be confused with it.
	ms.runtime.model = chat.Model{
		Provider:        provider,
		InputModalities: modelConfig.InputModalities,
	}
	ms.runtime.contextLimit = int64(modelConfig.ContextLimit)
	ms.runtime.modelName = modelConfig.Name
	return nil
}

// ensureLoop builds the session's loop, once. Every later call is the fast path.
//
// It is separate from SwitchModel because what configures a loop is the session,
// not the model: MCP settling adds tools, and that is the one event that has to
// rebuild it (Reset).
func (ms *modelService) ensureLoop(baseTools []chat.Tool, systemPrompt, extraSystemPrompt string, maxSteps int) {
	if ms.runtime.loop != nil {
		return
	}
	ms.runtime.loop = chat.NewLoop(chat.LoopConfig{
		Tools:             baseTools,
		SystemPrompt:      systemPrompt,
		ExtraSystemPrompt: extraSystemPrompt,
		MaxSteps:          maxSteps,
		Confirmer:         ms.deps.confirmer,
		IDs:               ms.deps.ids,
		Clock:             ms.deps.clock,
	})
}

// EnsureInitialized builds the loop and the model if either is missing; the two
// are built independently, because only one of them has to be.
//
// Each failure carries the code a client acts on: nothing configured, nothing
// initialized, or the model subsystem refusing to build. Returning them bare
// would put the command plane's internal-unclassified fallback on the wire, which tells
// a caller nothing about whether to fix its config or its provider.
func (ms *modelService) EnsureInitialized(baseTools []chat.Tool, systemPrompt, extraSystemPrompt string, maxSteps int) error {
	if ms.runtime.loop != nil && ms.runtime.model.Provider != nil {
		return nil
	}
	if ms.manager == nil {
		return &cmdErr{Code: protocol.ErrCodeInternalNotInitialized, Message: "model manager not initialized"}
	}
	activeModel := ms.manager.getActive()
	if activeModel == nil {
		return &cmdErr{Code: protocol.ErrCodeConfigMissing, Message: "no model configured; please add a model to model.conf"}
	}
	ms.ensureLoop(baseTools, systemPrompt, extraSystemPrompt, maxSteps)
	if ms.runtime.model.Provider == nil {
		if err := ms.SwitchModel(activeModel); err != nil {
			return &cmdErr{Code: protocol.ErrCodeConfigModelFailed, Message: err.Error()}
		}
	}
	return nil
}

// Reset drops the loop so the next EnsureInitialized rebuilds it around the
// tools MCP just added. The model stays: tools are not the model's.
func (ms *modelService) Reset() {
	ms.runtime.loop = nil
}

// ============================================================================
// Settings
// ============================================================================

// videoConfig is one snapshot of the session's video default.
//
// fps and res are read together — by applyVideoDefault, which fills them in on
// a VideoPart — and two independent reads could pair the new fps with the old
// res, a setting that never existed. One pointer, swapped whole, makes the pair
// indivisible.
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
// The run's HTTP client
// ============================================================================

// httpClient is this run's API client, built once and shared by every provider.
//
// Both of its inputs are session-level — the proxy and the debug log — so there
// is nothing here for a model switch to rebuild. A client per provider would open
// a second log for the same run and leave the run's history split across two.
//
// Called from run()'s goroutine only (SwitchModel, and the lazy build inside
// beginTask), which is why caching it needs no synchronization.
func (ms *modelService) httpClient() (*http.Client, error) {
	if ms.client != nil {
		return ms.client, nil
	}

	// A log the user asked for but cannot be opened is reported, not silently
	// downgraded to stderr (see debug.NewDebugWriter).
	var logWriter io.Writer
	if ms.debugDir != "" {
		dw, err := debug.NewDebugWriter(ms.debugDir, "alayacore-debug-api")
		if err != nil {
			return nil, err
		}
		ms.debugLog = dw
		logWriter = dw
	}

	client, err := providers.NewHTTPClient(ms.proxyURL, logWriter)
	if err != nil {
		return nil, err
	}
	ms.client = client
	return client, nil
}

// closeDebugLog releases the run's request log. run() calls it from its deferred
// teardown, where no task is in flight and so nothing can be writing to it.
//
// A nil receiver is a session with no model service, which has no log either.
func (ms *modelService) closeDebugLog() {
	if ms == nil || ms.debugLog == nil {
		return
	}
	ms.debugLog.Close()
	ms.debugLog = nil
}

// ============================================================================
// Package-level helper
// ============================================================================

// createProviderFromConfig builds one provider for modelCfg. The provider needs
// one piece of session state at construction: how to ask for the reasoning level
// (askReasoningLevel).
func (ms *modelService) createProviderFromConfig(modelCfg *modelConfig) (chat.Provider, error) {
	client, err := ms.httpClient()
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
