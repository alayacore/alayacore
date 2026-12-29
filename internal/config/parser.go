package config

import (
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// validKeyPattern defines the allowed format for config keys.
// Keys must start with a letter or underscore, followed by letters,
// digits, underscores, or hyphens. This ensures reliable key-value
// separation and allows values to contain colons without ambiguity.
var validKeyPattern = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_-]*$`)

// ParseError represents an issue encountered during config parsing,
// such as an unknown key or a value that could not be converted to the target field type.
type ParseError struct {
	Key   string // config key
	Value string // raw value string
	Err   string // description of the problem
	Msg   string // optional custom message; when set, replaces the default formatting
}

func (e ParseError) String() string {
	if e.Msg != "" {
		return e.Msg
	}
	return fmt.Sprintf("key %q: cannot parse value %q: %s", e.Key, e.Value, e.Err)
}

// ParseKeyValueBlocks splits config content into its blocks, one record each.
//
// A block separator is a line of its own: "---", with nothing else on it. The
// exact substring "\n---\n" used to be the rule, and every other placement
// split or merged the wrong thing — a "---" on the first line, a trailing
// separator, one with spaces after it, two of them touching. Each of those
// produced an empty block, which counts wherever the count is used
// (modelManager's totalBlocks) and shifts the block numbers in every error
// message about the file.
//
// A block with nothing in it is not a block: separators that touch each other
// or an end of the file produce none, and neither does a run of blank lines
// between two of them. Content with no separator at all is one block.
func ParseKeyValueBlocks(content string) []string {
	// CRLF is normalized first, so a file saved on a platform that writes it
	// splits the way one that does not does: the separator is a line, and a
	// stray \r would be a character on it.
	content = strings.ReplaceAll(content, "\r\n", "\n")

	var blocks []string
	var cur strings.Builder
	flush := func() {
		block := cur.String()
		if strings.TrimSpace(block) != "" {
			blocks = append(blocks, strings.TrimSuffix(block, "\n"))
		}
		cur.Reset()
	}
	for line := range strings.SplitSeq(content, "\n") {
		if strings.TrimSpace(line) == "---" {
			flush()
			continue
		}
		cur.WriteString(line)
		cur.WriteByte('\n')
	}
	flush()
	return blocks
}

// ParseKeyValue parses key-value config content into a struct using `config` tags.
// The content format is:
//
//	key: value
//	key: "quoted value"
//	key: 'quoted value'
//
// Lines starting with # are treated as comments and ignored.
// Lines starting with --- are block separators and ignored.
// Empty lines are ignored.
// Multiple configs can be separated by "---" on its own line (see ParseKeyValueBlocks).
//
// A slice or map field takes JSON and nothing else:
//
//	scopes: ["read", "write"]
//	args: ["-m", "jlink_mcp"]
//	env: {"TOKEN": "abc123"}
//
// A slice or map value that is not JSON is a parse error; there is no second
// spelling (a comma-separated list used to be one, and it is gone).
//
// Keys must match the pattern `^[a-zA-Z_][a-zA-Z0-9_-]*$` — this ensures reliable
// key-value separation and allows values to contain colons without ambiguity.
// Lines that don't match this pattern are reported as parse errors.
//
// A key appearing more than once in one block is a parse error: the first value
// that parsed is kept and later ones are ignored.
//
// Parse errors (e.g. non-numeric value for an int field) and unknown keys
// are collected and returned. Parsing continues after each error so all
// problems are reported at once.
func ParseKeyValue(content string, target any) []ParseError {
	errs, _ := ParseKeyValueSet(content, target)
	return errs
}

// ParseKeyValueSet is ParseKeyValue plus the keys the content set: a key whose
// line carried a value that parsed into the target. A key that is absent, that
// appears only in a comment, that carries an empty value (the parser's "unset"
// spelling) or whose value failed to parse is not in the set — which is how a
// caller tells "the file said 0" from "the file said nothing" without searching
// the text for the key (see session.parseSessionMeta).
func ParseKeyValueSet(content string, target any) ([]ParseError, map[string]bool) {
	v := reflect.ValueOf(target)
	if v.Kind() != reflect.Ptr || v.Elem().Kind() != reflect.Struct {
		return nil, nil
	}
	v = v.Elem()
	t := v.Type()

	tagToField := make(map[string]int)
	for i := 0; i < t.NumField(); i++ {
		tag := t.Field(i).Tag.Get("config")
		if tag != "" {
			key, _, _ := strings.Cut(tag, ",")
			if key == "-" {
				continue // skip internal fields
			}
			tagToField[key] = i
		}
	}

	var errs []ParseError
	// seenKeys is both the duplicate check and the answer handed back: a key
	// is in it exactly when a value claimed it, and a value claims a key only
	// by setting it (see parseLine).
	seenKeys := make(map[string]bool)

	for line := range strings.SplitSeq(content, "\n") {
		if lineErrs := parseLine(line, tagToField, seenKeys, v); len(lineErrs) > 0 {
			errs = append(errs, lineErrs...)
		}
	}

	return errs, seenKeys
}

// parseLine processes one config line: skips blank, block-separator, and
// comment lines, parses "key: value", and applies the value to the target
// struct. Returns nil (no action) or one ParseError to report.
func parseLine(line string, tagToField map[string]int, seenKeys map[string]bool, v reflect.Value) []ParseError {
	line = strings.TrimSpace(line)
	if line == "" || line == "---" || strings.HasPrefix(line, "#") {
		return nil // empty, block separator, or comment
	}

	key, value, perr := parseKeyValueLine(line)
	if perr != nil {
		return []ParseError{*perr}
	}

	fieldIdx, ok := tagToField[key]
	if !ok {
		return []ParseError{{Key: key, Value: value, Err: "unknown config key"}}
	}

	// Duplicate keys in one block are a configuration error: report them and
	// keep the first value that parsed, so the check runs before the set — a
	// duplicate must not overwrite — while the key is claimed only by a value
	// that set it. Claiming first let a line that failed to parse keep the key,
	// so a valid later line was reported as "duplicate ... first occurrence
	// kept" while the field held nothing at all.
	if value != "" && seenKeys[key] {
		return []ParseError{duplicateKey(key, value)}
	}
	if e := setField(fieldIdx, v, value, key); e != nil {
		return []ParseError{*e}
	}
	if value != "" {
		seenKeys[key] = true
	}
	return nil
}

// duplicateKey is what a repeated key in one block reports: the line is
// ignored, and what the field holds is the value that already claimed the key.
func duplicateKey(key, value string) ParseError {
	return ParseError{
		Key:   key,
		Value: value,
		Msg:   fmt.Sprintf("duplicate key %q: value %q ignored (first occurrence kept)", key, value),
	}
}

// parseKeyValueLine splits a config line into a key and value. The key
// must match validKeyPattern; the value is trimmed and unquoted.
func parseKeyValueLine(line string) (key, value string, perr *ParseError) {
	colonIdx := strings.IndexByte(line, ':')
	if colonIdx == -1 {
		return "", "", &ParseError{
			Key:   line,
			Value: "",
			Err:   "line without ':' separator (missing colon?)",
		}
	}

	key = strings.TrimSpace(line[:colonIdx])
	value = line[colonIdx+1:]

	// Validate key format
	if !validKeyPattern.MatchString(key) {
		return "", "", &ParseError{
			Key:   key,
			Value: strings.TrimSpace(value),
			Err:   fmt.Sprintf("invalid key format (must match %s)", validKeyPattern.String()),
		}
	}

	value = strings.TrimSpace(value)
	value = unquoteValue(value)
	return key, value, nil
}

// setField sets a struct field from a string value.
// Returns a ParseError if the value cannot be converted.
// Empty values are silently treated as "unset".
//
//nolint:gocyclo // Type switch over all supported field kinds requires many cases
func setField(fieldIdx int, v reflect.Value, value, key string) *ParseError {
	if value == "" {
		return nil
	}

	field := v.Field(fieldIdx)

	// Slice and map fields take JSON, and only JSON: a list such as
	// scopes: ["read", "write"], an object such as env: {"KEY": "val"}, and the
	// raw JSON of a json.RawMessage field. There is deliberately no fallback to
	// another spelling — a value that is not JSON is reported, because the
	// alternative (splitting it on commas) turned [read, write] into the silent
	// garbage ["[read", "write]"], dropped a malformed object entirely, and
	// blanked a malformed json.RawMessage without a word.
	if k := field.Kind(); k == reflect.Slice || k == reflect.Map {
		if !field.CanAddr() || !field.Addr().CanInterface() {
			return &ParseError{Key: key, Value: value, Err: "field cannot hold a JSON value"}
		}
		if err := json.Unmarshal([]byte(value), field.Addr().Interface()); err != nil {
			return &ParseError{Key: key, Value: value, Err: `invalid JSON (expected e.g. ["a","b"] or {"k":"v"})`}
		}
		return nil
	}

	// time.Time
	if field.Type() == reflect.TypeOf(time.Time{}) {
		t, err := time.Parse(time.RFC3339, value)
		if err != nil {
			return &ParseError{Key: key, Value: value, Err: "expected RFC3339 timestamp"}
		}
		field.Set(reflect.ValueOf(t))
		return nil
	}

	// time.Duration (int64 kind)
	if field.Type() == reflect.TypeOf(time.Duration(0)) {
		d, err := time.ParseDuration(value)
		if err != nil {
			return &ParseError{Key: key, Value: value, Err: "invalid duration"}
		}
		field.SetInt(int64(d))
		return nil
	}

	switch field.Kind() {
	case reflect.String:
		field.SetString(value)

	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		i, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			return &ParseError{Key: key, Value: value, Err: "invalid integer"}
		}
		field.SetInt(i)

	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		u, err := strconv.ParseUint(value, 10, 64)
		if err != nil {
			return &ParseError{Key: key, Value: value, Err: "invalid unsigned integer"}
		}
		field.SetUint(u)

	case reflect.Bool:
		// Checked before the write: an unparsable value is reported and leaves
		// the field as it was, like every other typed field here — setting the
		// zero value first silently cleared a default.
		if !isValidBool(value) {
			return &ParseError{Key: key, Value: value, Err: "invalid boolean (expected true/false/yes/no/on/off/1/0)"}
		}
		field.SetBool(parseBool(value))

	case reflect.Float32, reflect.Float64:
		f, err := strconv.ParseFloat(value, 64)
		if err != nil {
			return &ParseError{Key: key, Value: value, Err: "invalid float"}
		}
		field.SetFloat(f)
	}

	return nil
}

// unquoteValue strips surrounding quotes from a config value.
// Double-quoted strings support escape sequences (\n, \r, \", \\).
// Single-quoted strings are treated as raw literals (no escaping).
func unquoteValue(value string) string {
	if len(value) < 2 {
		return value
	}
	if value[0] == '"' && value[len(value)-1] == '"' {
		return unescapeQuoted(value[1 : len(value)-1])
	}
	if value[0] == '\'' && value[len(value)-1] == '\'' {
		return value[1 : len(value)-1]
	}
	return value
}

// escapeTable maps escape sequence characters to their actual values.
// Zero value means "not a known escape" — the raw characters are kept as-is.
var escapeTable = [256]byte{
	'\\': '\\',
	'"':  '"',
	'n':  '\n',
	'r':  '\r',
}

// unescapeQuoted processes escape sequences in a double-quoted config value.
// Recognized sequences: \\, \", \n, \r.
// Unknown sequences (e.g. \U) are kept as-is for backward compatibility.
func unescapeQuoted(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	i := 0
	for i < len(s) {
		if s[i] == '\\' && i+1 < len(s) {
			if c := escapeTable[s[i+1]]; c != 0 {
				b.WriteByte(c)
			} else {
				// Unknown escape: keep both characters as-is
				b.WriteByte('\\')
				b.WriteByte(s[i+1])
			}
			i += 2
		} else {
			b.WriteByte(s[i])
			i++
		}
	}
	return b.String()
}

// parseBool converts a boolean string to its bool value.
// Returns false for unrecognized strings.
func parseBool(s string) bool {
	switch strings.ToLower(s) {
	case "true", "1", "yes", "on":
		return true
	default:
		return false
	}
}

// isValidBool returns true if the string is a recognized boolean value.
func isValidBool(s string) bool {
	switch strings.ToLower(s) {
	case "true", "1", "yes", "on", "false", "0", "no", "off", "":
		return true
	default:
		return false
	}
}
