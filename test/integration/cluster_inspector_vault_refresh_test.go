package integration

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/state"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/vault"
	"github.com/paulharkink/another-agent-capability-toolkit/main/test/internal/vaultfixture"
)

func TestClusterInspectorCredentialRefreshPreservesManagedTargetFields(t *testing.T) {
	store, err := vaultfixture.Open(filepath.Join(t.TempDir(), "credentials.kdbx"), []byte("fixture-vault-password"))
	if err != nil {
		t.Fatal(err)
	}
	key := state.NewInstanceKey("fixture-owner", "fixture", "cluster-inspector", "ota")
	key.Target, key.MCPDefinition = "ota", "cluster-inspector"
	namespace := key.ID()
	managed := []byte(`{"mode":"token","kubeconfig":{"clusters":[{"name":"cluster","cluster":{"server":"https://synthetic.test"}}],"users":[{"name":"account","user":{"token":"old-fixture-token"}}]}}`)
	otherTarget := []byte(`{"mode":"token","kubeconfig":{"clusters":[{"name":"other","cluster":{"server":"https://other.test"}}],"users":[{"name":"account","user":{"token":"other-token"}}]}}`)
	entry := vault.ClusterInspectorCredentialEntry("ota")
	if err := store.SaveEntryFields([]string{"cluster-inspector", "target", "ota"}, map[string]any{
		"kubeconfig": string(managed), "notes": "preserve-me",
	}, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveEntryFields([]string{"cluster-inspector", "target", "other"}, map[string]any{"kubeconfig": string(otherTarget)}, nil); err != nil {
		t.Fatal(err)
	}
	api := vault.NewAPI(store, nil)
	token, err := api.IssueEntryTokenForInputs(namespace,
		[][]string{entry}, map[string]string{vault.ClusterInspectorCredentialName: "cluster-inspector/target/ota/kubeconfig"})
	if err != nil {
		t.Fatal(err)
	}

	request := func(method, path string, body []byte) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		response := httptest.NewRecorder()
		api.ServeHTTP(response, req)
		return response
	}
	read := request(http.MethodGet, "/v1/private-inputs/managed-kubeconfig", nil)
	if read.Code != http.StatusOK {
		t.Fatalf("credential read status=%d body=%s", read.Code, read.Body.String())
	}
	var readBody struct {
		Value string `json:"value"`
	}
	if err := json.Unmarshal(read.Body.Bytes(), &readBody); err != nil || readBody.Value != string(managed) {
		t.Fatalf("read managed credential: value=%q err=%v", readBody.Value, err)
	}

	refreshed := bytes.Replace(managed, []byte("old-fixture-token"), []byte("new-fixture-token"), 1)
	updateBody, _ := json.Marshal(map[string]string{"previous_value": string(managed), "value": string(refreshed)})
	updated := request(http.MethodPut, "/v1/cluster-inspector/credential", updateBody)
	if updated.Code != http.StatusNoContent {
		t.Fatalf("refresh status=%d body=%s", updated.Code, updated.Body.String())
	}
	fields, err := store.EntryFields(entry)
	if err != nil {
		t.Fatal(err)
	}
	if fields["kubeconfig"] != string(refreshed) || fields["notes"] != "preserve-me" {
		t.Fatalf("native managed fields changed during refresh: %#v", fields)
	}
	if got, err := store.EntryFields([]string{"cluster-inspector", "target", "other"}); err != nil || got["kubeconfig"] != string(otherTarget) {
		t.Fatalf("other target credential changed: fields=%#v err=%v", got, err)
	}
	staleBody, _ := json.Marshal(map[string]string{"previous_value": string(managed), "value": string(refreshed)})
	if stale := request(http.MethodPut, "/v1/cluster-inspector/credential", staleBody); stale.Code != http.StatusConflict {
		t.Fatalf("stale competing refresh status=%d, want 409", stale.Code)
	}
	legacy, found, err := store.Get(namespace, vault.ClusterInspectorCredentialName)
	if err != nil || found {
		t.Fatalf("refresh unexpectedly wrote the legacy record: found=%v value=%q err=%v", found, legacy, err)
	}
}

func TestClusterInspectorOpenShiftRefreshRequiresApprovedPassword(t *testing.T) {
	store, err := vaultfixture.Open(filepath.Join(t.TempDir(), "credentials.kdbx"), []byte("fixture-vault-password"))
	if err != nil {
		t.Fatal(err)
	}
	key := state.NewInstanceKey("fixture-owner", "fixture", "cluster-inspector", "ocp")
	key.Target, key.MCPDefinition = "ocp", "cluster-inspector"
	namespace := key.ID()
	entry := vault.ClusterInspectorCredentialEntry("ocp")
	previous := `{"mode":"openshift","kubeconfig":{"clusters":[{"name":"cluster","cluster":{"server":"https://synthetic.test"}}],"users":[{"name":"account","user":{"token":"old-token"}}]}}`
	updated := strings.Replace(previous, "old-token", "new-token", 1)
	if err := store.SaveEntryFields(entry, map[string]any{"kubeconfig": previous}, nil); err != nil {
		t.Fatal(err)
	}
	api := vault.NewAPI(store, nil)
	issue := func(withPassword bool) string {
		t.Helper()
		paths := [][]string{entry}
		inputs := map[string]string{vault.ClusterInspectorCredentialName: "cluster-inspector/target/ocp/kubeconfig"}
		if withPassword {
			passwordEntry := []string{"cluster-inspector", "target", "shared"}
			if err := store.SaveEntryFields(passwordEntry, map[string]any{"password": "synthetic-password"}, nil); err != nil {
				t.Fatal(err)
			}
			paths = append(paths, passwordEntry)
			inputs["password"] = "cluster-inspector/target/shared/password"
		}
		token, err := api.IssueEntryTokenForInputs(namespace, paths, inputs)
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	put := func(token string) int {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"previous_value": previous, "value": updated})
		req := httptest.NewRequest(http.MethodPut, "/v1/cluster-inspector/credential", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		response := httptest.NewRecorder()
		api.ServeHTTP(response, req)
		return response.Code
	}
	if code := put(issue(false)); code != http.StatusForbidden {
		t.Fatalf("OpenShift refresh without approved password status=%d, want 403", code)
	}
	if code := put(issue(true)); code != http.StatusNoContent {
		t.Fatalf("OpenShift refresh with approved password status=%d, want 204", code)
	}
}
