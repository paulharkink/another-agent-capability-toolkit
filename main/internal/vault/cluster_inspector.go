package vault

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
)

// ClusterInspectorCredentialName is the vault entry and private handoff scope
// for a managed kubeconfig. It has a separate record to allow atomic refresh.
const ClusterInspectorCredentialName = "managed-kubeconfig"

func (a *API) readClusterInspectorCredential(w http.ResponseWriter, namespace string) {
	value, found, err := a.store.Get(namespace, ClusterInspectorCredentialName)
	if err != nil {
		http.Error(w, "cluster credential unavailable", http.StatusInternalServerError)
		return
	}
	if !found {
		http.Error(w, "cluster credential not found", http.StatusNotFound)
		return
	}
	defer clear(value)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]string{"value": string(value)})
}

func (a *API) serveClusterInspectorCredential(w http.ResponseWriter, r *http.Request, namespace, token string) {
	restricted, scoped, valid := a.tokenScope(token, namespace, ClusterInspectorCredentialName)
	_, canRefresh, passwordScopeValid := a.tokenScope(token, namespace, "password")
	if !valid || !passwordScopeValid || !restricted || !scoped {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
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
	if previousMode == "openshift" && !canRefresh {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	swapped, err := a.store.CompareAndReplace(namespace, ClusterInspectorCredentialName, []byte(body.Previous), []byte(body.Value))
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
