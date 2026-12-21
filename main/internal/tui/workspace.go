package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/catalog"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/config"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/forms"
	mcpruntime "github.com/paulharkink/another-agent-capability-toolkit/main/internal/mcp"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/state"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/viewmodel"
)

// workspaceDestinations keeps each destination identity intact for selection
// and achievement reconciliation.
func workspaceDestinations(preview viewmodel.SetupPreview) []viewmodel.SetupDestination {
	return preview.Destinations
}

func destinationDisplayPath(preview viewmodel.SetupPreview, destination viewmodel.SetupDestination) string {
	if !preview.MCP {
		return firstNonempty(destination.Path, destination.SkillsPath)
	}
	configPath := firstNonempty(destination.ConfigPath, destination.Path)
	skillsPath := destination.SkillsPath
	if skillsPath == "" || filepath.Clean(skillsPath) == filepath.Clean(configPath) {
		return configPath
	}
	return "skills: " + skillsPath + " · config: " + configPath
}

func setupInputDisplayValue(input viewmodel.SetupInput) string {
	hidden := func(value string) bool {
		for _, hiddenValue := range input.HiddenChoices {
			if value == hiddenValue {
				return true
			}
		}
		return false
	}
	switch value := input.Value.(type) {
	case string:
		if hidden(value) {
			return "hidden selection"
		}
		return value
	case []string:
		visible := make([]string, 0, len(value))
		hasHidden := false
		for _, selected := range value {
			if hidden(selected) {
				hasHidden = true
				continue
			}
			visible = append(visible, selected)
		}
		if hasHidden {
			visible = append(visible, "hidden selection")
		}
		return fmt.Sprint(visible)
	default:
		return fmt.Sprint(value)
	}
}

func firstNonempty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

type tableEditState struct {
	parent    *forms.FormModel
	sectionID string
	row       map[string]any
	tableID   string
	rowKey    string
	resultKey string
}

func (m *Model) manifestSectionMatches(workspaceID string, section catalog.Section) bool {
	if len(section.Fields) == 0 {
		return workspaceID == "manifest-section:"+section.ID
	}
	for _, workspace := range m.form.Sections() {
		if workspace.ID == workspaceID {
			for _, field := range section.Fields {
				if slices.Contains(workspace.Fields, field) {
					return true
				}
			}
		}
	}
	return false
}

func (m *Model) manifestResultKey(workspaceID, actionID string) string {
	for _, section := range m.pendingSetup.UI.Sections {
		if m.manifestSectionMatches(workspaceID, section) && slices.Contains(section.Actions, actionID) {
			return workspaceID + "\x00" + section.ID
		}
	}
	return ""
}

func (m *Model) manifestResultTables(resultKey string) []catalog.UITable {
	parts := strings.SplitN(resultKey, "\x00", 2)
	if len(parts) != 2 || m.pendingSetup == nil || m.pendingSetup.UI == nil {
		return nil
	}
	for _, section := range m.pendingSetup.UI.Sections {
		if section.ID == parts[1] {
			var tables []catalog.UITable
			for _, table := range m.pendingSetup.UI.Tables {
				if slices.Contains(section.Tables, table.ID) {
					tables = append(tables, table)
				}
			}
			return tables
		}
	}
	return nil
}

func (m *Model) manifestSaveAction(resultKey string) string {
	parts := strings.SplitN(resultKey, "\x00", 2)
	if len(parts) != 2 || m.pendingSetup == nil || m.pendingSetup.UI == nil {
		return ""
	}
	for _, section := range m.pendingSetup.UI.Sections {
		if section.ID == parts[1] {
			for _, id := range section.Actions {
				for _, action := range m.pendingSetup.UI.Actions {
					if action.ID == id && action.Type == "save" {
						return id
					}
				}
			}
		}
	}
	return ""
}

func manifestRowKey(table catalog.UITable, row map[string]any) (string, error) {
	values := make([]any, 0, len(table.RowKey))
	for _, field := range table.RowKey {
		value, ok := row[field]
		if !ok || value == nil {
			return "", fmt.Errorf("table %s row lacks key %s", table.ID, field)
		}
		values = append(values, value)
	}
	key, err := json.Marshal(values)
	return string(key), err
}

func mergeManifestTableEdits(tables []catalog.UITable, generated map[string]any, edits map[string]map[string]map[string]any) error {
	for _, table := range tables {
		seen := map[string]bool{}
		rows := manifestTableRows(table, generated)
		if rows == nil {
			return fmt.Errorf("table %s source %q is not an array", table.ID, table.RowsFrom)
		}
		for _, value := range rows {
			row, ok := value.(map[string]any)
			if !ok {
				return fmt.Errorf("table %s contains a non-object row", table.ID)
			}
			key, err := manifestRowKey(table, row)
			if err != nil {
				return err
			}
			if seen[key] {
				return fmt.Errorf("table %s contains duplicate row key %s", table.ID, key)
			}
			seen[key] = true
			for _, column := range table.Columns {
				if column.Editable {
					if value, exists := edits[table.ID][key][column.Field]; exists {
						row[column.Field] = value
					}
				}
			}
		}
	}
	return nil
}

func manifestTableRows(table catalog.UITable, generated map[string]any) []any {
	var value any = generated
	for _, part := range strings.Split(strings.TrimPrefix(table.RowsFrom, "generated."), ".") {
		object, ok := value.(map[string]any)
		if !ok {
			return nil
		}
		value = object[part]
	}
	rows, _ := value.([]any)
	return rows
}

func manifestTableRowLabel(table catalog.UITable, row map[string]any) string {
	var labels []string
	for _, column := range table.Columns {
		if !column.Editable {
			switch value := row[column.Field].(type) {
			case string, bool, float64, json.Number:
				labels = append(labels, fmt.Sprint(value))
			}
		}
	}
	if len(labels) > 0 {
		return strings.Join(labels, " · ")
	}
	return table.ID
}

func (m *Model) refreshManifestTableSection(sectionID string) {
	if m.pendingSetup == nil || m.pendingSetup.UI == nil || m.form == nil {
		return
	}
	actions := m.form.SectionActionsID(sectionID)
	actions = slices.DeleteFunc(actions, func(action forms.FormAction) bool { return strings.HasPrefix(action.ID, "table-edit:") })
	var lines []string
	for _, section := range m.pendingSetup.UI.Sections {
		if !m.manifestSectionMatches(sectionID, section) {
			continue
		}
		resultKey := sectionID + "\x00" + section.ID
		generated := m.workspace.GeneratedBySection[resultKey]
		if generated == nil {
			continue
		}
		tables := m.manifestResultTables(resultKey)
		lines = append(lines, manifestTableLines(tables, generated)...)
		for _, table := range tables {
			for i, value := range manifestTableRows(table, generated) {
				row, ok := value.(map[string]any)
				if !ok {
					continue
				}
				actions = append(actions, forms.FormAction{ID: fmt.Sprintf("table-edit:%s:%d", table.ID, i), Label: "Edit " + manifestTableRowLabel(table, row)})
			}
		}
	}
	m.form.SetSectionContentID(sectionID, lines)
	m.form.SetSectionActionsID(sectionID, actions...)
}

func (m *Model) manifestActionInSection(sectionID string, action catalog.UIAction) bool {
	if m.form == nil || m.pendingSetup == nil || m.pendingSetup.UI == nil {
		return false
	}
	var workspaceFields []string
	for _, section := range m.form.Sections() {
		if section.ID == sectionID {
			workspaceFields = section.Fields
			break
		}
	}
	for _, section := range m.pendingSetup.UI.Sections {
		if !slices.Contains(section.Actions, action.ID) {
			continue
		}
		if len(section.Fields) == 0 && sectionID == "manifest-section:"+section.ID {
			return true
		}
		for _, field := range section.Fields {
			if slices.Contains(workspaceFields, field) {
				return true
			}
		}
	}
	return false
}

