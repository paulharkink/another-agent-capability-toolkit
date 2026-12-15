package polyrepo

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// Target contains non-secret connection settings and a reference to a Vault field.
type Target struct {
	Name         string
	Address      string
	PasswordPath string
}

func LoadTargets(path string) ([]Target, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, errors.New("AACT target configuration is unavailable")
	}
	defer file.Close()
	var config struct {
		Targets []struct {
			Name            string            `json:"name"`
			Inputs          map[string]any    `json:"inputs"`
			VaultInputPaths map[string]string `json:"vault_input_paths"`
		} `json:"targets"`
	}
	if err := json.NewDecoder(io.LimitReader(file, 16<<20)).Decode(&config); err != nil {
		return nil, errors.New("AACT target configuration is invalid")
	}
	seen := map[string]bool{}
	targets := make([]Target, 0, len(config.Targets))
	for _, entry := range config.Targets {
		if entry.Name == "local" {
			return nil, errors.New("target name local is reserved for this machine")
		}
		if strings.TrimSpace(entry.Name) == "" || seen[entry.Name] {
			return nil, errors.New("AACT target configuration has an empty or duplicate target name")
		}
		seen[entry.Name] = true
		address, ok := entry.Inputs["address"].(string)
		if !ok || strings.TrimSpace(address) == "" {
			return nil, fmt.Errorf("target %q has no OpenCode address", entry.Name)
		}
		if _, err := NewOpenCodeClient(address, "", nil); err != nil {
			return nil, fmt.Errorf("target %q has an invalid OpenCode address", entry.Name)
		}
		targets = append(targets, Target{Name: entry.Name, Address: address, PasswordPath: entry.VaultInputPaths["password"]})
	}
	return targets, nil
}
