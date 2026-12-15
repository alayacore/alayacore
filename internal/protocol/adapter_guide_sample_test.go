package protocol_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/protocol"
	"github.com/alayacore/alayacore/internal/theme"
	"github.com/alayacore/alayacore/internal/wire"
	"github.com/alayacore/alayacore/internal/wiretest"
)

// samplePath is the adapter-guide's model-list export. Nothing regenerated it
// automatically, so when ModelInfo gained SerialToolCalls (a field with no
// omitempty) the committed sample silently stopped matching what the binary
// broadcasts — and the guide's schema table omitted the field with it. This
// check ties the sample back to the type: the sample must round-trip through
// protocol.ModelInfo byte for byte.
//
// To update the sample deliberately, change ModelInfo, then re-emit it with the
// same models the sample documents and replace the file; this test failing is
// the reminder, not a reason to hand-edit JSON.
const samplePath = "../../adapter-guide/wire-samples/SM-model-list.txt"

func TestModelListSampleMatchesModelInfo(t *testing.T) {
	raw, err := os.ReadFile(samplePath)
	if err != nil {
		t.Fatalf("read %s: %v", samplePath, err)
	}

	// The sample is one frame: tag "SM", value an envelope.
	reader := bytes.NewReader(raw)
	tag, value, err := wiretest.NextFrame(reader)
	if err != nil {
		t.Fatalf("decode frame: %v", err)
	}
	if tag != wire.TagSystemMsg {
		t.Fatalf("tag = %q, want %q", tag, wire.TagSystemMsg)
	}

	env, err := protocol.ParseSystemMsg(value)
	if err != nil {
		t.Fatalf("parse system message: %v", err)
	}
	if env.Type != string(protocol.MsgTypeModelList) {
		t.Fatalf("type = %q, want %q", env.Type, protocol.MsgTypeModelList)
	}

	var payload struct {
		Models []protocol.ModelInfo `json:"models"`
	}
	if err := json.Unmarshal(env.Data, &payload); err != nil {
		t.Fatalf("decode model-list payload: %v", err)
	}
	if len(payload.Models) == 0 {
		t.Fatal("sample carries no models")
	}

	// A field added to (or removed from) ModelInfo changes this re-marshal,
	// which is the whole point: the sample must be regenerated with it.
	regenerated, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("re-marshal payload: %v", err)
	}
	if !bytes.Equal(regenerated, env.Data) {
		t.Errorf("SM-model-list.txt no longer matches protocol.ModelInfo:\n  sample:      %s\n  regenerated: %s",
			env.Data, regenerated)
	}
}

// themeListSamplePath is the adapter-guide's theme-list export: the frame the
// terminal caches its palettes from. It gets a full-fidelity check rather than
// the framing/JSON-only sweep below — theme-list's payload is a name plus a
// theme.Theme, and Theme is the one wire struct that lives outside
// internal/agent, so the round-trip needs no import this package cannot take. A
// palette role added to or dropped from Theme changes the re-marshal, which is
// the point: the schema table, the wire-value example, and this shipped frame
// must move together. They did not when `selection` went — the table and example
// were updated and the .bin was not, and the sweep below cannot see a field.
const themeListSamplePath = "../../adapter-guide/wire-samples/SM-theme-list.txt"

func TestThemeListSampleMatchesTheme(t *testing.T) {
	raw, err := os.ReadFile(themeListSamplePath)
	if err != nil {
		t.Fatalf("read %s: %v", themeListSamplePath, err)
	}

	// The sample is one frame: tag "SM", value an envelope.
	reader := bytes.NewReader(raw)
	tag, value, err := wiretest.NextFrame(reader)
	if err != nil {
		t.Fatalf("decode frame: %v", err)
	}
	if tag != wire.TagSystemMsg {
		t.Fatalf("tag = %q, want %q", tag, wire.TagSystemMsg)
	}

	env, err := protocol.ParseSystemMsg(value)
	if err != nil {
		t.Fatalf("parse system message: %v", err)
	}
	if env.Type != string(protocol.MsgTypeThemeList) {
		t.Fatalf("type = %q, want %q", env.Type, protocol.MsgTypeThemeList)
	}

	var payload struct {
		Themes []struct {
			Name  string       `json:"name"`
			Theme *theme.Theme `json:"theme"`
		} `json:"themes"`
	}
	if err := json.Unmarshal(env.Data, &payload); err != nil {
		t.Fatalf("decode theme-list payload: %v", err)
	}
	if len(payload.Themes) == 0 {
		t.Fatal("sample carries no themes")
	}

	// A field added to (or removed from) theme.Theme changes this re-marshal,
	// which is the whole point: the sample must be regenerated with it.
	regenerated, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("re-marshal payload: %v", err)
	}
	if !bytes.Equal(regenerated, env.Data) {
		t.Errorf("SM-theme-list.txt no longer matches theme.Theme:\n  sample:      %s\n  regenerated: %s",
			env.Data, regenerated)
	}
}

