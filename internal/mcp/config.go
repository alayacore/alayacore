package mcp

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/alayacore/alayacore/internal/config"
)

// LoadConfigs reads mcp.conf from the config directory and parses it
// into a slice of ServerConfig. Returns any parse errors. mcp.conf is
// optional: a missing file yields no configs and no errors.
func LoadConfigs(cfg *config.Settings) ([]ServerConfig, []string) {
	data, err := os.ReadFile(cfg.MCPConfigPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil // mcp.conf is optional
		}
		return nil, []string{fmt.Sprintf("reading %s: %v", filepath.Base(cfg.MCPConfigPath), err)}
	}
	return parseServerConfigs(string(data), filepath.Base(cfg.MCPConfigPath))
}

// parseServerConfigs parses mcp.conf content into a slice of ServerConfig.
// file is the source file name used in error messages (e.g. "mcp.conf").
// Returns any parse errors.
func parseServerConfigs(content string, file string) ([]ServerConfig, []string) {
	blocks := config.ParseKeyValueBlocks(content)
	parsed := make([]parsedBlock, 0, len(blocks))
	errs := make([]string, 0)

	for i, block := range blocks {
		cleaned, ok := stripComments(block)
		if !ok {
			continue
		}
		srv, blockErrs, ok := parseServerBlock(cleaned, i, file)
		errs = append(errs, blockErrs...)
		if ok {
			parsed = append(parsed, parsedBlock{srv: srv, blockNo: i + 1})
		}
	}

	return dedupeServers(parsed, file, errs)
}

// parsedBlock pairs a parsed server config with its source block number
// (1-based) so duplicate errors can point at the offending block.
type parsedBlock struct {
	srv     ServerConfig
	blockNo int
}

// dedupeServers keeps the first occurrence of each server name, reports
// subsequent duplicates as errors, and reports names that share a tool-name
// prefix — because what that produces is a tool list in which the two servers'
// tools differ only by a "-2" suffix, which is exactly what a user reading it
// will not know how to explain.
func dedupeServers(parsed []parsedBlock, file string, errs []string) ([]ServerConfig, []string) {
	seenNames := make(map[string]bool)
	// Tool-name prefix → the server that claimed it. Two servers sharing one
	// prefix are distinct servers with distinct tools, so neither is dropped;
	// what it costs is the suffix dedupeToolNames then has to add.
	prefixes := make(map[string]string)
	deduped := make([]ServerConfig, 0, len(parsed))
	for _, pb := range parsed {
		if seenNames[pb.srv.Name] {
			errs = append(errs, fmt.Sprintf("%s block %d: duplicate server name %q — skipped", file, pb.blockNo, pb.srv.Name))
			continue
		}
		seenNames[pb.srv.Name] = true

		// A name with no usable characters never reaches here: parseServerBlock
		// refuses it, since nothing can be built from it at all.
		prefix := sanitizeName(pb.srv.Name)
		if prev, taken := prefixes[prefix]; taken {
			errs = append(errs, fmt.Sprintf("%s block %d: server name %q shares the tool-name prefix %q with %q — rename one, or the tools of the later server are suffixed -2 and cannot be told apart", file, pb.blockNo, pb.srv.Name, prefix, prev))
		} else {
			prefixes[prefix] = pb.srv.Name
		}

		deduped = append(deduped, pb.srv)
	}
	return deduped, errs
}

// stripComments removes blank and comment lines from a config block and
// reports whether any real content remains. "#" is a line-level comment
// (ParseKeyValue skips such lines), but a block whose first line is a
// comment must still be parsed — only fully commented/blank blocks are
// dropped.
func stripComments(block string) (string, bool) {
	block = strings.TrimSpace(block)
	if block == "" {
		return "", false
	}

	kept := make([]string, 0)
	for _, line := range strings.Split(block, "\n") {
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		kept = append(kept, line)
	}
	if len(kept) == 0 {
		return "", false
	}
	return strings.Join(kept, "\n"), true
}

