package app

import (
	"context"
	"errors"
	"fmt"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/config"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/mcp"
)

type upgradeReplacementKey struct{}

// RuntimeUpgradeAttention indicates that replacement started, but a follow-up
// check or agent-registration refresh still needs attention.
type RuntimeUpgradeAttention struct{ Err error }

func (e *RuntimeUpgradeAttention) Error() string {
	return "replacement is running, but needs attention: " + e.Err.Error()
}
func (e *RuntimeUpgradeAttention) Unwrap() error { return e.Err }

// RestartRunningAfterUpgrade replaces only the exact locally owned runtimes
// captured before the upgrade. Other installations and subsequently stopped
// or replaced instances are never taken over.
func (s *Service) RestartRunningAfterUpgrade(ctx context.Context, captured []mcp.Instance, report func(mcp.Instance, error)) error {
	var failures []error
	for _, original := range captured {
		err := s.Store.WithLock(ctx, func() error {
			ctx = context.WithValue(ctx, instanceOperationLockKey{}, s.Store)
			current, err := s.Options.Runtime.List(ctx)
			if err != nil {
				return fmt.Errorf("inspect running MCPs: %w", err)
			}
			found := false
			for _, item := range current {
				if item.ID == original.ID && item.Key == original.Key && item.Status == "running" && item.Ownership == "local" {
					found = true
					break
				}
			}
			if !found {
				return errors.New("instance is no longer the same locally owned running container")
			}
			svc, err := s.forSourceWithBundle(original.Key.Source, true)
			if err != nil {
				return err
			}
			ref := config.InstanceRef{PackID: original.Key.Source, CapabilityID: original.Key.Package, Name: original.Key.Target}
			pkg, _, key, err := svc.loadInstance(ref)
			if err != nil {
				return err
			}
			mcpName := original.Key.MCPDefinition
			if mcpName == "" {
				mcpName = original.Key.MCP
			}
			definition, err := selectMCPProfile(pkg, mcpName)
			if err != nil {
				return err
			}
			if mcpDefinitionKey(key, pkg, definition) != original.Key {
				return errors.New("instance identity no longer matches its saved capability")
			}
			ctx = context.WithValue(ctx, upgradeReplacementKey{}, original.ID)
			result, err := svc.RunInstanceMCP(ctx, "start", InstanceRequest{Ref: ref}, mcpName)
			if err != nil {
				for _, instance := range result.Instances {
					if instance.Status == "running" && instance.ID != original.ID {
						return &RuntimeUpgradeAttention{Err: err}
					}
				}
				return fmt.Errorf("start replacement: %w", err)
			}
			return nil
		})
		if report != nil {
			report(original, err)
		}
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", original.Name, err))
		}
	}
	return errors.Join(failures...)
}
