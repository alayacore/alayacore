package chat

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

type probeArgs struct {
	Path  string `json:"path"`
	Start int    `json:"start"`
	Count int    `json:"count"`
}

// runProbe executes one input through TypedExecute and returns the error, if any.
func runProbe(t *testing.T, input string) error {
	t.Helper()
	_, err := TypedExecute(func(_ context.Context, _ probeArgs) ([]ContentPart, error) {
		return nil, nil
	})(context.Background(), json.RawMessage(input))
	if err == nil {
		t.Fatalf("input %q was accepted", input)
	}
	return err
}

// TestTypedExecuteRefusesAnUndeclaredKey pins the reason decodeInput does not
// call json.Unmarshal: an unknown key is not ignored, it is refused.
//
// The failure this prevents is a tool that runs with an argument it was never
// given. A model that meant `start` and wrote `strt` used to get the whole file
// where it asked for a range, with nothing in the result saying so — and the
// schema the call was built from is already in the model's context, so naming
// the key is the whole correction it needs.
func TestTypedExecuteRefusesAnUndeclaredKey(t *testing.T) {
	for _, input := range []string{
		`{"path":"f","strt":2}`,
		`{"path":"f","start_":2}`,
		`{"path":"f","startLine":2}`,
		`{"path":"f","note":"hi"}`,
	} {
		err := runProbe(t, input)
		if !strings.Contains(err.Error(), "unknown field") {
			t.Errorf("input %q: err = %v, want it to name the unknown field", input, err)
		}
	}
}

// TestTypedExecuteAcceptsWhatTheSchemaDeclares is the other half: the refusal is
// about keys, not about strictness in general, so a well-formed input still
// reaches the function with every field set.
func TestTypedExecuteAcceptsWhatTheSchemaDeclares(t *testing.T) {
	var seen probeArgs
	_, err := TypedExecute(func(_ context.Context, args probeArgs) ([]ContentPart, error) {
		seen = args
		return nil, nil
	})(context.Background(), json.RawMessage(`{"path":"f","start":10,"count":20}`))
	if err != nil {
		t.Fatalf("a well-formed input was refused: %v", err)
	}
	if seen.Path != "f" || seen.Start != 10 || seen.Count != 20 {
		t.Errorf("args = %+v, want path=f start=10 count=20", seen)
	}
}

// TestTypedExecuteRefusesTrailingData keeps the switch off json.Unmarshal from
// loosening anything else: Unmarshal refuses bytes after the top-level value and
// a Decoder does not, so that refusal is carried over deliberately.
func TestTypedExecuteRefusesTrailingData(t *testing.T) {
	err := runProbe(t, `{"path":"f"}{"path":"g"}`)
	if !strings.Contains(err.Error(), "trailing data") {
		t.Errorf("err = %v, want it to refuse the bytes after the input", err)
	}
}
