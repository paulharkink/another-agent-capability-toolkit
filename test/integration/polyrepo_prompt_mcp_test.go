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
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/polyrepo"
)

func TestPolyrepoMCPWaitsForPromptAndReportsPermission(t *testing.T) {
	notices := make(chan map[string]any, 5)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/session/origin":
			fmt.Fprint(w, `{"data":{"id":"origin","location":{"directory":"/origin"}}}`)
		case "/api/session/origin/synthetic":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("invalid notice: %v", err)
			}
			notices <- body
			fmt.Fprint(w, `{"data":{"id":"notice","sessionID":"origin"}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer origin.Close()
	t.Setenv("AACT_POLYREPO_LOCAL_ADDRESS", origin.URL)
	t.Setenv("AACT_VAULT_SECRET_INPUT_AACT_POLYREPO_LOCAL_PASSWORD", "")
	prompt := make(chan struct{})
	complete := make(chan struct{})
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/session/main":
			fmt.Fprint(w, `{"data":{"id":"main","location":{"directory":"/repo"}}}`)
		case "/api/permission/request":
			if r.URL.Query().Get("location[directory]") != "/repo" {
				t.Errorf("permission request did not use the target repository: %s", r.URL.RawQuery)
			}
			fmt.Fprint(w, `{"data":[{"id":"perm","sessionID":"main","action":"shell"},{"id":"perm-child","sessionID":"child","action":"write"},{"id":"unrelated","sessionID":"other","action":"write"}]}`)
		case "/api/session/child":
			fmt.Fprint(w, `{"data":{"id":"child","parentID":"main","location":{"directory":"/repo"}}}`)
		case "/api/event":
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"type\":\"server.connected\",\"data\":{}}\n\n")
			w.(http.Flusher).Flush()
			select {
			case <-prompt:
			case <-r.Context().Done():
				return
			}
			for _, event := range []string{
				`{"type":"session.execution.succeeded","data":{"sessionID":"main"}}`,
				`{"type":"permission.asked","data":{"id":"perm","sessionID":"main","action":"shell"}}`,
				`{"type":"session.inbox.delivered","data":{"sessionID":"main","inboxID":"msg-this"}}`,
				`{"type":"permission.asked","data":{"id":"perm-child","sessionID":"child","action":"write"}}`,
				`{"type":"session.execution.succeeded","data":{"sessionID":"child"}}`,
			} {
				fmt.Fprintf(w, "data: %s\n\n", event)
				w.(http.Flusher).Flush()
			}
			select {
			case <-complete:
			case <-r.Context().Done():
				return
			}
			fmt.Fprint(w, "data: {\"type\":\"session.execution.succeeded\",\"data\":{\"sessionID\":\"main\"}}\n\n")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		case "/api/session/main/prompt":
			close(prompt)
			fmt.Fprint(w, `{"data":{"id":"msg-this","sessionID":"main"}}`)
		case "/api/session/main/message":
			fmt.Fprint(w, `{"data":[{"id":"old","type":"assistant","content":[{"type":"text","text":"old result"}]},{"id":"msg-this","type":"user"},{"id":"answer","type":"assistant","content":[{"type":"text","text":"work completed"}]},{"id":"idle","type":"idle","outcome":"succeeded"}],"cursor":{}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer remote.Close()
	root := t.TempDir()
	configPath := filepath.Join(root, "targets.json")
	data, _ := json.Marshal(map[string]any{"targets": []any{map[string]any{"name": "win", "inputs": map[string]any{"address": remote.URL}}}})
	if err := os.WriteFile(configPath, data, 0600); err != nil {
		t.Fatal(err)
	}
	cache := polyrepo.NewRepositoryCache(filepath.Join(root, "maps.json"))
	if err := cache.ReplaceForAddress("win", remote.URL, []polyrepo.Repository{{Host: "git.example", Name: "team/repo", Path: "/repo"}}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(polyrepo.MCPHandler(polyrepo.NewGateway(configPath, "", cache, nil)))
	defer server.Close()
	progress := make(chan string, 5)
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, &mcp.ClientOptions{ProgressNotificationHandler: func(_ context.Context, req *mcp.ProgressNotificationClientRequest) { progress <- req.Params.Message }})
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: server.URL}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	params := &mcp.CallToolParams{Name: "send_message", Arguments: map[string]any{"target": "win", "directory": "/repo", "session": "main", "text": "do the work"}}
	params.Meta = mcp.Meta{"ai.opencode/sessionID": "origin"}
	params.SetProgressToken("p1")
	results := make(chan *mcp.CallToolResult, 1)
	failures := make(chan error, 1)
	go func() {
		result, err := session.CallTool(ctx, params)
		if err != nil {
			failures <- err
			return
		}
		results <- result
	}()
	select {
	case notice := <-progress:
		if !strings.Contains(strings.ToLower(notice), "permission") {
			t.Fatalf("unexpected progress %q", notice)
		}
	case err := <-failures:
		t.Fatal(err)
	case <-ctx.Done():
		t.Fatal("no permission progress")
	}
	select {
	case notice := <-notices:
		if notice["resume"] != false || !strings.Contains(strings.ToLower(fmt.Sprint(notice["text"])), "permission") {
			t.Fatalf("invalid notice: %v", notice)
		}
	case <-ctx.Done():
		t.Fatal("origin session did not receive permission notice")
	}
	select {
	case notice := <-progress:
		if !strings.Contains(notice, "child") {
			t.Fatalf("missing child session in notification: %q", notice)
		}
	case <-ctx.Done():
		t.Fatal("no child permission progress")
	}
	select {
	case result := <-results:
		t.Fatalf("returned before parent execution finished: %+v", result)
	case err := <-failures:
		t.Fatal(err)
	case <-time.After(150 * time.Millisecond):
	}
	close(complete)
	select {
	case result := <-results:
		if result.IsError || len(result.Content) == 0 {
			t.Fatalf("tool failed: %+v", result)
		}
		encoded, _ := json.Marshal(result)
		if !strings.Contains(string(encoded), "work completed") || strings.Contains(string(encoded), "old result") {
			t.Fatalf("incorrect answer: %s", encoded)
		}
	case err := <-failures:
		t.Fatal(err)
	case <-ctx.Done():
		t.Fatal("call did not finish")
	}
}

