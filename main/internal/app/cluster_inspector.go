package app

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/catalog"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/mcp"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/state"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/vault"
)

// runMCPAction keeps Inspector's credential IPC between the manager and its
// trusted auth helper. The credential never enters the public action result.
func (s *Service) runMCPAction(ctx context.Context, runner *mcp.ActionRunner, p catalog.Package, req mcp.ActionRequest) (mcp.ActionResult, error) {
	if p.ID != "cluster-inspector" || (req.Action != "authenticate" && req.Action != "prepare") {
		return runner.Run(ctx, p, req)
	}
	backend, ok := s.Store.ConfiguredSecretBackend().(*vault.Store)
	if !ok {
		return mcp.ActionResult{}, errors.New("unlock the AACT vault to manage Cluster Inspector credentials")
	}
	key, err := s.Store.ResolveInstanceKey(req.Instance.Ref.PackID, p.ID, req.Instance.Ref.Name)
	if err != nil {
		return mcp.ActionResult{}, err
	}
	entry := vault.ClusterInspectorCredentialEntry(key.Target)
	credential, err := readClusterInspectorCredential(backend, entry)
	if err != nil {
		return mcp.ActionResult{}, errors.New("could not read Cluster Inspector credentials from the vault")
	}
	found := credential != ""
	if found {
		req.ManagedCredential = []byte(credential)
		defer clear(req.ManagedCredential)
	}
	result, err := runner.Run(ctx, p, req)
	updated := result.ManagedCredential
	result.ManagedCredential = nil
	defer clear(updated)
	if err != nil || result.AuthRequired {
		return result, err
	}
	if len(updated) > 0 {
		var managed struct {
			Mode       string          `json:"mode"`
			Kubeconfig json.RawMessage `json:"kubeconfig"`
		}
		if json.Unmarshal(updated, &managed) != nil || (managed.Mode != "token" && managed.Mode != "kubeconfig" && managed.Mode != "openshift") || len(managed.Kubeconfig) == 0 || managed.Kubeconfig[0] != '{' {
			return mcp.ActionResult{}, errors.New("Cluster Inspector returned invalid managed credentials")
		}
		if req.Action == "prepare" && found {
			saved, err := backend.CompareAndReplaceEntryField(entry, vault.ClusterInspectorCredentialField, credential, string(updated))
			if err != nil {
				return mcp.ActionResult{}, errors.New("could not save Cluster Inspector credentials in the vault")
			}
			if !saved {
				return mcp.ActionResult{}, errors.New("Cluster Inspector credentials changed during preparation; retry")
			}
		} else if err := backend.SaveEntryFields(entry, map[string]any{vault.ClusterInspectorCredentialField: string(updated)}, nil); err != nil {
			return mcp.ActionResult{}, errors.New("could not save Cluster Inspector credentials in the vault")
		}
		found = true
	}
	if !found {
		return mcp.ActionResult{}, errors.New("Cluster Inspector authentication did not provide a managed kubeconfig")
	}
	return result, nil
}

func readClusterInspectorCredential(backend *vault.Store, entry []string) (string, error) {
	fields, err := backend.EntryFields(entry)
	if err != nil {
		return "", err
	}
	credential, _ := fields[vault.ClusterInspectorCredentialField].(string)
	return credential, nil
}

func (s *Service) clusterInspectorVaultAccess(key state.Key) ([][]string, map[string]string, error) {
	entries, paths, err := s.Store.VaultEntriesForInputs(key, []string{"password"})
	if err != nil {
		return nil, nil, err
	}
	entry := vault.ClusterInspectorCredentialEntry(key.Target)
	if !slices.ContainsFunc(entries, func(path []string) bool { return slices.Equal(path, entry) }) {
		entries = append(entries, entry)
	}
	paths[vault.ClusterInspectorCredentialName] = strings.Join(append(entry, vault.ClusterInspectorCredentialField), "/")
	return entries, paths, nil
}
