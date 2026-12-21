package state

import (
	"errors"
	"os"
	"path/filepath"
)

// RuntimeReference records a previously observed exact Docker container with
// its resolved instance identity. It can be inspected without reconstructing
// identity from the container's labels.
type RuntimeReference struct {
	Key                Key    `json:"key"`
	ContainerID        string `json:"container_id"`
	OwnerID            string `json:"owner_id"`
	RegistrationName   string `json:"registration_name"`
	URL                string `json:"url"`
	VaultNamespace     string `json:"vault_namespace,omitempty"`
	RuntimeShared      bool   `json:"runtime_shared"`
	ConfiguredHostPort int    `json:"configured_host_port,omitempty"`
}

func (s *Store) runtimeReferencesPath() string {
	return filepath.Join(s.root, "manager", "runtime-references.json")
}

func (s *Store) loadRuntimeReferences() ([]RuntimeReference, error) {
	var refs []RuntimeReference
	if err := readJSON(s.runtimeReferencesPath(), &refs); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return refs, nil
}

func (s *Store) RuntimeReferences() ([]RuntimeReference, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadRuntimeReferences()
}

func (s *Store) SaveRuntimeReferences(refs []RuntimeReference) error {
	if s.readonly {
		return ErrReadOnly
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return WriteJSON(s.runtimeReferencesPath(), refs)
}

func (s *Store) RemoveRuntimeReference(containerID string) error {
	if s.readonly {
		return ErrReadOnly
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	refs, err := s.loadRuntimeReferences()
	if err != nil {
		return err
	}
	kept := refs[:0]
	for _, ref := range refs {
		if ref.ContainerID != containerID {
			kept = append(kept, ref)
		}
	}
	if len(refs) == len(kept) {
		return nil
	}
	return WriteJSON(s.runtimeReferencesPath(), kept)
}