func (m *Model) openManifestTableRow(sectionID, actionID string) tea.Cmd {
	for _, section := range m.pendingSetup.UI.Sections {
		if !m.manifestSectionMatches(sectionID, section) {
			continue
		}
		resultKey := sectionID + "\x00" + section.ID
		for _, table := range m.manifestResultTables(resultKey) {
			for i, value := range manifestTableRows(table, m.workspace.GeneratedBySection[resultKey]) {
				if actionID != fmt.Sprintf("table-edit:%s:%d", table.ID, i) {
					continue
				}
				row, ok := value.(map[string]any)
				if !ok {
					return nil
				}
				var inputs []catalog.Input
				prefill := map[string]any{}
				for _, column := range table.Columns {
					if column.Editable {
						inputs = append(inputs, catalog.Input{Name: column.Field, Label: column.Label, Type: column.Type})
						if value, exists := row[column.Field]; exists {
							prefill[column.Field] = value
						}
					}
				}
				key, err := manifestRowKey(table, row)
				if err != nil {
					m.output = err.Error()
					return nil
				}
				m.tableEdit = &tableEditState{parent: m.form, sectionID: sectionID, row: row, tableID: table.ID, rowKey: key, resultKey: resultKey}
				m.form = forms.NewForm(m.ctx, inputs, prefill)
				m.form.SetTitle("Edit " + manifestTableRowLabel(table, row))
				m.form.SetSubmitLabel("Done")
				_, _, width, height, ok := m.setupOverlayBounds()
				if ok {
					m.form.Update(tea.WindowSizeMsg{Width: width, Height: height})
				}
				return nil
			}
		}
	}
	return nil
}

func manifestTableLines(tables []catalog.UITable, generated map[string]any) []string {
	var lines []string
	for _, table := range tables {
		rows := manifestTableRows(table, generated)
		if rows == nil {
			lines = append(lines, table.ID+": no rows")
			continue
		}
		headings := make([]string, 0, len(table.Columns))
		for _, column := range table.Columns {
			headings = append(headings, column.Label)
		}
		lines = append(lines, strings.Join(headings, " | "))
		for _, value := range rows {
			row, ok := value.(map[string]any)
			if !ok {
				continue
			}
			fields := make([]string, 0, len(table.Columns))
			for _, column := range table.Columns {
				if v, exists := row[column.Field]; exists {
					cell := fmt.Sprint(v)
					cell = strings.ReplaceAll(cell, "|", "\\|")
					cell = strings.ReplaceAll(cell, "\n", " ↵ ")
					fields = append(fields, cell)
				} else {
					fields = append(fields, "")
				}
			}
			lines = append(lines, strings.Join(fields, " | "))
		}
	}
	return lines
}

const (
	sectionInputsID           = "tool:inputs"
	sectionSharedInputsID     = "tool:shared-inputs"
	sectionOverviewID         = "tool:overview"
	sectionAgentsID           = "tool:agent-access"
	sectionEndpointID         = "tool:endpoint"
	sectionRuntimeID          = "tool:runtime"
	sectionLogsID             = "tool:logs"
	sectionInformationID      = "tool:information"
	sectionInstanceSettingsID = "instance:settings"
)

func isInputSection(id string) bool {
	return id == sectionInputsID || id == sectionSharedInputsID || id == sectionInstanceSettingsID || strings.HasPrefix(id, "target:") || strings.HasPrefix(id, "manifest-section:")
}

// workspaceState is the cached editor context for one exact target. It keeps
// the invoking layer and profile observation beside the target draft so later
// route handling can restore Back without losing the parent selection.
type workspaceState struct {
	Managed              *viewmodel.ManagedCapabilityInstance
	ManagedDrafts        map[string]map[string]any
	InstanceRef          config.InstanceRef
	Key                  state.Key
	SelectedMCP          string
	SelectedRuntimeID    string
	RuntimeRecordTargets []runtimeRecordTarget
	Section              string
	SectionID            string
	InvokingView         string
	InvokingSelection    int
	Active               bool
	Existing             bool
	Installed            bool
	AgentAccessStatus    map[string]agentAccessInstallStatus
	AgentAccessObserved  bool
	InputsSaved          bool
	SaveNotice           string
	AgentActionsKnown    bool
	AgentActionsDisabled bool
	ObservedOnly         bool
	Preview              *viewmodel.SetupPreview
	Instance             *viewmodel.Instance
	InstanceSnapshot     *viewmodel.InstanceSnapshot
	Draft                map[string]any
	GeneratedBySection   map[string]map[string]any
	SkillBySection       map[string]string
	DirtyTableSections   map[string]bool
	TableEdits           map[string]map[string]map[string]any
	TableDirty           bool
	TableSectionID       string
}

type agentAccessInstallStatus struct {
	Installed bool
	MCP       bool
}

type runtimeRecordTarget struct {
	Key       state.Key
	ID        string
	Ownership string
}

const runtimeManagedElsewhereReason = "Runtime belongs to another installation (another AACT installation); manage it there."

func (m *Model) workspaceForeignRuntimeReason(mcpName string) string {
	if m.workspace == nil {
		return ""
	}
	parent := m.workspaceObservedForeignCapability()
	if parent == nil {
		return ""
	}
	return firstNonempty(parent.ManagementReason, parent.ConfigError, runtimeManagedElsewhereReason)
}

func observedForeignRunningRuntime(ownership, status string) bool {
	return ownership == "other-aact" && strings.EqualFold(strings.TrimSpace(status), "running")
}

func (m *Model) workspaceObservedForeignCapability() *viewmodel.CapabilityInstance {
	if m.workspace == nil {
		return nil
	}
	snapshot, ok := m.capabilityInstances[m.workspace.Key.Package]
	if !ok {
		return nil
	}
	for _, instance := range capabilityInstances(snapshot) {
		if capabilityInstanceKey(instance).Parent() != m.workspace.Key.Parent() || instance.Origin != "observed" || instance.ConfigStatus != "read-only" || instance.Ownership != "other-aact" {
			continue
		}
		copy := instance
		return &copy
	}
	return nil
}

func (m *Model) workspaceInputsReadOnly() bool {
	return m.workspaceForeignRuntimeReason("") != ""
}

type runtimeRecordRemovalBackend interface {
	UIRemoveRuntimeRecord(context.Context, state.Key, string) (string, error)
}

func (m *Model) refreshObservedWorkspaceFacts() {
	if m.workspace == nil || !m.workspace.ObservedOnly || m.workspace.Instance == nil || m.form == nil {
		return
	}
	profile := m.workspace.Instance
	key := m.workspace.Key
	registered := "none observed"
	if len(profile.RegisteredAgents) > 0 {
		registered = strings.Join(profile.RegisteredAgents, ", ")
	}
	m.form.SetSectionContentID(sectionOverviewID, []string{
		"Package configuration unavailable: this package is absent from the local catalog.",
		"Capability Pack: " + key.Source + " · Capability: " + key.Package,
		"Runtime: " + nonempty(profile.RuntimeStatus, "unknown") + " · Ownership: " + nonempty(profile.Ownership, "unknown"),
		"Locate the Capability Pack directory to edit capability settings and manage complete agent bindings.",
	})
	m.form.SetSectionContentID(sectionAgentsID, []string{
		"Observed registrations: " + registered,
		"Complete agent bindings require the Capability Pack catalog. Locate the pack directory to manage them.",
	})
	m.form.SetSectionContentID(sectionEndpointID, []string{
		"Endpoint: " + nonempty(profile.URL, "not configured"),
		"Transport: " + nonempty(profile.Transport, "unknown"),
		"Connection checks observe this endpoint and do not change its configuration.",
	})
	checkDisabled := ""
	if profile.URL == "" {
		checkDisabled = "No MCP endpoint is configured"
	} else if _, ok := m.backend.(connectionBackend); !ok {
		checkDisabled = "The active AACT backend does not provide connection checks"
	}
	m.form.SetSectionActionsID(sectionEndpointID, forms.FormAction{ID: "check-connection", Label: "Check connection", Disabled: checkDisabled})
	m.form.SetSectionContentID(sectionInformationID, []string{
		"Observed instance: Capability Pack " + key.Source + " · Capability " + key.Package + " · Instance " + key.Instance,
		"Observed endpoint: " + nonempty(profile.URL, "unavailable"),
		"Observed transport: " + nonempty(profile.Transport, "unknown"),
		"Runtime status: " + nonempty(profile.RuntimeStatus, "unknown"),
		"Runtime ownership: " + nonempty(profile.Ownership, "unknown"),
		"This workspace reflects observed instance facts; it does not imply package installation or local runtime ownership.",
	})
	m.form.SetSectionActionsID(sectionOverviewID, forms.FormAction{ID: "locate-source", Label: "Locate Capability Pack"})
	m.form.SetSectionActionsID(sectionAgentsID, forms.FormAction{ID: "locate-source", Label: "Locate Capability Pack"})
}

func (s *workspaceState) cacheDraft(draft map[string]any) { s.Draft = cloneSetupValues(draft) }
func (s workspaceState) cachedDraft() map[string]any      { return cloneSetupValues(s.Draft) }

