package config

import (
	"errors"
	"fmt"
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
