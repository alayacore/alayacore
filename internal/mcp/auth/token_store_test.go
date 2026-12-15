package auth

import (
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

// TestTokenFileKeysAreKebabCase: the cache file's keys are names this project
// invents, so they are spelled the way docs/vocabulary.md says every such name
// is. Checked on what save writes rather than on the struct, because the file is
// what a later build reads.
func TestTokenFileKeysAreKebabCase(t *testing.T) {
	store := NewFileTokenStore(t.TempDir())
	if err := store.SaveToken("srv", &Token{
		AccessToken:      "a",
		TokenType:        "Bearer",
		RefreshToken:     "r",
		ExpiresAt:        time.Now().Add(time.Hour),
		Scopes:           []string{"s"},
		TokenEndpoint:    "https://example.test/token",
		ClientID:         "c",
		ClientAuthMethod: "client_secret_basic",
		Issuer:           "https://example.test",
	}); err != nil {
		t.Fatalf("SaveToken() error = %v", err)
	}

	data, err := os.ReadFile(store.tokenFilePath("srv"))
	if err != nil {
		t.Fatal(err)
	}
	kebab := regexp.MustCompile(`^[a-z][a-z0-9]*(-[a-z0-9]+)*$`)
	keys := 0
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		key, _, ok := strings.Cut(line, ":")
		if !ok {
			t.Fatalf("line without a key: %q", line)
		}
		keys++
		if !kebab.MatchString(key) {
			t.Errorf("token file key %q is not kebab-case", key)
		}
	}
	if keys == 0 {
		t.Fatal("no keys found in the token file — the check went quiet")
	}
}

func TestFileTokenStore_SaveAndLoad(t *testing.T) {
	dir := t.TempDir()
	store := NewFileTokenStore(dir)

	token := &Token{
		AccessToken:  "test-access-token",
		TokenType:    "Bearer",
		RefreshToken: "test-refresh-token",
		ExpiresAt:    time.Now().Add(1 * time.Hour),
		Scopes:       []string{"read", "write"},
	}

	if err := store.SaveToken("test-server", token); err != nil {
		t.Fatalf("SaveToken() error = %v", err)
	}

	// Verify file exists
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("expected 1 file, got %d", len(entries))
	}

	loaded, err := store.LoadToken("test-server")
	if err != nil {
		t.Fatalf("LoadToken() error = %v", err)
	}
	if loaded == nil {
		t.Fatal("LoadToken() returned nil")
	}
	if loaded.AccessToken != token.AccessToken {
		t.Errorf("AccessToken = %q, want %q", loaded.AccessToken, token.AccessToken)
	}
	if loaded.RefreshToken != token.RefreshToken {
		t.Errorf("RefreshToken = %q, want %q", loaded.RefreshToken, token.RefreshToken)
	}
	if loaded.TokenType != token.TokenType {
		t.Errorf("TokenType = %q, want %q", loaded.TokenType, token.TokenType)
	}
	// Compare with second precision (Unix timestamp truncation).
	if !loaded.ExpiresAt.Equal(token.ExpiresAt.Truncate(time.Second)) &&
		!loaded.ExpiresAt.Equal(token.ExpiresAt) {
		t.Errorf("ExpiresAt = %v, want %v (or truncated)", loaded.ExpiresAt, token.ExpiresAt)
	}
	if len(loaded.Scopes) != len(token.Scopes) {
		t.Errorf("Scopes = %v, want %v", loaded.Scopes, token.Scopes)
	}
}

