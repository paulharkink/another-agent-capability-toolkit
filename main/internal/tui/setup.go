package tui

import (
	"context"
	"errors"
	"fmt"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/agents"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/catalog"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/forms"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/state"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/viewmodel"
)

type setupBackend interface {
	UISetupPreview(context.Context, viewmodel.SetupRequest) (viewmodel.SetupPreview, error)
	UIInstall(context.Context, viewmodel.SetupInstallRequest) (viewmodel.OperationResult, error)
}

type setupAgentInstallBackend interface {
	UIInstallAgents(context.Context, viewmodel.SetupInstallRequest) (viewmodel.OperationResult, error)
}

type setupInputSaveBackend interface {
	UISaveInputs(context.Context, viewmodel.SetupInstallRequest) error
}

type setupGeneratorBackend interface {
	UIScanCapabilityGenerator(context.Context, viewmodel.SetupInstallRequest) (map[string]any, error)
}

type setupGeneratorResultMsg struct {
	key       state.Key
	sectionID string
	resultKey string
	skill     string
	generated map[string]any
	err       error
}

type setupInstanceSaveBackend interface {
	UISaveInstanceSettings(context.Context, viewmodel.SetupInstallRequest) (viewmodel.OperationResult, error)
}

type savedInstanceSettingsError struct{ cause error }

func (e savedInstanceSettingsError) Error() string {
	return "instance settings saved; agent access failed: " + e.cause.Error()
}
func (e savedInstanceSettingsError) Unwrap() error     { return e.cause }
func (e savedInstanceSettingsError) InputsSaved() bool { return true }
func (e savedInstanceSettingsError) ViewerURL() string { return "" }

type savedInputsAttention interface {
	error
	InputsSaved() bool
	ViewerURL() string
}

type setupInputsSavedMsg struct {
	key              state.Key
	preview          viewmodel.SetupPreview
	destinationField string
	uninstall        bool
	err              error
	inputsChanged    bool
	savedFields      []string
	tableSaved       bool
	tableSectionID   string
}

type setupPreviewMsg struct {
	preview viewmodel.SetupPreview
	err     error
}

type setupProgressEmitter struct {
	ctx    context.Context
	events chan viewmodel.OperationProgress
	done   <-chan struct{}
}

func (e setupProgressEmitter) emit(progress viewmodel.OperationProgress) {
	select {
	case <-e.done:
		return
	case <-e.ctx.Done():
		return
	default:
	}
	select {
	case e.events <- progress:
	default:
		select {
		case <-e.events:
		default:
		}
		select {
		case e.events <- progress:
		default:
		}
	}
}

func (m *Model) beginSetup(sourceID, packageID, environment, target string) tea.Cmd {
	for _, capability := range m.capabilities() {
		if capability.Source == sourceID && capability.Package == packageID {
			m.openInstanceCreation(capability)
			return nil
		}
	}
	m.output = "Select a Capability Pack capability before creating a target."
	return nil
}

func (m *Model) openEmptySharedInstanceWorkspace(instance viewmodel.ManagedCapabilityInstance) tea.Cmd {
	backend, ok := m.backend.(sharedInstancePreviewBackend)
	if !ok {
		m.output = "Shared instance settings are unavailable."
		return nil
	}
	ref := instanceRefForKey(instance.Key)
	m.workspace = &workspaceState{InstanceRef: ref, Key: instance.Key, Managed: &instance, Section: "Instance settings", SectionID: sectionInstanceSettingsID, InvokingView: m.view, InvokingSelection: m.workspaceInvokingSelection(), Active: true, Existing: true}
	m.home.Modal = nil
	m.busy, m.action = true, "load instance settings"
	return func() tea.Msg {
		preview, err := backend.PreviewSharedInstance(m.ctx, instance.Key.Package)
		return setupPreviewMsg{preview: preview, err: err}
	}
}

func (m *Model) openTargetWorkspace(request viewmodel.SetupRequest, selectedSection string) tea.Cmd {
	if request.Ref.PackID == "" || request.Ref.CapabilityID == "" || request.Ref.Name == "" {
		m.output = "Choose a Capability Pack instance to open its workspace. Environment targets are not operational instances."
		return nil
	}
	backend, ok := m.backend.(setupBackend)
	if !ok {
		m.output = "The active AACT backend does not support setup operations"
		return nil
	}
	if selectedSection == "Overview" {
		for _, capability := range m.capabilities() {
			if capability.Source == request.Ref.PackID && capability.Package == request.Ref.CapabilityID && m.skillOnlyWithoutInputs(capability) {
				selectedSection = "Agents"
				break
			}
		}
	}
	key := state.Key{Source: request.Ref.PackID, Package: request.Ref.CapabilityID, Instance: request.Ref.Name, InstanceID: request.Ref.InstanceID, Target: request.Ref.Name}
	for _, candidate := range capabilityInstances(m.capabilityInstances[key.Package]) {
		if candidate.Ref == request.Ref {
			key = candidate.Key
			break
		}
	}
	priorDraft := map[string]any(nil)
	if m.workspace != nil && m.workspace.Key == key {
		priorDraft = m.workspace.cachedDraft()
	}
	m.retryOperation = func() tea.Cmd { return m.openTargetWorkspace(request, selectedSection) }
	workspace := &workspaceState{
		InstanceRef: request.Ref, Key: key, Section: selectedSection, InvokingView: m.view, Active: true,
		InvokingSelection: m.workspaceInvokingSelection(), Draft: priorDraft,
		Instance: m.instanceForWorkspace(key), InstanceSnapshot: copyInstanceSnapshot(m.instanceSnapshot),
	}
	switch selectedSection {
	case "Overview":
		workspace.Section, workspace.SectionID = "Inputs", sectionInputsID
	case "Agents":
		workspace.SectionID = sectionAgentsID
	case "Runtime":
		workspace.SectionID = sectionRuntimeID
	case "Logs":
		workspace.SectionID = sectionLogsID
	case "Information":
		workspace.SectionID = sectionInformationID
	}
	workspace.Existing = workspace.Instance != nil || m.targetHasSavedRecord(key)
	workspace.Installed = m.targetHasInstallRecord(key)
	m.workspace = workspace
	m.home.Modal = nil
	m.management.Modal = ""
	m.busy = true
	m.action = "load setup"
	ctx := m.ctx
	return func() tea.Msg {
		preview, err := backend.UISetupPreview(ctx, request)
		return setupPreviewMsg{preview: preview, err: err}
	}
}

func (m *Model) workspaceInvokingSelection() int {
	if m.view == "Environments" {
		return m.management.TargetIndex
	}
	if m.view == "Catalog" {
		return m.home.Context.Index
	}
	return m.selected
}

