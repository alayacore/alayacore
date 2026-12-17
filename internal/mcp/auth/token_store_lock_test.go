package auth

import (
	"os"
	"sync"
	"testing"
)

// A load that removes an unparsable file is doing a write, and the store
// serializes it as one: the removal takes the write lock, so it cannot run
// beside another load of the same broken file and cannot land on a token a Save
// has written in the meantime. The store must end holding the saved token
// whichever the two goroutines the lock ordered first.
func TestBrokenTokenRemovalCannotDropAConcurrentSave(t *testing.T) {
	dir := t.TempDir()
	store := NewFileTokenStore(dir)
	path := store.tokenFilePath("server")

	for round := 0; round < 50; round++ {
		// A key this build does not read: LoadToken removes the file.
		if err := os.WriteFile(path, []byte("access_token: \"old\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); _, _ = store.LoadToken("server") }()
		go func() {
			defer wg.Done()
			_ = store.SaveToken("server", &Token{AccessToken: "fresh", TokenType: "Bearer"})
		}()
		wg.Wait()

		got, err := store.LoadToken("server")
		if err != nil {
			t.Fatalf("round %d: LoadToken after the race = %v", round, err)
		}
		if got == nil || got.AccessToken != "fresh" {
			t.Fatalf("round %d: token = %+v, want the one SaveToken wrote", round, got)
		}
	}
}