func TestPolyrepoReportsExecutionFailureInsteadOfSuccess(t *testing.T) {
	prompt := make(chan struct{})
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/session/main":
			fmt.Fprint(w, `{"data":{"id":"main","location":{"directory":"/repo"}}}`)
		case "/api/permission/request":
			fmt.Fprint(w, `{"data":[]}`)
		case "/api/session/main/prompt":
			close(prompt)
			fmt.Fprint(w, `{"data":{"id":"msg-this","sessionID":"main"}}`)
		case "/api/event":
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"type\":\"server.connected\",\"data\":{}}\n\n")
			w.(http.Flusher).Flush()
			select {
			case <-prompt:
			case <-r.Context().Done():
				return
			}
			fmt.Fprint(w, "data: {\"type\":\"session.inbox.delivered\",\"data\":{\"sessionID\":\"main\",\"inboxID\":\"msg-this\"}}\n\ndata: {\"type\":\"session.execution.failed\",\"data\":{\"sessionID\":\"main\",\"error\":{\"message\":\"failure-fixture\"}}}\n\n")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer remote.Close()
	root := t.TempDir()
	path := filepath.Join(root, "targets.json")
	data, _ := json.Marshal(map[string]any{"targets": []any{map[string]any{"name": "win", "inputs": map[string]any{"address": remote.URL}}}})
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	cache := polyrepo.NewRepositoryCache(filepath.Join(root, "maps.json"))
	if err := cache.ReplaceForAddress("win", remote.URL, []polyrepo.Repository{{Host: "git.example", Name: "team/repo", Path: "/repo"}}); err != nil {
		t.Fatal(err)
	}
	gateway := polyrepo.NewGateway(path, "", cache, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := gateway.SendMessage(ctx, "win", "/repo", "main", "do work", nil)
	if err == nil || !strings.Contains(err.Error(), "failure-fixture") {
		t.Fatalf("execution failure not reported: %v", err)
	}
}