func (m *Model) switchManagedTarget(name, section string) tea.Cmd {
	previous := m.workspace
	if previous == nil || previous.Managed == nil {
		return nil
	}
	var target *viewmodel.CapabilityInstance
	for i := range previous.Managed.Targets {
		if previous.Managed.Targets[i].Ref.Name == name {
			target = &previous.Managed.Targets[i]
			break
		}
	}
	if target == nil {
		return nil
	}
	drafts := previous.ManagedDrafts
	if drafts == nil {
		drafts = map[string]map[string]any{}
	}
	if m.form != nil {
		instanceDraft, targetDraft := map[string]any{}, map[string]any{}
		values := m.form.Values()
		if m.pendingSetup != nil {
			for _, input := range m.pendingSetup.Inputs {
				names := []string{input.Definition.Name, m.pendingSetup.SharedApprovalFields[input.Definition.Name]}
				for _, field := range names {
					if field == "" || !m.form.HasUnsavedField(field) {
						continue
					}
					if input.Definition.Scope == "instance" {
						instanceDraft[field] = values[field]
					} else {
						targetDraft[field] = values[field]
					}
				}
			}
		}
		if m.pendingSetupField != "" && m.form.HasUnsavedField(m.pendingSetupField) {
			instanceDraft[m.pendingSetupField] = values[m.pendingSetupField]
		}
		if m.pendingSetupItemsField != "" && m.form.HasUnsavedField(m.pendingSetupItemsField) {
			instanceDraft[m.pendingSetupItemsField] = values[m.pendingSetupItemsField]
		}
		if m.pendingSetup != nil {
			field := m.pendingSetup.RuntimeSharingField
			if field != "" && m.form.HasUnsavedField(field) {
				instanceDraft[field] = values[field]
			}
		}
		drafts[""] = instanceDraft
		drafts[previous.Key.Target] = targetDraft
	}
	cmd := m.openTargetWorkspace(viewmodel.SetupRequest{Ref: target.Ref}, "Overview")
	m.form = nil
	if m.workspace != nil {
		m.workspace.Managed = previous.Managed
		m.workspace.ManagedDrafts = drafts
		m.workspace.Draft = cloneSetupValues(drafts[name])
		if m.workspace.Draft == nil {
			m.workspace.Draft = map[string]any{}
		}
		for field, value := range drafts[""] {
			m.workspace.Draft[field] = value
		}
		m.workspace.SectionID = section
		m.workspace.Section = "Target: " + name
		m.workspace.InvokingView, m.workspace.InvokingSelection = previous.InvokingView, previous.InvokingSelection
	}
	return cmd
}

func workspaceInformationLines(preview viewmodel.SetupPreview, width int) []string {
	inner := max(20, width)
	name := preview.PackageName
	if name == "" {
		name = preview.Key.Package
	}
	lines := []string{
		"Capability information",
		fmt.Sprintf("Capability: %s · package %s", name, preview.Key.Package),
		fmt.Sprintf("Capability Pack: %s · directory %s", preview.Key.Source, preview.SourceRoot),
	}
	if preview.CredentialState != "" {
		lines = append(lines, "Credential state: "+preview.CredentialState)
	}
	if preview.CredentialNote != "" {
		lines = append(lines, splitDisplayLine("Credential note: "+preview.CredentialNote, inner)...)
	}
	instancePath := preview.InstancePath
	if instancePath == "" {
		instancePath = preview.ProfilePath
	}
	if instancePath != "" {
		lines = append(lines, "Target: "+preview.Key.Target, "Pack target TOML (read-only): "+instancePath)
	} else if preview.TargetPath != "" {
		lines = append(lines, "Target: "+preview.Key.Target, "Exact TOML: "+preview.TargetPath)
	}
	instanceTOML := preview.InstanceTOML
	if instanceTOML == "" {
		instanceTOML = preview.ProfileTOML
	}
	if instanceTOML != "" {
		lines = append(lines, "Read-only instance TOML")
		for _, line := range strings.Split(strings.TrimSuffix(instanceTOML, "\n"), "\n") {
			lines = append(lines, splitDisplayLine(line, inner)...)
		}
	} else if preview.TargetTOML != "" {
		lines = append(lines, "Raw TOML")
		for _, rawLine := range strings.Split(strings.TrimSuffix(preview.TargetTOML, "\n"), "\n") {
			lines = append(lines, splitDisplayLine(rawLine, inner)...)
		}
	} else {
		lines = append(lines, "Raw TOML: (empty)")
	}
	lines = append(lines, "Resolved inputs and value origins")
	for _, input := range preview.Inputs {
		if input.Hidden || !input.HasValue {
			continue
		}
		label := input.Definition.Label
		if label == "" {
			label = input.Definition.Name
		}
		path := input.ProvenancePath
		if path == "" {
			path = "path unavailable"
		}
		lines = append(lines, splitDisplayLine(fmt.Sprintf("%s: %s · from %s · %s", label, setupInputDisplayValue(input), input.Provenance, path), inner)...)
	}
	destinations := workspaceDestinations(preview)
	if preview.MCP {
		lines = append(lines, "Agent destinations · planned skill and MCP configuration paths")
	} else {
		lines = append(lines, "Agent destinations · skill directories")
	}
	if len(destinations) == 0 {
		lines = append(lines, "No named agent destinations are available")
	} else {
		for _, destination := range destinations {
			selection := "not selected"
			if destination.Selected {
				selection = "selected for apply"
			}
			path := destinationDisplayPath(preview, destination)
			lines = append(lines, splitDisplayLine(fmt.Sprintf("%s · %s · %s", destination.ID, selection, path), inner)...)
			if destination.Detection != "" {
				lines = append(lines, splitDisplayLine("Detection: "+destination.Detection, inner)...)
			}
			if destination.Note != "" {
				lines = append(lines, splitDisplayLine("Note: "+destination.Note, inner)...)
			}
			if destination.DisabledReason != "" {
				lines = append(lines, splitDisplayLine("Unavailable for new setup: "+destination.DisabledReason, inner)...)
			}
		}
	}
	return lines
}

func workspaceOverviewLines(preview viewmodel.SetupPreview, installed bool, profile *viewmodel.Instance) []string {
	if profile != nil && observedForeignRunningRuntime(profile.Ownership, profile.RuntimeStatus) {
		return []string{
			"Inputs are managed by another AACT installation.",
			"MCP runtime: " + nonempty(profile.RuntimeStatus, "unknown"),
			"Ownership: " + nonempty(profile.Ownership, "unknown"),
			"Endpoint: " + nonempty(profile.URL, "not configured"),
		}
	}
	configuration := "not saved"
	if preview.Configured {
		configuration = "saved"
	}
	installation := "not recorded"
	if installed {
		installation = "recorded"
	}
	lines := []string{"Configuration: " + configuration + " · package installation: " + installation}
	if !preview.MCP {
		lines = append(lines, "Next: review package settings, then Save and apply.")
		return lines
	}
	if profile == nil {
		lines = append(lines, "MCP runtime: not observed", "Ownership: unknown", "Endpoint: not configured")
		lines = append(lines, "Next: edit configuration, then use Save and apply.")
		return lines
	}
	runtime := profile.RuntimeStatus
	if runtime == "" {
		runtime = "unknown"
	}
	owner := profile.Ownership
	if owner == "" {
		owner = "unknown"
	}
	lines = append(lines, "MCP runtime: "+runtime, "Ownership: "+owner, "Endpoint: "+nonempty(profile.URL, "not configured"))
	return lines
}

func workspaceProfileInformationLines(profile *viewmodel.Instance) []string {
	if profile == nil {
		return nil
	}
	status := nonempty(profile.RuntimeStatus, "unknown")
	owner := nonempty(profile.Ownership, "unknown")
	endpoint := nonempty(profile.URL, "not configured")
	lines := []string{"Selected MCP definition", "Endpoint URI: " + endpoint, "Live runtime status: " + status, "Runtime ownership: " + owner}
	if profile.RegistrationDisabledReason != "" {
		lines = append(lines, "Registration availability: "+profile.RegistrationDisabledReason)
	}
	observedAt := profile.ObservedAt
	if observedAt.IsZero() {
		observedAt = profile.LastActionAt
	}
	if observedAt.IsZero() {
		lines = append(lines, "Live observation time: unavailable")
	} else {
		freshness := "current"
		if profile.ObservationStale {
			freshness = "stale"
		}
		lines = append(lines, fmt.Sprintf("Live observation: %s · %s", freshness, observedAt.Format(time.RFC3339)))
	}
	if profile.LocalLastAction != "" {
		lastAction := "Local last action: " + profile.LocalLastAction
		if !profile.LocalLastActionAt.IsZero() {
			lastAction += " · " + profile.LocalLastActionAt.Format(time.RFC3339)
		}
		lines = append(lines, lastAction)
	}
	if len(profile.RegisteredAgents) == 0 {
		lines = append(lines, "Local registrations: none")
	} else {
		lines = append(lines, "Local registrations: "+strings.Join(profile.RegisteredAgents, ", "))
	}
	return lines
}

