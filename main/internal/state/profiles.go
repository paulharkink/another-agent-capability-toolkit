package state

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// InstanceSelection records the selected components and destinations for an
// instance before its MCP has been started or registered with an agent.
type InstanceSelection struct {
	ItemIDs          []string `json:"item_ids"`
	DestinationIDs   []string `json:"destination_ids"`
	DefaultSelection bool     `json:"default_selection,omitempty"`
}

// InstanceRecord keeps a configured instance visible even before runtime
// registration. Profile aliases remain for source compatibility.
type InstanceRecord struct {
	Selection     *InstanceSelection `json:"selection,omitempty"`
	Key           Key                `json:"key"`
	Name          string             `json:"name,omitempty"`
	Local         bool               `json:"local,omitempty"`
	RuntimeShared bool               `json:"runtime_shared,omitempty"`
}
type ProfileSelection = InstanceSelection
type ProfileRecord = InstanceRecord

type instanceLedger struct {
	Version   int              `json:"version"`
	Instances []InstanceRecord `json:"instances"`
}

func (s *Store) instancesPath() string { return filepath.Join(s.root, "manager", "instances.json") }

func (s *Store) loadInstances() (instanceLedger, error) {
	var saved instanceLedger
	err := readJSON(s.instancesPath(), &saved)
	if errors.Is(err, os.ErrNotExist) {
		return instanceLedger{Version: 2}, nil
	}
	if err != nil {
		return saved, err
	}
	if saved.Version != 2 {
		return saved, errors.New("unsupported instance state version")
	}
	return saved, nil
}

func (s *Store) Instances() ([]InstanceRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	saved, err := s.loadInstances()
	return saved.Instances, err
}

