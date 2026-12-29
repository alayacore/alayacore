package app

import "os"

// WatchSignals runs a minimal signal loop for an adapter: onSignal is invoked
// for each delivery on sigCh with the signal that arrived, and the loop returns
// when sigCh is closed or done fires (the session has exited, so there is
// nothing left to cancel).
//
// The signal is passed rather than dropped because an adapter that answers two
// of them differently needs to know which one it caught — SIGINT and SIGTERM
// mean the same thing to a non-interactive adapter but are reported under
// different codes, and a handler that cannot tell them apart reports one for
// both. Adapters use this to react without a hand-rolled select that competes
// with the rest of Start.
func WatchSignals(sigCh <-chan os.Signal, done <-chan struct{}, onSignal func(os.Signal)) {
	for {
		select {
		case sig, ok := <-sigCh:
			if !ok {
				return
			}
			onSignal(sig)
		case <-done:
			return
		}
	}
}