func nonempty(value, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return value
}

func (m *Model) instanceForMCPName(name string) *viewmodel.Instance {
	if m.workspace == nil {
		return nil
	}
	if m.workspace.InstanceRef.CapabilityID != "" {
		for _, p := range m.capabilityInstances[m.workspace.Key.Package].Instances {
			if p.Key != m.workspace.Key && !(p.Origin == "observed" && p.Key.Parent() == m.workspace.Key.Parent()) {
				continue
			}
			for _, r := range p.MCPs {
				if r.MCPID == name {
					return configurationRuntimeInstance(p, r, m.workspace.Preview)
				}
			}
		}
	}
	key := m.workspace.Key
	if snapshot := m.workspace.InstanceSnapshot; snapshot != nil {
		for _, profile := range runtimeInstances(snapshot) {
			if profile.Key.Parent() == key.Parent() && (profile.Key.Target == "" || profile.Key.Target == key.Target) && profile.Key.MCPDefinition == name {
				copy := profile
				return &copy
			}
		}
	}
	for _, instance := range m.mcps {
		if instance.Key.Parent() == key.Parent() && (instance.Key.Target == "" || instance.Key.Target == key.Target) && instance.Key.MCPDefinition == name {
			return &viewmodel.Instance{Key: instance.Key, Name: instance.Name, URL: instance.URL, RuntimeStatus: instance.Status, Ownership: instance.Ownership}
		}
	}
	if m.workspace.Instance != nil && m.workspace.Instance.Key.MCPDefinition == name {
		copy := *m.workspace.Instance
		return &copy
	}
	if m.workspace.Instance != nil && m.workspace.Instance.Key.MCPDefinition == "" && m.workspace.Preview != nil {
		emptyShared := m.workspace.Managed != nil && m.workspace.Managed.TargetsShareInstance && key.Target == "" && m.workspace.Instance.Ownership == "local" && m.workspace.Instance.RuntimeStatus == "never-started"
		if len(m.workspace.Preview.MCPDefinitions) != 1 && !emptyShared {
			return nil
		}
		copy := *m.workspace.Instance
		if observedKey, ok := m.workspace.Preview.MCPDefinitionKeys[name]; ok {
			copy.Key = observedKey
		} else {
			copy.Key.MCPDefinition = name
		}
		return &copy
	}
	return nil
}

func (m *Model) runtimeStatusForMCP(name string) *viewmodel.RuntimeStatus {
	if m.workspace == nil {
		return nil
	}
	snapshot, ok := m.capabilityInstances[m.workspace.Key.Package]
	if !ok {
		return nil
	}
	for _, instance := range capabilityInstances(snapshot) {
		if instance.Key != m.workspace.Key && !(instance.Origin == "observed" && instance.Key.Parent() == m.workspace.Key.Parent()) {
			continue
		}
		for i := range instance.MCPs {
			if instance.MCPs[i].MCPID == name {
				return &instance.MCPs[i]
			}
		}
	}
	return nil
}

func (m *Model) workspaceRuntimeOperation(action, name string) operation {
	key := m.workspace.Key
	if profile := m.instanceForMCPName(name); profile != nil && profile.Key.MCPDefinition == name {
		key = profile.Key
	} else if m.workspace.Preview != nil {
		if exact, ok := m.workspace.Preview.MCPDefinitionKeys[name]; ok {
			key = exact
		}
	}
	op := runtimeOperation(action, key, name)
	op.ref = instanceRefForKey(m.workspace.Key)
	op.instanceOnly = m.workspace.Key.Target == "" && m.workspace.Managed != nil && m.workspace.Managed.TargetsShareInstance
	return op
}

func (m *Model) legacyWorkspaceMCP() *viewmodel.Instance {
	if m.workspace == nil {
		return nil
	}
	key := m.workspace.Key
	if m.workspace.Instance != nil {
		profile := *m.workspace.Instance
		if profile.Key.Parent() == key.Parent() && (profile.Key.Target == "" || profile.Key.Target == key.Target) {
			return &profile
		}
	}
	matches := []viewmodel.Instance{}
	if snapshot := m.workspace.InstanceSnapshot; snapshot != nil {
		for _, profile := range runtimeInstances(snapshot) {
			if profile.Key.Parent() == key.Parent() && (profile.Key.Target == "" || profile.Key.Target == key.Target) {
				matches = append(matches, profile)
			}
		}
	}
	if len(matches) == 1 {
		return &matches[0]
	}
	return nil
}

func (m *Model) workspaceOverviewAction(stroke string) (bool, tea.Cmd) {
	if m.workspace == nil || m.form == nil {
		return false, nil
	}
	switch strings.ToLower(stroke) {
	case "g", "r":
		m.workspace.Section = "Agent access"
		m.workspace.SectionID = sectionAgentsID
		m.form.SelectSectionID(sectionAgentsID)
		m.form.FocusSection()
	case "i":
		m.workspace.Section = "Information"
		m.workspace.SectionID = sectionInformationID
		m.form.SelectSectionID(sectionInformationID)
		m.form.FocusSection()
	case "l":
		if !m.form.HasSectionID(sectionLogsID) {
			return false, nil
		}
		m.workspace.Section = "Logs"
		m.workspace.SectionID = sectionLogsID
		m.form.SelectSectionID(m.workspace.SectionID)
		m.form.FocusSection()
		if m.workspace.Preview == nil || len(m.workspace.Preview.MCPDefinitions) > 1 {
			m.output = "Choose a specific MCP under Runtime to view its logs."
			return true, nil
		}
		var profile *viewmodel.Instance
		if len(m.workspace.Preview.MCPDefinitions) == 1 {
			profile = m.instanceForMCPName(m.workspace.Preview.MCPDefinitions[0].Name)
		} else {
			profile = m.legacyWorkspaceMCP()
		}
		if profile == nil {
			m.output = "Runtime observation is unavailable; refresh this target before viewing logs."
			return true, nil
		}
		m.workspace.cacheDraft(m.form.Values())
		return true, m.openProfileLogs(InstanceRow{Key: m.workspace.Key, URL: profile.URL, Name: profile.Name, Status: profile.RuntimeStatus, Instance: profile})
	case "s", "x":
		shortcut := strings.ToLower(stroke)
		if shortcut == "s" {
			if m.workspace.Preview == nil || !m.workspace.Preview.MCP {
				return false, nil
			}
			definitions := m.workspace.Preview.MCPDefinitions
			if len(definitions) > 1 {
				parent := m.workspace.Instance
				row := InstanceRow{}
				if parent != nil {
					row = InstanceRow{Key: parent.Key, Instance: parent, URL: parent.URL, Status: parent.RuntimeStatus}
				}
				if reason := m.instanceActionReason(row, "s"); reason != "" {
					m.output = reason
					return true, nil
				}
				m.output = "Choose a specific MCP under Runtime to start it."
				return true, nil
			}
			profile := (*viewmodel.Instance)(nil)
			mcpName := ""
			if len(definitions) == 1 {
				mcpName = definitions[0].Name
				profile = m.instanceForMCPName(mcpName)
			} else {
				profile = m.legacyWorkspaceMCP()
				if profile != nil {
					mcpName = profile.Key.MCPDefinition
				}
			}
			if profile == nil && m.workspace.Instance != nil {
				parent := *m.workspace.Instance
				profile = &parent
			}
			row := InstanceRow{}
			if profile != nil {
				row = InstanceRow{Key: profile.Key, Instance: profile, URL: profile.URL, Status: profile.RuntimeStatus}
			}
			if reason := m.instanceActionReason(row, "s"); reason != "" {
				m.output = reason
				return true, nil
			}
			if m.instanceError != nil {
				m.output = "Runtime observation failed: " + m.instanceError.Error() + "; refresh this target before starting it."
				return true, nil
			}
			if mcpName == "" && len(definitions) > 0 {
				m.output = "Choose a specific MCP under Runtime to start it."
				return true, nil
			}
			m.workspace.cacheDraft(m.form.Values())
			return true, m.run(m.workspaceRuntimeOperation("start", mcpName))
		}
		if m.workspace.Preview == nil || len(m.workspace.Preview.MCPDefinitions) > 1 {
			m.output = "Choose a specific MCP under Runtime to stop it."
			return true, nil
		}
		definition := catalog.MCP{}
		var profile *viewmodel.Instance
		if len(m.workspace.Preview.MCPDefinitions) == 1 {
			definition = m.workspace.Preview.MCPDefinitions[0]
			profile = m.instanceForMCPName(definition.Name)
		} else {
			profile = m.legacyWorkspaceMCP()
			if profile != nil {
				definition.Name = profile.Key.MCPDefinition
			}
		}
		if profile == nil {
			m.output = "No locally owned MCP runtime is available to stop."
			return true, nil
		}
		reason := m.instanceActionReason(InstanceRow{Key: profile.Key, Instance: profile, URL: profile.URL, Status: profile.RuntimeStatus}, shortcut)
		if reason != "" {
			m.output = reason
			return true, nil
		}
		m.workspace.cacheDraft(m.form.Values())
		return true, m.run(m.workspaceRuntimeOperation("stop", definition.Name))
	default:
		return false, nil
	}
	return true, nil
}