func (m *Model) targetHasSavedRecord(key state.Key) bool {
	for _, installation := range m.inventory {
		if installation.Key == key && installation.Component != "runtime" && installation.Component != "skill" {
			return true
		}
	}
	return false
}

func (m *Model) targetHasInstallRecord(key state.Key) bool {
	for _, instance := range capabilityInstances(m.capabilityInstances[key.Package]) {
		if capabilityInstanceKey(instance) != key {
			continue
		}
		for _, component := range instance.Components {
			if component.Status == "installed" && component.AgentID != "" && (component.Kind == "skill" || component.Kind == "mcp") {
				return true
			}
		}
	}
	return false
}

func (m *Model) targetAgentAccessStatus(key state.Key) (map[string]agentAccessInstallStatus, bool) {
	snapshot, observed := m.capabilityInstances[key.Package]
	statuses := map[string]agentAccessInstallStatus{}
	if !observed {
		return statuses, false
	}
	for _, instance := range capabilityInstances(snapshot) {
		if capabilityInstanceKey(instance) != key {
			continue
		}
		for _, component := range instance.Components {
			if component.AgentID == "" || component.Status != "installed" {
				continue
			}
			status := statuses[component.AgentID]
			switch component.Kind {
			case "skill", "plugin", "mcp":
				status.Installed = true
				if component.Kind == "mcp" {
					status.MCP = true
				}
			}
			statuses[component.AgentID] = status
		}
	}
	return statuses, true
}

func capabilityInstanceKey(instance viewmodel.CapabilityInstance) state.Key {
	key := instance.Key
	if key.Source == "" {
		key.Source = instance.Ref.PackID
	}
	if key.Package == "" {
		key.Package = instance.Ref.CapabilityID
	}
	if key.InstanceID == "" {
		key.InstanceID = instance.Ref.InstanceID
	}
	if key.Instance == "" {
		key.Instance = instance.Ref.Name
	}
	return key
}

const dirtyInputsAgentActionReason = "Save changed inputs before installing."

const unsavedInputsAgentActionReason = "Save valid inputs before installing."

func (m *Model) agentAccessInputGuardReason() string {
	if m.workspace == nil || m.workspace.Preview == nil {
		return ""
	}
	hasEditableInputs := false
	for _, input := range m.workspace.Preview.Inputs {
		if input.Editable {
			hasEditableInputs = true
			break
		}
	}
	if len(m.workspace.Preview.ValidationIssues) > 0 {
		return "Inputs need attention: " + strings.Join(m.workspace.Preview.ValidationIssues, "; ")
	}
	if hasEditableInputs && !m.workspace.InputsSaved {
		return unsavedInputsAgentActionReason
	}
	if m.hasUnsavedSetupInputs() {
		return dirtyInputsAgentActionReason
	}
	return ""
}

func (m *Model) hasUnsavedSetupInputs() bool {
	if m.form == nil || m.workspace == nil || m.workspace.Preview == nil {
		return false
	}
	if m.workspace.TableDirty {
		return true
	}
	values := m.form.Values()
	if field := m.workspace.Preview.RuntimeSharingField; field != "" {
		if current, ok := values[field].(bool); ok && current != m.workspace.Preview.RuntimeShared {
			return true
		}
	}
	for _, input := range m.workspace.Preview.Inputs {
		if !input.Editable {
			continue
		}
		if input.Definition.Type == "secret" {
			if value, ok := values[input.Definition.Name].(string); !ok || strings.TrimSpace(value) == "" {
				// Empty secret fields mean preserve the private saved value; only
				// non-empty re-entry or an explicit ResetFields intent is a change.
				continue
			}
		}
		// TOML/JSON decoding can represent one typed value with different Go
		// types. Compare current and saved values after the form's schema
		// normalization so a persisted integer (for example, a port) is not
		// treated as a new edit merely because its decoder type changed.
		current, currentErr := forms.ResolvePartial([]catalog.Input{input.Definition}, values)
		savedValues := map[string]any{}
		if input.HasValue {
			savedValues[input.Definition.Name] = input.Value
		}
		saved, savedErr := forms.ResolvePartial([]catalog.Input{input.Definition}, savedValues)
		if currentErr == nil && savedErr == nil && reflect.DeepEqual(current[input.Definition.Name], saved[input.Definition.Name]) {
			continue
		}
		return true
	}
	return len(m.form.ResetFields()) > 0
}

func (m *Model) guardAgentAccessForDirtyInputs() bool {
	if reason := m.agentAccessInputGuardReason(); reason == "" {
		return false
	} else {
		m.output = reason
	}
	return true
}

func (m *Model) instanceForWorkspace(key state.Key) *viewmodel.Instance {
	if m.instanceMode() {
		for _, p := range capabilityInstanceRows(m.capabilityInstances[key.Package]) {
			if p.Key == key {
				if len(p.MCPs) == 1 {
					profile := configurationRuntimeInstance(p, p.MCPs[0], nil)
					if saved := exactInstanceSnapshot(m.instanceSnapshot, key); saved != nil {
						profile.URL = saved.URL
						profile.Transport = saved.Transport
						profile.RuntimeStatus = saved.RuntimeStatus
						profile.Ownership = saved.Ownership
						profile.RegisteredAgents = append([]string(nil), saved.RegisteredAgents...)
						profile.LastAction = saved.LastAction
						profile.LastActionAt = saved.LastActionAt
						profile.LocalLastAction = saved.LocalLastAction
						profile.LocalLastActionAt = saved.LocalLastActionAt
						profile.ObservedAt = saved.ObservedAt
						profile.ObservationStale = saved.ObservationStale
						profile.CanStart = saved.CanStart
						profile.CanStop = saved.CanStop
						profile.CanConfigureRegistrations = saved.CanConfigureRegistrations
						profile.StartDisabledReason = saved.StartDisabledReason
						profile.StopDisabledReason = saved.StopDisabledReason
						profile.RegistrationDisabledReason = saved.RegistrationDisabledReason
					}
					return profile
				}
				return nil
			}
		}
	}

	if m.instanceSnapshot != nil {
		var projected *viewmodel.Instance
		matches := 0
		for index := range m.instanceSnapshot.Profiles {
			profile := m.instanceSnapshot.Profiles[index]
			if profile.Key == key {
				profile.RegisteredAgents = append([]string(nil), profile.RegisteredAgents...)
				return &profile
			}
			if key.InstanceID != "" && profile.Key.Parent() == key.Parent() {
				copy := profile
				copy.Key = key
				projected = &copy
				matches++
			}
		}
		if matches == 1 {
			projected.RegisteredAgents = append([]string(nil), projected.RegisteredAgents...)
			return projected
		}
	}
	profile := &viewmodel.Instance{Key: key, RuntimeStatus: "unknown", Ownership: "unknown"}
	for _, installation := range m.inventory {
		if installation.Key == key && installation.Component == "mcp" && installation.AgentID != "" {
			profile.RegisteredAgents = append(profile.RegisteredAgents, installation.AgentID)
			if profile.URL == "" {
				profile.URL = installation.URL
			}
		}
	}
	if len(profile.RegisteredAgents) > 0 || profile.URL != "" {
		return profile
	}
	for _, candidate := range m.profiles() {
		if candidate.Key == key {
			if candidate.Instance != nil {
				return candidate.Instance
			}
			profile := &viewmodel.Instance{Key: key, Name: candidate.Name, URL: candidate.URL, RuntimeStatus: candidate.Status, Ownership: candidate.Instance.Ownership}
			if profile.Ownership == "local" {
				switch strings.ToLower(profile.RuntimeStatus) {
				case "never-started", "missing", "exited":
					profile.CanStart = true
				case "running":
					profile.CanStop = true
				default:
					profile.StartDisabledReason = "Runtime state does not permit Start"
					profile.StopDisabledReason = "Runtime state does not permit Stop"
				}
			} else if profile.Ownership != "" {
				profile.StartDisabledReason = "Runtime belongs to another installation"
				profile.StopDisabledReason = "Runtime belongs to another installation"
			} else {
				profile.Ownership = "unknown"
				profile.StartDisabledReason = "Runtime owner is unknown"
				profile.StopDisabledReason = "Runtime owner is unknown"
			}
			return profile
		}
	}
	return nil
}

