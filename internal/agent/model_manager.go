package agent

// modelManager is responsible for loading model definitions from a
// key-value config file (model.conf) and managing them in memory. It creates
// that file when it is missing, and never rewrites it afterwards: the file is
// the user's, the manager only reads it.
//
// All methods are called from the session's run() goroutine only, so no
// synchronization is needed.

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/alayacore/alayacore/internal/atomicfile"
	"github.com/alayacore/alayacore/internal/config"
	"github.com/alayacore/alayacore/internal/protocol"
)

// modelManager manages model configurations.
// It owns the in-memory model list and the path of the config file it was
// loaded from; the file itself stays the user's, apart from being created when
// it is missing.
type modelManager struct {
	models      []modelConfig
	activeID    int
	nextID      int
	filePath    string
	loadErrors  []string // config parse/validation errors from last load
	allRejected bool     // true when model blocks were present but ALL were rejected (no usable models remain)
}

// NoModelsErrorMessage returns a formatted error message for when no usable models
// are available. If models were found but all rejected, the message reflects that.
func NoModelsErrorMessage(configPath string, allRejected bool) string {
	var b strings.Builder
	if allRejected {
		b.WriteString("Error: All models were rejected due to configuration errors.\n")
	} else {
		b.WriteString("Error: No models configured.\n")
	}
	fmt.Fprintf(&b, "Please edit the model config file: %s\n", configPath)
	b.WriteString("\nExample:\n")
	b.WriteString(defaultModelConfig)
	b.WriteString("\n")
	return b.String()
}

func newModelManager(configPath string) *modelManager {
	mm := &modelManager{
		filePath: configPath,
		nextID:   1, // IDs start from 1; 0 is reserved as "no model"
	}
	if configPath != "" {
		// A missing file is created (first run). Anything else that stops the
		// read — permissions, a path that is not a file — is reported: the
		// startup error for an empty model list names this file and tells the
		// user to edit it, which is the wrong advice when it cannot be read.
		if err := mm.loadFromFile(configPath); err != nil {
			mm.loadErrors = append(mm.loadErrors, fmt.Sprintf("%s: %v", filepath.Base(configPath), err))
		}
	}
	return mm
}

// getLoadErrors returns validation messages from the last loadFromFile call.
// These include both parse errors (e.g. non-numeric value for an int field)
// and model errors (e.g. unknown protocol-type, missing required fields).
func (mm *modelManager) getLoadErrors() []string {
	return mm.loadErrors
}

// loadFromFile loads models from a config file in key-value format
// If the file doesn't exist or is empty, it creates the file with default config.
//
// File format:
//
//	name: "Model Name"
//	protocol-type: "openai-chat-completions"
//	base-url: "https://api.example.com/v1"
//	api-key: "your-api-key"
//	model-id: "gpt-4o"
//	---
//	name: "Another Model"
//	...
func (mm *modelManager) loadFromFile(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			// File doesn't exist - create it with default config
			if createErr := mm.createDefaultConfig(path); createErr != nil {
				return createErr
			}
			data = []byte(defaultModelConfig)
		} else {
			return err
		}
	}

	// If file is empty, write default config
	if len(strings.TrimSpace(string(data))) == 0 {
		if err := mm.createDefaultConfig(path); err != nil {
			return err
		}
		data = []byte(defaultModelConfig)
	}

	models, msgs := parseModelConfig(string(data), filepath.Base(path))

	mm.nextID = 1
	for i := range models {
		models[i].ID = mm.nextID
		mm.nextID++
	}

	// Track whether any model blocks were present but rejected
	totalBlocks := len(config.ParseKeyValueBlocks(string(data)))
	mm.allRejected = totalBlocks > 0 && len(models) == 0 && len(msgs) > 0

	mm.models = models
	mm.loadErrors = msgs

	if mm.filePath == "" {
		mm.filePath = path
	}

	return nil
}

// createDefaultConfig creates a default model config file
func (mm *modelManager) createDefaultConfig(path string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}

	return atomicfile.Write(path, []byte(defaultModelConfig), 0600)
}

