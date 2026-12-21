package app

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/config"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/mcp"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/state"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/viewmodel"
)

// UIProfileLogs revalidates the selected profile's runtime immediately before
// asking the runtime for logs. A stale UI row can therefore never turn a
// not-yet-created target into a Docker logs request.
func (s *Service) UIProfileLogs(ctx context.Context, key state.Key) (string, error) {
	if err := s.requireActivePack(key.Source); err != nil {
		return "", err
	}
	source, err := s.forSource(key.Source)
	if err != nil {
		return "", err
	}
	instances, err := source.Options.Runtime.List(ctx)
	if err != nil {
		return "", fmt.Errorf("refresh runtime observation before reading logs: %w", err)
	}
	for _, instance := range instances {
		if instance.Key != key || instance.Status != "running" {
			continue
		}
		if instance.Ownership != "local" {
			return "", fmt.Errorf("refusing logs: runtime ownership is %s", instance.Ownership)
		}
		result, err := source.RunInstanceMCP(ctx, "logs", instanceRequestForStateKey(key), mcpNameForStateKey(key))
		return result.Logs, err
	}
	return "", errors.New("No MCP container has been created for this target; configure this target and start it before opening logs")
}

// UIInstanceRun performs a lifecycle action for one observed MCP child definition.
// The child key is preserved so a named MCP action never affects a sibling.
func (s *Service) UIInstanceRun(ctx context.Context, action string, key state.Key) (string, error) {
	if err := s.requireActivePack(key.Source); err != nil {
		return "", err
	}
	source, err := s.forSource(key.Source)
	if err != nil {
		return "", err
	}
	return source.runConfigurationInstance(ctx, action, instanceRequestForStateKey(key), mcpNameForStateKey(key))
}

// UIRemoveRuntimeRecord removes one exact runtime identity. A live container
// is stopped only when it is still locally owned under this exact key; stale,
// unlinked, missing, external, or otherwise unowned entries lose only their
// exact local ledger row.
func (s *Service) UIRemoveRuntimeRecord(ctx context.Context, key state.Key, runtimeID string) (string, error) {
	if runtimeID == "" {
		return "", errors.New("runtime ID is required")
	}
	if err := s.requireActivePack(key.Source); err != nil {
		return "", err
	}
	source, err := s.forSource(key.Source)
	if err != nil {
		return "", err
	}
	if err := source.rejectForeignRuntimeMutation(ctx, key); err != nil {
		return "", err
	}
	rows, err := source.Store.Installations()
	if err != nil {
		return "", err
	}
	var record *state.Installation
	for i := range rows {
		row := rows[i]
		if row.Component == "runtime" && row.AgentID == "docker" && row.Key == key && row.SourcePath == runtimeID {
			copy := row
			record = &copy
			break
		}
	}
	instances, err := source.Options.Runtime.List(ctx)
	if err != nil {
		return "", fmt.Errorf("refresh runtime observation before removing record: %w", err)
	}
	for _, instance := range instances {
		if instance.ID != runtimeID {
			continue
		}
		if instance.Key != key {
			if record == nil {
				return "", errors.New("runtime ID is observed under a different MCP key; refusing to remove it")
			}
			if err := source.Store.Remove(*record); err != nil {
				return "", fmt.Errorf("forget stale runtime record %s: %w", runtimeID, err)
			}
			return "Forgot stale runtime record " + runtimeID + "; the observed runtime was left running under its current instance key", nil
		}
		if instance.Status == "missing" {
			continue
		}
		if instance.Ownership != "local" {
			if record == nil {
				return "", fmt.Errorf("refusing to delete runtime %s: ownership is %s", runtimeID, instance.Ownership)
			}
			if err := source.Store.Remove(*record); err != nil {
				return "", fmt.Errorf("forget runtime record %s: %w", runtimeID, err)
			}
			return "Forgot runtime record " + runtimeID + "; runtime ownership is " + instance.Ownership + " and no container was removed", nil
		}
		exact, ok := source.Options.Runtime.(interface {
			StopExact(context.Context, state.Key, string) error
		})
		if !ok {
			return "", errors.New("runtime does not support exact-ID removal; record was left unchanged")
		}
		if err := exact.StopExact(ctx, key, runtimeID); err != nil {
			return "", fmt.Errorf("remove exact runtime %s: %w", runtimeID, err)
		}
		return "Removed exact AACT-owned runtime " + runtimeID, nil
	}
	if record == nil {
		return "", errors.New("exact runtime ID is no longer observed; refresh before removing it")
	}
	if err := source.Store.Remove(*record); err != nil {
		return "", fmt.Errorf("forget missing runtime %s: %w", runtimeID, err)
	}
	return "Forgot exact missing runtime record " + runtimeID + "; no container was removed", nil
}

