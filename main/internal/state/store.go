package state

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

type Key struct {
	Source         string `json:"source"`
	Package        string `json:"package"`
	Environment    string `json:"environment"`
	Target         string `json:"target"`
	MCP            string `json:"mcp,omitempty"`
	MCPDefinition  string `json:"mcp_definition,omitempty"`
	SharedInstance bool   `json:"shared_instance,omitempty"`
}

func (k *Key) UnmarshalJSON(data []byte) error {
	type keyAlias Key
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	hasMCPDefinition := false
	for name := range fields {
		if strings.EqualFold(name, "mcp_definition") {
			hasMCPDefinition = true
			break
		}
	}
	var decoded struct {
		keyAlias
		LegacyProfile string `json:"profile,omitempty"`
	}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*k = Key(decoded.keyAlias)
	if k.MCPDefinition == "" && !hasMCPDefinition {
		k.MCPDefinition = decoded.LegacyProfile
	}
	return nil
}

func (k Key) ID() string {
	parts := []string{k.Source, k.Package, k.Environment, k.Target}
	if k.MCP != "" {
		parts = append(parts, k.MCP)
	}
	if k.MCPDefinition != "" {
		parts = append(parts, k.MCPDefinition)
	}
	if k.SharedInstance {
		parts = append(parts, "shared-instance")
	}
	h := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(h[:])
}

type Installation struct {
	// ReplaceMissingSkill is an in-memory effect, not persisted state.
	ReplaceMissingSkill  bool      `json:"-"`
	Key                  Key       `json:"key"`
	AgentID              string    `json:"agent_id"`
	AgentHome            string    `json:"agent_home,omitempty"`
	AgentKind            string    `json:"agent_kind,omitempty"`
	Component            string    `json:"component"`
	Destination          string    `json:"destination"`
	SourcePath           string    `json:"source_path,omitempty"`
	Mode                 string    `json:"mode"`
	ReleaseID            string    `json:"release_id,omitempty"`
	Digest               string    `json:"digest,omitempty"`
	RegistrationName     string    `json:"registration_name,omitempty"`
	URL                  string    `json:"url,omitempty"`
	Transport            string    `json:"transport,omitempty"`
	TimeoutMS            int       `json:"timeout_ms,omitempty"`
	ExternalRegistration bool      `json:"external_registration,omitempty"`
	LastAction           string    `json:"last_action,omitempty"`
	LastActionAt         time.Time `json:"last_action_at,omitempty"`
}
type Store struct {
	root          string
	mu            sync.Mutex
	readonly      bool
	secretBackend SecretBackend
}

// SecretBackend stores per-instance encrypted secret records.
type SecretBackend interface {
	Get(namespace, name string) ([]byte, bool, error)
	Put(namespace, name string, value []byte) error
	Delete(namespace, name string) error
}

func (s *Store) SetSecretBackend(backend SecretBackend) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.secretBackend = backend
}

func (s *Store) ConfiguredSecretBackend() SecretBackend {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.secretBackend
}

var ErrReadOnly = errors.New("state store is read-only")

type ledger struct {
	Version       int            `json:"version"`
	Installations []Installation `json:"installations"`
}
type answerRecord struct {
	Version                int                                  `json:"version"`
	Values                 map[string]any                       `json:"values"`
	ActiveInputGroups      map[string]string                    `json:"active_input_groups,omitempty"`
	PendingAuthInputGroups map[string]map[string]string         `json:"pending_auth_input_groups,omitempty"`
	VaultInputBindings     map[string]VaultInputBinding         `json:"vault_input_bindings,omitempty"`
	TableEdits             map[string]map[string]map[string]any `json:"table_edits,omitempty"`
}

// VaultInputBinding records an input's resolved entry field and sharing decision.
type VaultInputBinding struct {
	Path                string `json:"path"`
	RequestedSharedPath string `json:"requested_shared_path,omitempty"`
	SharedApproved      bool   `json:"shared_approved,omitempty"`
	PackMapping         bool   `json:"pack_mapping,omitempty"`
}

