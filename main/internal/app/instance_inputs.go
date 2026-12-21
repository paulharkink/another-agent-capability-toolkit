package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/catalog"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/state"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/vault"
	"strings"
)

// Vault fields are text. Decode only fields declared as lists; scalar strings
// may legitimately contain text that looks like JSON.
func decodeVaultLists(p catalog.Package, values map[string]any) error {
	for _, input := range p.Inputs {
		if !vaultBackedInput(input) || !(input.Multiple || input.Type == "multichoice" || input.Type == "multiple-choice") {
			continue
		}
		text, ok := values[input.Name].(string)
		if !ok {
			continue
		}
		var decoded []any
		decoder := json.NewDecoder(strings.NewReader(text))
		decoder.UseNumber()
		if err := decoder.Decode(&decoded); err != nil || decoded == nil || !json.Valid([]byte(text)) {
			return fmt.Errorf("invalid Vault list for input %s", input.Name)
		}
		values[input.Name] = decoded
	}
	return nil
}

func withoutTargetInstanceInputs(p catalog.Package, raw map[string]any) map[string]any {
	if p.InstanceMapping() != "shared" {
		return raw
	}
	var clone func(map[string]any) map[string]any
	clone = func(source map[string]any) map[string]any {
		copy := make(map[string]any, len(source))
		for key, value := range source {
			if nested, ok := value.(map[string]any); ok {
				copy[key] = clone(nested)
			} else {
				copy[key] = value
			}
		}
		return copy
	}
	filtered := clone(raw)
	removePath := func(path string) {
		if path == "" {
			return
		}
		delete(filtered, path)
		parts := strings.Split(path, ".")
		current := filtered
		for _, part := range parts[:len(parts)-1] {
			next, ok := current[part].(map[string]any)
			if !ok {
				return
			}
			current = next
		}
		delete(current, parts[len(parts)-1])
	}
	for _, input := range p.Inputs {
		if input.Scope != "instance" {
			continue
		}
		delete(filtered, input.Name)
		if inputs, ok := filtered["inputs"].(map[string]any); ok {
			delete(inputs, input.Name)
		}
		removePath(input.ConfigKey)
	}
	return filtered
}

func sharedInputKey(key state.Key) state.Key {
	return key.Parent()
}

func (s *Service) recordInstanceSelection(key state.Key, local bool, items, destinations []string, useDefaults bool) error {
	if key.Target != "" && local {
		if err := s.Store.RecordInstance(state.InstanceRecord{Key: key, Name: key.Target, Local: true}); err != nil {
			return err
		}
	}
	return s.Store.RecordInstance(state.InstanceRecord{
		Key: key.Parent(), Name: key.Instance, Local: local,
		Selection: &state.InstanceSelection{ItemIDs: items, DestinationIDs: destinations, DefaultSelection: useDefaults},
	})
}

func (s *Service) instanceAnswers(p catalog.Package, key state.Key, targetAnswers map[string]any) (map[string]any, error) {
	if p.InstanceMapping() != "shared" {
		return targetAnswers, nil
	}
	instanceAnswers, err := s.Store.Answers(sharedInputKey(key))
	if err != nil {
		return nil, err
	}
	for _, input := range p.Inputs {
		if input.Scope == "instance" {
			delete(targetAnswers, input.Name)
			if value, ok := instanceAnswers[input.Name]; ok {
				targetAnswers[input.Name] = value
			}
		}
	}
	return targetAnswers, nil
}

