package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sync"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/agents"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/catalog"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/config"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/mcp"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/render"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/viewmodel"
)

// UIScanCapabilityGenerator runs the capability's declared generator against
// the current form draft without saving the draft or installing a skill.
func (s *Service) UIScanCapabilityGenerator(ctx context.Context, q viewmodel.SetupInstallRequest) (map[string]any, error) {
	p, instance, key, err := s.loadRequestedInstance(ctx, InstanceRequest{Ref: q.Ref, InstanceOnly: q.InstanceOnly})
	if err != nil {
		return nil, err
	}
	p, instance, values, _, err := s.instanceValuesForPreview(p, instance, key, InstanceRequest{Ref: q.Ref, InstanceOnly: q.InstanceOnly, Inputs: q.Inputs, ActiveInputGroups: q.ActiveInputGroups})
	if err != nil {
		return nil, err
	}
	var selected *catalog.Skill
	for _, skill := range p.SkillDefinitions() {
		if skill.Name == q.GeneratedSkill || (q.GeneratedSkill == "" && len(p.SkillDefinitions()) == 1) {
			copy := skill
			selected = &copy
			break
		}
	}
	if selected == nil || selected.Generator == nil {
		return nil, errors.New("selected skill has no generator")
	}
	p.Generator = selected.Generator
	if selected.Source != "" {
		p.Dir = selected.Source
	}
	staging, err := os.MkdirTemp("", "aact-generator-preview-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(staging)
	return (&render.Generator{Executor: s.Options.Runner, OnStderr: s.Options.OnStderr}).GenerateProfile(ctx, p, values, instance, staging)
}

type operationProgressContextKey struct{}
type operationProgressScopeContextKey struct{}

// savedInputsAttention distinguishes a saved input change from a subsequent
// runtime or authentication problem. The UI can keep the form clean while
// presenting the recovery action separately.
type savedInputsAttention struct {
	cause  error
	viewer string
}

// Some values may have been written, but a failed save restored the shared
// access choice. Keep the form dirty so that choice can be retried.
type unsavedInputsError struct{ cause error }

func (e *unsavedInputsError) Error() string     { return e.cause.Error() }
func (e *unsavedInputsError) Unwrap() error     { return e.cause }
func (e *unsavedInputsError) InputsSaved() bool { return false }
func (e *unsavedInputsError) ViewerURL() string { return "" }

func (e *savedInputsAttention) Error() string {
	message := "inputs saved; " + e.cause.Error()
	if e.viewer != "" {
		message += "; open " + e.viewer
	}
	return message
}
func (e *savedInputsAttention) Unwrap() error     { return e.cause }
func (e *savedInputsAttention) InputsSaved() bool { return true }
func (e *savedInputsAttention) ViewerURL() string { return e.viewer }

type operationProgressScope struct {
	mu       sync.Mutex
	step     string
	observer func(viewmodel.OperationProgress)
}

func (p *operationProgressScope) setStep(step string) {
	if p == nil || step == "" || p.observer == nil {
		return
	}
	p.mu.Lock()
	p.step = step
	p.mu.Unlock()
	p.observer(viewmodel.OperationProgress{Step: step})
}

func (p *operationProgressScope) output(output []byte) {
	if p == nil || len(output) == 0 || p.observer == nil {
		return
	}
	p.mu.Lock()
	step := p.step
	p.mu.Unlock()
	p.observer(viewmodel.OperationProgress{Step: step, Output: string(output)})
}

func reportOperationStep(ctx context.Context, step string) {
	if progress, _ := ctx.Value(operationProgressContextKey{}).(*operationProgressScope); progress != nil {
		progress.setStep(step)
	}
}

func reportOperationOutput(ctx context.Context, output string) {
	if progress, _ := ctx.Value(operationProgressContextKey{}).(*operationProgressScope); progress != nil && output != "" {
		progress.output([]byte(output + "\n"))
	}
}

func (s *Service) withOperationProgress(ctx context.Context, observer func(viewmodel.OperationProgress)) (*Service, context.Context) {
	progress := &operationProgressScope{observer: observer}
	options := s.Options
	previousOnStderr := options.OnStderr
	options.OnStderr = func(output []byte) {
		if previousOnStderr != nil {
			previousOnStderr(output)
		}
		progress.output(output)
	}
	if runtime, ok := options.Runtime.(*mcp.Runtime); ok {
		runtimeCopy := *runtime
		previousRuntimeOnStderr := runtimeCopy.OnStderr
		runtimeCopy.OnStderr = func(output []byte) {
			if previousRuntimeOnStderr != nil {
				previousRuntimeOnStderr(output)
			}
			progress.output(output)
		}
		options.Runtime = &runtimeCopy
	}
	scoped := &Service{Source: s.Source, Store: s.Store, Options: options}
	ctx = context.WithValue(ctx, operationProgressContextKey{}, progress)
	ctx = context.WithValue(ctx, operationProgressScopeContextKey{}, true)
	return scoped, ctx
}

// UISetupPreview resolves a form without validating missing required answers or
// changing installed state. Values retain the source of their winning layer.
func (s *Service) UISetupPreview(ctx context.Context, q viewmodel.SetupRequest) (viewmodel.SetupPreview, error) {
	if q.Ref.CapabilityID == "" || q.Ref.Name == "" {
		return viewmodel.SetupPreview{}, invalid(errors.New("instance reference (Capability Pack, capability, and instance) is required"))
	}
	if q.Ref.PackID != "" && q.Ref.PackID != s.Source.ID {
		return viewmodel.SetupPreview{}, invalid(fmt.Errorf("Capability Pack %q is not selected", q.Ref.PackID))
	}
	p, err := s.packageByID(q.Ref.CapabilityID)
	if err != nil {
		return viewmodel.SetupPreview{}, err
	}
	if p.HasMCP() && !q.InstanceOnly {
		local, err := s.preferLocalInstance(p, q.Ref)
		if err != nil {
			return viewmodel.SetupPreview{}, err
		}
		if !local {
			parent, _, observed, observeErr := s.observedForeignParent(ctx, s.Source.ID, p.ID, q.Ref.Name, q.Ref.InstanceID)
			if observeErr != nil {
				return viewmodel.SetupPreview{}, observeErr
			}
			if observed {
				return s.observedForeignSetupPreview(ctx, p, parent)
			}
		}
	}
	request := InstanceRequest{Ref: q.Ref, InstanceOnly: q.InstanceOnly}
	p, instance, key, err := s.loadRequestedInstance(ctx, request)
	if err != nil {
		return viewmodel.SetupPreview{}, err
	}
	return s.previewLoadedInstance(ctx, request, p, instance, key)
}

// Prefer the exact local ID when explicitly selected. Without an ID, a saved
// local instance takes precedence over a foreign instance with the same name.
func (s *Service) preferLocalInstance(p catalog.Package, ref config.InstanceRef) (bool, error) {
	localRef := ref
	localRef.InstanceID = ""
	key, err := s.localTargetKey(p, localRef)
	if err != nil {
		return false, err
	}
	if ref.InstanceID != "" {
		return ref.InstanceID == key.InstanceID, nil
	}
	records, err := s.Store.Instances()
	if err != nil {
		return false, err
	}
	for _, record := range records {
		if record.Key.Parent() == key.Parent() {
			return true, nil
		}
	}
	return false, nil
}

// UISaveInputs persists ordinary answers and private secret inputs without
// installing agent links or starting stopped runtimes. For a conditional
// browser-login MCP, it applies saved inputs to an already-running local MCP.
func (s *Service) UISaveInputs(ctx context.Context, q viewmodel.SetupInstallRequest) error {
	if q.Ref.CapabilityID == "" || q.Ref.Name == "" {
		return invalid(errors.New("instance reference (Capability Pack, capability, and instance) is required"))
	}
	return s.Store.WithLock(ctx, func() (result error) {
		p, instance, key, err := s.loadRequestedInstance(ctx, InstanceRequest{Ref: q.Ref, InstanceOnly: q.InstanceOnly})
		if err != nil {
			return err
		}
		if q.RuntimeShared != nil && !p.HasMCP() {
			return invalid(errors.New("runtime sharing applies to capabilities with an MCP"))
		}
		if err := s.rejectForeignRuntimeMutation(ctx, key); err != nil {
			return err
		}
		previousBindings, err := s.Store.VaultInputBindings(key)
		if err != nil {
			return err
		}
		inputOverrides := make(map[string]any, len(q.Inputs))
		for name, value := range q.Inputs {
			inputOverrides[name] = value
		}
		resetSecrets := make([]string, 0)
		secretValues := make(map[string]any)
		for _, input := range p.Inputs {
			if !vaultBackedInput(input) {
				continue
			}
			if value, exists := inputOverrides[input.Name]; exists {
				if text, isText := value.(string); input.Type == "secret" && isText && text == "" {
					// Secret fields are deliberately blank in reopened forms. A
					// blank is not a request to erase the privately stored value.
					delete(inputOverrides, input.Name)
				} else if text, isText := value.(string); input.Type != "secret" && isText && text == "" {
					resetSecrets = append(resetSecrets, input.Name)
				} else if value != nil {
					secretValues[input.Name] = value
				}
			}
		}
		for _, name := range q.ResetInputs {
			for _, input := range p.Inputs {
				if input.Name == name && vaultBackedInput(input) {
					resetSecrets = append(resetSecrets, name)
					delete(inputOverrides, name)
					delete(secretValues, name)
					break
				}
			}
		}
		p, instance, values, _, err := s.instanceValuesForPreview(p, instance, key, InstanceRequest{
			Ref: q.Ref, Inputs: inputOverrides, ActiveInputGroups: q.ActiveInputGroups, ResetInputs: q.ResetInputs, SharedApprovals: q.SharedApprovals,
		})
		if err != nil {
			return err
		}
		fixed, err := fixedTargetInputs(p.Inputs, config.Target{Path: instance.Path, InputPolicy: instance.InputPolicy}, instance.Raw)
		if err != nil {
			return invalid(err)
		}
		previous, err := s.Store.ActiveInputGroups(key)
		if err != nil {
			return err
		}
		groups := effectiveActiveInputGroups(p.Inputs, values, fixed, q.ActiveInputGroups, previous)
		if err := validateActiveInputGroups(p.Inputs, groups); err != nil {
			return invalid(err)
		}
		reset := make(map[string]bool, len(q.ResetInputs))
		for _, name := range q.ResetInputs {
			reset[name] = true
		}
		safe := make(map[string]any, len(values))
		for _, input := range p.Inputs {
			if vaultBackedInput(input) || reset[input.Name] {
				continue
			}
			if value, ok := values[input.Name]; ok {
				safe[input.Name] = value
			}
		}
		snapshot, err := s.snapshotVaultBindings(p, key)
		if err != nil {
			return err
		}
		bindingsCommitted := false
		defer func() {
			if result != nil && !bindingsCommitted {
				changed, checkErr := s.vaultBindingsChanged(snapshot)
				restoreErr := s.restoreVaultBindings(snapshot)
				if restoreErr == nil {
					restoreErr = s.refreshRunningVaultAccess(ctx, p, key, previousBindings)
				}
				result = errors.Join(result, checkErr, restoreErr)
				if changed || checkErr != nil {
					result = &unsavedInputsError{cause: result}
				}
			}
		}()
		if err := s.ensurePrivateVaultBindings(key, p, q.SharedApprovals); err != nil {
			return err
		}
		if err := s.saveScopedSecrets(p, key, secretValues, resetSecrets); err != nil {
			return err
		}
		if err := s.saveScopedAnswers(p, key, safe, groups); err != nil {
			return err
		}
		if q.TableEdits != nil {
			if err := s.Store.SaveTableEdits(key, q.TableEdits); err != nil {
				return err
			}
		}
		if q.Generated != nil && q.GeneratedSkill != "" {
			if err := s.saveSkillReaderArtifact(ctx, p, instance, key, values, q.GeneratedSkill, q.Generated); err != nil {
				return &savedInputsAttention{cause: fmt.Errorf("inputs were saved, but the skill reader artifact could not be updated: %w", err)}
			}
		} else {
			for _, skill := range p.SkillDefinitions() {
				if skill.Generator != nil || !s.hasSkillReader(p.ID, skill.Name) {
					continue
				}
				if err := s.saveSkillReaderArtifact(ctx, p, instance, key, values, skill.Name, map[string]any{}); err != nil {
					return &savedInputsAttention{cause: fmt.Errorf("inputs were saved, but the skill reader artifact could not be updated: %w", err)}
				}
			}
		}
		if err := s.refreshRunningVaultAccess(ctx, p, key, previousBindings); err != nil {
			return fmt.Errorf("running Vault access could not be updated; shared access changes were not saved: %w", err)
		}
		bindingsCommitted = true
		if q.RuntimeShared != nil {
			if err := s.Store.SetRuntimeSharing(key, *q.RuntimeShared); err != nil {
				return fmt.Errorf("could not save runtime sharing: %w", err)
			}
		}
		for _, definition := range p.MCPDefinitions() {
			if definition.BrowserController == nil || len(definition.BrowserController.When) == 0 {
				continue
			}
			child := mcpDefinitionKey(key, p, definition)
			instances, err := s.Options.Runtime.List(ctx)
			if err != nil {
				return &savedInputsAttention{cause: fmt.Errorf("the running MCP could not be checked: %w", err)}
			}
			for _, old := range instances {
				if old.Key != child || old.Status != "running" || old.Ownership != "local" {
					continue
				}
				if err := validateProfileValuesForActiveGroups(p.Inputs, values, groups); err != nil {
					return &savedInputsAttention{cause: fmt.Errorf("the running MCP could not be updated: %w", err)}
				}
				cp := p
				cp.MCP, cp.MCPs = &definition, nil
				updated, err := s.startConfigurationProfile(ctx, cp, instance, key, child, activeInputValues(p.Inputs, values, groups), false, profileStartOptions{deferProtocolHealth: definition.HealthPath != ""})
				if err != nil {
					return &savedInputsAttention{cause: fmt.Errorf("the running MCP could not be updated; if it stopped, start it again: %w", err)}
				}
				agentID, err := s.staleRuntimeRegistration(child, definition, values, updated.URL)
				if err != nil {
					return &savedInputsAttention{cause: fmt.Errorf("MCP updated, but agent registrations could not be checked: %w", err)}
				}
				var registrationWarning error
				if agentID != "" {
					registrationWarning = fmt.Errorf("MCP updated, but its %s agent registration needs refreshing; start the MCP to refresh it", agentID)
				}
				if definition.HealthPath != "" {
					headers, err := profileRegistrationHeaders(definition, values)
					if err != nil {
						return &savedInputsAttention{cause: errors.Join(registrationWarning, fmt.Errorf("MCP updated, but authentication could not be checked: %w", err))}
					}
					healthHeaders := make(http.Header, len(headers))
					for name, value := range headers {
						healthHeaders.Set(name, value)
					}
					waitForAuthentication := mcp.WaitForAuthentication
					browserSelected := catalog.InputVisible(catalog.Input{VisibleWhen: definition.BrowserController.When}, values)
					if browserSelected {
						waitForAuthentication = mcp.WaitForBrowserAuthentication
					}
					authenticated, err := waitForAuthentication(ctx, updated.URL, definition.HealthPath, healthHeaders)
					if err != nil {
						if browserSelected {
							viewer, attentionErr := s.browserAuthenticationAttention(ctx, child, err)
							return &savedInputsAttention{cause: errors.Join(registrationWarning, attentionErr), viewer: viewer}
						}
						return &savedInputsAttention{cause: errors.Join(registrationWarning, fmt.Errorf("MCP updated, but authentication could not be checked: %w", err))}
					}
					if !authenticated && browserSelected {
						viewer, attentionErr := s.browserAuthenticationAttention(ctx, child, errors.New("authentication was not confirmed"))
						return &savedInputsAttention{cause: errors.Join(registrationWarning, attentionErr), viewer: viewer}
					}
					if authenticated {
						if err := mcp.HealthWithHeaders(ctx, updated.URL, definition.Transport, healthHeaders); err != nil {
							return &savedInputsAttention{cause: errors.Join(registrationWarning, fmt.Errorf("MCP updated, but MCP protocol is unavailable: %w", err))}
						}
					}
				}
				if registrationWarning != nil {
					return &savedInputsAttention{cause: registrationWarning}
				}
				break
			}
		}
		return nil
	})
}

func currentUserHome() string {
	home, _ := os.UserHomeDir()
	return home
}

func uiDiscoveryProbe() agents.DiscoveryProbe {
	probe, err := agents.DefaultDiscoveryProbe()
	if err != nil {
		return agents.DiscoveryProbe{}
	}
	return probe
}

func (s *Service) discoveryProbe() agents.DiscoveryProbe {
	if s.Options.DiscoveryProbe != nil {
		return *s.Options.DiscoveryProbe
	}
	return uiDiscoveryProbe()
}

// targetInputChoices turns wildcard table keys in a target TOML into stable
// checkbox values. For example, dbms.*.tenants.* yields dbms/tenant IDs.
// UIInstall preserves the pre-workspace combined operation for API callers
// that rely on its save/apply behavior. The staged TUI calls UIInstallAgents.
func (s *Service) UIInstall(ctx context.Context, q viewmodel.SetupInstallRequest) (viewmodel.OperationResult, error) {
	if q.Ref.CapabilityID == "" || q.Ref.Name == "" {
		return viewmodel.OperationResult{}, invalid(errors.New("instance reference (Capability Pack, capability, and instance) is required"))
	}
	if q.ExternalURL != "" && len(q.ExternalURLs) == 0 {
		p, _, _, err := s.loadInstance(q.Ref)
		if err != nil {
			return viewmodel.OperationResult{}, err
		}
		definitions := p.MCPDefinitions()
		if len(definitions) != 1 {
			return viewmodel.OperationResult{}, invalid(errors.New("a single external endpoint requires exactly one MCP definition"))
		}
		q.ExternalURLs = map[string]string{definitions[0].Name: q.ExternalURL}
	}
	return s.ApplyInstance(ctx, InstanceRequest{
		Ref: q.Ref, Inputs: q.Inputs, ActiveInputGroups: q.ActiveInputGroups, SharedApprovals: q.SharedApprovals,
		ResetInputs: q.ResetInputs, ItemIDs: q.ItemIDs, DefaultSelection: q.DefaultSelection, DestinationIDs: q.DestinationIDs,
		Uninstall: q.Uninstall, ExternalURLs: q.ExternalURLs,
	})
}

// UISaveInstanceSettings saves inputs and reconciles the selected agent
// bindings without starting a stopped runtime.
func (s *Service) UISaveInstanceSettings(ctx context.Context, q viewmodel.SetupInstallRequest) (viewmodel.OperationResult, error) {
	result := viewmodel.OperationResult{SavedApplicable: true, Step: "save"}
	if err := s.UISaveInputs(ctx, q); err != nil {
		return result, err
	}
	result.Saved = true
	if len(q.DestinationIDs) == 0 {
		// Removing existing bindings is handled by the agent-only uninstall
		// flow; an instance with no bindings requires no agent operation.
		rows, err := s.Store.Installations()
		if err != nil {
			return result, err
		}
		_, _, key, err := s.loadRequestedInstance(ctx, InstanceRequest{Ref: q.Ref, InstanceOnly: q.InstanceOnly})
		if err != nil {
			return result, err
		}
		installed := false
		for _, row := range rows {
			if sameCapabilityKey(row.Key, key) && row.AgentID != "" && row.AgentID != "docker" && row.Component != "runtime" {
				installed = true
				break
			}
		}
		if !installed {
			return result, nil
		}
		q.Uninstall = true
	}
	result, err := s.UIInstallAgents(ctx, q)
	result.SavedApplicable, result.Saved = true, true
	return result, err
}

// UIInstallAgents installs agent bindings without saving inputs or starting
// MCP runtimes. Ordinary inputs must already be saved; secret inputs resolve
// from private instance state, with a currently submitted value taking priority.
func (s *Service) UIInstallAgents(ctx context.Context, q viewmodel.SetupInstallRequest) (viewmodel.OperationResult, error) {
	if q.Ref.CapabilityID == "" || q.Ref.Name == "" {
		return viewmodel.OperationResult{}, invalid(errors.New("instance reference (Capability Pack, capability, and instance) is required"))
	}
	if q.Ref.PackID != s.Source.ID {
		return viewmodel.OperationResult{}, invalid(fmt.Errorf("Capability Pack %q is not selected", q.Ref.PackID))
	}
	p, err := s.packageByID(q.Ref.CapabilityID)
	if err != nil {
		return viewmodel.OperationResult{}, err
	}
	if p.HasMCP() && !q.InstanceOnly {
		local, err := s.preferLocalInstance(p, q.Ref)
		if err != nil {
			return viewmodel.OperationResult{}, err
		}
		if !local {
			parent, runtimes, observed, observeErr := s.observedForeignInstall(ctx, p, q.Ref.Name, q.Ref.InstanceID)
			if observeErr != nil {
				return viewmodel.OperationResult{}, observeErr
			}
			if observed {
				return s.ApplyInstance(ctx, InstanceRequest{
					Ref: q.Ref, ItemIDs: q.ItemIDs, DestinationIDs: q.DestinationIDs,
					Uninstall: q.Uninstall, InstallOnly: true,
					observedForeign: &observedForeignAgentInstall{Parent: parent, Runtimes: runtimes},
				})
			}
		}
	}
	p, _, key, err := s.loadRequestedInstance(ctx, InstanceRequest{Ref: q.Ref, InstanceOnly: q.InstanceOnly})
	if err != nil {
		return viewmodel.OperationResult{}, err
	}
	groups, err := s.Store.ActiveInputGroups(key)
	if err != nil {
		return viewmodel.OperationResult{}, err
	}
	externalURLs := q.ExternalURLs
	if q.ExternalURL != "" && len(externalURLs) == 0 {
		definitions := p.MCPDefinitions()
		if len(definitions) != 1 {
			return viewmodel.OperationResult{}, invalid(errors.New("a single external endpoint requires exactly one MCP definition"))
		}
		externalURLs = map[string]string{definitions[0].Name: q.ExternalURL}
	}
	// Secret values are never stored in ordinary answer files. Keep a secret
	// entered in the open Inputs form available to configure the agent's MCP
	// registration, while all other values come from the last explicit Save.
	secrets := map[string]any{}
	for _, input := range p.Inputs {
		if input.Type == "secret" {
			if value, ok := q.Inputs[input.Name]; ok && value != nil {
				if text, isText := value.(string); isText && text == "" {
					continue
				}
				secrets[input.Name] = value
			}
		}
	}
	return s.ApplyInstance(ctx, InstanceRequest{
		Ref: q.Ref, InstanceOnly: q.InstanceOnly, Inputs: secrets, ActiveInputGroups: groups,
		Generated: q.Generated, GeneratedSkill: q.GeneratedSkill,
		ItemIDs: q.ItemIDs, DefaultSelection: q.DefaultSelection, DestinationIDs: q.DestinationIDs,
		Uninstall: q.Uninstall, ExternalURLs: externalURLs, InstallOnly: true,
	})
}

// UIUninstallSkillOnly is retained for source compatibility. It translates
// the old request into the ordinary Pack-owned default Instance lifecycle.
func (s *Service) UIUninstallSkillOnly(ctx context.Context, q viewmodel.SkillOnlyUninstallRequest) (viewmodel.OperationResult, error) {
	ref, err := defaultSkillInstanceRef(s, q.SourceID, q.PackageID)
	if err != nil {
		return viewmodel.OperationResult{}, err
	}
	key, err := s.Store.ResolveInstanceKey(ref.PackID, ref.CapabilityID, ref.Name)
	if err != nil {
		return viewmodel.OperationResult{}, err
	}
	rows, err := s.Store.Installations()
	if err != nil {
		return viewmodel.OperationResult{}, err
	}
	installed := map[string]bool{}
	for _, row := range rows {
		if sameCapabilityKey(row.Key, key) && row.Component == "skill" {
			installed[row.AgentID] = true
		}
	}
	remove := map[string]bool{}
	for _, id := range q.DestinationIDs {
		remove[id] = true
	}
	remaining := make([]string, 0, len(installed))
	for id := range installed {
		if !remove[id] {
			remaining = append(remaining, id)
		}
	}
	return s.UIInstallAgents(ctx, viewmodel.SetupInstallRequest{SetupRequest: viewmodel.SetupRequest{Ref: ref}, DestinationIDs: remaining, Uninstall: true})
}

// UIInstallSkillOnly is retained for source compatibility, but uses the same
// default Capability Instance and ordinary install path as every other skill.
func (s *Service) UIInstallSkillOnly(ctx context.Context, q viewmodel.SkillOnlyInstallRequest) (viewmodel.OperationResult, error) {
	ref, err := defaultSkillInstanceRef(s, q.SourceID, q.PackageID)
	if err != nil {
		return viewmodel.OperationResult{}, err
	}
	return s.UIInstall(ctx, viewmodel.SetupInstallRequest{SetupRequest: viewmodel.SetupRequest{Ref: ref}, DestinationIDs: q.DestinationIDs})
}

func defaultSkillInstanceRef(s *Service, packID, capabilityID string) (config.InstanceRef, error) {
	if packID == "" || capabilityID == "" {
		return config.InstanceRef{}, invalid(errors.New("Capability Pack and capability are required"))
	}
	if err := s.requireActivePack(packID); err != nil {
		return config.InstanceRef{}, invalid(err)
	}
	p, err := s.packageByID(capabilityID)
	if err != nil {
		return config.InstanceRef{}, err
	}
	if !p.HasSkill() || p.HasMCP() || len(p.Inputs) != 0 || len(p.Plugins) != 0 || p.InstanceMapping() == "shared" {
		return config.InstanceRef{}, invalid(errors.New("default instance compatibility applies only to a zero-input skill capability"))
	}
	return config.InstanceRef{PackID: packID, CapabilityID: capabilityID, Name: "default"}, nil
}