func DefaultRoot(goos, home string, getenv func(string) string) string {
	if override := getenv("AACT_STATE_DIR"); override != "" {
		return override
	}
	if goos == "windows" {
		base := getenv("LOCALAPPDATA")
		if base == "" {
			base = filepath.Join(home, "AppData", "Local")
		}
		return filepath.Join(base, "aact", "state")
	}
	base := getenv("XDG_STATE_HOME")
	if base == "" {
		base = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(base, "aact")
}
func Open(root string) (*Store, error) {
	return open(root, false)
}
func OpenReadOnly(root string) (*Store, error) { return open(root, true) }
func open(root string, readonly bool) (*Store, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	defaultPath := root == "" && os.Getenv("AACT_STATE_DIR") == ""
	if root == "" {
		root = DefaultRoot(runtime.GOOS, home, os.Getenv)
	}
	if root == "~" {
		root = home
	} else if strings.HasPrefix(root, "~/") || strings.HasPrefix(root, "~\\") {
		root = filepath.Join(home, root[2:])
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if defaultPath && runtime.GOOS != "windows" {
		legacy := filepath.Join(filepath.Dir(root), "agent-skills")
		root, err = resolveLegacyDefaultRoot(root, legacy, readonly)
		if err != nil {
			return nil, err
		}
	}
	if !readonly {
		if err = os.MkdirAll(filepath.Join(root, "manager"), 0700); err != nil {
			return nil, err
		}
	}
	return &Store{root: root, readonly: readonly}, nil
}

// resolveLegacyDefaultRoot moves the historical default state directory to
// the AACT-named directory. Explicit state-directory overrides bypass this.
// Read-only opens inspect the legacy root in place rather than mutating it.
func resolveLegacyDefaultRoot(root, legacy string, readonly bool) (string, error) {
	return resolveLegacyDefaultRootWithRename(root, legacy, readonly, os.Rename)
}

func resolveLegacyDefaultRootWithRename(root, legacy string, readonly bool, rename func(string, string) error) (string, error) {
	legacyInfo, err := os.Lstat(legacy)
	if errors.Is(err, os.ErrNotExist) {
		return root, nil
	}
	if err != nil {
		return "", fmt.Errorf("inspect legacy state directory %s: %w", legacy, err)
	}
	if !legacyInfo.IsDir() {
		return "", fmt.Errorf("legacy state path %s is not a directory", legacy)
	}

	rootInfo, rootErr := os.Lstat(root)
	rootExists := rootErr == nil
	if rootErr != nil && !errors.Is(rootErr, os.ErrNotExist) {
		return "", fmt.Errorf("inspect AACT state directory %s: %w", root, rootErr)
	}
	if rootExists {
		if !rootInfo.IsDir() {
			return "", fmt.Errorf("cannot migrate legacy state from %s: AACT state path %s is not a directory", legacy, root)
		}
		entries, readErr := os.ReadDir(root)
		if readErr != nil {
			return "", fmt.Errorf("inspect AACT state directory %s: %w", root, readErr)
		}
		if len(entries) != 0 {
			return "", fmt.Errorf("both legacy state directory %s and AACT state directory %s contain data; choose which directory to keep, move or archive the other, then relaunch", legacy, root)
		}
	}
	if readonly {
		return legacy, nil
	}
	if rootExists {
		if err := os.Remove(root); err != nil {
			return "", fmt.Errorf("prepare AACT state directory %s for migration: %w", root, err)
		}
	}
	if err := rename(legacy, root); err != nil {
		return "", fmt.Errorf("migrate state directory %s to %s: %w", legacy, root, err)
	}
	if err := rewriteLegacyAuthAliases(root, legacy); err != nil {
		if rollbackErr := rename(root, legacy); rollbackErr != nil {
			return "", errors.Join(fmt.Errorf("rewrite authentication aliases after migrating state: %w", err), fmt.Errorf("restore legacy state directory: %w", rollbackErr))
		}
		return "", fmt.Errorf("rewrite authentication aliases after migrating state: %w", err)
	}
	return root, nil
}

func rewriteLegacyAuthAliases(root, legacy string) error {
	path := filepath.Join(root, "manager", "auth-aliases.json")
	aliases := map[string]string{}
	if err := readJSON(path, &aliases); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	legacyRoot, err := filepath.Abs(legacy)
	if err != nil {
		return err
	}
	newRoot, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	changed := false
	for id, aliasedPath := range aliases {
		absolute, err := filepath.Abs(aliasedPath)
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(legacyRoot, absolute)
		if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(os.PathSeparator)) {
			continue
		}
		aliases[id] = filepath.Join(newRoot, relative)
		changed = true
	}
	if !changed {
		return nil
	}
	return WriteJSON(path, aliases)
}
func (s *Store) Root() string              { return s.root }
func (s *Store) KeyDir(k Key) string       { return filepath.Join(s.root, "instances", k.ID()) }
func (s *Store) GeneratedDir(k Key) string { return filepath.Join(s.root, "generated", k.ID()) }
func (s *Store) InstallationID() (string, error) {
	path := filepath.Join(s.root, "manager", "installation-id")
	read := func() (string, error) {
		b, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		id := strings.TrimSpace(string(b))
		decoded, err := hex.DecodeString(id)
		if err != nil || len(decoded) != 16 {
			return "", fmt.Errorf("invalid installation ID in %s", path)
		}
		return id, nil
	}
	if id, err := read(); !errors.Is(err, os.ErrNotExist) {
		return id, err
	}
	if s.readonly {
		return "", os.ErrNotExist
	}
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".installation-id-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name())
	if err = f.Chmod(0600); err == nil {
		_, err = fmt.Fprintln(f, hex.EncodeToString(random[:]))
	}
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return "", err
	}
	if closeErr != nil {
		return "", closeErr
	}
	if err = os.Link(f.Name(), path); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}
	return read()
}
func (s *Store) Answers(k Key) (map[string]any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var rec answerRecord
	err := readJSON(filepath.Join(s.root, "answers", k.ID()+".json"), &rec)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]any{}, nil
	}
	if err != nil {
		return nil, err
	}
	if rec.Version != 1 {
		return nil, fmt.Errorf("unsupported answers state version %d", rec.Version)
	}
	if rec.Values == nil {
		rec.Values = map[string]any{}
	}
	return rec.Values, nil
}
func (s *Store) HasAnswers(k Key) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	info, err := os.Stat(filepath.Join(s.root, "answers", k.ID()+".json"))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("answers path for %s is not a regular file", k.ID())
	}
	return true, nil
}
func (s *Store) SaveAnswers(k Key, v map[string]any) error {
	return s.SaveAnswersWithActiveInputGroups(k, v, nil)
}

