package chat

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
)

// SchemaField tags for struct fields
// Use like: `json:"name" jsonschema:"required" jsonschema_desc:"The name of the file"`
//
// Supported tags (each is an independent Go struct tag key, no delimiter
// conflicts):
//   - jsonschema:"required"           — marks the field as required
//   - jsonschema_desc:"..."           — sets the field description
//   - jsonschema_type:"..."           — overrides the inferred type
//   - jsonschema_enum:"..."           — pipe-separated list of allowed values
//
// Type inference (automatic, no tag needed):
//   - string → "string"
//   - int, int8, int16, int32, int64 → "integer"
//   - uint, uint8, uint16, uint32, uint64 → "integer"
//   - float32, float64 → "number"
//   - bool → "boolean"
type SchemaField struct {
	Type        string   `json:"type,omitempty"`
	Description string   `json:"description,omitempty"`
	Enum        []string `json:"enum,omitempty"`
}

const (
	schemaTypeString  = "string"
	schemaTypeInteger = "integer"
	schemaTypeNumber  = "number"
	schemaTypeBoolean = "boolean"
)

// inferSchemaType maps Go types to JSON schema types
func inferSchemaType(t reflect.Type) string {
	if t.Kind() == reflect.Ptr {
		t = t.Elem()
	}

	switch t.Kind() {
	case reflect.String:
		return schemaTypeString
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return schemaTypeInteger
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return schemaTypeInteger
	case reflect.Float32, reflect.Float64:
		return schemaTypeNumber
	case reflect.Bool:
		return schemaTypeBoolean
	default:
		return schemaTypeString // fallback
	}
}

// GenerateSchema generates a JSON schema from a flat struct using reflection.
// Returns an error if v is not a struct or marshaling fails.
//
// Limitations (flat-struct only):
//   - Nested structs: fields with struct types fall back to "string" type
//     in the generated schema (no recursive property expansion).
//   - Slices/arrays: fields with slice or array types also fall back to
//     "string" (no support for array-type schemas or array-of-objects).
//   - Embedded (anonymous) fields are silently skipped.
//   - No $ref, allOf, anyOf, oneOf — every field generates an inline schema.
//
// For complex tool schemas that need nested objects or $ref, construct the
// json.RawMessage manually or use a full JSON schema library.
func GenerateSchema(v any) (json.RawMessage, error) {
	t := reflect.TypeOf(v)
	if t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return nil, fmt.Errorf("GenerateSchema: expected struct, got %s", t.Kind())
	}

	schema := map[string]any{
		"type":       "object",
		"properties": make(map[string]SchemaField),
	}
	properties := make(map[string]SchemaField)
	schema["properties"] = properties
	var required []string

	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		if field.Anonymous {
			continue
		}

		jsonTag := field.Tag.Get("json")
		if jsonTag == "-" {
			continue
		}

		fieldName := strings.Split(jsonTag, ",")[0]
		if fieldName == "" {
			fieldName = field.Name
		}

		schemaField := SchemaField{
			Type: inferSchemaType(field.Type),
		}

		parseSchemaTag(&schemaField, field, fieldName, &required)

		properties[fieldName] = schemaField
	}

	if len(required) > 0 {
		schema["required"] = required
	}

	result, err := json.Marshal(schema)
	if err != nil {
		return nil, fmt.Errorf("GenerateSchema: %w", err)
	}
	return json.RawMessage(result), nil
}

// MustGenerateSchema is like GenerateSchema but panics on error.
// Use only with statically-known struct types (e.g. tool input structs).
func MustGenerateSchema(v any) json.RawMessage {
	schema, err := GenerateSchema(v)
	if err != nil {
		panic(err)
	}
	return schema
}

// parseSchemaTag extracts directives from jsonschema struct tags.
// Each directive is an independent Go struct tag key:
//
//	`jsonschema:"required" jsonschema_desc:"..." jsonschema_type:"..." jsonschema_enum:"..."`
//
// This avoids delimiter conflicts that plague flat-string formats.
func parseSchemaTag(sf *SchemaField, field reflect.StructField, fieldName string, required *[]string) {
	if _, ok := field.Tag.Lookup("jsonschema"); ok {
		*required = append(*required, fieldName)
	}
	if desc, ok := field.Tag.Lookup("jsonschema_desc"); ok {
		sf.Description = desc
	}
	if typeVal, ok := field.Tag.Lookup("jsonschema_type"); ok {
		sf.Type = typeVal
	}
	if enumStr, ok := field.Tag.Lookup("jsonschema_enum"); ok {
		sf.Enum = strings.Split(enumStr, "|")
	}
}