func exactInstanceSnapshot(snapshot *viewmodel.InstanceSnapshot, key state.Key) *viewmodel.Instance {
	if snapshot == nil {
		return nil
	}
	for index := range snapshot.Profiles {
		if snapshot.Profiles[index].Key == key {
			profile := snapshot.Profiles[index]
			profile.RegisteredAgents = append([]string(nil), profile.RegisteredAgents...)
			return &profile
		}
	}
	return nil
}

func copyInstanceSnapshot(snapshot *viewmodel.InstanceSnapshot) *viewmodel.InstanceSnapshot {
	if snapshot == nil {
		return nil
	}
	copySnapshot := *snapshot
	copySnapshot.Profiles = append([]viewmodel.Instance(nil), snapshot.Profiles...)
	for index := range copySnapshot.Profiles {
		copySnapshot.Profiles[index].RegisteredAgents = append([]string(nil), snapshot.Profiles[index].RegisteredAgents...)
	}
	return &copySnapshot
}

type setupRetryDraft struct {
	itemField        string
	itemsTouched     bool
	preview          viewmodel.SetupPreview
	values           map[string]any
	resetInputs      []string
	returnValues     map[string]any
	destinationField string
	uninstall        bool
	origin           string
	section          string
	step             string
	failure          string
}

func (m *Model) achievedDestinationIDs(draft *setupRetryDraft, result *viewmodel.OperationResult) []string {
	if draft == nil || result == nil || draft.destinationField == "" {
		return nil
	}
	if draft.itemField != "" {
		return achievedComponentDestinations(draft, result)
	}
	requested, _ := draft.values[draft.destinationField].([]string)
	if len(requested) == 0 {
		return nil
	}
	requiresSkill := false
	for _, capability := range m.capabilities() {
		if capability.Package == draft.preview.Key.Package && capability.Source == draft.preview.Key.Source {
			requiresSkill = capability.Skill
			break
		}
	}
	definitions := draft.preview.MCPDefinitions
	if len(definitions) == 0 && draft.preview.MCP {
		definitions = []catalog.MCP{{Name: ""}}
	}
	if !requiresSkill && len(definitions) == 0 {
		return nil
	}
	completed := map[string]map[string]bool{}
	requestedIDs := make(map[string]bool, len(requested))
	for _, id := range requested {
		requestedIDs[id] = true
	}
	parent := draft.preview.Key.Parent()
	for _, change := range result.Changes {
		if change.Component != "skill" && change.Component != "mcp" {
			continue
		}
		if !requestedIDs[change.AgentID] || change.Key.Parent() != parent {
			continue
		}
		if completed[change.AgentID] == nil {
			completed[change.AgentID] = map[string]bool{}
		}
		if change.Component == "skill" {
			completed[change.AgentID]["skill"] = true
		} else {
			completed[change.AgentID]["mcp:"+change.Key.MCPDefinition] = true
			if change.Key.MCPDefinition == "" && len(definitions) == 1 {
				completed[change.AgentID]["mcp:"+definitions[0].Name] = true
			}
		}
	}
	complete := []string{}
	for _, id := range requested {
		components := completed[id]
		if requiresSkill && !components["skill"] {
			continue
		}
		allMCPs := true
		for _, definition := range definitions {
			if !components["mcp:"+definition.Name] {
				allMCPs = false
				break
			}
		}
		if allMCPs {
			complete = append(complete, id)
		}
	}
	return complete
}

func (m *Model) openSetupForm(preview viewmodel.SetupPreview) {
	m.openSetupFormWithValues(preview, nil)
}

