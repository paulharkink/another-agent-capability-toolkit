package vault

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/browsercontroller"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/daemon"
)

const maxAPIRequestBytes = 1 << 20

var tokenRegistryNamespace = func() string {
	sum := sha256.Sum256([]byte("AACT internal vault token registry"))
	return hex.EncodeToString(sum[:])
}()

var daemonSecretNamespace = func() string {
	sum := sha256.Sum256([]byte("AACT internal vault daemon secrets"))
	return hex.EncodeToString(sum[:])
}()

const daemonControlSecretName = "daemon-control-token"
const daemonTLSKeySecretName = "daemon-tls-private-key"
const daemonTLSCertSecretName = "daemon-tls-certificate"
const daemonTLSKeyPairSecretName = "daemon-tls-key-pair"

// API exposes the vault to containers through per-instance bearer tokens.
// Tokens and their container ownership are persisted only inside the encrypted
// vault so they can be revoked after an AACT process restart.
type API struct {
	mu              sync.RWMutex
	store           *Store
	tokens          map[string]string              // bearer token -> capability-instance ID
	owners          map[string]string              // bearer token -> container ID
	containerLabels map[string]string              // bearer token -> trusted container display label
	entryScopes     map[string]map[string]struct{} // bearer token -> exact KeePass entries
	entryInputs     map[string]map[string]string   // bearer token -> input name and resolved field path
	browserService  *browsercontroller.Service
}

func (a *API) RevokeTokensForInstance(namespace string) error {
	if err := validateInstanceNamespace(namespace); err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	var result error
	for token, boundNamespace := range a.tokens {
		if boundNamespace != namespace {
			continue
		}
		if err := a.store.Delete(tokenRegistryNamespace, token); err != nil {
			result = errors.Join(result, fmt.Errorf("remove persisted token: %w", err))
			continue
		}
		delete(a.tokens, token)
		delete(a.owners, token)
		delete(a.containerLabels, token)
		delete(a.entryScopes, token)
		delete(a.entryInputs, token)
	}
	return result
}

func (a *API) BindTokenContainer(token, containerID string) error {
	return a.BindTokenContainerWithLabel(token, containerID, "")
}

