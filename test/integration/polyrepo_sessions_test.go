package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/polyrepo"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/vault"
)

func TestPolyrepoOpenCodeSessionsUseSelectedProjectAndRootSessions(t *testing.T) {
	const directory = `C:\work\other project`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != "opencode" || pass != "synthetic-password" {
			t.Error("missing OpenCode credentials")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Path != "/api/session" {
			t.Errorf("unexpected endpoint %s", r.URL.Path)
			w.WriteHeader(404)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case "GET":
			if r.URL.Query().Get("cursor") == "" {
				if r.URL.Query().Get("directory") != directory || r.URL.Query().Get("parentID") != "null" {
					t.Error("session list did not select root sessions for the project")
				}
				fmt.Fprint(w, `{"data":[{"id":"one","location":{"directory":"C:\\work\\other project"}}],"cursor":{"next":"page2"}}`)
			} else {
				fmt.Fprint(w, `{"data":[{"id":"two","location":{"directory":"C:\\work\\other project"}}],"cursor":{}}`)
			}
		case "POST":
			var request struct {
				Location struct {
					Directory string `json:"directory"`
				} `json:"location"`
				ParentID string `json:"parentID"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.Location.Directory != directory || request.ParentID != "" {
				t.Errorf("session was not created as a root in the selected directory: %+v %v", request, err)
			}
			fmt.Fprint(w, `{"data":{"id":"created","location":{"directory":"C:\\work\\other project"}}}`)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer server.Close()
	client, err := polyrepo.NewOpenCodeClient(server.URL, "synthetic-password", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	sessions, err := client.ListSessions(context.Background(), directory)
	if err != nil || len(sessions) != 2 || sessions[0].ID != "one" || sessions[1].ID != "two" {
		t.Fatalf("session listing failed: %+v %v", sessions, err)
	}
	created, err := client.CreateSession(context.Background(), directory, "Project work")
	if err != nil || created.ID != "created" || created.Location.Directory != directory {
		t.Fatalf("session creation failed: %+v %v", created, err)
	}
}

func TestPolyrepoMCPExposesProjectsAndSessionsWithoutRemoteShell(t *testing.T) {
	root := t.TempDir()
	opencode := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/session" || r.URL.Query().Get("directory") != "/repo" || r.URL.Query().Get("parentID") != "null" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		fmt.Fprint(w, `{"data":[{"id":"session1","location":{"directory":"/repo"}}],"cursor":{}}`)
	}))
	defer opencode.Close()
	configPath := filepath.Join(root, "targets.json")
	config, _ := json.Marshal(map[string]any{"targets": []any{map[string]any{"name": "windows", "inputs": map[string]any{"address": opencode.URL}}}})
	if err := os.WriteFile(configPath, config, 0600); err != nil {
		t.Fatal(err)
	}
	cache := polyrepo.NewRepositoryCache(filepath.Join(root, "maps.json"))
	if err := cache.ReplaceForAddress("windows", opencode.URL, []polyrepo.Repository{{Host: "git.example", Name: "team/project", Path: "/repo"}}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(polyrepo.MCPHandler(polyrepo.NewGateway(configPath, "", cache, nil)))
	defer server.Close()
	post := func(body, session string) (*http.Response, []byte) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, server.URL, bytes.NewBufferString(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if session != "" {
			req.Header.Set("Mcp-Session-Id", session)
		}
		response, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(response.Body)
		response.Body.Close()
		return response, data
	}
	response, body := post(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"fixture","version":"1"}}}`, "")
	if response.StatusCode != 200 {
		t.Fatalf("MCP initialize failed: %s", body)
	}
	session := response.Header.Get("Mcp-Session-Id")
	if session == "" {
		t.Fatal("MCP session was not created")
	}
	response, body = post(`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`, session)
	if response.StatusCode != 200 || !strings.Contains(string(body), "list_repositories") || !strings.Contains(string(body), "list_sessions") || strings.Contains(string(body), `"name":"execute`) {
		t.Fatalf("unexpected MCP tools: %s", body)
	}
	response, body = post(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"list_repositories","arguments":{"target":"windows"}}}`, session)
	if response.StatusCode != 200 || !strings.Contains(string(body), "team/project") {
		t.Fatalf("MCP could not list the target's repositories: %s", body)
	}
	response, body = post(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"list_sessions","arguments":{"target":"windows","directory":"/repo"}}}`, session)
	if response.StatusCode != 200 || !strings.Contains(string(body), "session1") {
		t.Fatalf("MCP could not list project conversations: %s", body)
	}
	response, body = post(`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"list_sessions","arguments":{"target":"windows","directory":"/foreign"}}}`, session)
	if response.StatusCode != 200 || !strings.Contains(string(body), `"isError":true`) {
		t.Fatalf("MCP accepted a project outside the repository map: %s", body)
	}
}

