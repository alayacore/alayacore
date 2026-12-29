package chat

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
)

// TypedExecuteFunc is a type-safe tool execution function
type TypedExecuteFunc[T any] func(ctx context.Context, args T) ([]ContentPart, error)

// decodeInput unmarshals a tool's arguments into args, refusing a key the tool's
// own struct does not declare.
//
// json.Unmarshal drops an unknown key in silence, which for a tool argument is
// not a harmless ignore: the field keeps its zero value and the call runs with
// it. A model that meant `start` and wrote `strt` therefore asked for a range
// and got the whole file, with nothing in the result to say the range was never
// seen — the one failure mode a tool result must not have, because silence reads
// as an answer. Refusing names the key, and the schema the call was built from
// is already in the model's context, so the correction is one step away.
//
// This is the built-in tools' path only. An MCP server's arguments are not ours
// to schema-check: its schema comes from the server, and a key this client did
// not predict is that server's business, not a defect to fail the call over.
func decodeInput(input json.RawMessage, args any) error {
	dec := json.NewDecoder(bytes.NewReader(input))
	dec.DisallowUnknownFields()
	if err := dec.Decode(args); err != nil {
		return err
	}
	// json.Unmarshal refuses bytes after the top-level value and a Decoder does
	// not, so the refusal is checked here rather than loosened by the switch.
	if dec.More() {
		return fmt.Errorf("json: trailing data after the tool input")
	}
	return nil
}

// TypedExecute wraps a type-safe function to work with raw JSON
// Note: It only handles JSON unmarshaling. Tools should validate their own invariants.
func TypedExecute[T any](fn TypedExecuteFunc[T]) func(context.Context, json.RawMessage) ([]ContentPart, error) {
	return func(ctx context.Context, input json.RawMessage) ([]ContentPart, error) {
		var args T
		if err := decodeInput(input, &args); err != nil {
			return nil, err
		}
		return fn(ctx, args)
	}
}

// TypedExecuteStreamingFunc is a type-safe streaming tool execution function.
// onDelta delivers ephemeral preview snapshots for display only.
type TypedExecuteStreamingFunc[T any] func(ctx context.Context, args T, onDelta func(text string)) ([]ContentPart, error)

// TypedExecuteStreaming wraps a type-safe streaming function to work with
// raw JSON. See TypedExecute for unmarshal semantics.
func TypedExecuteStreaming[T any](fn TypedExecuteStreamingFunc[T]) func(context.Context, json.RawMessage, func(string)) ([]ContentPart, error) {
	return func(ctx context.Context, input json.RawMessage, onDelta func(string)) ([]ContentPart, error) {
		var args T
		if err := decodeInput(input, &args); err != nil {
			return nil, err
		}
		return fn(ctx, args, onDelta)
	}
}
