package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/app"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/config"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/mcp"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/state"
)

func migrateInstanceIdentities(ctx context.Context, store *state.Store, source config.Source, bundle string, out io.Writer) error {
	done, err := store.IdentitiesMigrated()
	if err != nil || done {
		return err
	}
	service := app.New(source, store, appOptions(out, bundle, false))
	capabilities, err := service.IdentityMigrationCapabilities()
	if err != nil {
		return err
	}
	observed, err := mcp.NewDockerRuntime(store).IdentityMigrationObservations(ctx)
	if err != nil {
		hasRuntimes, ledgerErr := store.LegacyRuntimeRecordsExist()
		if ledgerErr != nil {
			return ledgerErr
		}
		if hasRuntimes {
			return fmt.Errorf("inspect existing Docker runtimes before identity migration: %w", err)
		}
		observed = nil
	}
	return store.MigrateIdentities(ctx, observed, capabilities...)
}

// captureBeforeIdentityMigration is also used by the staged installer. It
// records owned running containers without writing to the previous release's
// state. The installed release resolves their identities after the upgrade.
func captureBeforeIdentityMigration(ctx context.Context, store *state.Store, owner string) ([]mcp.Instance, error) {
	observed, err := mcp.NewDockerRuntime(store).IdentityMigrationObservations(ctx)
	if err != nil {
		hasRuntimes, ledgerErr := store.LegacyRuntimeRecordsExist()
		if ledgerErr != nil {
			return nil, ledgerErr
		}
		if hasRuntimes {
			return nil, err
		}
		return nil, nil
	}
	var captured []mcp.Instance
	for _, item := range observed {
		ref := item.Reference
		if !item.Running || ref.OwnerID != owner {
			continue
		}
		captured = append(captured, mcp.Instance{
			Key: ref.Key, ID: ref.ContainerID, Name: ref.RegistrationName,
			RegistrationName: ref.RegistrationName, URL: ref.URL, Status: "running",
			Ownership: "local", OwnerID: owner, RuntimeShared: ref.RuntimeShared,
			ConfiguredHostPort: ref.ConfiguredHostPort,
		})
	}
	return captured, nil
}

// decodeUpgradeCapture handles the handover from a release that captured its
// running containers before the identity migration. The exact migrated Docker
// reference must still exist and be locally owned.
func decodeUpgradeCapture(store *state.Store, captured []json.RawMessage) ([]mcp.Instance, error) {
	owner, err := store.InstallationID()
	if err != nil {
		return nil, err
	}
	refs, err := store.RuntimeReferences()
	if err != nil {
		return nil, err
	}
	instances := make([]mcp.Instance, 0, len(captured))
	for _, raw := range captured {
		var instance mcp.Instance
		if err := json.Unmarshal(raw, &instance); err != nil {
			return nil, err
		}
		if instance.Key.InstanceID == "" {
			var resolved *state.RuntimeReference
			for _, ref := range refs {
				if ref.ContainerID == instance.ID && ref.OwnerID == owner {
					copy := ref
					resolved = &copy
					break
				}
			}
			if resolved == nil {
				// The runtime may have disappeared after the old executable
				// captured it. Let the regular exact-container check report
				// this individual failure and continue the other replacements.
				instance.Key = state.Key{}
				instances = append(instances, instance)
				continue
			}
			instance.Key = resolved.Key
			instance.OwnerID = resolved.OwnerID
			instance.RuntimeShared = resolved.RuntimeShared
		}
		if instance.Ownership != "local" || instance.OwnerID != owner || instance.Key.InstanceID != state.InstanceID(owner, instance.Key.Source, instance.Key.Package, instance.Key.Instance) {
			instance.Key = state.Key{}
		}
		instances = append(instances, instance)
	}
	return instances, nil
}
