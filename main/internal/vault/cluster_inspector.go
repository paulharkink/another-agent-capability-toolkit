package vault

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
)

// ClusterInspectorCredentialName is the alias for a managed target kubeconfig.
const ClusterInspectorCredentialName = "managed-kubeconfig"

// ClusterInspectorCredentialField is the protected field on the target entry.
const ClusterInspectorCredentialField = "kubeconfig"

// ClusterInspectorCredentialEntry maps a managed target to its native entry.
func ClusterInspectorCredentialEntry(target string) []string {
	return []string{"cluster-inspector", "target", target}
}

func (a *API) serveClusterInspectorCredential(w http.ResponseWriter, r *http.Request, namespace, token string) {
	if r.Method != http.MethodPut {
		w.Header().Set("Allow", http.MethodPut)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxAPIRequestBytes)
	defer r.Body.Close()
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	var body struct {
		Previous string `json:"previous_value"`
		Value    string `json:"value"`
	}
	if err := decoder.Decode(&body); err != nil || !errors.Is(decoder.Decode(new(any)), io.EOF) {
		http.Error(w, "invalid credential refresh", http.StatusBadRequest)
		return
	}
	previousMode, previousConfig := tokenCredential(body.Previous)
	newMode, newConfig := tokenCredential(body.Value)
	if previousMode == "" || previousMode != newMode || !reflect.DeepEqual(previousConfig, newConfig) {
		http.Error(w, "invalid credential refresh", http.StatusBadRequest)
		return
	}
	// Keep the policy valid until the field update completes.
	a.mu.RLock()
	defer a.mu.RUnlock()
	bound, valid := a.tokens[token]
	if !valid || bound != namespace {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	scope := a.entryScopes[token]
	inputs := a.entryInputs[token]
	parts := strings.Split(inputs[ClusterInspectorCredentialName], "/")
	if len(parts) != 4 || parts[0] != "cluster-inspector" || parts[1] != "target" || parts[3] != ClusterInspectorCredentialField {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	entry := parts[:3]
	if _, allowed := scope[strings.Join(entry, "/")]; !allowed {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if previousMode == "openshift" {
		passwordPath := inputs["password"]
		i := strings.LastIndexByte(passwordPath, '/')
		if i < 0 {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		passwordEntry, field := passwordPath[:i], passwordPath[i+1:]
		if _, allowed := scope[passwordEntry]; !allowed {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		fields, err := a.store.EntryFields(strings.Split(passwordEntry, "/"))
		if err != nil {
			http.Error(w, "cluster credential unavailable", http.StatusInternalServerError)
			return
		}
		if value, _ := fields[field].(string); value == "" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
	}
	swapped, err := a.store.CompareAndReplaceEntryField(entry, ClusterInspectorCredentialField, body.Previous, body.Value)
	if err != nil {
		http.Error(w, "cluster credential unavailable", http.StatusInternalServerError)
		return
	}
	if !swapped {
		http.Error(w, "cluster credential changed", http.StatusConflict)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func tokenCredential(value string) (string, map[string]any) {
	var record struct {
		Mode       string         `json:"mode"`
		Kubeconfig map[string]any `json:"kubeconfig"`
	}
	if json.Unmarshal([]byte(value), &record) != nil || (record.Mode != "openshift" && record.Mode != "token") {
		return "", nil
	}
	users, _ := record.Kubeconfig["users"].([]any)
	if len(users) != 1 {
		return "", nil
	}
	entry, _ := users[0].(map[string]any)
	user, _ := entry["user"].(map[string]any)
	token, _ := user["token"].(string)
	if len(user) != 1 || token == "" {
		return "", nil
	}
	delete(user, "token")
	return record.Mode, record.Kubeconfig
}
