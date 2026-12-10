package integration_test

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/polyrepo"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/vault"
)

func TestPolyrepoChecksOriginBeforeStartingRemoteWork(t *testing.T) {
	var remoteRequests atomic.Int32
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		remoteRequests.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer remote.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/session/unauthorized":
			w.WriteHeader(http.StatusUnauthorized)
		case "/api/session/fail":
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer origin.Close()
	t.Setenv("AACT_POLYREPO_LOCAL_ADDRESS", origin.URL)
	t.Setenv("AACT_VAULT_SECRET_INPUT_AACT_POLYREPO_LOCAL_PASSWORD", "")
	root := t.TempDir()
	targets := filepath.Join(root, "targets.json")
	data, _ := json.Marshal(map[string]any{"targets": []any{map[string]any{"name": "win", "inputs": map[string]any{"address": remote.URL}}}})
	if err := os.WriteFile(targets, data, 0600); err != nil {
		t.Fatal(err)
	}
	cache := polyrepo.NewRepositoryCache(filepath.Join(root, "maps.json"))
	if err := cache.ReplaceForAddress("win", remote.URL, []polyrepo.Repository{{Host: "git", Name: "repo", Path: "/repo"}}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(polyrepo.MCPHandler(polyrepo.NewGateway(targets, "", cache, nil)))
	defer server.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: server.URL}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	for _, id := range []string{"", "../invalid", "unauthorized", "fail"} {
		params := &mcp.CallToolParams{Name: "send_message", Arguments: map[string]any{"target": "win", "directory": "/repo", "session": "remote", "text": "work"}}
		if id != "" {
			params.Meta = mcp.Meta{"ai.opencode/sessionID": id}
		}
		result, err := session.CallTool(ctx, params)
		if err != nil || !result.IsError {
			t.Fatalf("invalid origin accepted: %+v %v", result, err)
		}
	}
	self := &mcp.CallToolParams{Name: "send_message", Arguments: map[string]any{"target": "local", "directory": "/repo", "session": "origin", "text": "work"}, Meta: mcp.Meta{"ai.opencode/sessionID": "origin"}}
	result, err := session.CallTool(ctx, self)
	if err != nil || !result.IsError {
		t.Fatalf("sending to the caller was accepted: %+v %v", result, err)
	}
	encoded, _ := json.Marshal(result)
	if !strings.Contains(string(encoded), "cannot send a message to the calling session") {
		t.Fatalf("self-send error was unclear: %s", encoded)
	}
	if remoteRequests.Load() != 0 {
		t.Fatal("started remote work before confirming originating session")
	}
}

func TestPolyrepoLocalPasswordUsesScopedVaultInput(t *testing.T) {
	store, err := vault.Open(filepath.Join(t.TempDir(), "fixture.kdbx"), []byte("synthetic-master"))
	if err != nil {
		t.Fatal(err)
	}
	path := []string{"polyrepo", "instance", "polyrepo"}
	if err := store.SaveEntryFields(path, map[string]any{"local_password": "synthetic-local-password"}, nil); err != nil {
		t.Fatal(err)
	}
	api := vault.NewAPI(store, nil)
	token, err := api.IssueEntryTokenForInputs(strings.Repeat("a", 64), [][]string{path}, map[string]string{"local_password": "polyrepo/instance/polyrepo/local_password"})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewTLSServer(api)
	defer server.Close()
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	handoff, _ := json.Marshal(map[string]string{"api_address": server.URL, "certificate": string(cert), "token": token})
	file := filepath.Join(t.TempDir(), "handoff.json")
	if err := os.WriteFile(file, handoff, 0600); err != nil {
		t.Fatal(err)
	}
	password, err := polyrepo.ReadVaultInput(context.Background(), file, "local_password")
	if err != nil || password != "synthetic-local-password" {
		t.Fatalf("local credential not accessible: %v", err)
	}
	if _, err := polyrepo.ReadVaultInput(context.Background(), file, "foreign"); err == nil {
		t.Fatal("read an input not in token mapping")
	}
}

