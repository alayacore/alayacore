// Package llm is the model conversation: the tool-calling loop, the Provider
// contract a stream arrives through, and the machinery around them — stream
// assembly, retry, media fitting, tool-input repair and schema generation.
//
// It is not an HTTP client. The four wire protocols and the client each dials
// with live in llm/providers, and llm/factory.NewProvider picks one from
// protocol-type; this package drives whichever Provider it is handed.
//
// The Loop holds no conversation. History arrives on each call and comes back
// through the events, so the caller owns what persists — which is what lets a
// step be re-entered from inside its own callback, and what lets a session
// rebuild a request from a record it read off disk.
package llm
