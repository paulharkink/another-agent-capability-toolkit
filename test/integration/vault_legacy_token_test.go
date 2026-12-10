package integration_test

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/vault"
)

func TestLegacyPrivateInputTokenIsInvalidatedOnReload(t *testing.T) {
	store, err := vault.Open(filepath.Join(t.TempDir(), "fixture.kdbx"), []byte("fixture-vault-password"))
	if err != nil {
		t.Fatal(err)
	}
	namespace := strings.Repeat("a", 64)
	legacyToken := strings.Repeat("b", 64)
	registryHash := sha256.Sum256([]byte("AACT internal vault token registry"))
	registry := hex.EncodeToString(registryHash[:])
	if err := store.Put(registry, legacyToken, []byte(`{"namespace":"`+namespace+`","private_input_access":["password"]}`)); err != nil {
		t.Fatal(err)
	}
	issuer := vault.NewAPI(store, nil)
	generic, err := issuer.IssueToken(namespace)
	if err != nil {
		t.Fatal(err)
	}
	entry, err := issuer.IssueEntryTokenForInputs(namespace, [][]string{{"fixture", "target", "demo"}}, map[string]string{"password": "fixture/target/demo/password"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveEntryFields([]string{"fixture", "target", "demo"}, map[string]any{"password": "synthetic-value"}, nil); err != nil {
		t.Fatal(err)
	}
	api := vault.NewAPI(store, nil)
	if err := api.LoadTokens(); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodGet, "/v1/secrets", nil)
	request.Header.Set("Authorization", "Bearer "+legacyToken)
	response := httptest.NewRecorder()
	api.ServeHTTP(response, request)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("legacy token not invalidated: HTTP %d", response.Code)
	}
	if _, found, err := store.Get(registry, legacyToken); err != nil || found {
		t.Fatalf("legacy token was not revoked: found=%v err=%v", found, err)
	}
	for _, test := range []struct {
		token, path string
		want        int
	}{{generic, "/v1/secrets", http.StatusOK}, {entry, "/v1/private-inputs/password", http.StatusOK}, {entry, "/v1/secrets", http.StatusForbidden}} {
		request := httptest.NewRequest(http.MethodGet, test.path, nil)
		request.Header.Set("Authorization", "Bearer "+test.token)
		response := httptest.NewRecorder()
		api.ServeHTTP(response, request)
		if response.Code != test.want {
			t.Fatalf("%s: HTTP %d, want %d", test.path, response.Code, test.want)
		}
	}
}
