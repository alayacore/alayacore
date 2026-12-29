// Package chat is the model conversation: the tool-calling loop, the Provider
// contract a stream arrives through, and the machinery around them — stream
// assembly, retry, media fitting, tool-input repair and schema generation.
//
// What it asks of the far end is behavior, not identity: accept a conversation
// and a set of tool definitions, and answer with content blocks and tool calls.
// Nothing here checks that the far end is a language model, and nothing depends
// on it. The name says chat because that is the shape the contract enforces.
//
// It is not an HTTP client. The four wire protocols and the client each dials
// with live in chat/providers, and chat/factory.NewProvider picks one from
// protocol-type; this package drives whichever Provider it is handed.
//
// The Loop holds no conversation. History arrives on each call and comes back
// through the events, so the caller owns what persists — which is what lets a
// step be re-entered from inside its own callback, and what lets a session
// rebuild a request from a record it read off disk.
package chat
