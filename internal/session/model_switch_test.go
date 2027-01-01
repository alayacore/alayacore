package session

// A model switch writes the state a step asks for and touches no machinery. The
// loop the steps walk belongs to the session, the debug log belongs to the run,
// and a step already streaming keeps the provider it was handed — so switching
// while a task runs cannot reach it. These pin that, because it is what makes a
// switch safe to accept mid-task.

import (
	"context"
	"io"
	"os"
	"testing"
	"time"

	"github.com/alayacore/alayacore/internal/chat"
	"github.com/alayacore/alayacore/internal/protocol"
)

// buildableModel is a config SwitchModel can build a provider from. The endpoint
// is never contacted: NewProvider only assembles the client.
func buildableModel(name string, limit int) *modelConfig {
	return &modelConfig{
		Name:         name,
		ProtocolType: protocol.ProtocolOpenAIChatCompletions,
		BaseURL:      "http://127.0.0.1:1",
		APIKey:       "key",
		ModelID:      "model-id",
		MaxTokens:    64,
		ContextLimit: limit,
	}
}

// TestSwitchModelWritesStateAndKeepsTheLoop: a switch replaces the model a step
// runs on and the window it is measured against, and leaves the loop exactly as
// it was. The loop carries the session's tools, prompt and step budget, none of
// which a model decides — so rebuilding it would discard machinery for no reason.
func TestSwitchModelWritesStateAndKeepsTheLoop(t *testing.T) {
	ms := &modelService{}
	loop := chat.NewLoop(chat.LoopConfig{MaxSteps: 5})
	ms.runtime.loop = loop

	if err := ms.SwitchModel(buildableModel("Model A", 1000)); err != nil {
		t.Fatalf("SwitchModel: %v", err)
	}
	if ms.runtime.model.Provider == nil {
		t.Fatal("a switch left no provider for a step to run on")
	}
	if ms.runtime.contextLimit != 1000 || ms.runtime.modelName != "Model A" {
		t.Errorf("switch wrote neither the window nor the name: %+v", ms.runtime)
	}

	if err := ms.SwitchModel(buildableModel("Model B", 2000)); err != nil {
		t.Fatalf("SwitchModel: %v", err)
	}
	if ms.runtime.loop != loop {
		t.Errorf("the switch replaced the loop: got %p, want the session's %p", ms.runtime.loop, loop)
	}
	if ms.runtime.contextLimit != 2000 || ms.runtime.modelName != "Model B" {
		t.Errorf("the second switch did not land: %+v", ms.runtime)
	}
}

// TestModelSwitchKeepsOneDebugLog: the log is the run's, not any one model's, so
// switching twice writes one file. A switch that built its own client would open
// a second and leave half the run's history in each.
func TestModelSwitchKeepsOneDebugLog(t *testing.T) {
	dir := t.TempDir()
	ms := &modelService{debugDir: dir}
	// No run() to close it here, so the test does: a log left open keeps its
	// directory removable only on the systems where unlink does not care.
	defer ms.closeDebugLog()

	for i, name := range []string{"Model A", "Model B"} {
		if err := ms.SwitchModel(buildableModel(name, 1000*(i+1))); err != nil {
			t.Fatalf("SwitchModel: %v", err)
		}
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 1 {
		names := make([]string, len(entries))
		for i, e := range entries {
			names[i] = e.Name()
		}
		t.Errorf("two switches wrote %d debug logs, want 1: %v", len(entries), names)
	}
}

// TestResetDropsTheLoopAndKeepsTheModel: MCP settling adds tools, so the loop is
// rebuilt around them. The model is not part of a tool list, so a reset leaves it
// in force — rebuilding it would throw away the provider and its HTTP client for
// nothing, and the next step would ask for a model nobody switched to.
func TestResetDropsTheLoopAndKeepsTheModel(t *testing.T) {
	ms := &modelService{}
	ms.ensureLoop(nil, "prompt", "", 5)
	if err := ms.SwitchModel(buildableModel("Model A", 1000)); err != nil {
		t.Fatalf("SwitchModel: %v", err)
	}
	provider := ms.runtime.model.Provider

	ms.Reset()

	if ms.runtime.loop != nil {
		t.Error("Reset left the loop standing, so MCP's new tools would never reach it")
	}
	if ms.runtime.model.Provider != provider {
		t.Errorf("Reset took the model with it: provider = %v, want the one in force", ms.runtime.model.Provider)
	}
}

// TestEnsureInitializedBuildsOnlyWhatIsMissing: the loop and the model are built
// independently, because only one of them has to be. After MCP has dropped the
// loop the model is still in force, and a session that has never been
// initialized builds both.
func TestEnsureInitializedBuildsOnlyWhatIsMissing(t *testing.T) {
	model := buildableModel("Model A", 1000)
	ms := &modelService{manager: &modelManager{models: []modelConfig{*model}, activeID: model.ID}}

	if err := ms.EnsureInitialized(nil, "prompt", "", 5); err != nil {
		t.Fatalf("EnsureInitialized: %v", err)
	}
	if ms.runtime.loop == nil || ms.runtime.model.Provider == nil {
		t.Fatalf("a cold session built neither half: %+v", ms.runtime)
	}
	loop, provider := ms.runtime.loop, ms.runtime.model.Provider

	// MCP settles: the loop goes, the model stays. Re-initializing must not
	// rebuild the model along with it.
	ms.Reset()
	if err := ms.EnsureInitialized(nil, "prompt+mcp", "", 5); err != nil {
		t.Fatalf("EnsureInitialized after Reset: %v", err)
	}
	if ms.runtime.loop == nil {
		t.Fatal("the loop was not rebuilt around the new tools")
	}
	if ms.runtime.model.Provider != provider {
		t.Error("the model was rebuilt along with the loop")
	}
	if ms.runtime.loop == loop {
		t.Error("the loop was not replaced, so MCP's tools never reached it")
	}
}

// TestTheRunReleasesTheRequestLog: the log is the run's, so the run lets it go.
//
// httpClient opens the file once and the client holds it for the life of the run,
// so no one else owns the descriptor — before run() closed it, every session run
// with --debug-log kept its log open until the process exited. The two assertions
// are the proof together: a file was opened, and the field holding it is empty
// once run() has returned.
func TestTheRunReleasesTheRequestLog(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	r, w := io.Pipe()

	s := &Session{
		modelService:  newModelService(newModelManager(""), newRuntimeManager(""), loopDeps{}, nil),
		Config:        Config{Input: r, Output: &syncOutput{}},
		taskEventCh:   make(chan taskEvent, 64),
		sessionCtx:    ctx,
		sessionCancel: cancel,
		confirmChs:    make(map[string]chan bool),
		askCh:         make(chan ask),
		runDoneCh:     make(chan struct{}),
	}
	s.mcpService = newMCPService(nil)

	// Opened before Start: httpClient is what opens the log, and in a real run a
	// provider's construction calls it. Opening it here keeps the test off
	// SwitchModel's goroutine rules, which are not what it is about.
	s.modelService.debugDir = dir
	if _, err := s.modelService.httpClient(); err != nil {
		t.Fatalf("httpClient: %v", err)
	}

	s.Start()
	sendQuit(t, w, "q1")
	select {
	case <-s.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("run() did not exit after :quit")
	}
	_ = w.Close()
	cancel()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("want the one request log in %s, got %d entries", dir, len(entries))
	}
	if s.modelService.debugLog != nil {
		t.Error("the request log is still held after run() returned")
	}
}
