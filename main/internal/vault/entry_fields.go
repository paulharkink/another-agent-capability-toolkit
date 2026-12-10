package vault

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"

	keepass "github.com/tobischo/gokeepasslib/v3"
	"github.com/tobischo/gokeepasslib/v3/wrappers"
)

const nativeRevisionKey = "aact.input-revision"

// EntryRevision returns an opaque revision for a native entry.
func (s *Store) EntryRevision(path []string) (string, error) {
	if err := validateEntryPath(path); err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pathMu.Lock()
	defer s.pathMu.Unlock()
	unlock, err := lockVaultFile(s.path)
	if err != nil {
		return "", err
	}
	defer unlock()
	if err := s.refreshLocked(); err != nil {
		return "", err
	}
	result := ""
	err = s.withPlaintextLocked(func() error {
		entry, err := s.findNativeEntry(path, false)
		if err != nil || entry == nil {
			return err
		}
		for _, item := range entry.CustomData {
			if item.Key == nativeRevisionKey {
				result = item.Value
				break
			}
		}
		return nil
	})
	return result, err
}

// EntryFields reads the named fields of a KeePass entry below the AACT root.
func (s *Store) EntryFields(path []string) (map[string]any, error) {
	if err := validateEntryPath(path); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pathMu.Lock()
	defer s.pathMu.Unlock()
	unlock, err := lockVaultFile(s.path)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := s.refreshLocked(); err != nil {
		return nil, err
	}
	var result map[string]any
	err = s.withPlaintextLocked(func() error {
		entry, err := s.findNativeEntry(path, false)
		if err != nil {
			return err
		}
		if entry == nil {
			return nil
		}
		result = map[string]any{}
		for _, field := range entry.Values {
			if field.Key != "Title" {
				result[field.Key] = field.Value.Content
			}
		}
		return nil
	})
	return result, err
}

// SaveEntryFields merges fields in a native KeePass entry and persists them.
func (s *Store) SaveEntryFields(path []string, values map[string]any, reset []string) error {
	_, err := s.saveEntryFields(path, values, reset, nil)
	return err
}

// CompareAndReplaceEntryField updates a field only if its current value matches.
func (s *Store) CompareAndReplaceEntryField(path []string, field, expected, value string) (bool, error) {
	if value == "" {
		return false, errors.New("replacement vault field must be nonempty")
	}
	return s.saveEntryFields(path, map[string]any{field: value}, nil, func(entry *keepass.Entry) bool {
		current := entry.Get(field)
		return current != nil && current.Value.Content == expected
	})
}

func (s *Store) saveEntryFields(path []string, values map[string]any, reset []string, matches func(*keepass.Entry) bool) (bool, error) {
	if err := validateEntryPath(path); err != nil {
		return false, err
	}
	for name, value := range values {
		if err := validateNativeField(name); err != nil {
			return false, err
		}
		if _, ok := value.(string); !ok {
			return false, fmt.Errorf("vault field %q must be a string", name)
		}
	}
	for _, name := range reset {
		if err := validateNativeField(name); err != nil {
			return false, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pathMu.Lock()
	defer s.pathMu.Unlock()
	unlock, err := lockVaultFile(s.path)
	if err != nil {
		return false, err
	}
	defer unlock()
	if err := s.refreshLocked(); err != nil {
		return false, err
	}
	backup, err := os.ReadFile(s.path)
	if err != nil {
		return false, err
	}
	matched := false
	err = s.withPlaintextLocked(func() error {
		entry, err := s.findNativeEntry(path, matches == nil && len(values) > 0)
		if err != nil || entry == nil || (matches != nil && !matches(entry)) {
			return err
		}
		matched = true
		changed := false
		for _, name := range reset {
			fields := entry.Values[:0]
			for _, field := range entry.Values {
				if field.Key != name {
					fields = append(fields, field)
				} else {
					changed = true
				}
			}
			entry.Values = fields
		}
		for name, value := range values {
			text := value.(string)
			if text == "" {
				continue
			}
			field := entry.Get(name)
			if field == nil {
				changed = true
				entry.Values = append(entry.Values, keepass.ValueData{Key: name, Value: keepass.V{Content: text, Protected: wrappers.NewBoolWrapper(true)}})
			} else {
				changed = changed || field.Value.Content != text
				field.Value.Content = text
				field.Value.Protected = wrappers.NewBoolWrapper(true)
			}
		}
		if changed {
			var value [16]byte
			if _, err := rand.Read(value[:]); err != nil {
				return err
			}
			revision := hex.EncodeToString(value[:])
			found := false
			for i := range entry.CustomData {
				if entry.CustomData[i].Key == nativeRevisionKey {
					entry.CustomData[i].Value = revision
					found = true
					break
				}
			}
			if !found {
				entry.CustomData = append(entry.CustomData, keepass.CustomData{Key: nativeRevisionKey, Value: revision})
			}
		}
		return nil
	})
	if err != nil || (matches != nil && !matched) {
		return false, err
	}
	if err := s.persistLocked(); err != nil {
		if restoreErr := s.restoreLocked(backup); restoreErr != nil {
			return false, errors.Join(err, restoreErr)
		}
		return false, err
	}
	return matched, nil
}

func validateEntryPath(path []string) error {
	if len(path) < 2 {
		return errors.New("vault entry requires a capability and entry name")
	}
	for _, segment := range path {
		if segment == "" || segment == "." || segment == ".." || strings.ContainsAny(segment, "/\\\x00") {
			return errors.New("invalid vault entry path")
		}
	}
	return nil
}

func validateNativeField(name string) error {
	if name == "" || name == "Title" || strings.ContainsAny(name, "/\\\x00") {
		return errors.New("invalid vault field name")
	}
	return nil
}

func (s *Store) findNativeEntry(path []string, create bool) (*keepass.Entry, error) {
	group := s.rootGroupLocked()
	if group == nil {
		return nil, errors.New("vault is missing AACT root group")
	}
	for _, name := range path[:len(path)-1] {
		var next *keepass.Group
		for i := range group.Groups {
			if group.Groups[i].Name == name {
				next = &group.Groups[i]
				break
			}
		}
		if next == nil {
			if !create {
				return nil, nil
			}
			child := keepass.NewGroup()
			child.Name = name
			group.Groups = append(group.Groups, child)
			next = &group.Groups[len(group.Groups)-1]
		}
		group = next
	}
	name := path[len(path)-1]
	for i := range group.Entries {
		if group.Entries[i].GetTitle() == name {
			return &group.Entries[i], nil
		}
	}
	if !create {
		return nil, nil
	}
	entry := keepass.NewEntry()
	entry.Values = append(entry.Values, keepass.ValueData{Key: "Title", Value: keepass.V{Content: name}})
	group.Entries = append(group.Entries, entry)
	return &group.Entries[len(group.Entries)-1], nil
}