func (m *Model) configureWorkspaceForm(preview viewmodel.SetupPreview) {
	if m.workspace == nil || m.workspace.Key != preview.Key || m.form == nil {
		return
	}
	stored := preview
	m.workspace.Preview = &stored
	if m.workspace.TableEdits == nil && preview.TableEdits != nil {
		data, err := json.Marshal(preview.TableEdits)
		if err == nil {
			_ = json.Unmarshal(data, &m.workspace.TableEdits)
		}
	}
	m.workspace.AgentAccessStatus, m.workspace.AgentAccessObserved = m.targetAgentAccessStatus(preview.Key)
	orphanRuntimes := m.workspaceOrphanRuntimes(preview)
	sections := workspaceFormSections(preview, m.form.Definitions(), m.pendingSetupField)
	if m.workspace.Managed != nil {
		sections = managedWorkspaceSections(preview, m.form.Definitions(), m.pendingSetupField, *m.workspace.Managed)
	}
	if preview.UI != nil {
		var standalone []forms.FormSection
		for _, section := range preview.UI.Sections {
			if len(section.Fields) == 0 && (len(section.Tables) > 0 || len(section.Actions) > 0) {
				standalone = append(standalone, forms.FormSection{ID: "manifest-section:" + section.ID, Title: section.Title})
			}
		}
		if len(sections) > 0 {
			sections = append(sections[:1], append(standalone, sections[1:]...)...)
		} else {
			sections = standalone
		}
	}
	inputsReadOnly := m.workspaceInputsReadOnly()
	if inputsReadOnly {
		found := false
		for i := range sections {
			if sections[i].ID == sectionInputsID || sections[i].ID == sectionSharedInputsID {
				sections[i].Fields = nil
				found = true
			}
		}
		if !found {
			sections = append([]forms.FormSection{{ID: sectionInputsID, Title: "Inputs"}}, sections...)
		}
	}
	if len(orphanRuntimes) > 0 && !preview.MCP {
		sections = append(sections, forms.FormSection{ID: sectionRuntimeID, Title: "Runtime"})
	}
	m.form.SetSections(sections...)
	if preview.UI != nil && len(preview.UI.Actions) > 0 {
		for _, workspaceSection := range sections {
			var actions []forms.FormAction
			for _, section := range preview.UI.Sections {
				matches := len(section.Fields) == 0 && workspaceSection.ID == "manifest-section:"+section.ID
				for _, field := range section.Fields {
					if slices.Contains(workspaceSection.Fields, field) {
						matches = true
						break
					}
				}
				if matches {
					for _, id := range section.Actions {
						for _, action := range preview.UI.Actions {
							if action.ID == id {
								actions = append(actions, forms.FormAction{ID: "manifest:" + action.ID, Label: action.Label})
							}
						}
					}
				}
			}
			if len(actions) == 0 {
				continue
			}
			existing := m.form.SectionActionsID(workspaceSection.ID)
			existing = slices.DeleteFunc(existing, func(action forms.FormAction) bool {
				return strings.HasPrefix(action.ID, "manifest:") || strings.HasPrefix(action.ID, "table-edit:")
			})
			m.form.SetSectionActionsID(workspaceSection.ID, append(existing, actions...)...)
			m.refreshManifestTableSection(workspaceSection.ID)
		}
	}
	if m.workspace.Managed != nil {
		m.form.SetSectionContentID("instance:create-target", []string{"Add a target to this instance."})
		m.form.SetSectionActionsID("instance:create-target", forms.FormAction{ID: "create-target", Label: "Create target…"})
	}
	m.configureComponentActions()
	m.form.SetSectionHeading("Workspace sections")
	if m.workspace.Section == "" {
		m.workspace.Section = "Inputs"
		m.workspace.SectionID = sectionInputsID
		for _, section := range sections {
			if len(section.Fields) > 0 {
				m.workspace.Section = section.Title
				m.workspace.SectionID = section.ID
				break
			}
		}
	}
	if m.workspace.Instance != nil {
		m.workspace.Instance.Key = preview.Key
	}
	m.workspace.InputsSaved = preview.Configured
	ready, required := 0, 0
	for _, input := range preview.Inputs {
		if input.Hidden || !input.Definition.Required {
			continue
		}
		required++
		if input.HasValue {
			ready++
		}
	}
	inputLines := []string{fmt.Sprintf("Inputs · %d / %d required ready", ready, required), "Save stores these inputs. It does not install or start anything."}
	if inputsReadOnly {
		inputLines = []string{"Inputs are managed by another AACT installation."}
	}
	if m.workspace.SaveNotice != "" && !inputsReadOnly {
		inputLines = append(inputLines, m.workspace.SaveNotice)
	}
	if m.hasUnsavedSetupInputs() && !inputsReadOnly {
		inputLines = append(inputLines, "Unsaved changes · Save before installing or starting.")
	}
	for _, issue := range preview.ValidationIssues {
		if inputsReadOnly {
			break
		}
		inputLines = append(inputLines, "Needs attention: "+issue)
	}
	if m.workspace.SelectedMCP != "" && !inputsReadOnly {
		inputLines = append(inputLines, "Editing inputs for MCP "+m.workspace.SelectedMCP+" · answers are saved for this target.")
	}
	for _, section := range preview.Sections {
		if inputsReadOnly {
			break
		}
		if len(section.Fields) > 0 {
			inputLines = append(inputLines, strings.ToUpper(section.Title))
		}
	}
	m.form.SetSectionContentID(sectionInputsID, inputLines)

	agentAccess := []string{"Select agents to install this capability for.", "Agent install edits configuration only; it does not start Docker.", "Agent          Target   Skill         MCP config"}
	for _, destination := range workspaceDestinations(preview) {
		status := "Not installed"
		marker := "[ ]"
		if destination.Selected {
			marker = "[x]"
		}
		mcpStatus := "Not installed"
		if !preview.MCP {
			mcpStatus = "—"
		}
		if m.workspace.AgentAccessObserved {
			if observed := m.workspace.AgentAccessStatus[destination.ID]; observed.Installed {
				status = "Installed"
			}
			if preview.MCP && m.workspace.AgentAccessStatus[destination.ID].MCP {
				mcpStatus = "Installed"
			}
		} else if destination.Selected {
			// Older backends without component observations can only report the
			// selected preview state. Modern backends use the observed rows above.
			status = "Installed"
			if preview.MCP {
				mcpStatus = "Installed"
			}
		}
		name := firstNonempty(destination.Name, destination.ID)
		agentAccess = append(agentAccess, fmt.Sprintf("%-14s %-8s %-13s %s", name, marker, status, mcpStatus))
		details := []string{}
		detectionFailed := strings.HasPrefix(strings.ToLower(destination.Detection), "failed")
		if detectionFailed {
			details = append(details, destination.Detection)
		}
		note := strings.ToLower(destination.Note)
		if detectionFailed || strings.Contains(note, "conflict") || strings.Contains(note, "permission") || strings.Contains(note, "failed") {
			details = append(details, destination.Note)
		}
		if destination.DisabledReason != "" {
			details = append(details, destination.DisabledReason)
		}
		for _, detail := range details {
			agentAccess = append(agentAccess, "  "+name+": "+detail)
		}
	}
	m.form.SetSectionContentID(sectionAgentsID, agentAccess)
	m.refreshAgentAccessActions()

	m.workspace.RuntimeRecordTargets = nil
	if preview.MCP || len(orphanRuntimes) > 0 {
		runtime := []string{}
		logs := []string{}
		runtimeActions := []forms.FormAction{}
		definitions := append([]catalog.MCP(nil), preview.MCPDefinitions...)
		if len(definitions) == 0 {
			if profile := m.legacyWorkspaceMCP(); profile != nil {
				definitions = append(definitions, catalog.MCP{Name: profile.Key.MCPDefinition})
			}
		}
		for _, definition := range definitions {
			profile := m.instanceForMCPName(definition.Name)
			if len(preview.MCPDefinitions) == 0 {
				profile = m.legacyWorkspaceMCP()
			}
			label := definition.Name
			if label == "" && profile != nil {
				label = nonempty(profile.Name, preview.Key.Package)
			}
			status, owner, endpoint := "not observed", "unknown", "not configured"
			if profile != nil {
				status, owner, endpoint = nonempty(profile.RuntimeStatus, "unknown"), nonempty(profile.Ownership, "unknown"), nonempty(profile.URL, "not configured")
			}
			child := m.runtimeStatusForMCP(definition.Name)
			runtimeLine := label + " · status: " + status + " · ownership: " + owner + " · endpoint: " + endpoint
			instanceName := preview.Key.Instance
			var targetNames []string
			if preview.Key.Target != "" {
				targetNames = []string{preview.Key.Target}
			}
			if m.workspace.Managed != nil {
				instanceName = m.workspace.Managed.Name
				targetNames = nil
				for _, target := range m.workspace.Managed.Targets {
					if target.Ref.Name != "" {
						targetNames = append(targetNames, target.Ref.Name)
					}
				}
			} else if child != nil && child.Key.Target == "" {
				targetNames = nil
				for _, target := range capabilityInstances(m.capabilityInstances[preview.Key.Package]) {
					if target.Key.Parent() == preview.Key.Parent() && target.Key.Target != "" {
						targetNames = append(targetNames, target.Key.Target)
					}
				}
			}
			if instanceName != "" && len(targetNames) > 0 {
				targetLabel := "target "
				if len(targetNames) != 1 {
					targetLabel = "targets "
				}
				runtimeLine = "Instance " + instanceName + " (" + targetLabel + strings.Join(targetNames, ", ") + ") · " + runtimeLine
			}
			if m.workspace.SelectedMCP == definition.Name {
				runtimeLine = "> " + runtimeLine
			}
			runtime = append(runtime, runtimeLine)
			foreignReason := m.workspaceForeignRuntimeReason(definition.Name)
			if foreignReason == "" && m.runtimeLoginRunsOnHost(definition.Name) {
				runtime = append(runtime, "  You can log in before starting this MCP. If Start asks for credentials, select Login.")
			}
			startProfile := profile
			if startProfile == nil && len(preview.MCPDefinitions) == 0 && m.workspace.Instance != nil {
				parent := *m.workspace.Instance
				startProfile = &parent
			}
			startRow := InstanceRow{}
			if startProfile != nil {
				startRow = InstanceRow{Key: startProfile.Key, Instance: startProfile, URL: startProfile.URL, Status: startProfile.RuntimeStatus}
			}
			startDisabled := m.runtimeStartDisabledReason(definition.Name, startRow)
			if foreignReason != "" {
				startDisabled = foreignReason
			}
			runtimeActions = append(runtimeActions, forms.FormAction{ID: "start:" + definition.Name, Label: "Start " + definition.Name, Disabled: startDisabled})
			if definition.BrowserController != nil {
				authenticateDisabled := m.runtimeAuthenticateDisabledReason(definition.Name, startRow, "browser-login")
				if foreignReason != "" {
					authenticateDisabled = foreignReason
				}
				runtimeActions = append(runtimeActions, forms.FormAction{ID: "browser-login:" + definition.Name, Label: "Log in to " + definition.Name, Disabled: authenticateDisabled})
			}
			if _, supportsAuthentication := definition.Actions["authenticate"]; supportsAuthentication {
				authenticateDisabled := m.runtimeAuthenticateDisabledReason(definition.Name, startRow, "authenticate")
				if foreignReason != "" {
					authenticateDisabled = foreignReason
				}
				runtimeActions = append(runtimeActions, forms.FormAction{ID: "authenticate:" + definition.Name, Label: "Authenticate " + definition.Name, Disabled: authenticateDisabled})
			}
			if child != nil {
				if child.Error != "" {
					runtime = append(runtime, "  MCP observation: "+child.Error)
				}
				for _, record := range child.RuntimeRecords {
					line := fmt.Sprintf("  Runtime ID: %s · %s · ownership: %s", record.ID, record.Status, record.Ownership)
					if record.Name != "" {
						line += " · container: " + record.Name
					}
					if record.URL != "" {
						line += " · endpoint: " + record.URL
					}
					if record.LastAction != "" {
						line += " · last action: " + record.LastAction
					}
					if record.ID == m.workspace.SelectedRuntimeID {
						line = "> " + line
					}
					runtime = append(runtime, line)
					if strings.TrimSpace(record.ID) == "" {
						continue
					}
					targetIndex := len(m.workspace.RuntimeRecordTargets)
					m.workspace.RuntimeRecordTargets = append(m.workspace.RuntimeRecordTargets, runtimeRecordTarget{Key: child.Key, ID: record.ID, Ownership: record.Ownership})
					deleteLabel := "Delete runtime " + record.ID
					deleteID := "delete-runtime:" + fmt.Sprint(targetIndex)
					disabled := ""
					switch {
					case child.Stale:
						if strings.TrimSpace(child.Error) != "" {
							disabled = "Runtime observation failed: " + strings.TrimSpace(child.Error)
						} else {
							disabled = "Runtime observation is stale; refresh before deleting"
						}
					case record.Status == "missing":
						deleteLabel = "Forget missing runtime " + record.ID
					case record.Ownership == "other-aact":
						disabled = runtimeManagedElsewhereReason
					case record.Ownership != "local":
						disabled = "Runtime ownership is " + record.Ownership + "; AACT cannot delete it"
					}
					runtimeActions = append(runtimeActions, forms.FormAction{ID: deleteID, Label: deleteLabel, Disabled: disabled})
				}
			}
			editDisabled := foreignReason
			runtimeActions = append(runtimeActions, forms.FormAction{ID: "edit-inputs:" + definition.Name, Label: "Edit capability inputs for " + definition.Name, Disabled: editDisabled})
			if profile != nil && profile.CanStop && (child == nil || len(child.RuntimeRecords) == 1) {
				runtimeActions = append(runtimeActions, forms.FormAction{ID: "stop:" + definition.Name, Label: "Stop " + definition.Name})
			} else if profile != nil && profile.RuntimeStatus == "running" && child != nil && len(child.RuntimeRecords) > 1 {
				runtimeActions = append(runtimeActions, forms.FormAction{ID: "stop:" + definition.Name, Label: "Stop " + definition.Name, Disabled: "Multiple runtime records are linked; select one exact record"})
			} else if foreignReason != "" {
				runtimeActions = append(runtimeActions, forms.FormAction{ID: "stop:" + definition.Name, Label: "Stop " + definition.Name, Disabled: foreignReason})
			}
			if profile != nil && profile.RuntimeStatus == "running" && (child == nil || len(child.RuntimeRecords) == 1) {
				runtimeActions = append(runtimeActions, forms.FormAction{ID: "logs:" + definition.Name, Label: "View " + definition.Name + " logs"})
			}
			if profile != nil && profile.URL != "" && (child == nil || len(child.RuntimeRecords) <= 1) {
				runtimeActions = append(runtimeActions, forms.FormAction{ID: "check-connection:" + definition.Name, Label: "Check " + definition.Name + " connection"})
			}
			logs = append(logs, label+" · "+status)
		}
		for _, orphan := range orphanRuntimes {
			label := nonempty(orphan.MCPID, "unknown MCP")
			runtime = append(runtime, "Unlinked MCP runtime · "+label+" · status: "+nonempty(orphan.Status, "unknown")+" · ownership: "+nonempty(orphan.Ownership, "unknown"))
			if orphan.Error != "" {
				runtime = append(runtime, "  "+orphan.Error)
			}
			for _, record := range orphan.RuntimeRecords {
				if strings.TrimSpace(record.ID) == "" {
					continue
				}
				line := "  Runtime ID: " + record.ID + " · " + nonempty(record.Status, "unknown") + " · ownership: " + nonempty(record.Ownership, "unknown")
				if record.Name != "" {
					line += " · container: " + record.Name
				}
				if record.URL != "" {
					line += " · endpoint: " + record.URL
				}
				runtime = append(runtime, line)
				targetIndex := len(m.workspace.RuntimeRecordTargets)
				m.workspace.RuntimeRecordTargets = append(m.workspace.RuntimeRecordTargets, runtimeRecordTarget{Key: orphan.Key, ID: record.ID, Ownership: record.Ownership})
				label := "Forget runtime record " + record.ID
				disabled := ""
				if orphan.Stale {
					if strings.TrimSpace(orphan.Error) != "" {
						disabled = "Runtime observation failed: " + strings.TrimSpace(orphan.Error)
					} else {
						disabled = "Runtime observation is stale; refresh before removing this record"
					}
				} else if record.Ownership == "other-aact" {
					disabled = runtimeManagedElsewhereReason
				} else if record.Status != "missing" && record.Ownership == "local" {
					label = "Delete runtime " + record.ID
				} else if record.Status == "missing" {
					label = "Forget missing runtime " + record.ID
				}
				runtimeActions = append(runtimeActions, forms.FormAction{ID: "delete-runtime:" + fmt.Sprint(targetIndex), Label: label, Disabled: disabled})
			}
		}
		if len(runtime) == 0 {
			runtime = []string{"Runtime definitions are unavailable in this setup preview."}
		}
		if len(logs) == 0 {
			logs = []string{"No runtime logs are available."}
		}
		status := "Stopped"
		authentication := ""
		if len(definitions) > 0 {
			if profile := m.instanceForMCPName(definitions[0].Name); profile != nil {
				if profile.RuntimeStatus == "running" {
					status = "Running"
				}
				if label := authenticationDisplayStatus(profile.AuthenticationStatus); label != "" {
					authentication = "Authentication: " + label
				}
			}
		}
		inputStatus, installStatus := "Not saved", "Not installed"
		if m.workspace.InputsSaved {
			inputStatus = "Saved"
		}
		if m.workspace.Installed {
			installStatus = "Complete"
		}
		header := []string{"Status: " + status}
		if inputsReadOnly {
			header = append(header, "Inputs are managed by another AACT installation.")
		} else {
			if len(preview.ValidationIssues) > 0 {
				header = append(header, "Inputs need attention: "+strings.Join(preview.ValidationIssues, "; "))
			}
			if authentication != "" {
				header = append(header, authentication)
			}
			header = append(header, "Inputs: "+inputStatus, "Agent install: "+installStatus, "This starts the Docker instance. It does not edit agent configuration.")
		}
		runtime = append(header, runtime...)
		m.form.SetSectionContentID(sectionRuntimeID, runtime)
		m.form.SetSectionActionsID(sectionRuntimeID, runtimeActions...)
		m.form.SetSectionContentID(sectionLogsID, logs)
	}
	informationPreview := preview
	if inputsReadOnly {
		informationPreview.Inputs = nil
		informationPreview.InstanceTOML = ""
		informationPreview.ProfileTOML = ""
		informationPreview.TargetTOML = ""
		informationPreview.InstancePath = ""
		informationPreview.ProfilePath = ""
		informationPreview.TargetPath = ""
	}
	information := workspaceInformationLines(informationPreview, m.form.SectionContentWidth())
	if inputsReadOnly {
		information = append([]string{"Inputs are managed by another AACT installation."}, information...)
	}
	if preview.MCP {
		if profileInformation := workspaceProfileInformationLines(m.workspace.Instance); len(profileInformation) > 0 {
			information = append(profileInformation, information...)
		}
	}
	m.form.SetSectionContentID(sectionInformationID, information)
	if m.workspace.SectionID != "" && !m.form.HasSectionID(m.workspace.SectionID) {
		m.workspace.SectionID = ""
	}
	if m.workspace.SectionID == "" && !m.form.HasSection(m.workspace.Section) {
		m.workspace.Section = "Inputs"
		m.workspace.SectionID = sectionInputsID
	}
	selectionChanged := false
	if m.workspace.SectionID != "" && m.form.SectionID() != m.workspace.SectionID {
		selectionChanged = m.form.SelectSectionID(m.workspace.SectionID)
	} else if m.workspace.SectionID == "" && m.form.SectionTitle() != m.workspace.Section {
		m.form.SelectSection(m.workspace.Section)
		selectionChanged = true
	}
	if selectionChanged {
		m.form.FocusSection()
	}
	m.form.SetSubmitLabel("Save")
	m.form.SetSubmitHidden(m.workspace.Active && (!isInputSection(m.form.SectionID()) || inputsReadOnly))
	m.form.SetCancelHidden(m.workspace.Active && (!isInputSection(m.form.SectionID()) || inputsReadOnly))
	m.form.SetTabThroughControls(m.workspace.Active && isInputSection(m.form.SectionID()) && !inputsReadOnly)
	m.refreshAgentAccessActions()
}

