package app

import (
	"context"
	"errors"
	"fmt"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/catalog"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/config"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/mcp"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/state"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/viewmodel"
	"maps"
	"slices"
	"strings"
)

func (s *Service) refreshRunningVaultAccess(ctx context.Context, p catalog.Package, key state.Key, previous map[string]state.VaultInputBinding) error {
	if !p.HasMCP() {
		return nil
	}
	updateAccess := slices.ContainsFunc(p.Inputs, func(input catalog.Input) bool {
		return input.Shared || input.PrivateVaultFallback != nil
	})
	for _, binding := range previous {
		updateAccess = updateAccess || binding.RequestedSharedPath != "" || binding.PackMapping
	}
	if !updateAccess {
		return nil
	}
	instances, err := s.Options.Runtime.List(ctx)
	if err != nil {
		return err
	}
	for _, definition := range p.MCPDefinitions() {
		if len(definition.VaultSecretEnvInputs) == 0 && definition.BrowserController == nil && p.InstanceMapping() != "shared" {
			continue
		}
		child := mcpDefinitionKey(key, p, definition)
		for _, runtime := range instances {
			if runtime.Key != child || runtime.Status != "running" || runtime.Ownership != "local" {
				continue
			}
			updater, ok := s.Options.Runtime.(interface {
				UpdateVaultAccess(context.Context, state.Key, [][]string, map[string]string) error
			})
			if !ok {
				return errors.New("running runtime cannot update its Vault permissions")
			}
			names := []string{}
			for _, input := range p.Inputs {
				if vaultBackedInput(input) {
					names = append(names, input.Name)
				}
			}
			entries, paths, err := s.Store.VaultEntriesForInputs(key, names)
			if p.ID == "cluster-inspector" {
				entries, paths, err = s.clusterInspectorVaultAccess(key)
			}
			if err != nil {
				return err
			}
			var sharedTargets []mcp.SharedTarget
			if p.InstanceMapping() == "shared" {
				selected := p
				selected.MCP = &definition
				targets, err := s.sharedTargetSpecs(selected)
				if err != nil {
					return err
				}
				sharedTargets = targets
				entries, paths, err = s.sharedTargetVaultEntries(p, key, targets)
				if err != nil {
					return err
				}
			}
			if err := updater.UpdateVaultAccess(ctx, child, entries, paths); err != nil {
				return err
			}
			if sharedTargets != nil {
				if err := s.updateSharedTargetConfigReferences(child, sharedTargets); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (s *Service) snapshotVaultBindings(p catalog.Package, key state.Key) (map[state.Key]map[string]state.VaultInputBinding, error) {
	keys := []state.Key{key}
	if p.InstanceMapping() == "shared" && !key.SharedInstance {
		keys = append(keys, sharedInputKey(key))
	}
	snapshot := make(map[state.Key]map[string]state.VaultInputBinding, len(keys))
	for _, k := range keys {
		bindings, err := s.Store.VaultInputBindings(k)
		if err != nil {
			return nil, err
		}
		snapshot[k] = bindings
	}
	return snapshot, nil
}

func (s *Service) restoreVaultBindings(snapshot map[state.Key]map[string]state.VaultInputBinding) error {
	var result error
	for key, bindings := range snapshot {
		result = errors.Join(result, s.Store.SaveVaultInputBindings(key, bindings))
	}
	return result
}

func (s *Service) vaultBindingsChanged(snapshot map[state.Key]map[string]state.VaultInputBinding) (bool, error) {
	for key, bindings := range snapshot {
		current, err := s.Store.VaultInputBindings(key)
		if err != nil {
			return false, err
		}
		if !maps.Equal(bindings, current) {
			return true, nil
		}
	}
	return false, nil
}

// ensurePrivateVaultBindings persists the concrete private references used by
// an instance. Existing decisions remain attached to that instance.
func (s *Service) ensurePrivateVaultBindings(key state.Key, p catalog.Package, choices ...map[string]viewmodel.SharedInputApproval) error {
	keys := []state.Key{key}
	if p.InstanceMapping() == "shared" && !key.SharedInstance {
		keys = append(keys, sharedInputKey(key))
	}
	for _, current := range keys {
		bindings, err := s.Store.VaultInputBindings(current)
		if err != nil {
			return err
		}
		bindings, changed, err := resolveVaultInputBindings(current, p, bindings, choices...)
		if err != nil {
			return err
		}
		if changed {
			if err := s.Store.SaveVaultInputBindings(current, bindings); err != nil {
				return err
			}
		}
	}
	return nil
}

func resolveVaultInputBindings(key state.Key, p catalog.Package, bindings map[string]state.VaultInputBinding, choices ...map[string]viewmodel.SharedInputApproval) (map[string]state.VaultInputBinding, bool, error) {
	changed := false
	type sharedInput struct {
		name, privatePath, sharedPath string
		packMapping                   bool
	}
	groups := map[string][]sharedInput{}
	for _, input := range p.Inputs {
		if p.InstanceMapping() == "shared" && (input.Scope == "instance") != key.SharedInstance {
			continue
		}
		previous, exists := bindings[input.Name]
		if !vaultBackedInput(input) {
			if previous.PackMapping {
				delete(bindings, input.Name)
				changed = true
			}
			continue
		}
		packMapping := input.PrivateVaultFallback != nil
		name := key.Target
		if key.SharedInstance {
			name = p.ID
		}
		if input.Shared {
			privatePath, err := config.ResolveVaultInputPath(p.ID, name, input, true, false)
			if err != nil {
				return nil, false, invalid(err)
			}
			sharedPath, err := config.ResolveVaultInputPath(p.ID, name, input, true, true)
			if err != nil {
				return nil, false, invalid(err)
			}
			entry := sharedPath[:strings.LastIndex(sharedPath, "/")]
			groups[entry] = append(groups[entry], sharedInput{input.Name, privatePath, sharedPath, packMapping})
			continue
		}
		if exists && !packMapping && !previous.PackMapping && previous.RequestedSharedPath == "" {
			continue
		}
		path, err := config.ResolveVaultInputPath(p.ID, name, input, false, false)
		if err != nil {
			return nil, false, invalid(err)
		}
		binding := state.VaultInputBinding{Path: path, PackMapping: packMapping}
		if !exists || previous != binding {
			bindings[input.Name] = binding
			changed = true
		}
	}
	for _, inputs := range groups {
		var selected *bool
		allPreviouslyApproved := true
		for _, input := range inputs {
			previous, exists := bindings[input.name]
			if !exists || !previous.SharedApproved || previous.RequestedSharedPath != input.sharedPath {
				allPreviouslyApproved = false
			}
			if len(choices) == 0 {
				continue
			}
			choice, exists := choices[0][input.name]
			if !exists {
				continue
			}
			if choice.Path != input.sharedPath {
				return nil, false, invalid(fmt.Errorf("shared path for %s changed; review its access choice", input.name))
			}
			if selected != nil && *selected != choice.Allowed {
				return nil, false, invalid(errors.New("shared inputs in the same entry must have the same access choice"))
			}
			value := choice.Allowed
			selected = &value
		}
		allowed := allPreviouslyApproved
		if selected != nil {
			allowed = *selected
		}
		for _, input := range inputs {
			binding := state.VaultInputBinding{
				Path: input.privatePath, RequestedSharedPath: input.sharedPath,
				SharedApproved: allowed, PackMapping: input.packMapping,
			}
			if allowed {
				binding.Path = input.sharedPath
			}
			if bindings[input.name] != binding {
				bindings[input.name] = binding
				changed = true
			}
		}
	}
	return bindings, changed, nil
}

func vaultBackedInput(input catalog.Input) bool {
	return input.Type == "secret" || input.Shared || input.VaultPath != ""
}