func (a *API) BindTokenContainerWithLabel(token, containerID, label string) error {
	if containerID == "" || strings.Contains(containerID, "/") {
		return errors.New("invalid container ID")
	}
	if len(label) > 128 {
		return errors.New("invalid container display label")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	namespace, ok := a.tokens[token]
	if !ok {
		return errors.New("vault token not found")
	}
	if label == "" && a.owners[token] == containerID {
		label = a.containerLabels[token]
	}
	if err := a.persistTokenLocked(token, namespace, containerID, label); err != nil {
		return err
	}
	a.owners[token] = containerID
	if label != "" {
		a.containerLabels[token] = label
	} else {
		delete(a.containerLabels, token)
	}
	return nil
}

func (a *API) RevokeTokensForContainer(namespace, containerID string) error {
	if err := validateInstanceNamespace(namespace); err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	var result error
	for token, owner := range a.owners {
		if owner != containerID || a.tokens[token] != namespace {
			continue
		}
		if err := a.store.Delete(tokenRegistryNamespace, token); err != nil {
			result = errors.Join(result, fmt.Errorf("remove persisted container token: %w", err))
			continue
		}
		delete(a.tokens, token)
		delete(a.owners, token)
		delete(a.containerLabels, token)
		delete(a.entryScopes, token)
		delete(a.entryInputs, token)
	}
	return result
}

// RevokeTokensByContainerID revokes all tokens bound to one exact Docker ID.
// It supports stale-runtime cleanup when Docker metadata no longer provides
// the namespace label needed by the namespace-qualified operation.
func (a *API) RevokeTokensByContainerID(containerID string) error {
	if containerID == "" || strings.Contains(containerID, "/") {
		return errors.New("invalid container ID")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	var result error
	for token, owner := range a.owners {
		if owner != containerID {
			continue
		}
		if err := a.store.Delete(tokenRegistryNamespace, token); err != nil {
			result = errors.Join(result, fmt.Errorf("remove persisted container token: %w", err))
			continue
		}
		delete(a.tokens, token)
		delete(a.owners, token)
		delete(a.containerLabels, token)
		delete(a.entryScopes, token)
		delete(a.entryInputs, token)
	}
	return result
}

// IssueToken creates an unpersisted random bearer token for one instance.
func (a *API) IssueToken(namespace string) (string, error) {
	if err := validateInstanceNamespace(namespace); err != nil {
		return "", err
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	token := base64.RawURLEncoding.EncodeToString(raw[:])
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.persistTokenLocked(token, namespace, "", ""); err != nil {
		return "", fmt.Errorf("persist container vault token: %w", err)
	}
	a.tokens[token] = namespace
	return token, nil
}

// IssueEntryToken grants read access to complete native KeePass entries.
func (a *API) IssueEntryToken(namespace string, paths [][]string) (string, error) {
	return a.IssueEntryTokenForInputs(namespace, paths, nil)
}

func (a *API) IssueEntryTokenForInputs(namespace string, paths [][]string, inputs map[string]string) (string, error) {
	if err := validateInstanceNamespace(namespace); err != nil {
		return "", err
	}
	scope, err := validateEntryScope(paths, inputs)
	if err != nil {
		return "", err
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	token := base64.RawURLEncoding.EncodeToString(raw[:])
	a.mu.Lock()
	defer a.mu.Unlock()
	a.entryScopes[token] = scope
	a.entryInputs[token] = cloneEntryInputs(inputs)
	if err := a.persistTokenLocked(token, namespace, "", ""); err != nil {
		delete(a.entryScopes, token)
		delete(a.entryInputs, token)
		return "", fmt.Errorf("persist scoped container vault policy: %w", err)
	}
	a.tokens[token] = namespace
	return token, nil
}

func validateEntryScope(paths [][]string, inputs map[string]string) (map[string]struct{}, error) {
	scope := make(map[string]struct{}, len(paths))
	for _, path := range paths {
		if err := validateEntryPath(path); err != nil {
			return nil, err
		}
		scope[strings.Join(path, "/")] = struct{}{}
	}
	for name, path := range inputs {
		if name == "" || strings.ContainsAny(name, "/\\\r\n\x00") {
			return nil, errors.New("invalid mapped input name")
		}
		parts := strings.Split(path, "/")
		if len(parts) < 3 {
			return nil, errors.New("invalid mapped input path")
		}
		if err := validateEntryPath(parts[:len(parts)-1]); err != nil {
			return nil, err
		}
		if err := validateNativeField(parts[len(parts)-1]); err != nil {
			return nil, err
		}
		if _, ok := scope[strings.Join(parts[:len(parts)-1], "/")]; !ok {
			return nil, errors.New("mapped input entry is not granted")
		}
	}
	return scope, nil
}

// UpdateContainerEntryAccess changes permissions of already-bound tokens.
func (a *API) UpdateContainerEntryAccess(container string, paths [][]string, inputs map[string]string) error {
	if container == "" || strings.Contains(container, "/") {
		return errors.New("invalid container ID")
	}
	scope, err := validateEntryScope(paths, inputs)
	if err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	matched := false
	for token, owner := range a.owners {
		if owner != container {
			continue
		}
		if _, ok := a.entryScopes[token]; !ok {
			continue
		}
		matched = true
		oldScope, oldInputs := a.entryScopes[token], a.entryInputs[token]
		a.entryScopes[token], a.entryInputs[token] = scope, cloneEntryInputs(inputs)
		if err := a.persistTokenLocked(token, a.tokens[token], container, a.containerLabels[token]); err != nil {
			a.entryScopes[token], a.entryInputs[token] = oldScope, oldInputs
			return fmt.Errorf("update container vault permissions: %w", err)
		}
	}
	if !matched {
		return errors.New("container has no entry-scoped vault token")
	}
	return nil
}

func (a *API) persistTokenLocked(token, namespace, containerID, label string) error {
	_, entryScoped := a.entryScopes[token]
	encoded, err := json.Marshal(struct {
		Namespace    string            `json:"namespace"`
		ContainerID  string            `json:"container_id,omitempty"`
		DisplayLabel string            `json:"display_label,omitempty"`
		EntryAccess  []string          `json:"entry_access,omitempty"`
		InputPaths   map[string]string `json:"input_paths,omitempty"`
		EntryScoped  bool              `json:"entry_scoped,omitempty"`
	}{namespace, containerID, label, sortedPrivateInputNames(a.entryScopes[token]), a.entryInputs[token], entryScoped})
	if err != nil {
		return err
	}
	return a.store.Put(tokenRegistryNamespace, token, encoded)
}

func sortedPrivateInputNames(scope map[string]struct{}) []string {
	if len(scope) == 0 {
		return nil
	}
	names := make([]string, 0, len(scope))
	for name := range scope {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func (a *API) RevokeToken(token string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, ok := a.tokens[token]; !ok {
		return errors.New("vault token not found")
	}
	if err := a.store.Delete(tokenRegistryNamespace, token); err != nil {
		return fmt.Errorf("remove container vault token: %w", err)
	}
	delete(a.tokens, token)
	delete(a.owners, token)
	delete(a.containerLabels, token)
	delete(a.entryScopes, token)
	delete(a.entryInputs, token)
	return nil
}

// LoadTokens restores tokens from their encrypted internal vault namespace.
func (a *API) LoadTokens() error {
	values, err := a.store.List(tokenRegistryNamespace)
	if err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for token, rawNamespace := range values {
		var record struct {
			Namespace          string            `json:"namespace"`
			ContainerID        string            `json:"container_id"`
			DisplayLabel       string            `json:"display_label"`
			PrivateInputAccess json.RawMessage   `json:"private_input_access"`
			EntryAccess        []string          `json:"entry_access"`
			InputPaths         map[string]string `json:"input_paths"`
			EntryScoped        bool              `json:"entry_scoped"`
		}
		namespace := string(rawNamespace)
		if json.Unmarshal(rawNamespace, &record) == nil && record.Namespace != "" {
			namespace = record.Namespace
		}
		if err := validateInstanceNamespace(namespace); err != nil {
			return fmt.Errorf("invalid persisted vault token namespace: %w", err)
		}
		// Old name-scoped credentials have no safe entry policy. Revoke them
		// instead of loading them as unrestricted namespace credentials.
		if len(record.PrivateInputAccess) > 0 {
			if err := a.store.Delete(tokenRegistryNamespace, token); err != nil {
				return fmt.Errorf("invalidate old scoped vault token: %w", err)
			}
			delete(a.tokens, token)
			delete(a.owners, token)
			delete(a.containerLabels, token)
			delete(a.entryScopes, token)
			delete(a.entryInputs, token)
			continue
		}
		a.tokens[token] = namespace

		if record.EntryScoped || len(record.EntryAccess) > 0 {
			scope := make(map[string]struct{}, len(record.EntryAccess))
			for _, name := range record.EntryAccess {
				if err := validateEntryPath(strings.Split(name, "/")); err != nil {
					return fmt.Errorf("invalid persisted entry access")
				}
				scope[name] = struct{}{}
			}
			a.entryScopes[token] = scope
			a.entryInputs[token] = cloneEntryInputs(record.InputPaths)
		}
		if record.ContainerID != "" {
			a.owners[token] = record.ContainerID
			if record.DisplayLabel != "" && len(record.DisplayLabel) <= 128 {
				a.containerLabels[token] = record.DisplayLabel
			}
		}
	}
	return nil
}

func NewAPI(store *Store, tokens map[string]string) *API {
	copyTokens := make(map[string]string, len(tokens))
	for token, namespace := range tokens {
		copyTokens[token] = namespace
	}
	return &API{store: store, tokens: copyTokens, owners: map[string]string{}, containerLabels: map[string]string{}, entryScopes: map[string]map[string]struct{}{}, entryInputs: map[string]map[string]string{}}
}

func cloneEntryInputs(inputs map[string]string) map[string]string {
	result := make(map[string]string, len(inputs))
	for name, path := range inputs {
		result[name] = path
	}
	return result
}

func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if a == nil || a.store == nil {
		http.Error(w, "vault unavailable", http.StatusServiceUnavailable)
		return
	}
	namespace, token, ok := a.authenticateToken(r.Header.Get("Authorization"))
	if !ok {
		w.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/v1/private-inputs/") {
		a.servePrivateInput(w, r, namespace, token)
		return
	}
	if r.URL.Path == "/v1/cluster-inspector/credential" {
		a.serveClusterInspectorCredential(w, r, namespace, token)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/v1/entries/") {
		a.serveEntry(w, r, namespace, token)
		return
	}
	a.mu.RLock()
	bound, valid := a.tokens[token]
	_, entryRestricted := a.entryScopes[token]
	a.mu.RUnlock()
	if !valid || bound != namespace {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if entryRestricted && strings.HasPrefix(r.URL.Path, "/v1/secrets") {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if r.URL.Path == "/v1/secrets" {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		values, err := a.store.List(namespace)
		if err != nil {
			http.Error(w, "vault operation failed", http.StatusInternalServerError)
			return
		}
		result := make(map[string]string, len(values))
		for key, value := range values {
			result[key] = string(value)
		}
		writeJSON(w, http.StatusOK, result)
		return
	}
	const prefix = "/v1/secrets/"
	if !strings.HasPrefix(r.URL.Path, prefix) {
		http.NotFound(w, r)
		return
	}
	name := strings.TrimPrefix(r.URL.Path, prefix)
	if name == "" || strings.Contains(name, "/") {
		http.Error(w, "invalid secret name", http.StatusBadRequest)
		return
	}
	switch r.Method {
	case http.MethodGet:
		value, found, err := a.store.Get(namespace, name)
		if err != nil {
			http.Error(w, "vault operation failed", http.StatusBadRequest)
			return
		}
		if !found {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"value": string(value)})
	case http.MethodPut:
		reader := http.MaxBytesReader(w, r.Body, maxAPIRequestBytes)
		defer reader.Close()
		var body struct {
			Value string `json:"value"`
		}
		decoder := json.NewDecoder(reader)
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&body); err != nil {
			http.Error(w, "invalid request body", http.StatusBadRequest)
			return
		}
		var extra any
		if err := decoder.Decode(&extra); err != io.EOF {
			http.Error(w, "invalid request body", http.StatusBadRequest)
			return
		}
		if err := a.store.Put(namespace, name, []byte(body.Value)); err != nil {
			http.Error(w, "vault operation failed", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case http.MethodDelete:
		if err := a.store.Delete(namespace, name); err != nil {
			http.Error(w, "vault operation failed", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		w.Header().Set("Allow", "GET, PUT, DELETE")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (a *API) serveEntry(w http.ResponseWriter, r *http.Request, namespace, token string) {
	if r.Method != http.MethodGet {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/v1/entries/")
	path := strings.Split(name, "/")
	if err := validateEntryPath(path); err != nil {
		http.Error(w, "invalid entry path", http.StatusBadRequest)
		return
	}
	a.mu.RLock()
	bound, valid := a.tokens[token]
	scope := a.entryScopes[token]
	_, allowed := scope[name]
	a.mu.RUnlock()
	if !valid || bound != namespace {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if !allowed {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	fields, err := a.store.EntryFields(path)
	if err != nil {
		http.Error(w, "vault entry unavailable", http.StatusInternalServerError)
		return
	}
	if fields == nil {
		http.NotFound(w, r)
		return
	}
	fields["Title"] = path[len(path)-1]
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, fields)
}

func (a *API) servePrivateInput(w http.ResponseWriter, r *http.Request, namespace, token string) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/v1/private-inputs/")
	if name == "" || strings.Contains(name, "/") {
		http.Error(w, "invalid private input name", http.StatusBadRequest)
		return
	}
	a.mu.RLock()
	bound, valid := a.tokens[token]
	scope := a.entryScopes[token]
	entry := ""
	field := name
	if path, mapped := a.entryInputs[token][name]; mapped {
		parts := strings.Split(path, "/")
		if len(parts) >= 3 {
			entry, field = strings.Join(parts[:len(parts)-1], "/"), parts[len(parts)-1]
			if _, allowed := scope[entry]; !allowed {
				entry = ""
			}
		}
	} else if len(a.entryInputs[token]) == 0 && len(scope) == 1 {
		for path := range scope {
			entry = path
		}
	}
	a.mu.RUnlock()
	if !valid || bound != namespace {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if entry == "" {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	fields, err := a.store.EntryFields(strings.Split(entry, "/"))
	if err != nil {
		http.Error(w, "private input unavailable", http.StatusInternalServerError)
		return
	}
	value, ok := fields[field].(string)
	if !ok || value == "" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]string{"value": value})
}

func (a *API) authenticate(header string) (string, bool) {
	namespace, _, ok := a.authenticateToken(header)
	return namespace, ok
}

// AuthenticateDaemonRequest identifies a daemon client using its existing
// instance-scoped bearer credential.
func (a *API) AuthenticateDaemonRequest(header string) (daemon.ClientIdentity, bool) {
	namespace, token, ok := a.authenticateToken(header)
	if !ok {
		return daemon.ClientIdentity{}, false
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	if current, exists := a.tokens[token]; !exists || current != namespace {
		return daemon.ClientIdentity{}, false
	}
	return daemon.ClientIdentity{Instance: namespace, ContainerID: a.owners[token], DisplayLabel: a.containerLabels[token]}, true
}

func (a *API) authenticateToken(header string) (string, string, bool) {
	if !strings.HasPrefix(header, "Bearer ") {
		return "", "", false
	}
	provided := strings.TrimPrefix(header, "Bearer ")
	if provided == "" {
		return "", "", false
	}
	matched := ""
	matchedToken := ""
	valid := 0
	a.mu.RLock()
	defer a.mu.RUnlock()
	for token, namespace := range a.tokens {
		equal := subtle.ConstantTimeCompare([]byte(provided), []byte(token))
		valid |= equal
		if equal == 1 {
			matched = namespace
			matchedToken = token
		}
	}
	if valid != 1 || validateInstanceNamespace(matched) != nil {
		return "", "", false
	}
	return matched, matchedToken, true
}

func validateInstanceNamespace(namespace string) error {
	if err := validateNamespace(namespace); err != nil {
		return err
	}
	if namespace == tokenRegistryNamespace || namespace == daemonSecretNamespace {
		return errors.New("reserved vault namespace")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
