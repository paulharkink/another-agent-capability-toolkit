package integration

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/approval"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/approvalconfig"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/state"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/vault"
)

func TestDetachedDaemonApprovalAndCredentialScopes(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	root := t.TempDir()
	password := []byte("isolated-approval-daemon-fixture")
	path := filepath.Join(root, "credentials.kdbx")
	store, err := vault.Open(path, password)
	if err != nil {
		t.Fatal(err)
	}
	namespace := state.NewInstanceKey("11111111111111111111111111111111", "fixture", "cluster-inspector", "synthetic").ID()
	t.Setenv("AACT_VAULT_API_BIND_IP", "127.0.0.1")
	t.Setenv("AACT_APPROVAL_AUTOSTART", "0")
	control, err := vault.ControlTokenForVault(path, password)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(control)
	info, err := vault.StartDetached(buildPublicCLIBinary(t), root, password)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		reopened, err := vault.ControlTokenForVault(path, password)
		if err == nil {
			err = vault.StopDetached(info, reopened)
			clear(reopened)
		}
		if err != nil {
			t.Error(err)
		}
	})
	const mcpLabel = "aact-cluster-inspector-synthetic"
	token := func(container, label string, entries [][]string, inputs map[string]string) string {
		t.Helper()
		value, err := vault.IssueContainerEntryToken(info, control, namespace, entries, inputs)
		if err != nil {
			t.Fatal(err)
		}
		if label == "" {
			err = vault.BindContainerToken(info, control, container, value)
		} else {
			err = vault.BindContainerTokenWithLabel(info, control, container, value, label)
		}
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	ordinaryToken := token("approval-fixture", mcpLabel, nil, nil)
	entry := vault.ClusterInspectorCredentialEntry("synthetic")
	inspectorToken := token("inspector-fixture", "", [][]string{entry}, map[string]string{
		vault.ClusterInspectorCredentialName: strings.Join(append(entry, vault.ClusterInspectorCredentialField), "/"),
	})
	client := publicVaultHTTPClient(t, info)
	request := func(token, method, path string, body any) (int, []byte) {
		t.Helper()
		var reader io.Reader
		if body != nil {
			data, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			reader = bytes.NewReader(data)
		}
		req, err := http.NewRequestWithContext(ctx, method, info.APIAddress+path, reader)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, data
	}
	submit := func() string {
		t.Helper()
		id := approval.NewRequestID()
		code, _ := request(ordinaryToken, http.MethodPost, "/v1/approvals", approval.Request{ID: id, Description: "Verify synthetic operation"})
		if code != http.StatusOK {
			t.Fatalf("submit approval = HTTP %d", code)
		}
		return id
	}
	wait := func(id string, want approval.Outcome) {
		t.Helper()
		var revision uint64
		for {
			code, body := request(ordinaryToken, http.MethodGet, "/v1/approvals/"+id+"?after="+strconv.FormatUint(revision, 10), nil)
			var result approval.Snapshot
			if code != http.StatusOK || json.Unmarshal(body, &result) != nil {
				t.Fatalf("approval status failed: HTTP %d", code)
			}
			if result.Outcome == approval.Pending {
				revision = result.Revision
				continue
			}
			if result.Outcome != want {
				t.Fatalf("approval outcome = %q, want %q", result.Outcome, want)
			}
			return
		}
	}
	wait(submit(), approval.Unavailable)
	daemonState := approvalconfig.DaemonStore(root)
	identity, err := daemonState.Key()
	if err != nil {
		t.Fatal(err)
	}
	pub, helperKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	daemonPublic := identity.Public().(ed25519.PublicKey)
	prompts := make(chan string, 1)
	helper, err := approval.NewHelper(ctx, helperKey, func(identity string) (approval.Peer, bool) {
		return approval.Peer{Key: daemonPublic, Label: "test daemon"}, identity == approval.KeyID(daemonPublic)
	}, func(_ context.Context, prompt string) approval.Outcome {
		prompts <- prompt
		return approval.Approved
	})
	if err != nil {
		t.Fatal(err)
	}
	httpHelper := httptest.NewServer(helper)
	defer httpHelper.Close()
	if err := daemonState.Save(approvalconfig.Pairing{Key: pub, Label: "synthetic helper", URL: httpHelper.URL}); err != nil {
		t.Fatal(err)
	}
	if code, _ := request(ordinaryToken, http.MethodPost, "/v1/approvals", map[string]string{
		"id": approval.NewRequestID(), "description": "Verify synthetic operation", "display_label": "Spoofed requester",
	}); code != http.StatusBadRequest {
		t.Fatalf("approval accepted a caller-supplied label: HTTP %d", code)
	}
	wait(submit(), approval.Approved)
	select {
	case prompt := <-prompts:
		if want := "test daemon / " + mcpLabel + ": Verify synthetic operation"; prompt != want {
			t.Fatalf("native prompt = %q, want %q", prompt, want)
		}
	case <-ctx.Done():
		t.Fatal("configured helper did not request native verification")
	}

	const credentialPath = "/v1/private-inputs/" + vault.ClusterInspectorCredentialName
	const refreshPath = "/v1/cluster-inspector/credential"
	const tokenRecord = `{"mode":"token","kubeconfig":{"clusters":[{"name":"cluster","cluster":{"server":"https://synthetic.test"}}],"users":[{"name":"account","user":{"token":"old-fixture-token"}}]}}`
	updated := strings.Replace(tokenRecord, "old-fixture-token", "new-fixture-token", 1)
	if err := store.SaveEntryFields(entry, map[string]any{vault.ClusterInspectorCredentialField: tokenRecord}, nil); err != nil {
		t.Fatal(err)
	}
	refresh := map[string]string{"previous_value": tokenRecord, "value": updated}
	if code, _ := request(ordinaryToken, http.MethodGet, credentialPath, nil); code != http.StatusForbidden {
		t.Fatalf("approval-only token was given credential read access: %d", code)
	}
	if code, _ := request(ordinaryToken, http.MethodPut, refreshPath, refresh); code != http.StatusForbidden {
		t.Fatalf("approval-only token was given credential write access: %d", code)
	}
	redirect := map[string]string{"previous_value": tokenRecord, "value": strings.Replace(updated, "synthetic.test", "different.test", 1)}
	if code, _ := request(inspectorToken, http.MethodPut, refreshPath, redirect); code != http.StatusBadRequest {
		t.Fatalf("credential refresh changed the target: %d", code)
	}
	if code, _ := request(inspectorToken, http.MethodPut, refreshPath, refresh); code != http.StatusNoContent {
		t.Fatalf("trusted token refresh failed: %d", code)
	}
	if code, _ := request(inspectorToken, http.MethodPut, refreshPath, refresh); code != http.StatusConflict {
		t.Fatalf("stale refresh overwrote the latest credential: %d", code)
	}
	if code, body := request(inspectorToken, http.MethodGet, credentialPath, nil); code != http.StatusOK || !bytes.Contains(body, []byte("new-fixture-token")) {
		t.Fatalf("new credential not available after refresh: %d", code)
	}
	previousAddress := info.APIAddress
	if err := vault.StopDetached(info, control); err != nil {
		t.Fatal(err)
	}
	info, err = vault.StartDetached(buildPublicCLIBinary(t), root, password)
	if err != nil {
		t.Fatal(err)
	}
	if info.APIAddress != previousAddress {
		t.Fatalf("daemon restart invalidated the container handoff address: %s to %s", previousAddress, info.APIAddress)
	}
	wait(submit(), approval.Approved)
	if code, body := request(inspectorToken, http.MethodGet, credentialPath, nil); code != http.StatusOK || !bytes.Contains(body, []byte("new-fixture-token")) {
		t.Fatalf("restarted daemon did not load the refreshed credential and its access: %d", code)
	}
}
