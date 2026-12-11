package integration_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/polyrepo"
)

func TestPolyrepoFetchesRepositoryMapFromOpenCodeSkill(t *testing.T) {
	body := "# Local Git Repository Map\n\n| Host | Repository | Local path | Notes |\n| --- | --- | --- | --- |\n| `git.example` | `team/project` | `/home/work` | Windows &#124; build<br>test |\n| `git.example` | `team/project` | `C:\\work` | &lt;br&gt; |\n"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, password, ok := r.BasicAuth()
		if !ok || user != "opencode" || password != "fixture" || r.Method != "GET" || r.URL.Path != "/api/skill" || r.URL.RawQuery != "" {
			http.Error(w, "unexpected request", 400)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"location": map[string]any{"directory": "/tmp"}, "data": []any{map[string]any{"id": "git-repo-map", "content": body}}})
	}))
	defer server.Close()
	client, err := polyrepo.NewOpenCodeClient(server.URL, "fixture", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	repos, err := client.RepositoryMap(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(repos) != 2 || repos[0].Host != "git.example" || repos[0].Name != "team/project" || repos[0].Path != "/home/work" || repos[0].Note != "Windows | build\ntest" || repos[1].Path != `C:\work` || repos[1].Note != "<br>" {
		t.Fatalf("unexpected repositories: %+v", repos)
	}
}

func TestPolyrepoRejectsInvalidOrMissingMap(t *testing.T) {
	header := "| Host | Repository | Local path | Notes |\n| --- | --- | --- | --- |\n"
	for name, response := range map[string]string{
		"missing":     `{"data":[]}`,
		"empty skill": `{"data":[{"id":"git-repo-map","content":""}]}`,
		"duplicate":   `{"data":[{"id":"git-repo-map","content":"a"},{"id":"git-repo-map","content":"b"}]}`,
		"bad table":   `{"data":[{"id":"git-repo-map","content":"unrelated"}]}`,
		"broken row":  `{"data":[{"id":"git-repo-map","content":` + mustJSON(header+"| `git` | `name` |\n") + `}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(response)) }))
			defer server.Close()
			client, err := polyrepo.NewOpenCodeClient(server.URL, "", server.Client())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := client.RepositoryMap(context.Background()); err == nil {
				t.Fatalf("accepted invalid %s", name)
			}
		})
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"id": "git-repo-map", "content": header + "\nNo matching network Git origin checkout was found.\n"}}})
	}))
	defer server.Close()
	client, err := polyrepo.NewOpenCodeClient(server.URL, "", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	repos, err := client.RepositoryMap(context.Background())
	if err != nil || len(repos) != 0 {
		t.Fatalf("empty map: %+v %v", repos, err)
	}
}

func mustJSON(value string) string { b, _ := json.Marshal(value); return strings.TrimSpace(string(b)) }