func (m *Model) openSetupFormWithValues(preview viewmodel.SetupPreview, overrides map[string]any) {
	preview.SharedApprovalFields = map[string]string{}
	if len(preview.Items) == 1 && len(preview.SelectedItemIDs) == 0 && preview.DefaultSelection {
		preview.SelectedItemIDs = []string{preview.Items[0].ID}
	}
	defs := make([]catalog.Input, 0, len(preview.Inputs)+1)
	fullDefs := make([]catalog.Input, 0, len(preview.Inputs)+1)
	values := make(map[string]any, len(preview.Inputs)+1)
	visibilityContext := map[string]any{}
	hiddenInputs := []string{}
	hiddenChoices := map[string][]string{}
	destinationField := "__aact_destinations"
	for {
		collision := false
		for _, input := range preview.Inputs {
			if input.Definition.Name == destinationField {
				collision = true
				break
			}
		}
		if !collision {
			break
		}
		destinationField = "_" + destinationField
	}
	groups := map[string][]int{}
	fixedGroups := map[string]string{}
	for i, input := range preview.Inputs {
		if !input.Editable && input.Definition.ExclusiveGroup != "" && input.HasValue {
			if value, ok := input.Value.(string); ok && strings.TrimSpace(value) != "" {
				fixedGroups[input.Definition.ExclusiveGroup] = input.Definition.Label
				if fixedGroups[input.Definition.ExclusiveGroup] == "" {
					fixedGroups[input.Definition.ExclusiveGroup] = input.Definition.Name
				}
			}
		}
		if input.Editable && !input.Hidden && input.Definition.ExclusiveGroup != "" {
			groups[input.Definition.ExclusiveGroup] = append(groups[input.Definition.ExclusiveGroup], i)
		}
	}
	for _, input := range preview.Inputs {
		if !input.Editable && input.HasValue {
			visibilityContext[input.Definition.Name] = input.Value
		}
		if !input.Editable {
			continue
		}
		def := input.Definition
		if def.OptionsFrom != "" && input.HasValue {
			def = withUnavailableSavedChoices(def, input.Value)
		}
		label := def.Label
		if label == "" {
			label = def.Name
		}
		if input.HasValue {
			values[def.Name] = input.Value
			if setupDisplayValue(input) {
				origin := input.Provenance
				def.Label = label + " [" + origin + "]"
			}
		}
		fullDefs = append(fullDefs, def)
		if input.Hidden {
			hiddenInputs = append(hiddenInputs, def.Name)
			continue
		}
		if len(input.HiddenChoices) > 0 {
			hiddenChoices[def.Name] = append([]string(nil), input.HiddenChoices...)
		}
		defs = append(defs, def)
	}
	usedNames := map[string]bool{}
	for _, input := range preview.Inputs {
		usedNames[input.Definition.Name] = true
	}
	for _, capability := range m.catalog {
		if capability.ID == preview.Key.Package && m.sourceLabels[capability.Dir] == preview.Key.Source {
			for _, input := range capability.Inputs {
				usedNames[input.Name] = true
			}
		}
	}
	for _, def := range fullDefs {
		usedNames[def.Name] = true
	}
	linked := map[string][]string{}
	for _, input := range preview.Inputs {
		if !input.Definition.Shared {
			continue
		}
		name := "__aact_share_" + input.Definition.Name
		for usedNames[name] {
			name = "_" + name
		}
		usedNames[name] = true
		preview.SharedApprovalFields[input.Definition.Name] = name
		label := input.Definition.Label
		if label == "" {
			label = input.Definition.Name
		}
		approval := catalog.Input{Name: name, Type: "boolean", Label: "Allow shared " + label, Hint: "Shared key: " + input.SharedPath}
		fullDefs = append(fullDefs, approval)
		defs = append(defs, approval)
		values[name] = input.SharedApproved
		entry := input.SharedPath
		if n := strings.LastIndex(entry, "/"); n >= 0 {
			entry = entry[:n]
		}
		linked[entry] = append(linked[entry], name)
	}
	if preview.MCP && preview.InstanceOrigin != "observed" {
		name := "__aact_runtime_shared"
		for usedNames[name] || name == destinationField {
			name = "_" + name
		}
		usedNames[name] = true
		preview.RuntimeSharingField = name
		sharing := catalog.Input{Name: name, Type: "boolean", Label: "Allow other AACT installations to use this instance", Scope: "instance", Hint: "Applied when the MCP container is started or replaced."}
		fullDefs = append(fullDefs, sharing)
		defs = append(defs, sharing)
		values[name] = preview.RuntimeShared
	}
	choices := make([]catalog.Choice, 0, len(preview.Destinations))
	selected := []string{}
	requiresNamedDestination := preview.MCP
	for _, destination := range workspaceDestinations(preview) {
		if requiresNamedDestination && strings.EqualFold(destination.ID, "all") {
			continue
		}
		name := destination.Name
		if name == "" {
			name = destination.ID
		}
		name = agents.DisplayName(name)
		path := destinationDisplayPath(preview, destination)
		label := name
		if path != "" {
			label += " — " + path
		}
		choices = append(choices, catalog.Choice{Value: destination.ID, Label: label, DisabledReason: destination.DisabledReason})
		if destination.Selected {
			selected = append(selected, destination.ID)
		}
	}
	if len(choices) > 0 {
		destinationDef := catalog.Input{Name: destinationField, Label: "Destinations", Type: "multichoice", Options: choices}
		defs = append(defs, destinationDef)
		fullDefs = append(fullDefs, destinationDef)
		values[destinationField] = selected
	} else {
		destinationField = ""
	}
	m.pendingSetupItemsField = ""
	m.pendingSetupItemsTouched = false
	if len(preview.Items) > 1 || (len(preview.Items) == 1 && !preview.DefaultSelection) {
		field := "__aact_components"
		for {
			collision := false
			for _, def := range fullDefs {
				if def.Name == field {
					collision = true
				}
			}
			if !collision {
				break
			}
			field = "_" + field
		}
		m.pendingSetupItemsField = field
		preview.ItemFieldName = field
		componentDef := catalog.Input{Name: field, Label: "Components selected to apply", Type: "multichoice", Options: componentOptions(preview, selected)}
		defs = append(defs, componentDef)
		fullDefs = append(fullDefs, componentDef)
		values[field] = append([]string{}, preview.SelectedItemIDs...)
	}
	replayValues := make(map[string]any, len(overrides))
	for name, value := range overrides {
		replayValues[name] = value
	}
	if m.workspace != nil && m.workspace.Key == preview.Key {
		for name, value := range m.workspace.cachedDraft() {
			replayValues[name] = value
		}
	}
	if m.pendingSetupItemsField != "" {
		if _, ok := replayValues[m.pendingSetupItemsField]; ok {
			m.pendingSetupItemsTouched = true
		}
	}
	m.pendingSetup = &preview
	m.pendingSetupField = destinationField
	m.form = forms.NewFormWithPresentation(m.ctx, fullDefs, values, visibilityContext, hiddenInputs, hiddenChoices)
	for _, names := range linked {
		if len(names) > 1 {
			m.form.LinkBooleanFields(names...)
		}
	}
	if m.workspace != nil && m.workspace.Key == preview.Key {
		m.form.SetBackNavigation(true)
	}
	name := preview.PackageName
	if name == "" {
		name = preview.Key.Package
	}
	title := "Install · " + name
	m.form.SetTitle(title)
	sections := workspaceFormSections(preview, defs, destinationField)
	m.form.SetSections(sections...)
	if m.workspace == nil || m.workspace.Key != preview.Key {
		selectedID := sectionAgentsID
		for _, section := range sections {
			if len(section.Fields) > 0 {
				selectedID = section.ID
				break
			}
		}
		m.form.SelectSectionID(selectedID)
	}
	for group, indices := range groups {
		if fixedGroups[group] != "" || len(indices) < 2 {
			continue
		}
		names := make([]string, 0, len(indices))
		for _, index := range indices {
			names = append(names, preview.Inputs[index].Definition.Name)
		}
		m.form.SetActiveExclusiveGroup(group, preview.ActiveInputGroups[group], names...)
	}
	for _, input := range preview.Inputs {
		if !input.Editable || input.Hidden {
			continue
		}
		if input.Definition.Type == "secret" && input.SecretSaved {
			m.form.SetHint(input.Definition.Name, "Credential saved · leave blank to keep")
		}
		if fixed := fixedGroups[input.Definition.ExclusiveGroup]; fixed != "" {
			m.form.SetDisabled(input.Definition.Name, fixed+" is fixed by target")
			continue
		}
		if input.Provenance == "saved" || input.Provenance == "Saved override" {
			name := input.Definition.Name
			m.form.SetResetValue(name, input.InheritedValue, input.HasInheritedValue)
			inheritedOrigin := input.InheritedOrigin
			if inheritedOrigin == "" {
				inheritedOrigin = "unset"
			}
			baseLabel := input.Definition.Label
			if baseLabel == "" {
				baseLabel = name
			}
			m.form.SetResetPresentation(name, baseLabel+" ["+inheritedOrigin+"]", setupProvenanceHint(inheritedOrigin, input.InheritedPath))
			m.form.SetOverridePresentation(name, baseLabel+" [unsaved override]", "Unsaved override · Will save as an override · Ctrl+R restore inherited value")
			m.form.SetHint(name, setupProvenanceHint("saved", input.ProvenancePath)+" · Ctrl+R restore inherited value")
		} else if setupDisplayValue(input) && input.ProvenancePath != "" {
			m.form.SetHint(input.Definition.Name, setupProvenanceHint(input.Provenance, input.ProvenancePath))
		}
	}
	if m.workspace != nil && m.workspace.Key == preview.Key {
		m.configureWorkspaceForm(preview)
	}
	// Preview values and synthetic destination controls define the initial
	// resolved state. Replayed overrides/drafts are the only changes that should
	// appear in the unsaved summary.
	m.configureComponentActions()
	m.form.MarkClean()
	if len(replayValues) > 0 {
		if err := m.form.ApplyValues(replayValues); err != nil {
			m.output = "Could not restore configuration draft: " + err.Error()
		}
	}
	m.form.SetSubmitLabel("Save")
	m.form.SetSubmitHidden(m.workspace != nil && m.workspace.Active && (!isInputSection(m.workspace.SectionID) || m.workspaceInputsReadOnly()))
	m.form.SetCancelHidden(m.workspace != nil && m.workspace.Active && (!isInputSection(m.workspace.SectionID) || m.workspaceInputsReadOnly()))
	_, _, width, height, ok := m.setupOverlayBounds()
	if !ok {
		width, height = m.width, m.height
	}
	m.form.Update(tea.WindowSizeMsg{Width: width, Height: height})
	m.refreshComponentAvailability()
}

