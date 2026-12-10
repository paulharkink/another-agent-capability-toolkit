package mcp

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/state"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/vault"
)

// A stopped container loses its tmpfs handoff. Reissue and deliver a scoped
// daemon credential when restoring the exact previous container.
func (r *Runtime) restoreUpgradeHandoff(ctx context.Context, key state.Key, spec RunSpec, previous dockerInfo, label string) (err error) {
	namespace := previous.Config.Labels["aact.vault_namespace"]
	if namespace == "" {
		return nil
	}
	issuer, ok := r.VaultTokenIssuer.(vault.ScopedContainerHandoffIssuer)
	if !ok {
		return errors.New("scoped vault handoff is unavailable")
	}
	names := make([]string, 0, len(spec.VaultSecretInputs))
	for _, name := range spec.VaultSecretInputs {
		names = append(names, name)
	}
	if len(names) == 0 {
		names = append(names, vault.NoPrivateInputScope)
	}
	handoff, revoke, err := issuer.IssueContainerHandoffForPrivateInputs(namespace, names)
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			err = errors.Join(err, revoke())
		}
	}()
	if binder, ok := r.VaultTokenIssuer.(vault.ContainerHandoffLabelBinder); ok {
		err = binder.BindContainerHandoffWithLabel(previous.ID, handoff.Token, label)
	} else {
		err = r.VaultTokenIssuer.BindContainerHandoff(previous.ID, handoff.Token)
	}
	if err != nil {
		return err
	}
	if previous.Config.Labels["aact.browser_auth"] == "1" {
		if spec.BrowserController == nil {
			return errors.New("previous browser configuration is no longer available")
		}
		if err = r.registerBrowserWithDaemon(key, spec, previous.ID); err != nil {
			return err
		}
	}
	var payload bytes.Buffer
	if err = vault.WriteContainerHandoff(&payload, handoff); err != nil {
		return err
	}
	defer clear(payload.Bytes())
	var diagnostics bytes.Buffer
	executor := redactingExecutor{base: r.Executor, values: []string{handoff.Token}}
	_, err = executor.Run(ctx, []string{"docker", "exec", "--interactive", previous.ID, "/run/aact-vault-handoff"}, "", payload.Bytes(), nil, func(p []byte) {
		if diagnostics.Len() < 8192 {
			diagnostics.Write(p)
		}
	})
	if err != nil {
		return fmt.Errorf("deliver restored vault handoff: %w", dockerCommandError("vault handoff", err, diagnostics.Bytes()))
	}
	committed = true
	r.vaultRevokers.Store(previous.ID, revoke)
	return nil
}