// ActiveInputGroups returns declared exclusive-group selections stored with
// an answer record. The values contain input names, never credential values.
func (s *Store) ActiveInputGroups(k Key) (map[string]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, err := s.readAnswerRecord(k)
	if err != nil {
		return nil, err
	}
	groups := make(map[string]string, len(rec.ActiveInputGroups))
	for group, input := range rec.ActiveInputGroups {
		groups[group] = input
	}
	return groups, nil
}

// SaveAnswersWithActiveInputGroups atomically stores safe answer values and
// non-secret UI selections while retaining the existing v1 answer format.
func (s *Store) SaveAnswersWithActiveInputGroups(k Key, v map[string]any, groups map[string]string) error {
	if s.readonly {
		return ErrReadOnly
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	previous, err := s.readAnswerRecord(k)
	if err != nil {
		return err
	}
	active := make(map[string]string, len(groups))
	for group, input := range groups {
		if group != "" && input != "" {
			active[group] = input
		}
	}
	if groups == nil {
		// Ordinary answer writes do not erase independently selected methods.
		for group, input := range previous.ActiveInputGroups {
			active[group] = input
		}
	}
	return WriteJSON(filepath.Join(s.root, "answers", k.ID()+".json"), answerRecord{Version: 1, Values: v, ActiveInputGroups: active, PendingAuthInputGroups: previous.PendingAuthInputGroups, VaultInputBindings: previous.VaultInputBindings, TableEdits: previous.TableEdits})
}

func (s *Store) TableEdits(k Key) (map[string]map[string]map[string]any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	record, err := s.readAnswerRecord(k)
	return record.TableEdits, err
}

func (s *Store) SaveTableEdits(k Key, edits map[string]map[string]map[string]any) error {
	if s.readonly {
		return ErrReadOnly
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	record, err := s.readAnswerRecord(k)
	if err != nil {
		return err
	}
	record.TableEdits = edits
	return WriteJSON(filepath.Join(s.root, "answers", k.ID()+".json"), record)
}

func (s *Store) VaultInputBindings(k Key) (map[string]VaultInputBinding, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	record, err := s.readAnswerRecord(k)
	if err != nil {
		return nil, err
	}
	result := make(map[string]VaultInputBinding, len(record.VaultInputBindings))
	for name, binding := range record.VaultInputBindings {
		result[name] = binding
	}
	return result, nil
}

func (s *Store) SaveVaultInputBindings(k Key, bindings map[string]VaultInputBinding) error {
	if s.readonly {
		return ErrReadOnly
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	record, err := s.readAnswerRecord(k)
	if err != nil {
		return err
	}
	record.VaultInputBindings = make(map[string]VaultInputBinding, len(bindings))
	for name, binding := range bindings {
		record.VaultInputBindings[name] = binding
	}
	return WriteJSON(filepath.Join(s.root, "answers", k.ID()+".json"), record)
}

// PendingAuthInputGroups returns group selections whose authenticate action
// still needs to run for one MCP child identity.
func (s *Store) PendingAuthInputGroups(k Key, childID string) (map[string]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, err := s.readAnswerRecord(k)
	if err != nil {
		return nil, err
	}
	return cloneStringMap(rec.PendingAuthInputGroups[childID]), nil
}

// UpdatePendingAuthInputGroups replaces or removes pending transition markers
// for selected groups, scoped to one MCP child identity.
func (s *Store) UpdatePendingAuthInputGroups(k Key, childID string, changes map[string]string) error {
	if s.readonly {
		return ErrReadOnly
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, err := s.readAnswerRecord(k)
	if err != nil {
		return err
	}
	if rec.PendingAuthInputGroups == nil {
		rec.PendingAuthInputGroups = map[string]map[string]string{}
	}
	child := cloneStringMap(rec.PendingAuthInputGroups[childID])
	for group, input := range changes {
		if input == "" {
			delete(child, group)
		} else {
			child[group] = input
		}
	}
	if len(child) == 0 {
		delete(rec.PendingAuthInputGroups, childID)
	} else {
		rec.PendingAuthInputGroups[childID] = child
	}
	return WriteJSON(filepath.Join(s.root, "answers", k.ID()+".json"), rec)
}

// ClearPendingAuthInputGroups clears only markers still matching the snapshot
// successfully handled by that child action.
func (s *Store) ClearPendingAuthInputGroups(k Key, childID string, snapshot map[string]string) error {
	if s.readonly {
		return ErrReadOnly
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, err := s.readAnswerRecord(k)
	if err != nil {
		return err
	}
	child := cloneStringMap(rec.PendingAuthInputGroups[childID])
	for group, input := range snapshot {
		if child[group] == input {
			delete(child, group)
		}
	}
	if len(child) == 0 {
		delete(rec.PendingAuthInputGroups, childID)
	} else {
		rec.PendingAuthInputGroups[childID] = child
	}
	return WriteJSON(filepath.Join(s.root, "answers", k.ID()+".json"), rec)
}

func cloneStringMap(values map[string]string) map[string]string {
	copy := make(map[string]string, len(values))
	for key, value := range values {
		copy[key] = value
	}
	return copy
}

func (s *Store) readAnswerRecord(k Key) (answerRecord, error) {
	var rec answerRecord
	err := readJSON(filepath.Join(s.root, "answers", k.ID()+".json"), &rec)
	if errors.Is(err, os.ErrNotExist) {
		return answerRecord{Version: 1}, nil
	}
	if err != nil {
		return rec, err
	}
	if rec.Version != 1 {
		return rec, fmt.Errorf("unsupported answers state version %d", rec.Version)
	}
	return rec, nil
}
func (s *Store) loadLedger() (ledger, error) {
	var l ledger
	err := readJSON(filepath.Join(s.root, "manager", "installations.json"), &l)
	if errors.Is(err, os.ErrNotExist) {
		return ledger{Version: 1}, nil
	}
	if err != nil {
		return l, err
	}
	if l.Version != 1 {
		return l, fmt.Errorf("unsupported installation state version %d", l.Version)
	}
	return l, nil
}
func (s *Store) Installations() ([]Installation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, e := s.loadLedger()
	return l.Installations, e
}
func sameInstallation(a, b Installation) bool {
	if a.Key != b.Key || a.AgentID != b.AgentID || a.Component != b.Component || a.Destination != b.Destination {
		return false
	}
	// A runtime row represents one exact container. Multiple containers may
	// share a declared MCP key and destination, so the runtime ID (SourcePath)
	// participates in identity for those rows.
	return a.Component != "runtime" || a.SourcePath == b.SourcePath
}

// Record/Remove serialize writes within this Store. Multi-operation callers use
// WithLock to coordinate read-modify-write workflows across manager processes.
func (s *Store) Record(i Installation) error {
	if s.readonly {
		return ErrReadOnly
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	l, err := s.loadLedger()
	if err != nil {
		return err
	}
	var retired []string
	if i.Component == "skill" && i.ReplaceMissingSkill {
		kept := l.Installations[:0]
		for _, row := range l.Installations {
			if row.Component == "skill" && row.Destination == i.Destination {
				retired = append(retired, row.SourcePath)
				continue
			}
			kept = append(kept, row)
		}
		l.Installations = kept
	}
	i.ReplaceMissingSkill = false
	found := false
	for n, v := range l.Installations {
		if sameInstallation(v, i) {
			l.Installations[n] = i
			found = true
			break
		}
	}
	if !found {
		l.Installations = append(l.Installations, i)
	}
	if err := WriteJSON(filepath.Join(s.root, "manager", "installations.json"), l); err != nil {
		return err
	}
	for _, path := range retired {
		root := filepath.Join(s.root, "generated")
		rel, err := filepath.Rel(root, path)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		used := false
		for _, row := range l.Installations {
			if row.SourcePath == path {
				used = true
				break
			}
		}
		if !used {
			_ = os.RemoveAll(path)
		}
	}
	return nil
}
func (s *Store) Remove(i Installation) error {
	if s.readonly {
		return ErrReadOnly
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	l, err := s.loadLedger()
	if err != nil {
		return err
	}
	out := make([]Installation, 0, len(l.Installations))
	for _, v := range l.Installations {
		if !sameInstallation(v, i) {
			out = append(out, v)
		}
	}
	l.Installations = out
	return WriteJSON(filepath.Join(s.root, "manager", "installations.json"), l)
}

// RekeyRuntimeRecord updates one exact runtime ledger identity using fresh
// runtime observation metadata. Duplicate rows for the same key and container
// ID are collapsed into that authoritative observation.
func (s *Store) RekeyRuntimeRecord(old, updated Installation) error {
	if old.Component != "runtime" || old.SourcePath == "" || updated.Component != "runtime" || updated.AgentID != old.AgentID || updated.SourcePath != old.SourcePath || updated.Key.Source == "" || updated.Key.Package == "" || (updated.Key.Target == "" && !updated.Key.SharedInstance) {
		return errors.New("rekey requires an exact runtime record and complete observed target")
	}
	if s.readonly {
		return ErrReadOnly
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	l, err := s.loadLedger()
	if err != nil {
		return err
	}
	index := -1
	for i, row := range l.Installations {
		if sameInstallation(row, old) {
			index = i
			break
		}
	}
	if index < 0 {
		return errors.New("exact runtime ledger record was not found for rekey")
	}
	if l.Installations[index].AgentID != updated.AgentID {
		return errors.New("observed target runtime has a different ledger owner")
	}
	out := make([]Installation, 0, len(l.Installations))
	inserted := false
	for i, row := range l.Installations {
		if i == index {
			continue
		}
		if row.Component == "runtime" && row.Key == updated.Key && row.SourcePath == updated.SourcePath {
			if row.AgentID != updated.AgentID {
				return errors.New("target MCP runtime ID is recorded under a different ledger owner")
			}
			if !inserted {
				out = append(out, updated)
				inserted = true
			}
			continue
		}
		out = append(out, row)
	}
	if !inserted {
		out = append(out, updated)
	}
	l.Installations = out
	return WriteJSON(filepath.Join(s.root, "manager", "installations.json"), l)
}
func (s *Store) AuthDir(k Key) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var aliases map[string]string
	if readJSON(filepath.Join(s.root, "manager", "auth-aliases.json"), &aliases) == nil {
		if p := aliases[k.ID()]; p != "" {
			return p
		}
	}
	return filepath.Join(s.KeyDir(k), "auth")
}

// EnsureAuthDir creates the profile's authentication state directory with
// owner-only permissions and returns its persistent path.
func (s *Store) EnsureAuthDir(k Key) (string, error) {
	if s.readonly {
		return "", ErrReadOnly
	}
	path := s.AuthDir(k)
	if err := os.MkdirAll(path, 0700); err != nil {
		return "", err
	}
	if err := secureAuthDir(path); err != nil {
		return "", err
	}
	return path, nil
}

func (s *Store) AdoptAuth(k Key, path string) error {
	if s.readonly {
		return ErrReadOnly
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	path, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(s.root, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return errors.New("authentication adoption path must be inside state root")
	}
	aliases := map[string]string{}
	err = readJSON(filepath.Join(s.root, "manager", "auth-aliases.json"), &aliases)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for id, existing := range aliases {
		if id != k.ID() && filepath.Clean(existing) == path {
			return errors.New("authentication state is already owned by another source/target")
		}
	}
	aliases[k.ID()] = path
	return WriteJSON(filepath.Join(s.root, "manager", "auth-aliases.json"), aliases)
}
func (s *Store) WithLock(ctx context.Context, fn func() error) error {
	if s.readonly {
		return ErrReadOnly
	}
	f, err := os.OpenFile(filepath.Join(s.root, "manager", ".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	for {
		ok, e := tryLock(f)
		if e != nil {
			return e
		}
		if ok {
			defer unlock(f)
			return fn()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}
func readJSON(path string, out any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	if err = d.Decode(out); err != nil {
		return fmt.Errorf("read state %s: %w", filepath.Base(path), err)
	}
	if err = d.Decode(new(any)); err != io.EOF {
		return fmt.Errorf("read state %s: trailing or invalid JSON", filepath.Base(path))
	}
	return nil
}
func WriteJSON(path string, value any) error {
	b, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	return WriteAtomic(path, b, 0600)
}
func WriteAtomic(path string, b []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".aact-write-*")
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)
	if err = f.Chmod(mode); err == nil {
		_, err = f.Write(b)
	}
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(name, path)
}
