// Package app provides shared initialization and the Adapter interface
// for all UI frontends (terminal, plainio, terseio, rawio).
//
// Setup builds the system prompt, initializes the tools and the skills
// manager, and returns the Config a session starts from.
package app

// Adapter is the interface for all UI adapters (terminal, plainio, terseio, rawio).
type Adapter interface {
	Start() int
}