// TestFileTokenStore_IssuerRoundTrip: the authorization server that issued a
// token is persisted with it, so the next start can tell whether these
// credentials still belong to the server it is about to talk to.
func TestFileTokenStore_IssuerRoundTrip(t *testing.T) {
	store := NewFileTokenStore(t.TempDir())

	token := &Token{
		AccessToken: "access",
		TokenType:   "Bearer",
		ExpiresAt:   time.Now().Add(time.Hour),
		Issuer:      "https://auth.example.com/tenant1",
	}
	if err := store.SaveToken("srv", token); err != nil {
		t.Fatalf("SaveToken() error = %v", err)
	}

	loaded, err := store.LoadToken("srv")
	if err != nil || loaded == nil {
		t.Fatalf("LoadToken() = %v, %v", loaded, err)
	}
	if loaded.Issuer != token.Issuer {
		t.Errorf("Issuer = %q, want %q", loaded.Issuer, token.Issuer)
	}
}

func TestFileTokenStore_LoadNonExistent(t *testing.T) {
	dir := t.TempDir()
	store := NewFileTokenStore(dir)

	token, err := store.LoadToken("nonexistent")
	if err != nil {
		t.Fatalf("LoadToken() error = %v", err)
	}
	if token != nil {
		t.Errorf("expected nil, got %v", token)
	}
}