func (m *Model) workspaceOrphanRuntimes(preview viewmodel.SetupPreview) []viewmodel.RuntimeStatus {
	if m.workspace == nil {
		return nil
	}
	declared := map[string]bool{}
	for _, definition := range preview.MCPDefinitions {
		declared[definition.Name] = true
	}
	snapshot, ok := m.capabilityInstances[preview.Key.Package]
	if !ok {
		return nil
	}
	var orphaned []viewmodel.RuntimeStatus
	for _, instance := range capabilityInstances(snapshot) {
		if instance.Key != preview.Key {
			continue
		}
		for _, runtime := range instance.MCPs {
			if declared[runtime.MCPID] {
				continue
			}
			orphaned = append(orphaned, runtime)
		}
		break
	}
	return orphaned
}

func appendActionReason(current, reason string) string {
	if current == "" {
		return reason
	}
	return current + " · " + reason
}

func (m *Model) refreshAgentAccessActions() {
	if m.form == nil || m.workspace == nil || !m.workspace.Active || m.workspace.Preview == nil {
		return
	}
	reason := m.agentAccessInputGuardReason()
	installDisabled := reason != ""
	m.workspace.AgentActionsKnown = true
	m.workspace.AgentActionsDisabled = installDisabled
	m.form.SetSectionActionsID(sectionAgentsID,
		forms.FormAction{ID: "install-selected", Label: "Install selected", Disabled: reason},
		forms.FormAction{ID: "uninstall-selected", Label: "Uninstall selected"},
	)
}

