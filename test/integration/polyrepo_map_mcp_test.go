package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/polyrepo"
)

func TestPolyrepoMCPRefreshesAndCombinesRepositoryMaps(t *testing.T) {
	skill := "# Local Git Repository Map\n\n| Host | Repository | Local path | Notes |\n| --- | --- | --- | --- |\n| `git.example` | `team/project` | `/home/work` | Windows &#124; build<br>test |\n"
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/skill" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"location": map[string]any{"directory": "/tmp"}, "data": []any{map[string]any{"id": "git-repo-map", "name": "git-repo-map", "path": "/tmp/skills/git-repo-map/SKILL.md", "content": skill}}})
	}))
	defer remote.Close()
	root := t.TempDir()
	path := filepath.Join(root, "targets.json")
	data, _ := json.Marshal(map[string]any{"targets": []any{map[string]any{"name": "wsl", "inputs": map[string]any{"address": remote.URL}}, map[string]any{"name": "win", "inputs": map[string]any{"address": remote.URL}}}})
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	cache := polyrepo.NewRepositoryCache(filepath.Join(root, "maps.json"))
	if err := cache.ReplaceForAddress("win", remote.URL, []polyrepo.Repository{{Host: "git.example", Name: "team/project", Path: "C:\\work"}}); err != nil {
		t.Fatal(err)
	}
	localPath := filepath.Join(root, "local.md")
	local := "| Host | Repository | Local path | Notes |\n| --- | --- | --- | --- |\n| `git.example` | `team/project` | `/local/work` | local note |\n"
	if err := os.WriteFile(localPath, []byte(local), 0600); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(polyrepo.MCPHandler(polyrepo.NewGatewayWithLocalMap(path, "", cache, nil, localPath)))
	defer server.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	session, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: server.URL}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	refresh, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "refresh_repository_map", Arguments: map[string]any{"target": "wsl"}})
	if err != nil || refresh.IsError {
		t.Fatalf("refresh failed: %+v %v", refresh, err)
	}
	combined, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "polyrepo_map", Arguments: map[string]any{}})
	if err != nil || combined.IsError {
		t.Fatalf("combined map failed: %+v %v", combined, err)
	}
	body, _ := json.Marshal(combined)
	output := string(body)
	for _, want := range []string{"local", "/local/work", "local note", "wsl", "win", "/home/work", "Windows | build", "test", "C:", "team/project"} {
		if !strings.Contains(output, want) {
			t.Fatalf("combined map missing %q: %s", want, fmt.Sprint(combined))
		}
	}
	if err := os.Remove(localPath); err != nil {
		t.Fatal(err)
	}
	missing, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "polyrepo_map", Arguments: map[string]any{}})
	if err != nil || !missing.IsError {
		t.Fatalf("missing local map was presented as complete: %+v %v", missing, err)
	}
}

func TestPolyrepoRejectsReservedLocalTarget(t *testing.T) {
	path := filepath.Join(t.TempDir(), "targets.json")
	if err := os.WriteFile(path, []byte(`{"targets":[{"name":"local","inputs":{"address":"http://127.0.0.1:1234"}}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := polyrepo.LoadTargets(path); err == nil || !strings.Contains(err.Error(), "local") {
		t.Fatalf("reserved name accepted: %v", err)
	}
}
