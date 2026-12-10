# Tool Definition: Type-Safe Tools with Auto-Generated Schemas

How AlayaCore defines tools using type-safe Go patterns with auto-generated JSON schemas, eliminating manual schema JSON and boilerplate.

## Pattern Overview

Instead of writing raw JSON schemas and manual unmarshaling, each tool defines a Go struct with `jsonschema` tags. A generic `TypedExecute` wrapper handles unmarshaling automatically:

```go
type WriteFileInput struct {
	Path    string `json:"path" jsonschema:"required" jsonschema_desc:"File path to write"`
	Content string `json:"content" jsonschema:"required" jsonschema_desc:"Content to write to the file"`
}

func NewWriteFileTool() llm.Tool {
	return llm.NewTool("write_file", "Create a new file or replace the entire content of an existing file. …").
		WithSchema(llm.MustGenerateSchema(WriteFileInput{})).
		WithExecute(llm.TypedExecute(executeWriteFile)).
		Build()
}
```

> `executeWriteFile` is not shown: how a file is actually written — the temp
> file, the rename, the mode rules, creating the parent directory — is
> `internal/tools/write_file.go`'s and `internal/atomicfile`'s subject. This page
> is about the schema + `TypedExecute` pattern, and a copy of the write strategy
> here would go stale behind the code it copies.

## Before vs After

The old approach required writing raw JSON schemas and manual `json.Unmarshal` in every tool function. The new approach uses struct tags and `TypedExecute` to eliminate both. See the Pattern Overview above for the current style — a tool definition is a tagged struct and one `TypedExecute` call, with compile-time type safety and no manual JSON handling.

## Schema Tag Syntax

```go
type Example struct {
	Name     string  `json:"name" jsonschema:"required" jsonschema_desc:"The name"`
	Count    int     `json:"count" jsonschema_desc:"The count"`
	Rate     float64 `json:"rate" jsonschema_desc:"Rate per second"`
	Enabled  bool    `json:"enabled" jsonschema_desc:"Whether enabled"`
	Type     string  `json:"type" jsonschema:"required" jsonschema_desc:"The type" jsonschema_enum:"foo|bar|baz"`
	Optional string  `json:"optional" jsonschema_desc:"This is optional"`
}
```

| Tag | Description |
|-----|-------------|
| `jsonschema:"required"` | Field is required in the JSON schema |
| `jsonschema_desc:"..."` | Field description for the LLM |
| `jsonschema_type:"..."` | Override the inferred type (rarely needed) |
| `jsonschema_enum:"a\|b\|c"` | Pipe-separated allowed values |

Each directive is its own tag key rather than a comma-separated list inside one,
because a description is free text: a flat format makes any comma or `=` in it
delimiter syntax. `parseSchemaTag` in `internal/llm/schema.go` is the parser, and
its doc comment is the authority on the keys — prose here cannot fail a build,
while a tag the parser does not look up silently DROPS the description.

### Type Inference

JSON schema types are **automatically inferred** from Go field types:

| Go type | JSON schema type |
|---------|------------------|
| `string` | `"string"` |
| `int`, `int8`, `int16`, `int32`, `int64` | `"integer"` |
| `uint`, `uint8`, `uint16`, `uint32`, `uint64` | `"integer"` |
| `float32`, `float64` | `"number"` |
| `bool` | `"boolean"` |

No `jsonschema_type` tag is needed — just use the appropriate Go type and the schema generator handles it.

## Benefits

1. **Single source of truth** — Schema defined once via struct tags
2. **Type-safe** — Compile-time checking of input types
3. **Less boilerplate** — ~50-60% less code per tool
4. **Easier to maintain** — Add a field = add one line with tags
5. **Better separation** — Tool definition vs. execution logic
6. **Testable** — Execute functions can be tested independently

## Pattern Guide

For simple tools:

```go
func NewMyTool() llm.Tool {
	return llm.NewTool("name", "description").
		WithSchema(llm.MustGenerateSchema(MyInput{})).
		WithExecute(llm.TypedExecute(executeMyTool)).
		Build()
}

func executeMyTool(_ context.Context, args MyInput) ([]llm.ContentPart, error) {
	// Just the business logic
}
```

For tools needing closure variables:

```go
func NewMyTool(dep *Dependency) llm.Tool {
	return llm.NewTool("name", "description").
		WithSchema(llm.MustGenerateSchema(MyInput{})).
		WithExecute(llm.TypedExecute(func(_ context.Context, args MyInput) ([]llm.ContentPart, error) {
			// Can use dep here
		})).
		Build()
}
```

## Implementation Files

| File | Purpose |
|------|---------|
| `internal/llm/toolbuilder.go` | `ToolBuilder` — fluent tool definition construction (`NewTool`, `WithSchema`, `WithExecute`, `Build`) |
| `internal/llm/provider_helpers.go` | `GroupByRole`, `ParseDataURI` — shared helpers used by both providers |
| `internal/llm/schema.go` | `MustGenerateSchema()` — reads struct tags, produces JSON schema |
| `internal/llm/typed.go` | `TypedExecute[T]()` — generic unmarshaling + execution wrapper |
| `internal/llm/schema_test.go` | Tests for schema generator |

All five built-in tools use this pattern:

| Tool | File |
|------|------|
| `read_file` | `internal/tools/read_file.go` |
| `edit_file` | `internal/tools/edit_file.go` |
| `write_file` | `internal/tools/write_file.go` |
| `execute_command` | `internal/tools/execute_command.go` |
| `search_content` | `internal/tools/search_content.go` |

The `execute_command` tool delegates platform-specific logic to the `internal/tools/shell/` package, which handles shell detection and command execution across Unix and Windows. See [architecture.md](../architecture.md) for details.