func formSectionFields(sections []forms.FormSection, title string) []string {
	for _, section := range sections {
		if section.Title == title {
			return section.Fields
		}
	}
	return nil
}

func (m *Model) runtimeStartDisabledReason(mcpName string, row InstanceRow) string {
	if reason := m.workspaceForeignRuntimeReason(mcpName); reason != "" {
		return reason
	}
	if m.workspace == nil || m.workspace.Preview == nil {
		return m.instanceActionReason(row, "s")
	}
	parent := m.workspace.Instance
	if parent == nil {
		parent = exactInstanceSnapshot(m.instanceSnapshot, m.workspace.Key)
	}
	if row.Instance == nil && parent != nil && parent.Ownership != "local" {
		// Parent ownership does not make an unobserved named child startable,
		// but it does explain why AACT cannot safely manage that child.
		return runtimeStartBlocker(parent, "")
	}
	preview := m.workspace.Preview
	reason := m.instanceActionReason(row, "s")
	switch {
	case m.hasUnsavedSetupInputs():
		reason = appendActionReason(reason, "Save changed inputs first")
	case !m.workspace.InputsSaved && len(preview.ValidationIssues) > 0:
		reason = appendActionReason(reason, "Inputs need attention: "+strings.Join(preview.ValidationIssues, "; "))
	case !m.workspace.InputsSaved:
		reason = appendActionReason(reason, "Save valid inputs first")
	}
	return reason
}

