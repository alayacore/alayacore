package agent

// The command table: what the session can dispatch.
//
// One table, because a session has one. A registry object wrapping it bought
// nothing — there is no second set of commands to keep apart, and no state to
// own — so the definitions are a slice and the lookup is a map built from it.
// What a command is *called* and what arguments it takes is not here: that is
// commands.Defs, which an adapter shows too (see command's own comment).

import (
	"github.com/alayacore/alayacore/internal/commands"
)

// Every command here runs synchronously in the run() goroutine. There is no
// second policy: the one thing a command could not do mid-task — replace the
// model — is now safe, because the replacement is published as a snapshot and a
// task holds the one it started with (see modelRuntime and session_model.go).
// A user switching models while an answer streams is not a race the dispatcher
// has to refuse; it is a switch that lands on the next prompt, and the session
// says so in a notice.
//
// commandHandler is a function that handles a command.
//
// values holds one string per argument the command declares, in declared order,
// and is the only form a handler sees: the dispatcher split the request's tail
// with the declaration (commands.Defs.Split) and hands the result over, so no
// handler reads, trims or splits argument text of its own. An argument the
// request did not supply comes back "" (an absent optional), which the handler's
// own value checks then reject.
//
// It returns the structured result (serialized into CO result on success)
// and an error (serialized into a CmdError object on failure). The command
// ID is transport-level state — handlers never see it.
type commandHandler func(s *Session, values []string) (any, error)

// cmdErr is an error carrying a machine-readable code for the CO error
// object. Handlers may return plain errors (code defaults to
// protocol.ErrCodeInternalUnclassified — every refusal in this tree names its
// cause, so that fallback is a bug, not a code to branch on).
type cmdErr struct {
	Code    string
	Message string
}

func (e cmdErr) Error() string { return e.Message }

// command is the session's half of a command: its name and the handler that runs
// it. The name, description, argument shape and usage are vocabulary
// (commands.Defs) — an adapter shows the same table, and one of the two keeping
// a copy is how the help list drifted from the registry.
type command struct {
	Name    string
	Handler commandHandler
}

// lookupCommand returns the handler for name, or false when the registry does
// not have that command. (:continue and :summarize are dispatched before the
// registry is consulted and are deliberately absent — see handleInputMsg.)
func lookupCommand(name string) (command, bool) {
	cmd, ok := commandHandlers[name]
	return cmd, ok
}

// commandHandlers is commandDefs indexed by name, built once. The two cannot
// disagree: the map is derived from the slice, and the slice is the one list.
var commandHandlers = func() map[string]command {
	handlers := make(map[string]command, len(commandDefs))
	for _, cmd := range commandDefs {
		handlers[cmd.Name] = cmd
	}
	return handlers
}()

// commandDefs is every command the registry dispatches, with its handler. The
// names come from the shared commands package — the same table an
// adapter renders — so neither side can introduce a spelling of its own.
var commandDefs = []command{
	{commands.CommandNameQuit,
		func(s *Session, _ []string) (any, error) { return s.handleQuit() }},
	{commands.CommandNameCancel,
		func(s *Session, values []string) (any, error) {
			fate, err := cancelSteeringFate(values)
			if err != nil {
				return nil, err
			}
			return s.cancelTask(fate)
		}},
	{commands.CommandNameSave,
		func(s *Session, values []string) (any, error) { return s.saveSession(values) }},
	{commands.CommandNameModelSet,
		func(s *Session, values []string) (any, error) { return s.handleModelSet(values) }},
	{commands.CommandNameModelLoad,
		func(s *Session, _ []string) (any, error) { return s.handleModelLoad() }},
	{commands.CommandNameReasoningLevelSet,
		func(s *Session, values []string) (any, error) { return s.handleReasoningLevelSet(values) }},
	{commands.CommandNameThemeSet,
		func(s *Session, values []string) (any, error) { return s.handleThemeSet(values) }},
	{commands.CommandNameToolConfirm,
		func(s *Session, values []string) (any, error) { return s.handleToolConfirmCmd(values) }},
	{commands.CommandNameToolDecline,
		func(s *Session, values []string) (any, error) { return s.handleToolDeclineCmd(values) }},
	{commands.CommandNameFork,
		func(s *Session, values []string) (any, error) { return s.handleFork(values) }},
	{commands.CommandNameVideoConfigSet,
		func(s *Session, values []string) (any, error) { return s.handleVideoConfig(values) }},
	{commands.CommandNameMCPAuthorize,
		func(s *Session, values []string) (any, error) { return s.handleMCPAuthorize(values) }},
	{commands.CommandNameMCPDecline,
		func(s *Session, values []string) (any, error) { return s.handleMCPDecline(values) }},
	{commands.CommandNameMCPSkip,
		func(s *Session, _ []string) (any, error) { return s.handleMCPSkip() }},
}