func (s *Store) RecordInstance(instance InstanceRecord) error {
	if s.readonly {
		return ErrReadOnly
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	saved, err := s.loadInstances()
	if err != nil {
		return err
	}
	for i, current := range saved.Instances {
		if current.Key == instance.Key {
			instance.RuntimeShared = current.RuntimeShared
			saved.Instances[i] = instance
			return WriteJSON(s.instancesPath(), saved)
		}
	}
	saved.Instances = append(saved.Instances, instance)
	return WriteJSON(s.instancesPath(), saved)
}

func (s *Store) RuntimeSharing(key Key) (bool, error) {
	records, err := s.Instances()
	if err != nil {
		return false, err
	}
	for _, record := range records {
		if record.Key == key.Parent() {
			return record.RuntimeShared, nil
		}
	}
	return false, nil
}

func (s *Store) SetRuntimeSharing(key Key, shared bool) error {
	if s.readonly {
		return ErrReadOnly
	}
	parent := key.Parent()
	owner, err := s.InstallationID()
	if err != nil {
		return err
	}
	if parent.InstanceID != InstanceID(owner, parent.Source, parent.Package, parent.Instance) {
		return errors.New("only the owning AACT installation may configure runtime sharing")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	saved, err := s.loadInstances()
	if err != nil {
		return err
	}
	for i, record := range saved.Instances {
		if record.Key == parent {
			saved.Instances[i].RuntimeShared = shared
			return WriteJSON(s.instancesPath(), saved)
		}
	}
	saved.Instances = append(saved.Instances, InstanceRecord{Key: parent, Name: parent.Instance, Local: true, RuntimeShared: shared})
	return WriteJSON(s.instancesPath(), saved)
}

func (s *Store) RemoveInstance(key Key) error {
	if s.readonly {
		return ErrReadOnly
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	saved, err := s.loadInstances()
	if err != nil {
		return err
	}
	kept := saved.Instances[:0]
	for _, instance := range saved.Instances {
		if instance.Key != key {
			kept = append(kept, instance)
		}
	}
	saved.Instances = kept
	return WriteJSON(s.instancesPath(), saved)
}

func instanceRemovalRelativePath(root, path string) (string, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(absRoot, absPath)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", errors.New("path must be inside state root")
	}
	return rel, nil
}

func validateInstanceRemovalParent(root *os.Root, relativePath string) error {
	parentPath := filepath.Dir(relativePath)
	if parentPath == "." {
		return nil
	}
	parent, err := root.OpenRoot(parentPath)
	if errors.Is(err, os.ErrNotExist) {
		// The target cannot be removed if its parent does not exist.
		return nil
	}
	if err != nil {
		return err
	}
	return parent.Close()
}

// ForgetInstanceState removes credentials, answers, and the exact instance ledger entry.
func (s *Store) ForgetInstanceState(key Key) error {
	if s.readonly {
		return ErrReadOnly
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	aliasesPath := filepath.Join(s.root, "manager", "auth-aliases.json")
	aliases := map[string]string{}
	if err := readJSON(aliasesPath, &aliases); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	authPath := aliases[key.ID()]
	if authPath == "" {
		authPath = filepath.Join(s.KeyDir(key), "auth")
	}
	root, err := os.OpenRoot(s.root)
	if err != nil {
		return err
	}
	defer root.Close()
	authPath, err = instanceRemovalRelativePath(s.root, authPath)
	if err != nil {
		return fmt.Errorf("instance authentication path: %w", err)
	}
	answersPath, err := instanceRemovalRelativePath(s.root, filepath.Join(s.root, "answers", key.ID()+".json"))
	if err != nil {
		return fmt.Errorf("instance answers path: %w", err)
	}
	// Validate every parent through the root handle before removing anything.
	// Root methods keep deletion confined even if a directory is swapped after
	// validation.
	if err := validateInstanceRemovalParent(root, authPath); err != nil {
		return fmt.Errorf("instance authentication path: %w", err)
	}
	if err := validateInstanceRemovalParent(root, answersPath); err != nil {
		return fmt.Errorf("instance answers path: %w", err)
	}
	// Keep each mounted skill directory itself stable while invalidating its
	// contents. Running readers then observe removal, and a later recreation
	// cannot expose the deleted instance's saved files.
	skillReadersPath, err := instanceRemovalRelativePath(s.root, filepath.Join(s.KeyDir(key), "saved-skills"))
	if err != nil {
		return fmt.Errorf("saved skills path: %w", err)
	}
	readersRoot, err := root.OpenRoot(skillReadersPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("saved skills path: %w", err)
	}
	if err == nil {
		entries, readErr := fs.ReadDir(readersRoot.FS(), ".")
		if readErr != nil {
			readersRoot.Close()
			return readErr
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				if e := readersRoot.RemoveAll(entry.Name()); e != nil {
					readersRoot.Close()
					return e
				}
				continue
			}
			skillRoot, e := readersRoot.OpenRoot(entry.Name())
			if e != nil {
				readersRoot.Close()
				return e
			}
			files, e := fs.ReadDir(skillRoot.FS(), ".")
			if e == nil {
				for _, file := range files {
					if e = skillRoot.RemoveAll(file.Name()); e != nil {
						break
					}
				}
			}
			skillRoot.Close()
			if e != nil {
				readersRoot.Close()
				return e
			}
		}
		readersRoot.Close()
	}
	if err := root.RemoveAll(authPath); err != nil {
		return err
	}
	if err := root.Remove(answersPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if _, ok := aliases[key.ID()]; ok {
		delete(aliases, key.ID())
		if err := WriteJSON(aliasesPath, aliases); err != nil {
			return err
		}
	}
	saved, err := s.loadInstances()
	if err != nil {
		return err
	}
	kept := saved.Instances[:0]
	for _, instance := range saved.Instances {
		if instance.Key != key {
			kept = append(kept, instance)
		}
	}
	saved.Instances = kept
	return WriteJSON(s.instancesPath(), saved)
}

func (s *Store) Profiles() ([]ProfileRecord, error)         { return s.Instances() }
func (s *Store) RecordProfile(instance ProfileRecord) error { return s.RecordInstance(instance) }
func (s *Store) RemoveProfile(key Key) error                { return s.RemoveInstance(key) }