func (m *Model) saveSetupInputs(values map[string]any, selectedAction ...string) tea.Cmd {
	backend, ok := m.backend.(setupInputSaveBackend)
	if !ok || m.pendingSetup == nil || m.workspace == nil {
		m.output = "Input-only save is unavailable for this target."
		return nil
	}
	preview := *m.pendingSetup
	request := viewmodel.SetupInstallRequest{SetupRequest: m.packInstanceRequest(preview.Key), Inputs: map[string]any{}, ActiveInputGroups: m.form.ActiveInputGroups(), ResetInputs: m.form.ResetFields()}
	resultKey := ""
	if preview.UI != nil {
		var saves []catalog.UIAction
		for _, action := range preview.UI.Actions {
			if action.Type == "save" && action.PublishSkill && action.GeneratorResult == "current" && m.manifestActionInSection(m.form.SectionID(), action) {
				saves = append(saves, action)
			}
		}
		if len(selectedAction) == 0 && len(saves) > 1 {
			m.output = "Choose the Save action for the table you want to save."
			m.form.PrepareRetry(m.output)
			return nil
		}
		for _, action := range saves {
			if len(selectedAction) > 0 && selectedAction[0] != action.ID {
				continue
			}
			resultKey = m.manifestResultKey(m.form.SectionID(), action.ID)
			if action.Skill != m.workspace.SkillBySection[resultKey] {
				m.output = "Scan the skill selected by this Save action before saving."
				m.form.PrepareRetry(m.output)
				return nil
			}
			if m.workspace.GeneratedBySection[resultKey] == nil {
				m.output = "Scan before saving so the skill uses the displayed result."
				m.form.PrepareRetry(m.output)
				return nil
			}
			request.Generated = m.workspace.GeneratedBySection[resultKey]
			request.GeneratedSkill = action.Skill
			request.TableEdits = make(map[string]map[string]map[string]any, len(preview.TableEdits))
			for id, edits := range preview.TableEdits {
				request.TableEdits[id] = edits
			}
			for _, table := range m.manifestResultTables(resultKey) {
				if edits, ok := m.workspace.TableEdits[table.ID]; ok {
					request.TableEdits[table.ID] = edits
				}
			}
			break
		}
	}
	request.SharedApprovals = sharedApprovals(preview, values)
	managed := m.workspace.Managed != nil
	standaloneSection := strings.HasPrefix(m.form.SectionID(), "manifest-section:")
	instanceSection := managed && m.form.SectionID() == sectionInstanceSettingsID
	if preview.RuntimeSharingField != "" && (instanceSection || (!managed && m.form.SectionID() == sectionInputsID)) {
		shared, ok := values[preview.RuntimeSharingField].(bool)
		if ok {
			request.RuntimeShared = &shared
		}
	}
	if managed && standaloneSection && m.workspace.Managed.TargetsShareInstance {
		request.InstanceOnly = true
		request.Ref = m.workspace.InstanceRef
		request.Ref.Name = m.workspace.Managed.Name
	}
	if managed {
		if instanceSection || !strings.HasSuffix(m.form.SectionID(), ":shared") {
			request.SharedApprovals = nil
		}
		filtered := []string{}
		for _, name := range request.ResetInputs {
			for _, input := range preview.Inputs {
				if input.Definition.Name == name && (input.Definition.Scope == "instance") == instanceSection {
					filtered = append(filtered, name)
				}
			}
		}
		request.ResetInputs = filtered
		if standaloneSection {
			request.ResetInputs = nil
			request.ActiveInputGroups = nil
		}
		if instanceSection {
			request.InstanceOnly = m.workspace.Managed.TargetsShareInstance
			request.Ref = m.workspace.InstanceRef
			request.Ref.Name = m.workspace.Managed.Name
			selected, _ := values[m.pendingSetupField].([]string)
			request.DestinationIDs = append([]string{}, selected...)
			request.ItemIDs = append([]string(nil), preview.SelectedItemIDs...)
			request.DefaultSelection = preview.DefaultSelection
			if m.pendingSetupItemsField != "" {
				items, _ := values[m.pendingSetupItemsField].([]string)
				request.ItemIDs = append([]string{}, items...)
				request.DefaultSelection = preview.DefaultSelection && !m.pendingSetupItemsTouched
			}
		}
	}
	for _, input := range preview.Inputs {
		if standaloneSection {
			continue
		}
		if managed && (input.Definition.Scope == "instance") != instanceSection {
			continue
		}
		if managed && !instanceSection && input.Definition.Shared != strings.HasSuffix(m.form.SectionID(), ":shared") {
			continue
		}
		if !input.Editable {
			continue
		}
		if (input.Definition.Shared || input.Definition.VaultPath != "") && input.Definition.Type != "secret" && !m.form.HasUnsavedField(input.Definition.Name) {
			continue
		}
		if value, exists := values[input.Definition.Name]; exists {
			request.Inputs[input.Definition.Name] = value
		}
	}
	inputsChanged := m.hasUnsavedSetupInputs() || m.form.HasUnsavedChanges()
	var savedFields []string
	if managed {
		if standaloneSection {
			savedFields = []string{}
		}
		for _, input := range preview.Inputs {
			if standaloneSection {
				continue
			}
			if (input.Definition.Scope == "instance") != instanceSection {
				continue
			}
			if !instanceSection && input.Definition.Shared != strings.HasSuffix(m.form.SectionID(), ":shared") {
				continue
			}
			savedFields = append(savedFields, input.Definition.Name)
			if field := preview.SharedApprovalFields[input.Definition.Name]; field != "" {
				savedFields = append(savedFields, field)
			}
		}
		if instanceSection {
			savedFields = append(savedFields, m.pendingSetupField, m.pendingSetupItemsField, preview.RuntimeSharingField)
		}
	}
	if request.Generated != nil && !instanceSection {
		request.ItemIDs = append([]string(nil), preview.SelectedItemIDs...)
		request.DefaultSelection = preview.DefaultSelection
		for _, destination := range preview.Destinations {
			if destination.Selected {
				request.DestinationIDs = append(request.DestinationIDs, destination.ID)
			}
		}
	}
	ctx, key, destination, tableSectionID := m.ctx, preview.Key, m.pendingSetupField, resultKey
	m.busy, m.action = true, "save inputs"
	return func() tea.Msg {
		var err error
		if instanceSection {
			if combined, ok := m.backend.(setupInstanceSaveBackend); ok {
				var result viewmodel.OperationResult
				result, err = combined.UISaveInstanceSettings(ctx, request)
				if err != nil && result.Saved {
					err = savedInstanceSettingsError{cause: err}
				}
			} else {
				err = errors.New("combined instance and agent settings are unavailable")
			}
		} else {
			err = backend.UISaveInputs(ctx, request)
			if err == nil && request.Generated != nil && len(request.DestinationIDs) > 0 {
				if installer, ok := m.backend.(setupAgentInstallBackend); ok {
					_, err = installer.UIInstallAgents(ctx, request)
				} else {
					err = errors.New("skill installation service unavailable")
				}
				if err != nil {
					err = savedInstanceSettingsError{cause: err}
				}
			}
		}
		var attention savedInputsAttention
		if err == nil || (errors.As(err, &attention) && attention.InputsSaved()) {
			if request.RuntimeShared != nil {
				preview.RuntimeShared = *request.RuntimeShared
			}
			if request.TableEdits != nil {
				preview.TableEdits = request.TableEdits
			}
			validationPreview := preview
			validationPreview.Inputs = append([]viewmodel.SetupInput(nil), preview.Inputs...)
			resetInputNames := make(map[string]bool, len(request.ResetInputs))
			for _, name := range request.ResetInputs {
				resetInputNames[name] = true
			}
			applySetupInputResetsToPreview(&preview, request.ResetInputs)
			for i := range preview.Inputs {
				input := &preview.Inputs[i]
				name := input.Definition.Name
				if approval, exists := request.SharedApprovals[name]; exists {
					input.SharedApproved = approval.Allowed
				}
				if resetInputNames[name] {
					continue
				}
				if value, exists := request.Inputs[name]; exists {
					input.Value, input.HasValue, input.Provenance = value, true, "saved"
					if input.Definition.Type == "secret" {
						secret, ok := value.(string)
						if ok && strings.TrimSpace(secret) != "" {
							input.SecretSaved = true
						}
					}
				}
			}
			preview.Configured, preview.ValidationIssues = validateSavedSetupInputs(validationPreview, request.Inputs, request.ActiveInputGroups, request.ResetInputs)
		}
		return setupInputsSavedMsg{key: key, preview: preview, destinationField: destination, err: err, inputsChanged: inputsChanged, savedFields: savedFields, tableSaved: request.TableEdits != nil, tableSectionID: tableSectionID}
	}
}