func TestPolyrepoKeepsWaitingIfPermissionNoticeFails(t *testing.T) {
	prompt := make(chan struct{})
	release := make(chan struct{})
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/session/main":
			fmt.Fprint(w, `{"data":{"id":"main","location":{"directory":"/repo"}}}`)
		case "/api/permission/request":
			fmt.Fprint(w, `{"data":[]}`)
		case "/api/session/main/prompt":
			close(prompt)
			fmt.Fprint(w, `{"data":{"id":"msg","sessionID":"main"}}`)
		case "/api/session/main/message":
			fmt.Fprint(w, `{"data":[{"id":"msg","type":"user"},{"id":"answer","type":"assistant","content":[{"type":"text","text":"done"}]},{"id":"idle","type":"idle","outcome":"succeeded"}],"cursor":{}}`)
		case "/api/event":
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"type\":\"server.connected\",\"data\":{}}\n\n")
			w.(http.Flusher).Flush()
			select {
			case <-prompt:
			case <-r.Context().Done():
				return
			}
			fmt.Fprint(w, "data: {\"type\":\"session.inbox.delivered\",\"data\":{\"sessionID\":\"main\",\"inboxID\":\"msg\"}}\n\ndata: {\"type\":\"permission.asked\",\"data\":{\"id\":\"permission\",\"sessionID\":\"main\",\"action\":\"shell\"}}\n\n")
			w.(http.Flusher).Flush()
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			fmt.Fprint(w, "data: {\"type\":\"session.execution.succeeded\",\"data\":{\"sessionID\":\"main\"}}\n\n")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer remote.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/session/origin" {
			fmt.Fprint(w, `{"data":{"id":"origin"}}`)
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer origin.Close()
	t.Setenv("AACT_POLYREPO_LOCAL_ADDRESS", origin.URL)
	t.Setenv("AACT_VAULT_SECRET_INPUT_AACT_POLYREPO_LOCAL_PASSWORD", "")
	root := t.TempDir()
	targets := filepath.Join(root, "targets.json")
	data, _ := json.Marshal(map[string]any{"targets": []any{map[string]any{"name": "win", "inputs": map[string]any{"address": remote.URL}}}})
	if err := os.WriteFile(targets, data, 0600); err != nil {
		t.Fatal(err)
	}
	cache := polyrepo.NewRepositoryCache(filepath.Join(root, "maps.json"))
	if err := cache.ReplaceForAddress("win", remote.URL, []polyrepo.Repository{{Host: "git", Name: "repo", Path: "/repo"}}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(polyrepo.MCPHandler(polyrepo.NewGateway(targets, "", cache, nil)))
	defer server.Close()
	progress := make(chan string, 5)
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, &mcp.ClientOptions{ProgressNotificationHandler: func(_ context.Context, r *mcp.ProgressNotificationClientRequest) { progress <- r.Params.Message }})
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: server.URL}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	params := &mcp.CallToolParams{Name: "send_message", Arguments: map[string]any{"target": "win", "directory": "/repo", "session": "main", "text": "work"}, Meta: mcp.Meta{"ai.opencode/sessionID": "origin"}}
	params.SetProgressToken("p")
	results := make(chan *mcp.CallToolResult, 1)
	go func() { result, _ := session.CallTool(ctx, params); results <- result }()
	select {
	case <-progress:
	case <-ctx.Done():
		t.Fatal("no permission progress")
	}
	select {
	case warning := <-progress:
		if !strings.Contains(warning, "Could not deliver") {
			t.Fatalf("unexpected warning: %s", warning)
		}
	case <-ctx.Done():
		t.Fatal("no notice failure warning")
	}
	select {
	case result := <-results:
		t.Fatalf("abandoned remote work: %+v", result)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	select {
	case result := <-results:
		if result == nil || result.IsError {
			t.Fatalf("remote result unavailable: %+v", result)
		}
		body, _ := json.Marshal(result)
		if !strings.Contains(string(body), "Warning") || !strings.Contains(string(body), "done") {
			t.Fatalf("missing result or warning: %s", body)
		}
	case <-ctx.Done():
		t.Fatal("did not return after completion")
	}
}

