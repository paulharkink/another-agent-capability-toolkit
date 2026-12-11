package config

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/catalog"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/expressions"
)

// ResolveVaultInputPath resolves an input's field path under its enforced root.
func ResolveVaultInputPath(capability, target string, input catalog.Input, shared, approved bool) (string, error) {
	if !ValidInstanceName(capability) || capability == "shared" || !ValidInstanceName(target) {
		return "", errors.New("invalid capability or target for vault path")
	}
	if approved && !shared {
		return "", errors.New("private input cannot grant shared access")
	}
	relative := input.VaultPath
	if shared && !approved && input.PrivateVaultFallback != nil {
		relative = *input.PrivateVaultFallback
	}
	if relative == "" {
		kind := "target"
		if input.Scope == "instance" {
			kind = "instance"
		}
		relative = kind + "/" + target + "/" + input.Name
	}
	resolved, err := expressions.Evaluate(relative, map[string]any{"target": target}, "package.toml", "vault_path")
	if err != nil {
		return "", err
	}
	relative, ok := resolved.(string)
	if !ok || strings.Contains(relative, `\`) {
		return "", errors.New("vault path must be a relative path")
	}
	parts := strings.Split(relative, "/")
	if len(parts) < 2 {
		return "", errors.New("vault path must identify an entry and a field")
	}
	for _, part := range parts {
		if part == "" || part == "." || part == ".." || strings.ContainsRune(part, '\x00') {
			return "", fmt.Errorf("invalid vault path %q", relative)
		}
	}
	if parts[len(parts)-1] == "Title" {
		return "", errors.New("vault field cannot replace an entry title")
	}
	root := capability
	if shared && approved {
		root = "shared"
	}
	return root + "/" + relative, nil
}

type vaultInputMapping struct {
	path   string
	shared bool
}

func parseVaultInputMappings(raw map[string]any, file string, pkg catalog.Package, target string) (map[string]vaultInputMapping, error) {
	settings, _ := raw["aact"].(map[string]any)
	mappings := make(map[string]vaultInputMapping)
	for _, section := range []string{"private_inputs", "shared_inputs"} {
		value, present := settings[section]
		if !present {
			continue
		}
		inputs, ok := value.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%s: aact.%s must map input names to Vault paths", file, section)
		}
		shared := section == "shared_inputs"
		for name, value := range inputs {
			prefix := fmt.Sprintf("%s: aact.%s.%s", file, section, name)
			if _, duplicate := mappings[name]; duplicate {
				return nil, fmt.Errorf("%s: input is mapped in both private_inputs and shared_inputs", prefix)
			}
			index := slices.IndexFunc(pkg.Inputs, func(input catalog.Input) bool { return input.Name == name })
			if index < 0 {
				return nil, fmt.Errorf("%s: undeclared input", prefix)
			}
			input := pkg.Inputs[index]
			if pkg.InstanceMapping() == "shared" && input.Scope == "instance" {
				return nil, fmt.Errorf("%s: a target cannot set the Vault path of a shared instance input", prefix)
			}
			path, ok := value.(string)
			if !ok || path == "" {
				return nil, fmt.Errorf("%s: expected a relative Vault field path", prefix)
			}
			input.VaultPath = path
			resolved, err := ResolveVaultInputPath(pkg.ID, target, input, shared, shared)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", prefix, err)
			}
			_, relative, _ := strings.Cut(resolved, "/")
			mappings[name] = vaultInputMapping{path: relative, shared: shared}
		}
		delete(settings, section)
	}
	if len(mappings) > 0 && len(settings) == 0 {
		delete(raw, "aact")
	}
	return mappings, nil
}

// WithVaultInputMappings applies this target's Pack choices to a copy of the
// Capability's inputs. The original Capability remains usable by other targets.
func (i Instance) WithVaultInputMappings(pkg catalog.Package) catalog.Package {
	if len(i.vaultInputMappings) == 0 {
		return pkg
	}
	pkg.Inputs = slices.Clone(pkg.Inputs)
	for index := range pkg.Inputs {
		input := &pkg.Inputs[index]
		mapping, exists := i.vaultInputMappings[input.Name]
		if !exists {
			continue
		}
		if input.PrivateVaultFallback == nil {
			fallback := input.VaultPath
			input.PrivateVaultFallback = &fallback
		}
		input.Shared, input.VaultPath = mapping.shared, mapping.path
	}
	return pkg
}
