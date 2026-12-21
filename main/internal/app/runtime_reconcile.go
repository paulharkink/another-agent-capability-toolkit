package app

import (
	"context"
	"fmt"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/catalog"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/config"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/mcp"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/state"
)

// reconcileRuntimeLedger retires successfully stopped runtime records only
// after Docker confirms the exact container is absent. Other records remain
// available for explicit recovery from the instance UI.
func (s *Service) reconcileRuntimeLedger(ctx context.Context, p catalog.Package, instances []config.Instance, observed []mcp.Instance, observationAvailable bool) error {
	return s.Store.WithLock(ctx, func() error {
		return s.reconcileRuntimeLedgerLocked(p, instances, observed, observationAvailable)
	})
}

func (s *Service) reconcileRuntimeLedgerLocked(p catalog.Package, instances []config.Instance, observed []mcp.Instance, observationAvailable bool) error {
	rows, err := s.Store.Installations()
	if err != nil {
		return err
	}
	known := make(map[state.Key]struct{}, len(instances)*len(p.MCPDefinitions()))
	for _, instance := range instances {
		base, err := s.localTargetKey(p, instance.Ref)
		if err != nil {
			// Ambiguous identity is not evidence that any row is orphaned.
			return fmt.Errorf("cannot resolve instance %q safely: %w", instance.Ref.Name, err)
		}
		for _, definition := range p.MCPDefinitions() {
			known[mcpDefinitionKey(base, p, definition)] = struct{}{}
		}
	}
	if p.InstanceMapping() == "shared" {
		parent, err := s.Store.LocalInstanceKey(s.Source.ID, p.ID, p.ID)
		if err != nil {
			return err
		}
		for _, definition := range p.MCPDefinitions() {
			known[mcpDefinitionKey(parent, p, definition)] = struct{}{}
		}
	}
	observedByID := make(map[string]bool)
	if observationAvailable {
		for _, item := range observed {
			// List includes synthetic missing rows for ledger entries that were
			// absent from the fresh Docker inventory. They are not evidence that
			// the container is still present.
			if item.ID == "" || item.Status == "missing" {
				continue
			}
			observedByID[item.ID] = true
		}
	}
	for _, row := range rows {
		if row.Component != "runtime" || row.Key.Source != s.Source.ID || row.Key.Package != p.ID {
			continue
		}
		if _, keyIsDeclared := known[row.Key]; !keyIsDeclared {
			// Keep stale undeclared records visible so the user can explicitly
			// forget them or remove the exact locally owned runtime.
			continue
		}
		if observationAvailable && !observedByID[row.SourcePath] && row.AgentID == "docker" && row.LastAction == "stop" {
			// A successful stop removes the runtime. Once a fresh Docker list
			// confirms that exact ID is absent, discard only its stale record so
			// it cannot conflict with a later replacement runtime.
			if err := s.Store.Remove(row); err != nil {
				return fmt.Errorf("remove stopped runtime metadata %q: %w", row.SourcePath, err)
			}
		}
	}
	return nil
}
