package mcp

import (
	"context"
	"encoding/hex"
	"strconv"
	"strings"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/state"
)

// IdentityMigrationObservations captures exact running and stopped Docker
// containers for the one-time instance identity migration. Only this migration
// path decodes the previous Docker identity labels.
func (r *Runtime) IdentityMigrationObservations(ctx context.Context) ([]state.IdentityMigrationRuntime, error) {
	output, err := r.run(ctx, []string{"ps", "--all", "--filter", "label=aact.managed=1", "--format", "{{.ID}}"})
	if err != nil {
		return nil, err
	}
	var observations []state.IdentityMigrationRuntime
	for _, id := range strings.Fields(string(output)) {
		container, err := r.inspect(ctx, id)
		if isDockerNotFound(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		labels := container.Config.Labels
		if labels["aact.managed"] != "1" {
			continue
		}
		if current, ok := instance(container); ok {
			observations = append(observations, state.IdentityMigrationRuntime{
				Running: container.State.Running,
				Reference: state.RuntimeReference{
					Key: current.Key, ContainerID: current.ID, OwnerID: current.OwnerID,
					RegistrationName: current.RegistrationName, URL: current.URL, RuntimeShared: current.RuntimeShared,
					ConfiguredHostPort: current.ConfiguredHostPort, VaultNamespace: labels["aact.vault_namespace"],
				},
			})
			continue
		}
		if labels["aact.metadata_version"] != "" {
			continue
		}
		definition := labels["aact.mcp_definition"]
		if definition == "" {
			definition = labels["aact.profile"]
		}
		legacy := state.LegacyIdentityKey{
			Source: labels["aact.source"], Package: labels["aact.package"], Environment: labels["aact.environment"],
			Target: labels["aact.target"], MCP: labels["aact.mcp"], MCPDefinition: definition,
			SharedInstance: labels["aact.shared_instance"] == "1",
		}
		if legacy.Source == "" || legacy.Package == "" || (legacy.Target == "") != legacy.SharedInstance ||
			labels["aact.key"] != legacy.ID() {
			continue
		}
		owner := labels["aact.owner"]
		if owner != "" {
			decoded, err := hex.DecodeString(owner)
			if err != nil || len(decoded) != 16 {
				continue
			}
		}
		configuredPort, _ := strconv.Atoi(labels["aact.configured_host_port"])
		observed := withDockerObservation(container, Instance{
			URL: labels["aact.url"], RegistrationName: labels["aact.registration_name"], ConfiguredHostPort: configuredPort,
		})
		observations = append(observations, state.IdentityMigrationRuntime{
			LegacyKey: &legacy, Running: container.State.Running,
			Reference: state.RuntimeReference{
				Key: state.Key{MCPDefinition: definition}, ContainerID: observed.ID, OwnerID: owner,
				RegistrationName: observed.RegistrationName, URL: observed.URL, ConfiguredHostPort: observed.ConfiguredHostPort,
				VaultNamespace: labels["aact.vault_namespace"],
			},
		})
	}
	return observations, nil
}