func (s *Service) instanceSecrets(p catalog.Package, key state.Key, targetSecrets map[string]any) (map[string]any, error) {
	if p.ID == "cluster-inspector" {
		// The managed kubeconfig shares the target entry, but the kubeconfig
		// input shown in the form is a source file path.
		delete(targetSecrets, vault.ClusterInspectorCredentialField)
	}
	if p.InstanceMapping() != "shared" || key.Target == "" {
		return targetSecrets, nil
	}
	instanceKey := sharedInputKey(key)
	bindings, err := s.Store.VaultInputBindings(instanceKey)
	if err != nil {
		return nil, err
	}
	bindings, _, err = resolveVaultInputBindings(instanceKey, p, bindings)
	if err != nil {
		return nil, err
	}
	instanceSecrets, err := s.Store.SecretInputsWithBindings(instanceKey, bindings)
	if err != nil {
		return nil, err
	}
	for _, input := range p.Inputs {
		if input.Scope == "instance" && vaultBackedInput(input) {
			delete(targetSecrets, input.Name)
			if value, ok := instanceSecrets[input.Name]; ok {
				targetSecrets[input.Name] = value
			}
		}
	}
	return targetSecrets, nil
}

func (s *Service) saveScopedSecrets(p catalog.Package, key state.Key, values map[string]any, resets []string) error {
	if p.InstanceMapping() != "shared" || key.Target == "" {
		return s.Store.SaveSecretInputs(key, values, resets)
	}
	instanceNames := map[string]bool{}
	for _, input := range p.Inputs {
		if input.Scope == "instance" && vaultBackedInput(input) {
			instanceNames[input.Name] = true
		}
	}
	instanceValues, targetValues := map[string]any{}, map[string]any{}
	instanceResets, targetResets := []string{}, []string{}
	for name, value := range values {
		if instanceNames[name] {
			instanceValues[name] = value
		} else {
			targetValues[name] = value
		}
	}
	for _, name := range resets {
		if instanceNames[name] {
			instanceResets = append(instanceResets, name)
		} else {
			targetResets = append(targetResets, name)
		}
	}
	instanceKey := sharedInputKey(key)
	previous, err := s.Store.SecretInputs(instanceKey)
	if err != nil {
		return err
	}
	if err := s.Store.SaveSecretInputs(instanceKey, instanceValues, instanceResets); err != nil {
		return err
	}
	if err := s.Store.SaveSecretInputs(key, targetValues, targetResets); err != nil {
		restore := map[string]any{}
		clear := []string{}
		affected := map[string]bool{}
		for name := range instanceValues {
			affected[name] = true
		}
		for _, name := range instanceResets {
			affected[name] = true
		}
		for name := range affected {
			if value, ok := previous[name]; ok {
				restore[name] = value
			} else {
				clear = append(clear, name)
			}
		}
		if rollbackErr := s.Store.SaveSecretInputs(instanceKey, restore, clear); rollbackErr != nil {
			return errors.Join(err, fmt.Errorf("restore instance secrets: %w", rollbackErr))
		}
		return err
	}
	return nil
}

func (s *Service) saveScopedAnswers(p catalog.Package, key state.Key, values map[string]any, groups map[string]string) error {
	if p.InstanceMapping() != "shared" || key.Target == "" {
		return s.Store.SaveAnswersWithActiveInputGroups(key, values, groups)
	}
	instanceValues := map[string]any{}
	targetValues := map[string]any{}
	instanceNames := map[string]bool{}
	for _, input := range p.Inputs {
		if input.Scope == "instance" {
			instanceNames[input.Name] = true
		}
	}
	for name, value := range values {
		if instanceNames[name] {
			instanceValues[name] = value
		} else {
			targetValues[name] = value
		}
	}
	if len(instanceNames) > 0 {
		previous, err := s.Store.Answers(sharedInputKey(key))
		if err != nil {
			return err
		}
		if err := s.Store.SaveAnswers(sharedInputKey(key), instanceValues); err != nil {
			return err
		}
		if err := s.Store.SaveAnswersWithActiveInputGroups(key, targetValues, groups); err != nil {
			if rollbackErr := s.Store.SaveAnswers(sharedInputKey(key), previous); rollbackErr != nil {
				return errors.Join(err, fmt.Errorf("restore instance inputs: %w", rollbackErr))
			}
			return err
		}
		return nil
	}
	return s.Store.SaveAnswersWithActiveInputGroups(key, targetValues, groups)
}
