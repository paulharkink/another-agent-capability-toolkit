package state

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
)

// nativeSecretBackend stores inputs as named KeePass entry fields.
type nativeSecretBackend interface {
	EntryFields([]string) (map[string]any, error)
	SaveEntryFields([]string, map[string]any, []string) error
	EntryRevision([]string) (string, error)
}

func defaultInputEntry(k Key) []string {
	if k.SharedInstance {
		return []string{k.Package, "instance", k.Package}
	}
	return []string{k.Package, "target", k.Target}
}

func (s *Store) SecretInputs(k Key) (map[string]any, error) {
	return s.SecretInputsWithBindings(k, nil)
}

func (s *Store) SecretInputsWithBindings(k Key, bindings map[string]VaultInputBinding) (map[string]any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.secretBackend == nil {
		return map[string]any{}, nil
	}
	backend, ok := s.secretBackend.(nativeSecretBackend)
	if !ok {
		return nil, errors.New("vault does not support native entry fields")
	}
	values, err := backend.EntryFields(defaultInputEntry(k))
	if values == nil && err == nil {
		values = map[string]any{}
	}
	if err != nil {
		return nil, err
	}
	if bindings == nil {
		record, err := s.readAnswerRecord(k)
		if err != nil {
			return nil, err
		}
		bindings = record.VaultInputBindings
	}
	for name, binding := range bindings {
		entry, field, err := bindingPath(k, binding)
		if err != nil {
			return nil, err
		}
		fields, err := backend.EntryFields(entry)
		if err != nil {
			return nil, err
		}
		delete(values, name)
		if value, exists := fields[field]; exists {
			values[name] = value
		}
	}
	return values, err
}

func (s *Store) SecretInputsRevision(k Key) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.secretBackend == nil {
		return "", nil
	}
	backend, ok := s.secretBackend.(nativeSecretBackend)
	if !ok {
		return "", errors.New("vault does not support native entry fields")
	}
	record, err := s.readAnswerRecord(k)
	if err != nil {
		return "", err
	}
	defaultPath := defaultInputEntry(k)
	paths := map[string][]string{strings.Join(defaultPath, "/"): defaultPath}
	for _, binding := range record.VaultInputBindings {
		entry, _, err := bindingPath(k, binding)
		if err != nil {
			return "", err
		}
		paths[strings.Join(entry, "/")] = entry
	}
	keys := make([]string, 0, len(paths))
	for path := range paths {
		keys = append(keys, path)
	}
	sort.Strings(keys)
	if len(keys) == 1 {
		return backend.EntryRevision(paths[keys[0]])
	}
	hash := sha256.New()
	anyRevision := false
	for _, path := range keys {
		revision, err := backend.EntryRevision(paths[path])
		if err != nil {
			return "", err
		}
		if revision != "" {
			anyRevision = true
		}
		hash.Write([]byte(path))
		hash.Write([]byte{0})
		hash.Write([]byte(revision))
		hash.Write([]byte{0})
	}
	if !anyRevision {
		return "", nil
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func (s *Store) SaveSecretInputs(k Key, submitted map[string]any, resetNames []string) error {
	if s.readonly {
		return ErrReadOnly
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.secretBackend == nil {
		if len(submitted) == 0 && len(resetNames) == 0 {
			return nil
		}
		return errors.New("secret inputs require an unlocked vault")
	}
	backend, ok := s.secretBackend.(nativeSecretBackend)
	if !ok {
		return errors.New("vault does not support native entry fields")
	}
	record, err := s.readAnswerRecord(k)
	if err != nil {
		return err
	}
	type change struct {
		path   []string
		values map[string]any
		reset  []string
	}
	changes := map[string]*change{}
	entryFor := func(name string) (*change, string, error) {
		entry, field := defaultInputEntry(k), name
		if binding, exists := record.VaultInputBindings[name]; exists {
			var err error
			entry, field, err = bindingPath(k, binding)
			if err != nil {
				return nil, "", err
			}
		}
		path := strings.Join(entry, "/")
		if changes[path] == nil {
			changes[path] = &change{path: entry, values: map[string]any{}}
		}
		return changes[path], field, nil
	}
	for name, value := range submitted {
		change, field, err := entryFor(name)
		if err != nil {
			return err
		}
		// KeePass fields contain text. Input resolution already converts these
		// scalar strings back to the type declared in the manifest.
		if value != nil {
			switch reflect.ValueOf(value).Kind() {
			case reflect.Slice, reflect.Array:
				encoded, err := json.Marshal(value)
				if err != nil {
					return fmt.Errorf("encode vault input %s: %w", name, err)
				}
				value = string(encoded)
			case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
				reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
				reflect.Float32, reflect.Float64:
				value = fmt.Sprint(value)
			}
		}
		change.values[field] = value
	}
	for _, name := range resetNames {
		change, field, err := entryFor(name)
		if err != nil {
			return err
		}
		change.reset = append(change.reset, field)
	}
	paths := make([]string, 0, len(changes))
	for path := range changes {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	for _, path := range paths {
		change := changes[path]
		if err := backend.SaveEntryFields(change.path, change.values, change.reset); err != nil {
			return err
		}
	}
	return nil
}

func bindingPath(k Key, binding VaultInputBinding) ([]string, string, error) {
	parts := strings.Split(binding.Path, "/")
	shared := len(parts) > 0 && parts[0] == "shared" && binding.SharedApproved && binding.RequestedSharedPath == binding.Path
	if len(parts) < 3 || (!shared && (parts[0] != k.Package || parts[0] == "shared")) {
		return nil, "", errors.New("vault binding is outside the capability's private area")
	}
	for _, part := range parts {
		if part == "" || part == "." || part == ".." || strings.ContainsAny(part, "\\\x00") {
			return nil, "", errors.New("invalid vault binding path")
		}
	}
	return parts[:len(parts)-1], parts[len(parts)-1], nil
}

// VaultEntriesForInputs resolves saved private input references for a runtime.
func (s *Store) VaultEntriesForInputs(k Key, names []string) ([][]string, map[string]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	record, err := s.readAnswerRecord(k)
	if err != nil {
		return nil, nil, err
	}
	entries := map[string][]string{}
	paths := make(map[string]string, len(names))
	for _, name := range names {
		path := strings.Join(append(defaultInputEntry(k), name), "/")
		if binding, exists := record.VaultInputBindings[name]; exists {
			path = binding.Path
		}
		binding := VaultInputBinding{Path: path}
		if saved, exists := record.VaultInputBindings[name]; exists {
			binding = saved
		}
		entry, _, err := bindingPath(k, binding)
		if err != nil {
			return nil, nil, err
		}
		entries[strings.Join(entry, "/")] = entry
		paths[name] = path
	}
	keys := make([]string, 0, len(entries))
	for key := range entries {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	result := make([][]string, 0, len(keys))
	for _, key := range keys {
		result = append(result, entries[key])
	}
	return result, paths, nil
}
