package chat

import "context"

// testConfirmer is a Confirmer built from two functions, for the tests that only
// need to say "this name is gated" and "here is what happened when it was asked".
type testConfirmer struct {
	needs func(string) bool
	// ask receives the context so a test that wants the wait to outlive the ask
	// can block on it — which is what a real prompt does until someone answers.
	ask func(context.Context, ToolConfirmRequest) (bool, error)
}

func (c testConfirmer) NeedsConfirm(name string) bool { return c.needs(name) }

func (c testConfirmer) Confirm(ctx context.Context, req ToolConfirmRequest) (bool, error) {
	return c.ask(ctx, req)
}