// versionSamplePath is the adapter-guide's version frame — the first frame of
// every session, and the one an out-of-process adapter reads to decide whether
// it understands the rest.
//
// The number inside is the whole content of the file, and the sweep below cannot
// see it: the frame is one line with a valid tag and valid JSON, which is all
// that check asks. The file sat at message-version 14 through a release that
// moved the wire to 15 for exactly that reason. So this is the comparison, and
// the sample is regenerated by hand when the constant moves — this failing is
// the reminder.
const versionSamplePath = "../../adapter-guide/wire-samples/SM-message-version.txt"

func TestVersionSampleMatchesTheConstant(t *testing.T) {
	raw, err := os.ReadFile(versionSamplePath)
	if err != nil {
		t.Fatalf("read %s: %v", versionSamplePath, err)
	}

	tag, value, err := wire.Decode(raw)
	if err != nil {
		t.Fatalf("decode %s: %v", versionSamplePath, err)
	}
	if tag != wire.TagSystemMsg {
		t.Fatalf("tag = %q, want %q", tag, wire.TagSystemMsg)
	}

	env, err := protocol.ParseSystemMsg(value)
	if err != nil {
		t.Fatalf("parse system message: %v", err)
	}
	if env.Type != string(protocol.MsgTypeVersion) {
		t.Fatalf("type = %q, want %q", env.Type, protocol.MsgTypeVersion)
	}

	var payload protocol.MessageVersionMsg
	if err := json.Unmarshal(env.Data, &payload); err != nil {
		t.Fatalf("decode version payload: %v", err)
	}
	if payload.MessageVersion != protocol.MessageVersion {
		t.Errorf("%s says message-version %d, but this build speaks %d — the guide is what an adapter implements from, so update the sample with the constant",
			versionSamplePath, payload.MessageVersion, protocol.MessageVersion)
	}
}

// The guide names the version in two prose samples as well — the frame that
// opens every session and the "Complete wire values" block beside the sample
// table. Both sat at 21 through the bump to 22, because a number in prose is
// what nothing reads: the sample file was pinned and these two were copies of
// it. Every `"message-version":N` the guide writes must be the constant.
func TestGuideProseNamesTheCurrentVersion(t *testing.T) {
	const guidePath = "../../adapter-guide/README.md"
	raw, err := os.ReadFile(guidePath)
	if err != nil {
		t.Fatalf("read %s: %v", guidePath, err)
	}

	re := regexp.MustCompile(`"message-version":(\d+)`)
	found := re.FindAllStringSubmatch(string(raw), -1)
	if len(found) == 0 {
		t.Fatalf("%s has no \"message-version\":N sample — the check cannot run, so the guide moved", guidePath)
	}
	for _, m := range found {
		if m[1] != strconv.Itoa(protocol.MessageVersion) {
			t.Errorf("%s says \"message-version\":%s, but this build speaks %d — a sample an adapter copies must name the current number",
				guidePath, m[1], protocol.MessageVersion)
		}
	}
}

// "Complete wire values" is the guide's block of every system message written
// out in full: one line per sample file, `<file>  <frame body>`, which an adapter
// author copies a frame from. It is a third copy of the samples — the .txt files
// are the record, the schema table names them, and this block repeats them word
// for word — and nothing read it: check-docs.sh blanks fenced blocks, so a
// version left at 21 in this block survived the bump to 22 that the sample file
// caught.
//
// The check is exact. Each line must carry its sample file's value byte for
// byte, and the set of lines must be the set of SM-*.txt files — a sample the
// block omits is one a reader never sees, a line naming no file is a frame that
// does not exist. Alignment spaces are trimmed, so the columns may move freely.
func TestGuideCompleteWireValuesMatchTheSamples(t *testing.T) {
	const guidePath = "../../adapter-guide/README.md"
	raw, err := os.ReadFile(guidePath)
	if err != nil {
		t.Fatalf("read %s: %v", guidePath, err)
	}

	const marker = "Complete wire values:"
	guide := string(raw)
	at := strings.Index(guide, marker)
	if at < 0 {
		t.Fatalf("%s has no %q block — the check cannot run, so the guide moved", guidePath, marker)
	}
	rest := guide[at+len(marker):]
	open := strings.Index(rest, "```")
	if open < 0 {
		t.Fatalf("%s: %q is not followed by a fenced block", guidePath, marker)
	}
	rest = rest[open+3:]
	if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
		rest = rest[nl+1:] // the info string of the opening fence
	}
	end := strings.Index(rest, "```")
	if end < 0 {
		t.Fatalf("%s: the %q fence is not closed", guidePath, marker)
	}

	seen := make(map[string]bool)
	for _, line := range strings.Split(strings.TrimSpace(rest[:end]), "\n") {
		name, body, ok := strings.Cut(line, " ")
		if !ok || !strings.HasSuffix(name, ".txt") {
			t.Fatalf("%s: a line of the %q block is not `<sample file> <frame>`: %q", guidePath, marker, line)
		}
		body = strings.TrimSpace(body)
		seen[name] = true

		samplePath := filepath.Join("../../adapter-guide/wire-samples", name)
		sample, err := os.ReadFile(samplePath)
		if err != nil {
			t.Errorf("%s names %s, which is not a sample file: %v", marker, name, err)
			continue
		}
		tag, value, err := wire.Decode(sample)
		if err != nil {
			t.Errorf("decode %s: %v", samplePath, err)
			continue
		}
		if tag != wire.TagSystemMsg {
			t.Errorf("%s is a %q frame, not an SM frame — the block lists system messages only", name, tag)
			continue
		}
		if value != body {
			t.Errorf("%s: the guide's block and the sample file disagree:\n  block: %s\n  file : %s", name, body, value)
		}
	}

	files, err := filepath.Glob("../../adapter-guide/wire-samples/SM-*.txt")
	if err != nil {
		t.Fatalf("glob samples: %v", err)
	}
	if len(files) == 0 {
		t.Fatal("no SM-*.txt samples found — the path is wrong, not the samples")
	}
	for _, path := range files {
		if name := filepath.Base(path); !seen[name] {
			t.Errorf("%s is a sample but the %q block does not list it", name, marker)
		}
	}
}

