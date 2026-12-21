package app

import (
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/config"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/state"
)

// IdentityMigrationCapabilities resolves the available catalogs once during
// migration so former single-MCP keys and unrecorded presets can be identified.
func (s *Service) IdentityMigrationCapabilities() ([]state.IdentityMigrationCapability, error) {
	ids, err := s.Sources()
	if err != nil {
		return nil, err
	}
	sources := map[string]config.Source{}
	for _, id := range ids {
		svc, err := s.forSourceWithBundle(id, true)
		if err != nil {
			// An unavailable pack may still have sufficient information in the
			// legacy ledger and Docker metadata. The migration fails if it
			// cannot resolve an identity from those records.
			continue
		}
		sources[id] = svc.Source
	}
	if s.Source.ID != "" {
		sources[s.Source.ID] = s.Source
	}
	var capabilities []state.IdentityMigrationCapability
	for _, source := range sources {
		for _, p := range source.Catalog {
			capability := state.IdentityMigrationCapability{Source: source.ID, Package: p.ID, SharedTargets: p.InstanceMapping() == "shared"}
			for _, definition := range p.MCPDefinitions() {
				capability.MCPDefinitions = append(capability.MCPDefinitions, definition.Name)
			}
			instances, err := config.DiscoverInstances(source.CapabilityPack(), p.ID)
			if err != nil {
				return nil, err
			}
			for _, target := range instances {
				capability.Targets = append(capability.Targets, target.Ref.Name)
			}
			capabilities = append(capabilities, capability)
		}
	}
	return capabilities, nil
}