func TestPolyrepoContinuesWhenACPOriginIsOnPrivateServer(t *testing.T) {
	prompt := make(chan struct{})
	release := make(chan struct{})
	var misdirected atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			misdirected.Add(1)
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer origin.Close()
	t.Setenv("AACT_POLYREPO_LOCAL_ADDRESS", origin.URL)
	t.Setenv("AACT_VAULT_SECRET_INPUT_AACT_POLYREPO_LOCAL_PASSWORD", "")
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/session/main":
			fmt.Fprint(w, `{"data":{"id":"main","location":{"directory":"/repo"}}}`)
		case "/api/permission/request":
			fmt.Fprint(w, `{"data":[]}`)
		case "/api/session/main/prompt":
			close(prompt)
			fmt.Fprint(w, `{"data":{"id":"msg","sessionID":"main"}}`)
		case "/api/session/main/message":
			fmt.Fprint(w, `{"data":[{"id":"msg","type":"user"},{"id":"answer","type":"assistant","content":[{"type":"text","text":"done"}]},{"id":"idle","type":"idle","outcome":"succeeded"}],"cursor":{}}`)
		case "/api/event":
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"type\":\"server.connected\",\"data\":{}}\n\n")
			w.(http.Flusher).Flush()
			select {
			case <-prompt:
			case <-r.Context().Done():
				return
			}
			fmt.Fprint(w, "data: {\"type\":\"session.inbox.delivered\",\"data\":{\"sessionID\":\"main\",\"inboxID\":\"msg\"}}\n\ndata: {\"type\":\"permission.asked\",\"data\":{\"id\":\"permission\",\"sessionID\":\"main\",\"action\":\"shell\"}}\n\n")
			w.(http.Flusher).Flush()
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			fmt.Fprint(w, "data: {\"type\":\"session.execution.succeeded\",\"data\":{\"sessionID\":\"main\"}}\n\n")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer remote.Close()
	root := t.TempDir()
	targets := filepath.Join(root, "targets.json")
	data, _ := json.Marshal(map[string]any{"targets": []any{map[string]any{"name": "win", "inputs": map[string]any{"address": remote.URL}}}})
	if err := os.WriteFile(targets, data, 0600); err != nil {
		t.Fatal(err)
	}
	cache := polyrepo.NewRepositoryCache(filepath.Join(root, "maps.json"))
	if err := cache.ReplaceForAddress("win", remote.URL, []polyrepo.Repository{{Host: "git", Name: "repo", Path: "/repo"}}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(polyrepo.MCPHandler(polyrepo.NewGateway(targets, "", cache, nil)))
	defer server.Close()
	progress := make(chan string, 5)
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, &mcp.ClientOptions{ProgressNotificationHandler: func(_ context.Context, r *mcp.ProgressNotificationClientRequest) { progress <- r.Params.Message }})
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: server.URL}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	params := &mcp.CallToolParams{Name: "send_message", Arguments: map[string]any{"target": "win", "directory": "/repo", "session": "main", "text": "work"}, Meta: mcp.Meta{"ai.opencode/sessionID": "private-acp-session"}}
	params.SetProgressToken("p")
	results := make(chan *mcp.CallToolResult, 1)
	go func() { result, _ := session.CallTool(ctx, params); results <- result }()
	select {
	case notice := <-progress:
		if !strings.Contains(strings.ToLower(notice), "notice") {
			t.Fatalf("unexpected progress: %s", notice)
		}
	case result := <-results:
		t.Fatalf("ACP origin stopped remote work: %+v", result)
	case <-ctx.Done():
		t.Fatal("no origin warning")
	}
	select {
	case <-prompt:
	case <-ctx.Done():
		t.Fatal("remote prompt not started")
	}
	select {
	case result := <-results:
		t.Fatalf("call closed while remote waits: %+v", result)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	select {
	case result := <-results:
		if result == nil || result.IsError {
			t.Fatalf("remote result unavailable: %+v", result)
		}
		body, _ := json.Marshal(result)
		if !strings.Contains(string(body), "Warning") || !strings.Contains(string(body), "done") {
			t.Fatalf("missing result or warning: %s", body)
		}
	case <-ctx.Done():
		t.Fatal("did not return after completion")
	}
	if misdirected.Load() != 0 {
		t.Fatal("attempted notification to wrong local session")
	}
}