// TestFileTokenStore_UnparsableFileIsRemoved: the token file is a cache, so a
// file this build cannot parse — an unknown key, an old spelling — is a token it
// can never use. It is removed while the error is reported: leaving it would
// re-read and re-reject the same file on every start, and the authorization flow
// that follows is what recovers.
func TestFileTokenStore_UnparsableFileIsRemoved(t *testing.T) {
	dir := t.TempDir()
	store := NewFileTokenStore(dir)

	path := store.tokenFilePath("stale")
	if err := os.WriteFile(path, []byte("access_token: \"old\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	token, err := store.LoadToken("stale")
	if err == nil {
		t.Fatal("LoadToken() = nil error for a file with a key this build does not read")
	}
	if token != nil {
		t.Errorf("LoadToken() = %v, want nil beside the error", token)
	}
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Errorf("the unreadable cache is still on disk (stat err = %v); it must be removed, not re-read", statErr)
	}
	if again, err := store.LoadToken("stale"); err != nil || again != nil {
		t.Errorf("after the removal LoadToken() = (%v, %v), want (nil, nil): the next start authorizes fresh", again, err)
	}
}

func TestFileTokenStore_Delete(t *testing.T) {
	dir := t.TempDir()
	store := NewFileTokenStore(dir)

	// Save and delete
	token := &Token{AccessToken: "tok", TokenType: "Bearer", ExpiresAt: time.Now().Add(1 * time.Hour)}
	if err := store.SaveToken("test-server", token); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteToken("test-server"); err != nil {
		t.Fatalf("DeleteToken() error = %v", err)
	}

	// Verify deleted
	loaded, err := store.LoadToken("test-server")
	if err != nil {
		t.Fatalf("LoadToken() error = %v", err)
	}
	if loaded != nil {
		t.Error("expected nil after delete")
	}
}

func TestFileTokenStore_SanitizeTokenName(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"simple", "simple"},
		{"with-dashes", "with-dashes"},
		{"with_underscores", "with_underscores"},
		{"path/with/slashes", "path~2fwith~2fslashes"},
		{"dots.are.ok", "dots~2eare~2eok"},
		{"a b", "a~20b"},
		{"tilde~here", "tilde~7ehere"},
	}
	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			if got := sanitizeFileTokenName(tt.input); got != tt.want {
				t.Errorf("sanitizeFileTokenName(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

// TestFileTokenStore_SanitizeTokenNameUnique verifies the encoding is
// injective: server names that collided under the old mapping (e.g. "a/b"
// vs "a_b" both became "a_b") must map to distinct token files, so two
// servers' tokens can never cross-contaminate.
func TestFileTokenStore_SanitizeTokenNameUnique(t *testing.T) {
	pairs := [][2]string{
		{"a/b", "a_b"},
		{"a.b", "a_b"},
		{"a\\b", "a_b"},
		{"a_2f", "a/"},
		{"a~2fb", "a/b"},
		{"my server", "my_server"},
	}
	for _, p := range pairs {
		x, y := sanitizeFileTokenName(p[0]), sanitizeFileTokenName(p[1])
		if x == y {
			t.Errorf("sanitizeFileTokenName(%q) == sanitizeFileTokenName(%q) == %q", p[0], p[1], x)
		}
	}
}

func TestFileTokenStore_Overwrite(t *testing.T) {
	dir := t.TempDir()
	store := NewFileTokenStore(dir)

	// Save first token
	token1 := &Token{AccessToken: "token1", TokenType: "Bearer", ExpiresAt: time.Now().Add(1 * time.Hour)}
	if err := store.SaveToken("test", token1); err != nil {
		t.Fatal(err)
	}

	// Overwrite with second
	token2 := &Token{AccessToken: "token2", TokenType: "Bearer", ExpiresAt: time.Now().Add(2 * time.Hour)}
	if err := store.SaveToken("test", token2); err != nil {
		t.Fatal(err)
	}

	loaded, err := store.LoadToken("test")
	if err != nil {
		t.Fatal(err)
	}
	if loaded.AccessToken != "token2" {
		t.Errorf("got %q, want %q", loaded.AccessToken, "token2")
	}
}

func TestFileTokenStore_NilTokenDeletes(t *testing.T) {
	dir := t.TempDir()
	store := NewFileTokenStore(dir)

	// Save then save nil (should delete)
	token := &Token{AccessToken: "tok", TokenType: "Bearer", ExpiresAt: time.Now().Add(1 * time.Hour)}
	_ = store.SaveToken("test", token)
	_ = store.SaveToken("test", nil)

	loaded, err := store.LoadToken("test")
	if err != nil {
		t.Fatal(err)
	}
	if loaded != nil {
		t.Error("expected nil after saving nil")
	}
}

func TestFileTokenStore_NonExpiringToken(t *testing.T) {
	dir := t.TempDir()
	store := NewFileTokenStore(dir)

	// Token with no expiration (ExpiresAt is zero value).
	token := &Token{
		AccessToken:  "non-expiring",
		TokenType:    "Bearer",
		RefreshToken: "refresh-token",
		// ExpiresAt is zero value → non-expiring
	}

	if err := store.SaveToken("test-server", token); err != nil {
		t.Fatalf("SaveToken() error = %v", err)
	}

	// Verify file content — should NOT have expires_at field
	data, err := os.ReadFile(store.tokenFilePath("test-server"))
	if err != nil {
		t.Fatal(err)
	}
	if contains(string(data), "expires_at") {
		t.Errorf("non-expiring token should not have expires_at field, got: %s", data)
	}

	loaded, err := store.LoadToken("test-server")
	if err != nil {
		t.Fatalf("LoadToken() error = %v", err)
	}
	if loaded == nil {
		t.Fatal("LoadToken() returned nil")
	}
	if !loaded.Valid() {
		t.Error("non-expiring token should be valid")
	}
}

func contains(s, substr string) bool {
	return len(s) >= len(substr) && searchString(s, substr)
}

func searchString(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

func TestToken_Valid_NonExpiring(t *testing.T) {
	// Token with zero ExpiresAt should be valid (non-expiring).
	tok := &Token{AccessToken: "tok", TokenType: "Bearer"}
	if !tok.Valid() {
		t.Error("non-expiring token should be valid")
	}

	// Token with ExpiresAt in the future should be valid.
	tok = &Token{AccessToken: "tok", TokenType: "Bearer", ExpiresAt: time.Now().Add(1 * time.Hour)}
	if !tok.Valid() {
		t.Error("future-expiring token should be valid")
	}

	// Token with ExpiresAt in the past should be invalid.
	tok = &Token{AccessToken: "tok", TokenType: "Bearer", ExpiresAt: time.Now().Add(-1 * time.Hour)}
	if tok.Valid() {
		t.Error("past-expiring token should be invalid")
	}

	// Empty access token should be invalid.
	tok = &Token{}
	if tok.Valid() {
		t.Error("empty token should be invalid")
	}
}
