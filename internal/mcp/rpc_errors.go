package mcp

import (
	"errors"
	"fmt"
	"sort"
	"strings"
)

// Error codes this revision defines. They are the only meanings a client can
// attach to a number in the range JSON-RPC reserves for the protocol, and each
// carries in `data` what the caller has to do about it.
const (
	codeHeaderMismatch             = -32020
	codeMissingRequiredCapability  = -32021
	codeUnsupportedProtocolVersion = -32022
)

// explainServerError adds the remedy to the errors this revision defines, and
// leaves every other error exactly as the server sent it: a message invented
// here is worth less than the one the peer chose.
func (c *Client) explainServerError(err error) error {
	var rpcErr *RPCError
	if !errors.As(err, &rpcErr) {
		return err
	}

	switch rpcErr.Code {
	case codeUnsupportedProtocolVersion:
		supported := rpcErr.supportedVersions()
		if len(supported) == 0 {
			// The list is what makes this actionable. Without it the server's
			// own message is all there is to say.
			return err
		}
		requested := rpcErr.requestedVersion()
		if requested == "" {
			requested = c.config.ProtoVersion
		}
		return fmt.Errorf("%w: %s", err, versionMismatchAdvice(requested, supported))

	case codeHeaderMismatch:
		// The server is saying the tool definition in hand no longer matches
		// the request — the schema changed after this session froze it, or the
		// mirroring is wrong. Re-sending cannot fix either: the definitions
		// come from startup. Report it once and take the server out of service,
		// so the next call fails with the reason instead of repeating a
		// mismatch the model cannot act on.
		c.MarkStale("server rejected a request as a header/body mismatch; " +
			"its tool definitions no longer match this session, restart required")
		return fmt.Errorf("%w: restart alayacore to read the tool definitions again", err)

	case codeMissingRequiredCapability:
		required := rpcErr.requiredCapabilities()
		if len(required) == 0 {
			return err
		}
		return fmt.Errorf("%w (the server requires a client capability alayacore does not declare: %s)",
			err, strings.Join(required, ", "))
	}

	return err
}

// versionMismatchAdvice names the actionable part of a version refusal, in the
// same words from both paths that can hit one: a server that answers
// server/discover with a list we are not in, and a server that answers any
// request with UnsupportedProtocolVersionError.
func versionMismatchAdvice(requested string, supported []string) string {
	return fmt.Sprintf("configured %q, server supports %s (set proto-version in mcp.conf to one of these)",
		requested, strings.Join(supported, ", "))
}

// supportedVersions returns the versions an UnsupportedProtocolVersionError
// lists, in the server's own order.
func (e *RPCError) supportedVersions() []string {
	m, ok := e.Data.(map[string]any)
	if !ok {
		return nil
	}
	raw, ok := m["supported"].([]any)
	if !ok {
		return nil
	}
	versions := make([]string, 0, len(raw))
	for _, v := range raw {
		if s, ok := v.(string); ok {
			versions = append(versions, s)
		}
	}
	return versions
}

// requestedVersion returns the version an UnsupportedProtocolVersionError says
// was asked for, or "" when the server did not include it.
func (e *RPCError) requestedVersion() string {
	m, ok := e.Data.(map[string]any)
	if !ok {
		return ""
	}
	s, _ := m["requested"].(string)
	return s
}

// requiredCapabilities returns the capability names a
// MissingRequiredClientCapabilityError requires, sorted so that the message does
// not depend on map iteration order.
func (e *RPCError) requiredCapabilities() []string {
	m, ok := e.Data.(map[string]any)
	if !ok {
		return nil
	}
	caps, ok := m["requiredCapabilities"].(map[string]any)
	if !ok {
		return nil
	}
	names := make([]string, 0, len(caps))
	for name := range caps {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
