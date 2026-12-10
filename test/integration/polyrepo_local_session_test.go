package integration_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/polyrepo"
)

func TestPolyrepoUsesLocalServerForLocalRepositories(t *testing.T) {
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/session":
			if r.Method == http.MethodPost {
				fmt.Fprint(w, `{"data":{"id":"local-session","location":{"directory":"/local/repo"}}}`)
			} else {
				fmt.Fprint(w, `{"data":[{"id":"local-session","location":{"directory":"/local/repo"}}],"cursor":{}}`)
			}
		case "/api/session/local-session":
			fmt.Fprint(w, `{"data":{"id":"local-session","location":{"directory":"/local/repo"}}}`)
		case "/api/session/local-session/message":
			fmt.Fprint(w, `{"data":[{"id":"msg","type":"assistant"}],"cursor":{}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer local.Close()
	t.Setenv("AACT_POLYREPO_LOCAL_ADDRESS", local.URL)
	t.Setenv("AACT_VAULT_SECRET_INPUT_AACT_POLYREPO_LOCAL_PASSWORD", "")
	root := t.TempDir()
	targets := filepath.Join(root, "targets.json")
	mapPath := filepath.Join(root, "local.md")
	cache := polyrepo.NewRepositoryCache(filepath.Join(root, "maps.json"))
	if err := os.WriteFile(targets, []byte(`{"targets":[]}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mapPath, []byte("| Host | Repository | Local path | Notes |\n| --- | --- | --- | --- |\n| `git.example` | `team/project` | `/local/repo` | notes |\n"), 0600); err != nil {
		t.Fatal(err)
	}
	gateway := polyrepo.NewGatewayWithLocalMap(targets, "", cache, nil, mapPath)
	if _, err := gateway.RefreshRepositoryMap(context.Background(), "local"); err == nil || !strings.Contains(err.Error(), "AACT") {
		t.Fatalf("local refresh did not direct the user to AACT: %v", err)
	}
	targetsList, err := gateway.ListTargets()
	if err != nil || len(targetsList) != 1 || targetsList[0] != "local" {
		t.Fatalf("local missing: %v %v", targetsList, err)
	}
	repositories, err := gateway.ListRepositories("local")
	if err != nil || len(repositories) != 1 {
		t.Fatalf("local repositories: %v %v", repositories, err)
	}
	sessions, err := gateway.ListSessions(context.Background(), "local", "/local/repo")
	if err != nil || len(sessions) != 1 {
		t.Fatalf("local sessions: %v %v", sessions, err)
	}
	if _, err := gateway.CreateSession(context.Background(), "local", "/local/repo", "work"); err != nil {
		t.Fatal(err)
	}
	if _, err := gateway.ListMessages(context.Background(), "local", "/local/repo", "local-session"); err != nil {
		t.Fatal(err)
	}
	if _, err := gateway.ListSessions(context.Background(), "local", "/outside"); err == nil || !strings.Contains(err.Error(), "repository map") {
		t.Fatalf("outside project was accepted: %v", err)
	}
	t.Setenv("AACT_VAULT_SECRET_INPUT_AACT_POLYREPO_LOCAL_PASSWORD", "local_password")
	if _, err := gateway.ListSessions(context.Background(), "local", "/local/repo"); err == nil || !strings.Contains(err.Error(), "credential unavailable") {
		t.Fatalf("configured password with missing handoff was silently ignored: %v", err)
	}
}
