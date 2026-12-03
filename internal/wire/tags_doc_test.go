package wire

// The frame protocol's contract is published twice: as the Tag* constants here,
// and as the table Rule 2 of docs/development-principles.md hands an adapter
// author to implement from. Nothing read that table, so a tag renamed in Go or a
// row left behind in the doc would be found by whoever implemented it.
//
// Both directions are asserted, because each is a different defect: a tag the
// table publishes and this package does not have is an adapter written against
// nothing, and a tag this package has and the table omits is a capability no
// adapter can know exists — the incompleteness Rule 2 exists to prevent.
//
// The declared set is read out of wire.go rather than listed beside the test: a
// list is the second copy that drifts, which is the failure this looks for. A
// declaration the pattern cannot read makes the table look wrong, which fails
// loudly instead of hiding the constant.

import (
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// tagDecl reads a declaration: `TagAssistantF = "AF"`.
var tagDecl = regexp.MustCompile(`(?m)^\s*Tag[A-Za-z]+\s*=\s*"([A-Za-z][A-Za-z0-9])"`)

// tagCell reads the backticked tags of the table's Tag column, where a row may
// publish two: `UX` + `UE`, `AF`/`UF`.
var tagCell = regexp.MustCompile("`([A-Za-z][A-Za-z0-9])`")

const (
	frameTagsDeclarations = "wire.go"
	frameTagsTable        = "../../docs/development-principles.md"
)

func TestFrameTagTablePublishesExactlyTheDeclaredTags(t *testing.T) {
	declared := tagSet(captures(tagDecl.FindAllStringSubmatch(readFileForTags(t, frameTagsDeclarations), -1)))
	published := tagSet(publishedTags(t, readFileForTags(t, frameTagsTable)))

	for _, tag := range sortedTags(published) {
		if !declared[tag] {
			t.Errorf("the frame table publishes %q, which internal/wire does not declare", tag)
		}
	}
	for _, tag := range sortedTags(declared) {
		if !published[tag] {
			t.Errorf("internal/wire declares %q, which the frame table does not publish", tag)
		}
	}
}

// publishedTags returns the tags in Rule 2's table, and nowhere else in the
// page: the table is bounded by its header and by the first line that is not a
// row, so a tag mentioned in the prose around it is not counted as published.
func publishedTags(t *testing.T, doc string) []string {
	t.Helper()

	lines := strings.Split(doc, "\n")
	header := -1
	for i, line := range lines {
		if strings.HasPrefix(line, "| Direction | Tag | Covers |") {
			header = i
			break
		}
	}
	if header < 0 {
		t.Fatalf("%s has no `| Direction | Tag | Covers |` header: that table is what an adapter author implements from", frameTagsTable)
	}

	var tags []string
	for _, line := range lines[header+1:] {
		if !strings.HasPrefix(line, "|") {
			break
		}
		fields := strings.Split(line, "|")
		if len(fields) < 3 {
			continue
		}
		for _, match := range tagCell.FindAllStringSubmatch(fields[2], -1) {
			tags = append(tags, match[1])
		}
	}
	return tags
}

func readFileForTags(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

func tagSet(tags []string) map[string]bool {
	set := make(map[string]bool, len(tags))
	for _, tag := range tags {
		set[tag] = true
	}
	return set
}

// captures keeps the first group of each match: the tag inside the quotes, or
// inside the backticks.
func captures(matches [][]string) []string {
	tags := make([]string, 0, len(matches))
	for _, match := range matches {
		tags = append(tags, match[1])
	}
	return tags
}

func sortedTags(set map[string]bool) []string {
	tags := make([]string, 0, len(set))
	for tag := range set {
		tags = append(tags, tag)
	}
	sort.Strings(tags)
	return tags
}
