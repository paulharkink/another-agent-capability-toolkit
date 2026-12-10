package app

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/catalog"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/mcp"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/vault"
)

// runMCPAction keeps Inspector's credential IPC between the manager and its
// trusted auth helper. The credential never enters the public action result.
func (s *Service) runMCPAction(ctx context.Context, runner *mcp.ActionRunner, p catalog.Package, req mcp.ActionRequest) (mcp.ActionResult, error) {
	if p.ID != "cluster-inspector" || (req.Action != "authenticate" && req.Action != "prepare") {
		return runner.Run(ctx, p, req)
	}
	backend := s.Store.ConfiguredSecretBackend()
	if backend == nil {
		return mcp.ActionResult{}, errors.New("unlock the AACT vault to manage Cluster Inspector credentials")
	}
	key, err := s.Store.ResolveInstanceKey(req.Instance.Ref.PackID, p.ID, req.Instance.Ref.Name)
	if err != nil {
		return mcp.ActionResult{}, err
	}
	credential, found, err := backend.Get(key.ID(), vault.ClusterInspectorCredentialName)
	if err != nil {
		return mcp.ActionResult{}, errors.New("could not read Cluster Inspector credentials from the vault")
	}
	defer clear(credential)
	if found {
		req.ManagedCredential = credential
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
		if err := backend.Put(key.ID(), vault.ClusterInspectorCredentialName, updated); err != nil {
			return mcp.ActionResult{}, errors.New("could not save Cluster Inspector credentials in the vault")
		}
		found = true
	}
	if !found {
		return mcp.ActionResult{}, errors.New("Cluster Inspector authentication did not provide a managed kubeconfig")
	}
	return result, nil
}