func sharedApprovals(preview viewmodel.SetupPreview, values map[string]any) map[string]viewmodel.SharedInputApproval {
	approvals := map[string]viewmodel.SharedInputApproval{}
	for _, input := range preview.Inputs {
		field := preview.SharedApprovalFields[input.Definition.Name]
		if field == "" {
			continue
		}
		allowed, _ := values[field].(bool)
		approvals[input.Definition.Name] = viewmodel.SharedInputApproval{Path: input.SharedPath, Allowed: allowed}
	}
	return approvals
}

func applySetupInputResetsToPreview(preview *viewmodel.SetupPreview, resetInputs []string) {
	if preview == nil || len(resetInputs) == 0 {
		return
	}
	reset := make(map[string]bool, len(resetInputs))
	for _, name := range resetInputs {
		reset[name] = true
	}
	for i := range preview.Inputs {
		input := &preview.Inputs[i]
		if !reset[input.Definition.Name] {
			continue
		}
		if input.HasInheritedValue {
			input.Value = input.InheritedValue
			input.HasValue = true
			input.Provenance = firstNonempty(input.InheritedOrigin, "inherited")
			input.ProvenancePath = input.InheritedPath
		} else {
			input.Value = nil
			input.HasValue = false
			input.Provenance = "unset"
			input.ProvenancePath = ""
		}
		if input.Definition.Type == "secret" {
			input.SecretSaved = false
		}
	}
}

func validateSavedSetupInputs(preview viewmodel.SetupPreview, submitted map[string]any, activeGroups map[string]string, resetInputs []string) (bool, []string) {
	definitions := make([]catalog.Input, 0, len(preview.Inputs))
	values := make(map[string]any, len(preview.Inputs)+len(submitted))
	reset := make(map[string]bool, len(resetInputs))
	for _, name := range resetInputs {
		reset[name] = true
	}
	for _, input := range preview.Inputs {
		name := input.Definition.Name
		definitions = append(definitions, input.Definition)
		if reset[name] {
			if input.HasInheritedValue {
				values[name] = input.InheritedValue
			}
			continue
		}
		if input.HasValue {
			values[name] = input.Value
		}
	}
	for name, value := range submitted {
		if secret, ok := value.(string); ok && strings.TrimSpace(secret) == "" && !reset[name] {
			if _, alreadyPresent := values[name]; alreadyPresent {
				continue
			}
		}
		values[name] = value
	}
	groups := make(map[string]string, len(activeGroups))
	for group, name := range activeGroups {
		groups[group] = name
	}
	if err := forms.ValidateActiveGroups(definitions, values, groups); err != nil {
		return false, []string{err.Error()}
	}
	return true, nil
}