func (m *Model) runtimeAuthenticateDisabledReason(mcpName string, row InstanceRow, action string) string {
	if reason := m.workspaceForeignRuntimeReason(mcpName); reason != "" {
		return reason
	}
	if m.workspace == nil || m.workspace.Preview == nil {
		return "Refresh this target before logging in"
	}
	if m.hasUnsavedSetupInputs() {
		return "Save changed inputs first"
	}
	if !m.workspace.InputsSaved || !m.workspace.Preview.Configured {
		if len(m.workspace.Preview.ValidationIssues) > 0 {
			return "Inputs need attention: " + strings.Join(m.workspace.Preview.ValidationIssues, "; ")
		}
		return "Save valid inputs first"
	}
	definition := m.workspaceMCPDefinition(mcpName)
	if definition == nil {
		return "Refresh this target; its Login action is unavailable"
	}
	if action == "browser-login" {
		if definition.BrowserController == nil {
			return "This capability does not declare a browser login helper"
		}
		if len(definition.BrowserController.When) > 0 {
			values := make(map[string]any, len(m.workspace.Preview.Inputs))
			for _, input := range m.workspace.Preview.Inputs {
				if input.HasValue {
					values[input.Definition.Name] = input.Value
				}
			}
			if catalog.InputVisible(catalog.Input{VisibleWhen: definition.BrowserController.When}, values) {
				return ""
			}
		}
		exactMCP := row.Key.MCPDefinition == mcpName || (row.Instance != nil && row.Instance.Name == mcpName)
		if row.Instance == nil || !exactMCP || strings.ToLower(strings.TrimSpace(row.Status)) != "running" {
			return "Start this MCP before logging in"
		}
		return ""
	}
	command, ok := mcpruntime.ResolveActionCommand(*definition, "authenticate", "")
	if !ok {
		return "This MCP does not declare a Login action"
	}
	if command.Target != "container" {
		return ""
	}
	exactMCP := row.Key.MCPDefinition == mcpName || (row.Instance != nil && row.Instance.Name == mcpName)
	if row.Instance == nil || !exactMCP || strings.ToLower(strings.TrimSpace(row.Status)) != "running" {
		return "Start this MCP before logging in"
	}
	return ""
}

func (m *Model) workspaceMCPDefinition(name string) *catalog.MCP {
	if m.workspace == nil || m.workspace.Preview == nil {
		return nil
	}
	for i := range m.workspace.Preview.MCPDefinitions {
		if m.workspace.Preview.MCPDefinitions[i].Name == name {
			return &m.workspace.Preview.MCPDefinitions[i]
		}
	}
	return nil
}

func (m *Model) runtimeLoginRunsOnHost(name string) bool {
	definition := m.workspaceMCPDefinition(name)
	if definition == nil {
		return false
	}
	command, ok := mcpruntime.ResolveActionCommand(*definition, "authenticate", "")
	return ok && command.Target != "container"
}

func (m *Model) refreshRuntimeActionAvailability() {
	if m.form == nil || m.workspace == nil || !m.workspace.Active || m.workspace.Preview == nil {
		return
	}
	actions := m.form.SectionActionsID(sectionRuntimeID)
	changed := false
	for i := range actions {
		prefix := ""
		switch {
		case strings.HasPrefix(actions[i].ID, "start:"):
			prefix = "start:"
		case strings.HasPrefix(actions[i].ID, "authenticate:"):
			prefix = "authenticate:"
		case strings.HasPrefix(actions[i].ID, "browser-login:"):
			prefix = "browser-login:"
		default:
			continue
		}
		mcpName := strings.TrimPrefix(actions[i].ID, prefix)
		profile := m.instanceForMCPName(mcpName)
		if len(m.workspace.Preview.MCPDefinitions) == 0 {
			profile = m.legacyWorkspaceMCP()
		}
		row := InstanceRow{}
		if profile != nil {
			row = InstanceRow{Key: profile.Key, Instance: profile, URL: profile.URL, Status: profile.RuntimeStatus}
		} else if len(m.workspace.Preview.MCPDefinitions) == 0 && m.workspace.Instance != nil {
			parent := *m.workspace.Instance
			row = InstanceRow{Key: parent.Key, Instance: &parent, URL: parent.URL, Status: parent.RuntimeStatus}
		}
		disabled := ""
		if prefix == "start:" {
			disabled = m.runtimeStartDisabledReason(mcpName, row)
		} else {
			disabled = m.runtimeAuthenticateDisabledReason(mcpName, row, strings.TrimSuffix(prefix, ":"))
		}
		if actions[i].Disabled != disabled {
			actions[i].Disabled = disabled
			changed = true
		}
	}
	if changed {
		m.form.SetSectionActionsID(sectionRuntimeID, actions...)
	}
}

func managedWorkspaceSections(preview viewmodel.SetupPreview, defs []catalog.Input, destinationField string, instance viewmodel.ManagedCapabilityInstance) []forms.FormSection {
	instanceFields, targetFields, sharedFields := []string{}, []string{}, []string{}
	scopes, shared := map[string]string{}, map[string]bool{}
	for _, input := range preview.Inputs {
		scopes[input.Definition.Name] = input.Definition.Scope
		if input.Definition.Shared {
			shared[input.Definition.Name] = true
			shared[preview.SharedApprovalFields[input.Definition.Name]] = true
		}
	}
	for _, def := range defs {
		if def.Name == preview.ItemFieldName || def.Name == destinationField || def.Name == preview.RuntimeSharingField || scopes[def.Name] == "instance" {
			instanceFields = append(instanceFields, def.Name)
			continue
		}
		if shared[def.Name] {
			sharedFields = append(sharedFields, def.Name)
		} else {
			targetFields = append(targetFields, def.Name)
		}
	}
	sections := []forms.FormSection{{ID: sectionInstanceSettingsID, Title: "Instance settings", Fields: instanceFields}}
	for _, target := range instance.Targets {
		section := forms.FormSection{ID: "target:" + target.Ref.Name, Title: "Target: " + target.Ref.Name}
		if target.Ref.Name == preview.Key.Target {
			section.Fields = targetFields
		}
		sections = append(sections, section)
		if len(sharedFields) > 0 && target.Ref.Name == preview.Key.Target {
			sections = append(sections, forms.FormSection{ID: "target:" + target.Ref.Name + ":shared", Title: "Shared inputs: " + target.Ref.Name, Fields: sharedFields})
		}
	}
	if instance.TargetsShareInstance {
		sections = append(sections, forms.FormSection{ID: "instance:create-target", Title: "Create target…"})
	}
	if preview.MCP {
		sections = append(sections, forms.FormSection{ID: sectionRuntimeID, Title: "Run"}, forms.FormSection{ID: sectionLogsID, Title: "Logs"})
	}
	sections = append(sections, forms.FormSection{ID: sectionInformationID, Title: "Information"})
	return sections
}

func workspaceFormSections(preview viewmodel.SetupPreview, defs []catalog.Input, destinationField string) []forms.FormSection {
	known := make(map[string]bool, len(defs))
	ordered := make([]string, 0, len(defs))
	sharedNames := map[string]bool{}
	for _, input := range preview.Inputs {
		if input.Definition.Shared {
			sharedNames[input.Definition.Name] = true
			sharedNames[preview.SharedApprovalFields[input.Definition.Name]] = true
		}
	}
	shared := []string{}
	hasDestination := false
	for _, def := range defs {
		if def.Name == preview.ItemFieldName {
			continue
		}
		if def.Name == destinationField {
			hasDestination = true
			continue
		}
		known[def.Name] = true
		if sharedNames[def.Name] {
			shared = append(shared, def.Name)
		} else {
			ordered = append(ordered, def.Name)
		}
	}
	sections := []forms.FormSection{}
	if len(ordered) > 0 {
		sections = append(sections, forms.FormSection{ID: sectionInputsID, Title: "Inputs", Fields: ordered})
	}
	if len(shared) > 0 {
		sections = append(sections, forms.FormSection{ID: sectionSharedInputsID, Title: "Shared inputs", Fields: shared})
	}
	if preview.ItemFieldName != "" && len(preview.Items) > 1 {
		sections = append(sections, forms.FormSection{ID: sectionComponentsID, Title: "Components", Fields: []string{preview.ItemFieldName}})
	}
	var agentFields []string
	if hasDestination {
		agentFields = []string{destinationField}
	}
	sections = append(sections, forms.FormSection{ID: sectionAgentsID, Title: "Agent access", Fields: agentFields})
	if preview.MCP {
		sections = append(sections, forms.FormSection{ID: sectionRuntimeID, Title: "Runtime"}, forms.FormSection{ID: sectionLogsID, Title: "Logs"})
	}
	sections = append(sections, forms.FormSection{ID: sectionInformationID, Title: "Information"})
	return sections
}
