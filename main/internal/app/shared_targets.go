package app

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/catalog"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/config"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/mcp"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/state"
)

// sharedTargetSpecs resolves each target in its own existing input namespace.
// Secret values are deliberately excluded from the runtime configuration.
func (s *Service) sharedTargetSpecs(p catalog.Package) ([]mcp.SharedTarget, error) {
	definition, err := s.packageByID(p.ID)
	if err != nil {
		return nil, err
	}
	targets, err := s.instancesForCapability(p.ID)
	if err != nil {
		return nil, err
	}
	result := make([]mcp.SharedTarget, 0, len(targets))
	for _, target := range targets {
		if definition.TargetNameReserved(target.Ref.Name) {
			return nil, fmt.Errorf("target name %q is reserved by capability %q", target.Ref.Name, definition.ID)
		}
		key, err := s.localTargetKey(definition, target.Ref)
		if err != nil {
			return nil, err
		}
		targetDefinition := target.WithVaultInputMappings(definition)
		if err := s.ensurePrivateVaultBindings(key, targetDefinition); err != nil {
			return nil, err
		}
		resolved, _, values, _, err := s.instanceValues(targetDefinition, target, key, InstanceRequest{})
		if err != nil {
			return nil, fmt.Errorf("target %q: %w", target.Ref.Name, err)
		}
		item := mcp.SharedTarget{Name: target.Ref.Name, Inputs: map[string]any{}}
		for _, input := range resolved.Inputs {
			if input.Scope == "instance" {
				continue
			}
			if !vaultBackedInput(input) {
				if value, ok := values[input.Name]; ok {
					item.Inputs[input.Name] = value
				}
			}
		}
		bindings, err := s.Store.VaultInputBindings(key)
		if err != nil {
			return nil, err
		}
		for _, input := range resolved.Inputs {
			if input.Scope == "instance" {
				continue
			}
			if !vaultBackedInput(input) {
				continue
			}
			if input.Type == "secret" {
				value, present := values[input.Name].(string)
				if !present || strings.TrimSpace(value) == "" {
					continue
				}
			}
			if binding, exists := bindings[input.Name]; exists {
				if item.VaultInputPaths == nil {
					item.VaultInputPaths = map[string]string{}
				}
				item.VaultInputPaths[input.Name] = binding.Path
			}
		}
		for env, input := range p.MCP.VaultSecretEnvInputs {
			if value, ok := values[input].(string); ok && strings.TrimSpace(value) != "" {
				if item.VaultSecretInputs == nil {
					item.VaultSecretInputs = map[string]string{}
				}
				item.VaultSecretInputs[env] = input
			}
		}
		if len(item.VaultSecretInputs) > 0 {
			item.VaultNamespaceID = key.ID()
			item.VaultSecretRevision, err = s.Store.SecretInputsRevision(key)
			if err != nil {
				return nil, err
			}
		}
		result = append(result, item)
	}
	return result, nil
}

func (s *Service) sharedTargetVaultEntries(p catalog.Package, key state.Key, targets []mcp.SharedTarget) ([][]string, map[string]string, error) {
	unique := map[string][]string{}
	for _, target := range targets {
		key, err := s.localTargetKey(p, config.InstanceRef{PackID: s.Source.ID, CapabilityID: p.ID, Name: target.Name})
		if err != nil {
			return nil, nil, err
		}
		names := make([]string, 0, len(target.VaultInputPaths))
		for name := range target.VaultInputPaths {
			names = append(names, name)
		}
		entries, _, err := s.Store.VaultEntriesForInputs(key, names)
		if err != nil {
			return nil, nil, err
		}
		for _, entry := range entries {
			unique[strings.Join(entry, "/")] = entry
		}
	}
	instanceNames := []string{}
	for _, input := range p.Inputs {
		if input.Scope == "instance" && vaultBackedInput(input) {
			instanceNames = append(instanceNames, input.Name)
		}
	}
	instanceEntries, paths, err := s.Store.VaultEntriesForInputs(sharedInputKey(key), instanceNames)
	if err != nil {
		return nil, nil, err
	}
	for _, entry := range instanceEntries {
		unique[strings.Join(entry, "/")] = entry
	}
	keys := make([]string, 0, len(unique))
	for key := range unique {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	entries := make([][]string, 0, len(keys))
	for _, key := range keys {
		entries = append(entries, unique[key])
	}
	return entries, paths, nil
}

type sharedTargetConfig struct {
	Name            string            `json:"name"`
	Inputs          map[string]any    `json:"inputs"`
	VaultInputPaths map[string]string `json:"vault_input_paths,omitempty"`
}
type sharedRuntimeConfig struct {
	Targets []sharedTargetConfig `json:"targets"`
}

func (s *Service) sharedTargetConfigMount(key state.Key, targets []mcp.SharedTarget) (mcp.Mount, error) {
	configuration := sharedRuntimeConfig{Targets: make([]sharedTargetConfig, 0, len(targets))}
	for _, target := range targets {
		configuration.Targets = append(configuration.Targets, sharedTargetConfig{target.Name, target.Inputs, target.VaultInputPaths})
	}
	data, err := json.Marshal(configuration)
	if err != nil {
		return mcp.Mount{}, err
	}
	directory := filepath.Join(s.Store.KeyDir(key), "runtime-config")
	// The host must be able to replace this file on Windows, where mode 0444
	// sets the read-only attribute and prevents atomic replacement. The parent
	// directory is private, and the container receives a read-only mount.
	if err := writeSharedTargetConfig(filepath.Join(directory, "targets.json"), data); err != nil {
		return mcp.Mount{}, err
	}
	return mcp.Mount{Source: directory, Destination: "/run/aact-config", ReadOnly: true}, nil
}

// updateSharedTargetConfigReferences changes only live access paths; ordinary
// input changes retain their existing apply-on-start behavior.
func (s *Service) updateSharedTargetConfigReferences(key state.Key, targets []mcp.SharedTarget) error {
	path := filepath.Join(s.Store.KeyDir(key), "runtime-config", "targets.json")
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var existing sharedRuntimeConfig
	if err := json.Unmarshal(data, &existing); err != nil {
		return err
	}
	current := map[string]mcp.SharedTarget{}
	for _, target := range targets {
		current[target.Name] = target
	}
	for i := range existing.Targets {
		if target, ok := current[existing.Targets[i].Name]; ok {
			existing.Targets[i].VaultInputPaths = target.VaultInputPaths
		}
	}
	data, err = json.Marshal(existing)
	if err != nil {
		return err
	}
	return writeSharedTargetConfig(path, data)
}

func writeSharedTargetConfig(path string, data []byte) error {
	// An existing file from an earlier version may still carry Windows'
	// read-only attribute; clear it before replacing that file atomically.
	if runtime.GOOS == "windows" {
		if err := os.Chmod(path, 0644); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return state.WriteAtomic(path, data, 0644)
}