func (m *Model) uninstallSelectedAgents() tea.Cmd {
	if m.workspace == nil || m.workspace.Preview == nil || m.form == nil || m.pendingSetupField == "" {
		m.output = "Agent selection is unavailable for uninstall."
		return nil
	}
	selected, _ := m.form.Values()[m.pendingSetupField].([]string)
	remove := make(map[string]bool, len(selected))
	for _, id := range selected {
		remove[id] = true
	}
	// An empty, non-nil destination set means uninstall every checked target.
	// Preserve that distinction from an omitted destination selection, which
	// the service interprets as the user's configured defaults.
	remaining := make([]string, 0, len(m.workspace.Preview.Destinations))
	for _, destination := range m.workspace.Preview.Destinations {
		if destination.Selected && !remove[destination.ID] {
			remaining = append(remaining, destination.ID)
		}
	}
	if len(selected) == 0 {
		m.output = "Select installed agents to uninstall."
		return nil
	}
	values := cloneSetupValues(m.form.Values())
	values[m.pendingSetupField] = remaining
	m.uninstallingAgents = true
	return m.applySetupWithReset(values, m.form.ResetFields())
}

func setupDisplayValue(input viewmodel.SetupInput) bool {
	if !input.HasValue {
		return false
	}
	if value, ok := input.Value.(string); ok {
		return strings.TrimSpace(value) != ""
	}
	return true
}

func setupProvenanceHint(origin, path string) string {
	file := filepath.Base(path)
	switch origin {
	case "saved":
		return "Saved override · editable"
	case "environment":
		return "Environment default · editable · " + file
	case "source":
		return "Source default · editable · " + file
	case "package":
		return "Package default · editable · " + file
	case "unset":
		return "No lower-precedence value"
	default:
		return origin + " · editable · " + file
	}
}

func withUnavailableSavedChoices(def catalog.Input, value any) catalog.Input {
	known := map[string]bool{}
	for _, option := range def.Options {
		known[option.Value] = true
	}
	selected := []string{}
	switch entries := value.(type) {
	case []string:
		selected = entries
	case []any:
		for _, entry := range entries {
			if text, ok := entry.(string); ok {
				selected = append(selected, text)
			}
		}
	}
	for _, entry := range selected {
		if known[entry] {
			continue
		}
		label := "Unavailable saved choice " + entry + " — deselect to remove"
		if entry == "" {
			label = "Empty saved entry — deselect to remove"
		}
		def.Options = append(def.Options, catalog.Choice{Value: entry, Label: label})
		known[entry] = true
	}
	return def
}

func (m *Model) applySetup(values map[string]any) tea.Cmd {
	var resetInputs []string
	if m.form != nil {
		resetInputs = m.form.ResetFields()
	}
	return m.applySetupWithReset(values, resetInputs)
}