// parseServerBlock parses a single mcp.conf block into a ServerConfig.
// Returns ok=false when the block has no server name, or a name no tool-name
// prefix can be built from (both reported via errs).
func parseServerBlock(block string, blockIdx int, file string) (ServerConfig, []string, bool) {
	var fileCfg ServerConfigFile
	parseErrors := config.ParseKeyValue(block, &fileCfg)

	errs := make([]string, 0, len(parseErrors))
	for _, e := range parseErrors {
		errs = append(errs, fmt.Sprintf("%s block %d: %s", file, blockIdx+1, e.String()))
	}

	if fileCfg.Server == "" {
		errs = append(errs, fmt.Sprintf("%s block %d: skipping block with empty server name", file, blockIdx+1))
		return ServerConfig{}, errs, false
	}
	// A name is the only thing that says which server answered a tool call, so a
	// name that arrives at the tool-name prefix with pieces missing is refused
	// here, where it is written and where it can be rewritten. Two ways it can:
	// characters nothing can be made of ("db数据库", "müller"), and a name made
	// of nothing but separators, which sanitize leaves empty.
	if bad := unusableNameRunes(fileCfg.Server); len(bad) > 0 {
		errs = append(errs, fmt.Sprintf("%s block %d: skipping server %q: a tool name cannot hold %s — keep letters, digits, %q, or the separators space . / : which become %q", file, blockIdx+1, fileCfg.Server, quoteRunes(bad), "_", "-"))
		return ServerConfig{}, errs, false
	}
	prefix := sanitizeName(fileCfg.Server)
	if prefix == "" {
		errs = append(errs, fmt.Sprintf("%s block %d: skipping server %q: its name holds nothing but separators", file, blockIdx+1, fileCfg.Server))
		return ServerConfig{}, errs, false
	}
	// The prefix opens every tool name the server gets, so its first character
	// is the first character of each — and Gemini's FunctionDeclaration.name has
	// to begin with a letter or "_". A prefix that cannot ("3d") would
	// reach the wire and take the whole request down with it: the tool array is
	// one field, so the refusal is of every tool the session sends, not of the
	// one name. Refused here, then, where the name can be rewritten.
	if first, _ := utf8.DecodeRuneInString(prefix); !toolNameStartOK(first) {
		errs = append(errs, fmt.Sprintf("%s block %d: skipping server %q: its tool-name prefix %q begins with %q, and every tool name has to begin with a letter or %q — Gemini refuses any other start", file, blockIdx+1, fileCfg.Server, prefix, first, "_"))
		return ServerConfig{}, errs, false
	}
	// url and command are the two transports, and a block that names both
	// names no transport: createTransport's switch reaches Command first, so an
	// HTTP server with a leftover command line silently starts a process
	// instead of connecting. A block that names neither cannot connect at all
	// (that switch's default); its failure would arrive later, from inside a
	// connection attempt, naming neither the file nor the block. Both are
	// refused here, where the line can be fixed.
	switch {
	case fileCfg.URL != "" && fileCfg.Command != "":
		errs = append(errs, fmt.Sprintf("%s block %d: skipping server %q: both url and command are set — url is the HTTP transport and command is stdio, so name one", file, blockIdx+1, fileCfg.Server))
		return ServerConfig{}, errs, false
	case fileCfg.URL == "" && fileCfg.Command == "":
		errs = append(errs, fmt.Sprintf("%s block %d: skipping server %q: neither url nor command is set — url is the HTTP transport and command is stdio, so name one", file, blockIdx+1, fileCfg.Server))
		return ServerConfig{}, errs, false
	}
	return fileCfg.ToServerConfig(), errs, true
}

// quoteRunes renders the characters a server name cannot be made from, for the
// error that refuses it: quoted, deduplicated and bounded, because a name can be
// nothing but rejected characters and the error is not the place to list a
// hundred of them. The user has to see which character to remove, and that is
// the first few.
func quoteRunes(rs []rune) string {
	const shown = 5
	seen := make(map[rune]bool, len(rs))
	quoted := make([]string, 0, shown+1)
	for _, r := range rs {
		if seen[r] {
			continue
		}
		seen[r] = true
		if len(quoted) == shown {
			quoted = append(quoted, "…")
			break
		}
		quoted = append(quoted, strconv.QuoteRune(r))
	}
	return strings.Join(quoted, ", ")
}