// parseModelConfig parses the key-value model config format.
// file is the source file name used in error messages (e.g. "model.conf").
// Returns valid models and a list of validation messages (parse errors and model errors).
func parseModelConfig(content string, file string) ([]modelConfig, []string) {
	var msgs []string

	models, errs := parseModelList(content, file)
	msgs = append(msgs, errs...)

	// First pass: validate all models and collect names.
	type candidate struct {
		model modelConfig
		index int // original block index (1-based for reporting)
	}
	var validCands = make([]candidate, 0, len(models))
	for i, model := range models {
		if errs := validateModel(model); len(errs) > 0 {
			msgs = append(msgs, errs...)
			continue // skip broken model
		}
		validCands = append(validCands, candidate{model: model, index: i + 1})
	}

	// Second pass: check for duplicate names among valid models.
	// Keep the first occurrence; report and skip subsequent duplicates.
	seenNames := make(map[string]bool)
	result := make([]modelConfig, 0, len(validCands))
	for _, c := range validCands {
		if c.model.Name != "" && seenNames[c.model.Name] {
			msgs = append(msgs, fmt.Sprintf("%s block %d: duplicate name %q — skipped", file, c.index, c.model.Name))
			continue
		}
		seenNames[c.model.Name] = true
		result = append(result, c.model)
	}

	return result, msgs
}

// fatalParseKeys are the keys a parse failure rejects the whole block over.
//
// Everywhere else an unparsable value is reported and the field keeps its zero
// value, leaving the model usable — docs/configuration.md tells the user so.
// These are the keys whose zero is not "unset" but a mode: an unreadable
// input-modalities widens the model back to everything the protocol carries, so
// a restriction the user wrote disappears, and an unreadable reasoning_N leaves
// that level silently without fields. Naming them here rather than making the
// rule global keeps `max_tokens: abc` behaving exactly as it always has.
var fatalParseKeys = map[string]bool{
	"input-modalities": true,
	"reasoning-0":      true,
	"reasoning-1":      true,
	"reasoning-2":      true,
}

// validateModel checks required fields and returns errors for any issues found.
// A model with errors is unusable and should not be added to the model list.
func validateModel(m modelConfig) []string {
	var errs []string

	for _, key := range m.invalidKeys {
		if fatalParseKeys[key] {
			errs = append(errs, fmt.Sprintf("model %q: %s could not be parsed, so the model cannot be used — skipped", m.Name, key))
		}
	}

	if m.ProtocolType == "" {
		errs = append(errs, fmt.Sprintf("model %q: missing required field protocol-type — skipped", m.Name))
	} else if !protocol.KnownProtocolType(m.ProtocolType) {
		errs = append(errs, fmt.Sprintf("model %q: unknown protocol-type %q (expected one of %s) — skipped",
			m.Name, m.ProtocolType, strings.Join(protocol.ProtocolTypes, ", ")))
	}

	if m.BaseURL == "" {
		errs = append(errs, fmt.Sprintf("model %q: missing required field base-url — skipped", m.Name))
	} else if problem := baseURLProblem(m.BaseURL); problem != "" {
		errs = append(errs, fmt.Sprintf("model %q: invalid base-url %q: %s — skipped", m.Name, m.BaseURL, problem))
	}

	// Every provider construction refuses an empty key ("API key is required"),
	// so a block without one cannot serve a request: rejecting it here is what
	// keeps a model that loads and shows in the selector from failing on its
	// first use (or, worse, being persisted as the active model by a switch
	// that then fails). A local endpoint that wants no key takes a placeholder
	// string, as docs/configuration.md's sample shows.
	if m.APIKey == "" {
		errs = append(errs, fmt.Sprintf("model %q: missing required field api-key — skipped", m.Name))
	}

	if m.ModelID == "" {
		errs = append(errs, fmt.Sprintf("model %q: missing required field model-id — skipped", m.Name))
	}

	// The vocabulary is protocol.PlaneKinds's, not a copy: a kind added to the
	// input planes there becomes declarable here without a second list to keep
	// in step, and anything else is not an input at all. An empty list passes —
	// it is a legal declaration ("no media"), not a typo.
	for _, modality := range m.InputModalities {
		if !protocol.KindAllowed(protocol.PlaneUser, modality) {
			errs = append(errs, fmt.Sprintf("model %q: unknown input-modalities value %q (expected some of %s) — skipped",
				m.Name, modality, strings.Join(protocol.PlaneKinds(protocol.PlaneUser), ", ")))
		}
	}

	return errs
}