func (s *Service) UIProfileRun(ctx context.Context, action string, key state.Key) (string, error) {
	return s.UIInstanceRun(ctx, action, key)
}

func instanceRequestForStateKey(key state.Key) InstanceRequest {
	name := key.Target
	if name == "" {
		name = key.Instance
	}
	return InstanceRequest{Ref: config.InstanceRef{PackID: key.Source, CapabilityID: key.Package, Name: name, InstanceID: key.InstanceID}, InstanceOnly: key.Target == ""}
}

func mcpNameForStateKey(key state.Key) string {
	return key.MCPDefinition
}

// UIInstanceSnapshot merges configured instances and registrations with a Docker
// observation. A Docker failure leaves configured rows and the last successful
// observation visible, marked stale.
func (s *Service) UIInstanceSnapshot(ctx context.Context) (viewmodel.InstanceSnapshot, error) {
	var snapshot viewmodel.InstanceSnapshot
	configured, err := s.Store.Instances()
	if err != nil {
		return snapshot, err
	}
	installed, err := s.Store.Installations()
	if err != nil {
		return snapshot, err
	}
	instances, observationErr := s.Options.Runtime.List(ctx)
	stale := observationErr != nil
	s.observationMu.Lock()
	if stale {
		instances = append([]mcp.Instance(nil), s.lastInstances...)
		snapshot.ObservedAt = s.lastObservedAt
		snapshot.DockerError = observationErr.Error()
	} else {
		s.lastInstances = nil
		for _, instance := range instances {
			if instance.Status != "external" {
				s.lastInstances = append(s.lastInstances, instance)
			}
		}
		s.lastObservedAt = time.Now()
		snapshot.ObservedAt = s.lastObservedAt
	}
	s.observationMu.Unlock()
	snapshot.ObservationStale = stale
	ownerID, err := s.Store.InstallationID()
	if err != nil {
		return snapshot, err
	}

	byKey := map[state.Key]*viewmodel.Instance{}
	add := func(k state.Key) *viewmodel.Instance {
		if profile := byKey[k]; profile != nil {
			return profile
		}
		profile := &viewmodel.Instance{Key: k, Name: k.Package, RuntimeStatus: "never-started", Ownership: "local"}
		if k.InstanceID != state.InstanceID(ownerID, k.Source, k.Package, k.Instance) {
			profile.RuntimeStatus, profile.Ownership = "missing", "other-aact"
		}
		if k.Source == s.Source.ID {
			for _, packageInfo := range s.Source.Catalog {
				if packageInfo.ID == k.Package {
					profileName := k.MCPDefinition
					for _, definition := range packageInfo.MCPDefinitions() {
						if (len(packageInfo.MCPs) == 0 && profileName == "") || definition.Name == profileName {
							profile.Transport = definition.Transport
							break
						}
					}
					break
				}
			}
		}
		byKey[k] = profile
		return profile
	}
	for _, record := range configured {
		profile := add(record.Key)
		if record.Name != "" {
			profile.Name = record.Name
		}
	}
	for _, row := range installed {
		if row.Component != "mcp" && row.Component != "runtime" {
			continue
		}
		profile := add(row.Key)
		if row.Component == "mcp" {
			profile.RegisteredAgents = append(profile.RegisteredAgents, row.AgentID)
			if row.Transport != "" {
				profile.Transport = row.Transport
			}
			if profile.URL == "" {
				profile.URL = row.URL
			}
		} else {
			if row.URL != "" && profile.URL == "" {
				profile.URL = row.URL
			}
			profile.LocalLastAction = row.LastAction
			profile.LocalLastActionAt = row.LastActionAt
		}
	}
	priority := map[state.Key]int{}
	running := map[state.Key]int{}
	shareable := map[state.Key]bool{}
	for _, instance := range instances {
		if instance.Ownership == "other-aact" && !instance.RuntimeShared {
			continue
		}
		if instance.Ownership == "other-aact" && instance.RuntimeShared && instance.Status == "running" {
			shareable[instance.Key] = true
		}
		profile := add(instance.Key)
		if instance.Status == "running" {
			running[instance.Key]++
		}
		if instance.Ownership == "local" && instance.LastAction != "" && !instance.LastActionAt.Before(profile.LocalLastActionAt) {
			profile.LocalLastAction = instance.LastAction
			profile.LocalLastActionAt = instance.LastActionAt
		}
		rank := 3
		switch instance.Status {
		case "running":
			rank = 4
		case "missing":
			rank = 2
		case "external":
			rank = 1
		}
		if rank < priority[instance.Key] {
			continue
		}
		priority[instance.Key] = rank
		profile.RuntimeStatus = instance.Status
		profile.Ownership = instance.Ownership
		profile.URL = instance.URL
		profile.LastAction = instance.LastAction
		profile.LastActionAt = instance.LastActionAt
		profile.ObservedAt = snapshot.ObservedAt
		profile.ObservationStale = stale
	}
	for _, profile := range byKey {
		if running[profile.Key] > 1 {
			profile.RuntimeStatus = "conflict"
			profile.Ownership = "ambiguous"
			profile.URL = ""
		}
		if stale && profile.ObservedAt.IsZero() {
			profile.RuntimeStatus = "unavailable"
			profile.ObservationStale = true
		}
		profile.CanStart = !stale && profile.Ownership == "local" && (profile.RuntimeStatus == "never-started" || profile.RuntimeStatus == "stopped" || profile.RuntimeStatus == "missing" || profile.RuntimeStatus == "exited")
		profile.CanStop = !stale && profile.Ownership == "local" && profile.RuntimeStatus == "running"
		profile.CanConfigureRegistrations = profile.URL != "" && (profile.Ownership != "other-aact" || (!stale && shareable[profile.Key]))
		if !profile.CanStart {
			switch {
			case stale:
				if strings.TrimSpace(snapshot.DockerError) != "" {
					profile.StartDisabledReason = "Docker observation failed: " + strings.TrimSpace(snapshot.DockerError)
				} else {
					profile.StartDisabledReason = "Docker observation is stale; refresh this instance before starting"
				}
			case profile.RuntimeStatus == "conflict":
				profile.StartDisabledReason = "Multiple running containers claim this MCP definition"
			case profile.Ownership == "other-aact":
				profile.StartDisabledReason = "Owned by another installation (another AACT installation)"
			case profile.Ownership != "local":
				profile.StartDisabledReason = "Runtime owner is unknown"
			case profile.RuntimeStatus == "running":
				profile.StartDisabledReason = "Runtime is already running"
			case profile.RuntimeStatus == "disabled":
				profile.StartDisabledReason = "This MCP is disabled by the saved inputs"
			default:
				status := strings.TrimSpace(profile.RuntimeStatus)
				if status == "" {
					status = "unknown"
				}
				profile.StartDisabledReason = "Runtime status is " + status + "; refresh this instance before starting"
			}
		}
		if !profile.CanStop {
			switch {
			case stale:
				if strings.TrimSpace(snapshot.DockerError) != "" {
					profile.StopDisabledReason = "Docker observation failed: " + strings.TrimSpace(snapshot.DockerError)
				} else {
					profile.StopDisabledReason = "Docker observation is stale; refresh this instance before stopping"
				}
			case profile.RuntimeStatus == "conflict":
				profile.StopDisabledReason = "Multiple running containers claim this MCP definition"
			case profile.Ownership == "other-aact":
				profile.StopDisabledReason = "Owned by another installation (another AACT installation)"
			case profile.Ownership == "external":
				profile.StopDisabledReason = "Runtime is externally managed and cannot be stopped by AACT"
			case profile.Ownership != "local":
				profile.StopDisabledReason = "Runtime owner is unknown"
			default:
				status := strings.TrimSpace(profile.RuntimeStatus)
				if status == "" {
					status = "unknown"
				}
				profile.StopDisabledReason = "Runtime is " + status + "; there is no running container to stop"
			}
		}
		if !profile.CanConfigureRegistrations {
			if profile.RuntimeStatus == "conflict" {
				profile.RegistrationDisabledReason = "Multiple running containers claim this MCP definition"
			} else if profile.Ownership == "other-aact" {
				profile.RegistrationDisabledReason = "The Capability Instance is not currently shared by its owner"
			} else {
				profile.RegistrationDisabledReason = "No MCP endpoint is configured"
			}
		}
		sort.Strings(profile.RegisteredAgents)
		snapshot.Instances = append(snapshot.Instances, *profile)
		snapshot.Profiles = append(snapshot.Profiles, *profile)
	}
	sort.Slice(snapshot.Instances, func(i, j int) bool {
		a, b := snapshot.Instances[i].Key, snapshot.Instances[j].Key
		if a.Source != b.Source {
			return a.Source < b.Source
		}
		if a.Package != b.Package {
			return a.Package < b.Package
		}
		if a.Instance != b.Instance {
			return a.Instance < b.Instance
		}
		if a.InstanceID != b.InstanceID {
			return a.InstanceID < b.InstanceID
		}
		if a.Target != b.Target {
			return a.Target < b.Target
		}
		return a.MCPDefinition < b.MCPDefinition
	})
	snapshot.Profiles = append([]viewmodel.Instance(nil), snapshot.Instances...)
	return snapshot, nil
}

// UIProfileSnapshot is retained for callers of the former selected-instance API.
func (s *Service) UIProfileSnapshot(ctx context.Context) (viewmodel.ProfileSnapshot, error) {
	return s.UIInstanceSnapshot(ctx)
}