func TestPolyrepoReadsTargetPasswordUsingScopedVaultHandoff(t *testing.T) {
	store, err := vault.Open(filepath.Join(t.TempDir(), "vault.kdbx"), []byte("synthetic-master"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveEntryFields([]string{"polyrepo", "target", "windows"}, map[string]any{"password": "synthetic-target-password"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveEntryFields([]string{"polyrepo", "target", "wsl"}, map[string]any{"password": "synthetic-other-password"}, nil); err != nil {
		t.Fatal(err)
	}
	api := vault.NewAPI(store, nil)
	token, err := api.IssueEntryToken(strings.Repeat("a", 64), [][]string{{"polyrepo", "target", "windows"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := api.BindTokenContainer(token, "fixture-container"); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewTLSServer(api)
	defer server.Close()
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	handoff, err := json.Marshal(map[string]string{"api_address": server.URL, "certificate": string(cert), "token": token})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "vault.json")
	if err := os.WriteFile(path, handoff, 0600); err != nil {
		t.Fatal(err)
	}
	password, err := polyrepo.ReadVaultPassword(context.Background(), path, "polyrepo/target/windows/password")
	if err != nil || password != "synthetic-target-password" {
		t.Fatalf("target password unavailable: %v", err)
	}
	if _, err := polyrepo.ReadVaultPassword(context.Background(), path, "polyrepo/target/wsl/password"); err == nil {
		t.Fatal("read another target's entry outside token scope")
	}
	if err := api.UpdateContainerEntryAccess("fixture-container", [][]string{{"polyrepo", "target", "wsl"}}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := polyrepo.ReadVaultPassword(context.Background(), path, "polyrepo/target/windows/password"); err == nil {
		t.Fatal("revoked Vault entry remained readable")
	}
	password, err = polyrepo.ReadVaultPassword(context.Background(), path, "polyrepo/target/wsl/password")
	if err != nil || password != "synthetic-other-password" {
		t.Fatalf("newly permitted entry was not readable: %v", err)
	}
}

func TestPolyrepoLoadsAllTargetsFromAACTConfiguration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "targets.json")
	config := `{"targets":[{"name":"wsl","inputs":{"address":"http://wsl:8080"},"vault_input_paths":{"password":"polyrepo/target/wsl/password"}},{"name":"windows","inputs":{"address":"http://win:8080"},"vault_input_paths":{"password":"polyrepo/target/windows/password"}}]}`
	if err := os.WriteFile(path, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	targets, err := polyrepo.LoadTargets(path)
	if err != nil || len(targets) != 2 || targets[0].Name != "wsl" || targets[1].Name != "windows" || targets[1].Address != "http://win:8080" || targets[1].PasswordPath != "polyrepo/target/windows/password" {
		t.Fatalf("targets were not loaded: %+v %v", targets, err)
	}
}

func TestPolyrepoGatewayUsesConfiguredTargetAndKnownRepository(t *testing.T) {
	store, err := vault.Open(filepath.Join(t.TempDir(), "vault.kdbx"), []byte("synthetic-master"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveEntryFields([]string{"polyrepo", "target", "windows"}, map[string]any{"password": "synthetic-target-password"}, nil); err != nil {
		t.Fatal(err)
	}
	api := vault.NewAPI(store, nil)
	token, err := api.IssueEntryToken(strings.Repeat("a", 64), [][]string{{"polyrepo", "target", "windows"}})
	if err != nil {
		t.Fatal(err)
	}
	vaultServer := httptest.NewTLSServer(api)
	defer vaultServer.Close()
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: vaultServer.Certificate().Raw})
	handoff, _ := json.Marshal(map[string]string{"api_address": vaultServer.URL, "certificate": string(cert), "token": token})
	root := t.TempDir()
	handoffPath, targetPath := filepath.Join(root, "vault.json"), filepath.Join(root, "targets.json")
	if err := os.WriteFile(handoffPath, handoff, 0600); err != nil {
		t.Fatal(err)
	}
	opencode := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, _ := r.BasicAuth()
		if user != "opencode" || pass != "synthetic-target-password" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fmt.Fprint(w, `{"data":[{"id":"session1","location":{"directory":"/repo"}}],"cursor":{}}`)
	}))
	defer opencode.Close()
	config, _ := json.Marshal(map[string]any{"targets": []any{map[string]any{"name": "windows", "inputs": map[string]any{"address": opencode.URL}, "vault_input_paths": map[string]string{"password": "polyrepo/target/windows/password"}}}})
	if err := os.WriteFile(targetPath, config, 0600); err != nil {
		t.Fatal(err)
	}
	cache := polyrepo.NewRepositoryCache(filepath.Join(root, "maps.json"))
	if err := cache.ReplaceForAddress("windows", opencode.URL, []polyrepo.Repository{{Host: "git.example", Name: "team/project", Path: "/repo"}}); err != nil {
		t.Fatal(err)
	}
	gateway := polyrepo.NewGateway(targetPath, handoffPath, cache, opencode.Client())
	sessions, err := gateway.ListSessions(context.Background(), "windows", "/repo")
	if err != nil || len(sessions) != 1 || sessions[0].ID != "session1" {
		t.Fatalf("known target session listing failed: %+v %v", sessions, err)
	}
	if _, err := gateway.ListSessions(context.Background(), "windows", "/foreign"); err == nil {
		t.Fatal("allowed a project outside the target's repo map")
	}
	if _, err := gateway.ListSessions(context.Background(), "other", "/repo"); err == nil {
		t.Fatal("allowed an unconfigured target")
	}
}

func TestPolyrepoAgainstDisposableOpenCodeService(t *testing.T) {
	address, directory := os.Getenv("AACT_TEST_OPENCODE_URL"), os.Getenv("AACT_TEST_OPENCODE_PROJECT")
	if address == "" || directory == "" {
		t.Skip("disposable OpenCode service not provided")
	}
	client, err := polyrepo.NewOpenCodeClient(address, os.Getenv("AACT_TEST_OPENCODE_PASSWORD"), nil)
	if err != nil {
		t.Fatal(err)
	}
	stream, err := client.ConnectEvents(context.Background())
	if err != nil {
		t.Fatalf("connect event stream: %v", err)
	}
	if err := stream.Close(); err != nil {
		t.Fatal(err)
	}
	created, err := client.CreateSession(context.Background(), directory, "Polyrepo disposable session test")
	if err != nil {
		t.Fatal(err)
	}
	permissions, err := client.PendingPermissions(context.Background(), directory, created.ID)
	if err != nil || len(permissions) != 0 {
		t.Fatalf("pending permissions for new session: %+v %v", permissions, err)
	}
	listed, err := client.ListSessions(context.Background(), directory)
	if err != nil {
		t.Fatal(err)
	}
	for _, session := range listed {
		if session.ID == created.ID {
			return
		}
	}
	t.Fatal("created session did not appear in the project's root sessions")
}

func TestPolyrepoConnectsEventsBeforeSendingPrompt(t *testing.T) {
	var listening atomic.Bool
	permission := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/session/session1":
			fmt.Fprint(w, `{"data":{"id":"session1","location":{"directory":"/repo"}}}`)
		case "/api/event":
			w.Header().Set("Content-Type", "text/event-stream")
			listening.Store(true)
			fmt.Fprint(w, "data: {\"type\":\"server.connected\"}\n\n")
			w.(http.Flusher).Flush()
			select {
			case <-permission:
			case <-r.Context().Done():
				return
			}
			fmt.Fprint(w, "data: {\"type\":\"permission.asked\",\"data\":{\"sessionID\":\"session1\"}}\n\n")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		case "/api/session/session1/prompt":
			if !listening.Load() {
				t.Error("prompt was sent before event stream was connected")
			}
			var body struct {
				Text string `json:"text"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Text != "do the work" {
				t.Error("prompt body was incorrect")
			}
			close(permission)
			fmt.Fprint(w, `{"data":{"id":"message1","sessionID":"session1"}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	client, err := polyrepo.NewOpenCodeClient(server.URL, "fixture", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	stream, id, err := client.StartPrompt(context.Background(), "/repo", "session1", "do the work")
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	if id != "message1" {
		t.Fatalf("unexpected prompt ID %q", id)
	}
	event, err := stream.Next()
	if err != nil || !strings.Contains(string(event), "permission.asked") {
		t.Fatalf("permission event was not available: %s %v", event, err)
	}
}

func TestPolyrepoRejectsSessionsOutsideSelectedProject(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":{"id":"other","location":{"directory":"/different/project"}}}`)
	}))
	defer server.Close()
	client, err := polyrepo.NewOpenCodeClient(server.URL, "fixture", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.GetSession(context.Background(), "/requested/project", "other"); err == nil {
		t.Fatal("accepted a session belonging to another project")
	}
}

func TestPolyrepoDoesNotDiscloseCredentialWhenOpenCodeRejectsAuthentication(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "synthetic-password", http.StatusUnauthorized)
	}))
	defer server.Close()
	client, err := polyrepo.NewOpenCodeClient(server.URL, "synthetic-password", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.ListSessions(context.Background(), "/repo")
	if err == nil || !strings.Contains(err.Error(), "401") || strings.Contains(err.Error(), "synthetic-password") {
		t.Fatalf("authentication failure did not safely report its status: %v", err)
	}
}

func TestPolyrepoReadsMessagesOnlyFromSelectedProjectSession(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/session/session1":
			fmt.Fprint(w, `{"data":{"id":"session1","location":{"directory":"/repo"}}}`)
		case "/api/session/session1/message":
			if r.URL.Query().Get("cursor") == "" {
				fmt.Fprint(w, `{"data":[{"id":"message1","type":"user"}],"cursor":{"next":"page2"}}`)
			} else {
				fmt.Fprint(w, `{"data":[{"id":"message2","type":"assistant"}],"cursor":{}}`)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	client, err := polyrepo.NewOpenCodeClient(server.URL, "fixture", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	messages, err := client.ListMessages(context.Background(), "/repo", "session1")
	if err != nil || len(messages) != 2 || !strings.Contains(string(messages[1]), "message2") {
		t.Fatalf("message history failed: %s %v", messages, err)
	}
	if _, err := client.ListMessages(context.Background(), "/other", "session1"); err == nil {
		t.Fatal("read messages from another project")
	}
}

func TestPolyrepoChecksPendingPermissionWithoutApprovingIt(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Error("permission request must never be answered by this operation")
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		switch r.URL.Path {
		case "/api/session/session1":
			fmt.Fprint(w, `{"data":{"id":"session1","location":{"directory":"/repo"}}}`)
		case "/api/session/session1/permission":
			fmt.Fprint(w, `{"data":[{"id":"permission1","sessionID":"session1","action":"shell","resources":["test command"]}]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	client, err := polyrepo.NewOpenCodeClient(server.URL, "fixture", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	permissions, err := client.PendingPermissions(context.Background(), "/repo", "session1")
	if err != nil || len(permissions) != 1 || permissions[0].ID != "permission1" || permissions[0].Action != "shell" {
		t.Fatalf("pending permission was not reported: %+v %v", permissions, err)
	}
}