// The guide ships one .txt per frame it documents, and nothing kept them in
// step with the code. Two had already drifted by the time this was written:
// SM-model-list.txt had lost a field (the file above), and
// UF-read-file-success.txt carried raw 0x0A bytes inside a JSON string — no
// parser accepts it, yet it was published as the reference for what a UF frame
// looks like.
//
// This guard checks every sample for what must hold for any frame drawn from
// this protocol: exactly one frame and no trailing bytes, a tag this
// package defines, a filename that names that tag, an id prefix (where present)
// that decodes, and JSON where the tag carries JSON.
//
// What it deliberately does not check: whether the JSON's fields match the Go
// type. That needs a per-tag round-trip, and each sample that carries one gets
// it individually — see TestModelListSampleMatchesModelInfo,
// TestThemeListSampleMatchesTheme and TestVersionSampleMatchesTheConstant.
func TestAdapterGuideSamplesAreWellFormedFrames(t *testing.T) {
	files, err := filepath.Glob("../../adapter-guide/wire-samples/*.txt")
	if err != nil {
		t.Fatalf("glob samples: %v", err)
	}
	if len(files) == 0 {
		t.Fatal("no samples found — the path is wrong, not the samples")
	}

	known := map[string]bool{
		wire.TagAssistantF: true, wire.TagUserF: true,
		wire.TagUserX: true, wire.TagAssistantX: true, wire.TagAssistantXDelta: true,
		wire.TagUserEnd: true, wire.TagInputEnd: true,
		wire.TagCommandIn: true, wire.TagCommandOut: true, wire.TagSystemMsg: true,
		wire.TagAssistantFDelta: true, wire.TagUserFDelta: true,
	}
	// Tags whose payload is JSON. Every frame except the control frames (UE/CE),
	// whose line is the tag alone, carries a JSON object — text, media and tool
	// frames alike.
	jsonBearing := map[string]bool{
		wire.TagUserX: true, wire.TagAssistantX: true, wire.TagAssistantXDelta: true,
		wire.TagAssistantF: true, wire.TagAssistantFDelta: true,
		wire.TagUserF: true, wire.TagUserFDelta: true,
		wire.TagCommandIn: true, wire.TagCommandOut: true, wire.TagSystemMsg: true,
	}

	for _, path := range files {
		name := filepath.Base(path)
		t.Run(name, func(t *testing.T) {
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read: %v", err)
			}

			reader := bytes.NewReader(raw)
			tag, value, err := wiretest.NextFrame(reader)
			if err != nil {
				t.Fatalf("not a frame: %v", err)
			}
			if reader.Len() != 0 {
				t.Errorf("%d trailing bytes after the frame", reader.Len())
			}
			if !known[tag] {
				t.Fatalf("tag %q is not a tag this package defines", tag)
			}

			// The name is "<tag>-<what>" (or just "<tag>"); the tag must match,
			// so a renamed or misfiled sample cannot go unnoticed.
			wantTag := strings.TrimSuffix(name, ".txt")
			if i := strings.IndexByte(wantTag, '-'); i >= 0 {
				wantTag = wantTag[:i]
			}
			if tag != wantTag {
				t.Errorf("frame tag %q does not match the sample name %q", tag, name)
			}

			if jsonBearing[tag] && !json.Valid([]byte(value)) {
				t.Errorf("payload of %s is not valid JSON:\n%s", tag, value)
			}
		})
	}
}
