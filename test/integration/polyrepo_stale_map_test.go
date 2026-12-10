package integration_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/polyrepo"
)

func TestPolyrepoRejectsMapAfterTargetAddressChanges(t *testing.T) {
	var sessionRequests atomic.Int32
	skill := "| Host | Repository | Local path | Notes |\n| --- | --- | --- | --- |\n| `git.example` | `team/project` | `/new/repo` | new host |\n"
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/skill":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"id": "git-repo-map", "content": skill}}})
		case "/api/session":
			sessionRequests.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{}, "cursor": map[string]any{}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer remote.Close()
	root := t.TempDir()
	targets := filepath.Join(root, "targets.json")
	config, _ := json.Marshal(map[string]any{"targets": []any{map[string]any{"name": "win", "inputs": map[string]any{"address": remote.URL}}, map[string]any{"name": "other", "inputs": map[string]any{"address": "http://other.example"}}}})
	if err := os.WriteFile(targets, config, 0600); err != nil {
		t.Fatal(err)
	}
	local := filepath.Join(root, "local.md")
	if err := os.WriteFile(local, []byte("| Host | Repository | Local path | Notes |\n| --- | --- | --- | --- |\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cache := polyrepo.NewRepositoryCache(filepath.Join(root, "maps.json"))
	if err := cache.ReplaceForAddress("win", "http://old.example", []polyrepo.Repository{{Host: "git.example", Name: "team/project", Path: "/old/repo"}}); err != nil {
		t.Fatal(err)
	}
	if err := cache.ReplaceForAddress("other", "http://other.example", []polyrepo.Repository{{Host: "git.example", Name: "other/repo", Path: "/other"}}); err != nil {
		t.Fatal(err)
	}
	g := polyrepo.NewGatewayWithLocalMap(targets, "", cache, nil, local)
	if _, err := g.ListRepositories("win"); err == nil || !strings.Contains(err.Error(), "refresh") {
		t.Fatalf("stale map accepted: %v", err)
	}
	if _, err := g.ListSessions(context.Background(), "win", "/old/repo"); err == nil || !strings.Contains(err.Error(), "refresh") {
		t.Fatalf("stale path accepted: %v", err)
	}
	if sessionRequests.Load() != 0 {
		t.Fatal("routed a session request using the stale map")
	}
	if _, err := g.CombinedRepositoryMap(); err == nil || !strings.Contains(err.Error(), "refresh") {
		t.Fatalf("combined map included stale inventory: %v", err)
	}
	if _, err := g.RefreshRepositoryMap(context.Background(), "win"); err != nil {
		t.Fatal(err)
	}
	combined, err := g.CombinedRepositoryMap()
	if err != nil || len(combined["win"]) != 1 || combined["win"][0].Path != "/new/repo" || len(combined["other"]) != 1 || combined["other"][0].Path != "/other" {
		t.Fatalf("refresh failed or changed another target: %+v %v", combined, err)
	}
	legacy := `{"win":[{"host":"git.example","name":"team/project","path":"/legacy"}]}`
	if err := os.WriteFile(filepath.Join(root, "maps.json"), []byte(legacy), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := g.ListRepositories("win"); err == nil || !strings.Contains(err.Error(), "refresh") {
		t.Fatalf("unbound old map was trusted: %v", err)
	}
}