func (m *Model) applySetupWithReset(values map[string]any, resetInputs []string) tea.Cmd {
	uninstallingAgents := m.uninstallingAgents
	m.uninstallingAgents = false
	if !uninstallingAgents && m.workspace != nil && m.workspace.Active && m.workspace.SectionID == sectionAgentsID && m.guardAgentAccessForDirtyInputs() {
		m.uninstallingAgents = false
		return nil
	}
	backend, ok := m.backend.(setupBackend)
	if !ok || m.pendingSetup == nil {
		m.output = "The active AACT backend does not support setup operations"
		return nil
	}
	if workspace := m.workspace; workspace != nil && workspace.Active && workspace.Instance != nil && workspace.Instance.Ownership != "local" && strings.TrimSpace(workspace.Instance.URL) == "" {
		m.output = nonempty(workspace.Instance.StartDisabledReason, "Cannot safely apply configuration: runtime ownership is unknown and no observed endpoint is available.")
		return nil
	}
	preview := *m.pendingSetup
	preview.Inputs = append([]viewmodel.SetupInput(nil), m.pendingSetup.Inputs...)
	activeGroups := make(map[string]string, len(preview.ActiveInputGroups))
	for group, input := range preview.ActiveInputGroups {
		activeGroups[group] = input
	}
	if m.form != nil {
		activeGroups = m.form.ActiveInputGroups()
	}
	for _, name := range resetInputs {
		for _, input := range preview.Inputs {
			if input.Definition.Name != name || input.Definition.ExclusiveGroup == "" {
				continue
			}
			if activeGroups[input.Definition.ExclusiveGroup] == name {
				activeGroups[input.Definition.ExclusiveGroup] = ""
			}
		}
	}
	if len(activeGroups) > 0 {
		preview.ActiveInputGroups = activeGroups
	}
	reset := make(map[string]bool, len(resetInputs))
	for _, name := range resetInputs {
		reset[name] = true
		for i := range preview.Inputs {
			input := &preview.Inputs[i]
			if input.Definition.Name != name {
				continue
			}
			input.Value = input.InheritedValue
			input.HasValue = input.HasInheritedValue
			input.Provenance = input.InheritedOrigin
			if input.Provenance == "" {
				input.Provenance = "unset"
			}
			input.ProvenancePath = input.InheritedPath
		}
	}

	if workspace := m.workspace; workspace != nil && workspace.Active && workspace.Key == preview.Key {
		for _, definition := range preview.MCPDefinitions {
			profile := m.instanceForMCPName(definition.Name)
			if profile == nil || profile.Ownership == "local" || strings.TrimSpace(profile.URL) != "" {
				continue
			}
			owner := nonempty(profile.Ownership, "unknown")
			m.output = fmt.Sprintf("Cannot safely attach MCP %q: %s ownership has no observed endpoint URI.", definition.Name, owner)
			return nil
		}
	}
	destinationField := m.pendingSetupField
	section := ""
	if m.workspace != nil && m.workspace.Key == preview.Key {
		section = m.workspace.Section
	} else if m.form != nil {
		section = m.form.SectionTitle()
	}
	origin := m.view
	m.pendingSetup = nil
	destinations, _ := values[destinationField].([]string)
	m.pendingSetupField = ""
	m.setupRetry = &setupRetryDraft{preview: preview, values: cloneSetupValues(values), resetInputs: append([]string(nil), resetInputs...), destinationField: destinationField, itemField: m.pendingSetupItemsField, itemsTouched: m.pendingSetupItemsTouched, origin: origin, section: section, uninstall: uninstallingAgents}
	m.setupOperationPending = true
	inputs := make(map[string]any, len(preview.Inputs))
	for _, input := range preview.Inputs {
		if !input.Editable {
			continue
		}
		if value, exists := values[input.Definition.Name]; exists && !reset[input.Definition.Name] {
			inputs[input.Definition.Name] = value
		}
	}
	request := viewmodel.SetupInstallRequest{
		SetupRequest: m.packInstanceRequest(preview.Key),
		Inputs:       inputs, ActiveInputGroups: activeGroups, ResetInputs: append([]string(nil), resetInputs...), DestinationIDs: destinations, Uninstall: uninstallingAgents,
		DefaultSelection: preview.DefaultSelection,
	}
	request.SharedApprovals = sharedApprovals(preview, values)
	if m.pendingSetupItemsField != "" {
		items, _ := values[m.pendingSetupItemsField].([]string)
		request.ItemIDs = make([]string, len(items))
		copy(request.ItemIDs, items)
		request.DefaultSelection = preview.DefaultSelection && !m.pendingSetupItemsTouched
	}
	if workspace := m.workspace; workspace != nil && workspace.Active && workspace.Key == preview.Key {
		var profiles []viewmodel.Instance
		if workspace.InstanceSnapshot != nil {
			profiles = workspace.InstanceSnapshot.Profiles
		}
		if len(profiles) == 0 && workspace.Instance != nil {
			profiles = []viewmodel.Instance{*workspace.Instance}
		}
		packageDef := catalog.Package{}
		for _, candidate := range m.catalog {
			if candidate.ID == preview.Key.Package && m.sourceLabels[candidate.Dir] == preview.Key.Source {
				packageDef = candidate
				break
			}
		}
		matchedExternal := map[string]string{}
		for _, definition := range preview.MCPDefinitions {
			for _, profile := range profiles {
				matchingMCP := profile.Key.MCPDefinition == definition.Name
				if profile.Key.Parent() != preview.Key.Parent() || !matchingMCP || profile.Ownership == "local" || strings.TrimSpace(profile.URL) == "" {
					continue
				}
				matchedExternal[definition.Name] = strings.TrimSpace(profile.URL)
			}
		}
		if len(matchedExternal) > 0 {
			if packageDef.MCP != nil && len(preview.MCPDefinitions) == 1 {
				request.ExternalURL = matchedExternal[preview.MCPDefinitions[0].Name]
			} else {
				request.ExternalURLs = matchedExternal
			}
		}
	}
	m.busy = true
	m.action = "install"
	if uninstallingAgents {
		m.action = "uninstall"
	}
	m.progressStep = ""
	m.progressOutput = ""
	m.progressFrame = 0
	m.progressStarted = time.Now()
	m.progressLastOutput = time.Time{}
	m.progressOffset = 0
	m.home.Modal = nil
	m.setupOperationID++
	setupID := m.setupOperationID
	ctx := m.ctx
	request.Inputs = cloneSetupValues(request.Inputs)
	if request.DestinationIDs != nil {
		request.DestinationIDs = append([]string{}, request.DestinationIDs...)
	}
	if len(request.ExternalURLs) > 0 {
		urls := make(map[string]string, len(request.ExternalURLs))
		for name, endpoint := range request.ExternalURLs {
			urls[name] = endpoint
		}
		request.ExternalURLs = urls
	}
	progressEvents := make(chan viewmodel.OperationProgress, 32)
	progressDone := make(chan struct{})
	m.setupProgressEvents = progressEvents
	m.setupProgressDone = progressDone
	emitter := setupProgressEmitter{ctx: ctx, events: progressEvents, done: progressDone}
	ctx = viewmodel.WithOperationProgress(ctx, emitter.emit)
	stagedWorkspace := m.workspace != nil && m.workspace.Active
	operationCmd := func() tea.Msg {
		defer close(progressDone)
		var result viewmodel.OperationResult
		var err error
		if stagedWorkspace {
			if staged, ok := backend.(setupAgentInstallBackend); ok {
				result, err = staged.UIInstallAgents(ctx, request)
			} else {
				err = fmt.Errorf("agent-only install service unavailable; refusing to run the combined save/start operation")
			}
		} else {
			result, err = backend.UIInstall(ctx, request)
		}
		structured := result
		structured.SavedApplicable = true
		lines := []string{}
		if result.Saved {
			lines = append(lines, "Inputs saved")
		}
		if result.Message != "" {
			lines = append(lines, result.Message)
		}
		if len(result.Errors) > 0 || err != nil {
			if result.Step != "" {
				lines = append(lines, "Step: "+result.Step)
			}
			if result.Target != "" {
				lines = append(lines, "Target: "+result.Target)
			}
		}
		for _, change := range result.Changes {
			lines = append(lines, fmt.Sprintf("%s: %s configured", change.AgentID, change.Component))
		}
		lines = append(lines, result.Errors...)
		return operationMsg{origin: origin, output: strings.Join(lines, "\n"), err: err, failed: len(result.Errors) > 0, step: result.Step, target: result.Target, setupID: setupID, result: &structured}
	}
	return tea.Batch(operationCmd, waitSetupProgress(setupID, progressEvents, progressDone, ctx), setupProgressTick(setupID))
}

func waitSetupProgress(setupID uint64, events <-chan viewmodel.OperationProgress, done <-chan struct{}, ctx context.Context) tea.Cmd {
	return func() tea.Msg {
		select {
		case progress := <-events:
			return setupProgressMsg{setupID: setupID, progress: progress}
		case <-done:
			return setupProgressClosedMsg{setupID: setupID}
		case <-ctx.Done():
			return setupProgressClosedMsg{setupID: setupID}
		}
	}
}

func setupProgressTick(setupID uint64) tea.Cmd {
	return tea.Tick(150*time.Millisecond, func(time.Time) tea.Msg {
		return setupProgressTickMsg{setupID: setupID}
	})
}

func cloneSetupValues(values map[string]any) map[string]any {
	copyValues := make(map[string]any, len(values))
	for name, value := range values {
		if list, ok := value.([]string); ok {
			if list == nil {
				copyValues[name] = []string(nil)
			} else {
				copyValues[name] = append([]string{}, list...)
			}
		} else {
			copyValues[name] = value
		}
	}
	return copyValues
}

func setupTargetLabel(key state.Key) string {
	parts := []string{}
	if key.Source != "" && key.Package != "" {
		parts = append(parts, key.Source+" / "+key.Package)
	} else if key.Package != "" {
		parts = append(parts, key.Package)
	}
	if key.Instance != "" {
		parts = append(parts, "Instance "+key.Instance)
	}
	if key.Target != "" {
		parts = append(parts, "Target "+key.Target)
	}
	return strings.Join(parts, " · ")
}