// baseURLProblem explains why a configured base-url cannot be a request target,
// or returns "" when it can.
//
// url.Parse on its own is not a check: it accepts nearly every string, because a
// bare word is a valid *relative reference*. "localhost:11434" and
// "api.example.com/v1" both parse without complaint, so a base-url missing its
// scheme used to pass validation and resurface much later, from inside a task,
// as "unsupported protocol scheme """ — an error that names neither the file nor
// the line to fix. The three questions here are the ones a request will ask
// anyway: it can be parsed, it names a scheme this client speaks, and it names a
// host.
func baseURLProblem(raw string) string {
	u, err := url.Parse(raw)
	switch {
	case err != nil:
		return err.Error()
	case u.Scheme == "":
		return "it has no scheme (expected an absolute URL such as https://api.example.com/v1)"
	case u.Scheme != "http" && u.Scheme != "https":
		// A host and port written as a URL parses with the host as the scheme
		// ("localhost:11434" → scheme "localhost"), so showing the corrected
		// form is the shortest way to say what went wrong.
		return fmt.Sprintf("scheme %q is not http or https — for a host and port, write %q", u.Scheme, "https://"+raw)
	case u.Host == "":
		return "it names no host"
	}
	return ""
}

func (mm *modelManager) hasModels() bool {
	return len(mm.models) > 0
}

// hasRejected returns true if model blocks were present but ALL were
// rejected during the last load/sync — i.e. the config produced no usable
// models. Used to distinguish "no models configured" from "models present
// but all invalid" in error messages.
func (mm *modelManager) hasRejected() bool {
	return mm.allRejected
}

// getModels returns all models with full details (including API keys).
func (mm *modelManager) getModels() []modelConfig {
	result := make([]modelConfig, len(mm.models))
	copy(result, mm.models)
	return result
}

// getModel returns a model by ID (includes API key for internal use)
func (mm *modelManager) getModel(id int) *modelConfig {
	for i := range mm.models {
		if mm.models[i].ID == id {
			return &mm.models[i]
		}
	}
	return nil
}

// setActive sets the active model by ID (does NOT persist to file)
func (mm *modelManager) setActive(id int) error {
	// Verify the model exists
	for _, m := range mm.models {
		if m.ID == id {
			mm.activeID = id
			return nil
		}
	}
	return fmt.Errorf("model-set: model not found: %d", id)
}

// Returns false if there are no models.
func (mm *modelManager) setActiveToFirst() bool {
	if len(mm.models) == 0 {
		return false
	}
	mm.activeID = mm.models[0].ID
	return true
}

// getActive returns the active model (includes API key)
func (mm *modelManager) getActive() *modelConfig {
	for _, m := range mm.models {
		if m.ID == mm.activeID {
			return &m
		}
	}
	return nil
}

func (mm *modelManager) getActiveID() int {
	return mm.activeID
}

func (mm *modelManager) getFilePath() string {
	return mm.filePath
}

func (mm *modelManager) findModelByName(name string) int {
	for _, m := range mm.models {
		if m.Name == name {
			return m.ID
		}
	}
	return 0
}

// setActiveByName sets the active model by name (does NOT persist to file)
func (mm *modelManager) setActiveByName(name string) error {
	id := mm.findModelByName(name)
	if id == 0 {
		return fmt.Errorf("model-set: model not found: %q", name)
	}
	return mm.setActive(id)
}
