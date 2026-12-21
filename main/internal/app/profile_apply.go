package app

import (
	"context"
	"errors"
	"fmt"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/agents"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/catalog"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/config"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/expressions"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/forms"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/install"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/mcp"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/render"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/state"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/viewmodel"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

type instanceOperationLockKey struct{}

type AdapterProvider interface {
	Adapter(string) (agents.Adapter, error)
	Adapters() []agents.Adapter
}
type InstanceRequest struct {
	Ref                                  config.InstanceRef
	InstanceOnly                         bool
	Inputs                               map[string]any
	Generated                            map[string]any
	GeneratedSkill                       string
	ActiveInputGroups                    map[string]string
	SharedApprovals                      map[string]viewmodel.SharedInputApproval
	ResetInputs, ItemIDs, DestinationIDs []string
	DefaultSelection                     bool
	Interactive, SkillsOnly              bool
	InstallOnly                          bool
	Uninstall                            bool
	ExternalURLs                         map[string]string
	observedForeign                      *observedForeignAgentInstall
}

// ProfileRequest remains as a source-compatibility alias for callers compiled
// against the previous selected-instance API.
type ProfileRequest = InstanceRequest

type observedForeignAgentInstall struct {
	Parent   state.Key
	Runtimes map[string]mcp.Instance
}

// configuredMCPRegistrationURL computes the stable host endpoint used by the
// Docker runtime from the capability's declared inputs. Agent registration
// must be installable before Start, so local MCP definitions need a fixed host
// port rather than one allocated only after a container starts.
func configuredMCPRegistrationURL(definition catalog.MCP, values map[string]any) (string, error) {
	if definition.HostPortInput == "" {
		return "", fmt.Errorf("MCP %q cannot be installed before Start because it has no configured host port", definition.Name)
	}
	port, err := resolvePortInputValue(definition.HostPortInput, values[definition.HostPortInput])
	if err != nil {
		return "", err
	}
	host := "localhost"
	if definition.AdvertisedHostInput != "" {
		if value, ok := values[definition.AdvertisedHostInput].(string); ok && strings.TrimSpace(value) != "" {
			host = strings.TrimSpace(value)
		}
	}
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	}
	endpoint := "http://" + net.JoinHostPort(host, strconv.Itoa(port)) + definition.EndpointPath
	if err := validateEndpointURL(endpoint); err != nil {
		return "", err
	}
	return endpoint, nil
}

// ConfiguredMCPRegistrationURL returns the local address that registration
// should use for an MCP definition with a declared host port. Callers should
// use this instead of reconstructing host and endpoint path rules.
func ConfiguredMCPRegistrationURL(definition catalog.MCP, values map[string]any) (string, error) {
	return configuredMCPRegistrationURL(definition, values)
}

func isDynamicChoice(input catalog.Input) bool {
	switch input.Type {
	case "choice", "multichoice", "multiple-choice":
		return len(input.Options) == 0
	default:
		return false
	}
}

func selectedPrepareMCPs(p catalog.Package, values map[string]any, items []catalog.InstallationItem) []catalog.MCP {
	selected := map[string]bool{}
	for _, item := range items {
		for _, name := range item.MCPs {
			selected[name] = true
		}
	}
	result := []catalog.MCP{}
	for _, definition := range packageMCPProfiles(p, values) {
		if selected[definition.Name] && definition.Actions["prepare"].Argv != nil {
			result = append(result, definition)
		}
	}
	return result
}

func editProfileInputs(ctx context.Context, editor Editor, presentationEditor PresentationEditor, defs []catalog.Input, values, fixed map[string]any, ui config.PackageUI) error {
	visible, editable := editableWithFixedContext(defs, values, fixed)
	if len(visible) == 0 {
		return nil
	}
	var edited map[string]any
	var err error
	if presentationEditor != nil {
		edited, err = presentationEditor(ctx, visible, editable, ui.HideInputs, ui.HideChoices)
	} else {
		edited, err = editor(ctx, visible, editable)
	}
	if err != nil {
		return err
	}
	merged := withFixed(mergeEditedValues(values, edited), fixed)
	for name := range values {
		delete(values, name)
	}
	for name, value := range merged {
		values[name] = value
	}
	return nil
}

func validateObservedSkillInputs(pkg catalog.Package, skill catalog.Skill, values map[string]any) error {
	missingValue := func(input catalog.Input) bool {
		value, available := values[input.Name]
		if !available || value == nil {
			return true
		}
		if text, ok := value.(string); ok && strings.TrimSpace(text) == "" {
			return true
		}
		return false
	}
	if skill.Generator != nil {
		for _, input := range pkg.Inputs {
			if missingValue(input) {
				return fmt.Errorf("cannot run skill generator for the observed foreign instance: input value %q is unavailable from the running Docker observation; enter it in the owning AACT instance or remove the input dependency from the generator", input.Name)
			}
		}
	}
	root := skill.Source
	if root == "" {
		root = pkg.Dir
	} else if !filepath.IsAbs(root) {
		root = filepath.Join(pkg.Dir, root)
	}
	for _, template := range skill.Templates {
		name := template.Source
		if name == "" || filepath.IsAbs(name) || strings.Contains(name, "\\") {
			return fmt.Errorf("unsafe package path %q", name)
		}
		clean := filepath.Clean(name)
		if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
			return fmt.Errorf("unsafe package path %q", name)
		}
		rootAbs, err := filepath.Abs(root)
		if err != nil {
			return err
		}
		templatePath := filepath.Join(rootAbs, clean)
		resolvedRoot, err := filepath.EvalSymlinks(rootAbs)
		if err != nil {
			return err
		}
		resolvedPath, err := filepath.EvalSymlinks(templatePath)
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(resolvedRoot, resolvedPath)
		if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			return fmt.Errorf("package resource %q escapes skill source", name)
		}
		contents, err := os.ReadFile(resolvedPath)
		if err != nil {
			return err
		}
		for _, input := range pkg.Inputs {
			if !missingValue(input) {
				continue
			}
			pattern := `{{\s*[#^/]?\s*inputs\.` + regexp.QuoteMeta(input.Name) + `(?:\s|\})`
			if regexp.MustCompile(pattern).Match(contents) {
				return fmt.Errorf("cannot render skill %q for the observed foreign instance: input value %q is unavailable from the running Docker observation; enter it in the owning AACT instance or make the skill template independent of it", skill.Name, input.Name)
			}
		}
	}
	return nil
}

func (s *Service) adapterRegistry() AdapterProvider {
	if s.Options.Adapters != nil {
		return s.Options.Adapters
	}
	return agents.NewRegistry(agents.Dependencies{Store: s.Store, Runner: s.Options.Runner, Probe: s.discoveryProbe()})
}
func (s *Service) agentScope(id string) agents.Scope {
	if scope, ok := s.Options.AgentScopes[id]; ok {
		return scope
	}
	return agents.Scope{ID: id}
}
func (s *Service) localTargetKey(p catalog.Package, ref config.InstanceRef) (state.Key, error) {
	name := ref.Name
	if p.InstanceMapping() == "shared" {
		name = p.ID
	}
	key, err := s.Store.LocalInstanceKey(s.Source.ID, p.ID, name)
	if err != nil {
		return key, err
	}
	if ref.InstanceID != "" && ref.InstanceID != key.InstanceID {
		return state.Key{}, invalid(errors.New("selected instance is not configured by this AACT installation"))
	}
	key.Target = ref.Name
	return key, nil
}

func (s *Service) loadInstance(ref config.InstanceRef) (catalog.Package, config.Instance, state.Key, error) {
	p, err := s.packageByID(ref.CapabilityID)
	if err != nil {
		return p, config.Instance{}, state.Key{}, err
	}
	if ref.PackID != "" && ref.PackID != s.Source.ID {
		return p, config.Instance{}, state.Key{}, invalid(fmt.Errorf("Capability Pack %q is not selected", ref.PackID))
	}
	ref.PackID = s.Source.ID
	if p.HasSkill() && !p.HasMCP() && len(p.Inputs) == 0 && p.InstanceMapping() != "shared" && ref.Name != "" && ref.Name != "default" {
		return p, config.Instance{}, state.Key{}, invalid(errors.New("zero-input skill capabilities use the single default instance"))
	}
	if ref.Name == "" {
		instances, err := s.instancesForCapability(p.ID)
		if err != nil {
			return p, config.Instance{}, state.Key{}, err
		}
		if len(instances) != 1 {
			names := []string{}
			for _, pr := range instances {
				names = append(names, pr.Ref.Name)
			}
			return p, config.Instance{}, state.Key{}, invalid(fmt.Errorf("select an instance for %s (available: %s); create another instance if none exist", p.ID, strings.Join(names, ", ")))
		}
		ref.Name = instances[0].Ref.Name
	}
	key, err := s.localTargetKey(p, ref)
	if err != nil {
		return p, config.Instance{}, key, err
	}
	ref.InstanceID = key.InstanceID
	instance, err := config.LoadInstance(s.Source.CapabilityPack(), p.ID, ref.Name)
	if err == nil {
		instance.Ref.InstanceID = key.InstanceID
		return instance.WithVaultInputMappings(p), instance, key, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return p, instance, key, invalid(err)
	}
	records, e := s.Store.Instances()
	if e != nil {
		return p, instance, key, e
	}
	for _, record := range records {
		if record.Key == key && record.Local {
			return p, config.Instance{Ref: ref, Raw: map[string]any{}}, key, nil
		}
	}
	// A skill-only capability with no inputs has no instance configuration to
	// create. Allow its default instance reference to be used as a transient
	// setup request instead of requiring a fabricated TOML file.
	if p.HasSkill() && !p.HasMCP() && len(p.Inputs) == 0 && p.InstanceMapping() != "shared" {
		return p, config.Instance{Ref: ref, Raw: map[string]any{}}, key, nil
	}
	return p, instance, key, invalid(err)
}
func (s *Service) instancesForCapability(id string) ([]config.Instance, error) {
	instances, err := config.DiscoverInstances(s.Source.CapabilityPack(), id)
	if err != nil {
		return nil, err
	}
	if p, packageErr := s.packageByID(id); packageErr == nil && p.HasSkill() && !p.HasMCP() && len(p.Inputs) == 0 && p.InstanceMapping() != "shared" {
		// A plain skill has one ordinary default Capability Instance, even if
		// stale TOMLs or state records from older versions name other targets.
		instances = []config.Instance{{Ref: config.InstanceRef{PackID: s.Source.ID, CapabilityID: id, Name: "default"}, Raw: map[string]any{}}}
		return instances, nil
	}
	records, err := s.Store.Instances()
	if err != nil {
		return nil, err
	}
	for _, r := range records {
		if r.Key.Source != s.Source.ID || r.Key.Package != id || !r.Local || r.Key.Target == "" || r.Key.MCPDefinition != "" {
			continue
		}
		found := false
		for _, p := range instances {
			if p.Ref.Name == r.Key.Target {
				found = true
			}
		}
		if !found {
			instances = append(instances, config.Instance{Ref: config.InstanceRef{PackID: s.Source.ID, CapabilityID: id, Name: r.Key.Target}, Raw: map[string]any{}})
		}
	}
	slices.SortFunc(instances, func(a, b config.Instance) int { return strings.Compare(a.Ref.Name, b.Ref.Name) })
	return instances, nil
}

// CreateSharedInstance creates the one capability-wide instance separately
// from its targets. Its stable name is the capability ID.
func (s *Service) CreateSharedInstance(ctx context.Context, capabilityID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p, err := s.packageByID(capabilityID)
	if err != nil {
		return err
	}
	if p.InstanceMapping() != "shared" {
		return invalid(errors.New("capability does not use a shared instance"))
	}
	key, err := s.Store.LocalInstanceKey(s.Source.ID, p.ID, p.ID)
	if err != nil {
		return err
	}
	return s.Store.WithLock(ctx, func() error {
		records, err := s.Store.Instances()
		if err != nil {
			return err
		}
		for _, record := range records {
			if record.Key == key {
				return invalid(fmt.Errorf("instance %q already exists", p.ID))
			}
		}
		return s.Store.RecordInstance(state.InstanceRecord{Key: key, Name: p.ID, Local: true})
	})
}
func (s *Service) CreateInstance(ctx context.Context, ref config.InstanceRef) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if ref.PackID != "" && ref.PackID != s.Source.ID {
		return invalid(errors.New("select this Capability Pack before creating an instance"))
	}
	p, err := s.packageByID(ref.CapabilityID)
	if err != nil {
		return err
	}
	if p.HasSkill() && !p.HasMCP() && len(p.Inputs) == 0 && p.InstanceMapping() != "shared" {
		return invalid(errors.New("zero-input skill capabilities use one default instance and cannot create another instance"))
	}
	if !config.ValidInstanceName(ref.Name) {
		return invalid(fmt.Errorf("invalid instance name %q", ref.Name))
	}
	if p.TargetNameReserved(ref.Name) {
		return invalid(fmt.Errorf("target name %q is reserved by capability %q", ref.Name, p.ID))
	}
	key, err := s.localTargetKey(p, ref)
	if err != nil {
		return err
	}
	if err := s.rejectForeignRuntimeMutation(ctx, key); err != nil {
		return err
	}
	return s.Store.WithLock(ctx, func() error {
		existing, err := s.instancesForCapability(ref.CapabilityID)
		if err != nil {
			return err
		}
		for _, instance := range existing {
			if instance.Ref.Name == ref.Name {
				return invalid(fmt.Errorf("instance %q already exists", ref.Name))
			}
		}
		if p.HasSkill() && !p.HasMCP() && len(p.Plugins) == 0 && p.InstanceMapping() != "shared" && len(existing) != 0 {
			return invalid(errors.New("skill-only capabilities can have only one instance"))
		}
		records, err := s.Store.Instances()
		if err != nil {
			return err
		}
		found := false
		for _, record := range records {
			if record.Key == key.Parent() {
				found = true
				break
			}
		}
		if !found {
			if p.InstanceMapping() == "shared" {
				return invalid(errors.New("create the shared instance before adding a target"))
			}
			if err := s.Store.RecordInstance(state.InstanceRecord{Key: key.Parent(), Name: key.Instance, Local: true}); err != nil {
				return err
			}
		}
		return s.Store.RecordInstance(state.InstanceRecord{Key: key, Name: ref.Name, Local: true})
	})
}
func (s *Service) CreateProfile(ctx context.Context, ref config.InstanceRef) error {
	return s.CreateInstance(ctx, ref)
}

func (s *Service) instanceValues(p catalog.Package, pr config.Instance, key state.Key, q InstanceRequest) (catalog.Package, config.Instance, map[string]any, map[string]any, error) {
	return s.instanceValuesWithIncompleteInputs(p, pr, key, q, false)
}

func (s *Service) instanceValuesForPreview(p catalog.Package, pr config.Instance, key state.Key, q InstanceRequest) (catalog.Package, config.Instance, map[string]any, map[string]any, error) {
	return s.instanceValuesWithIncompleteInputs(p, pr, key, q, true)
}

func (s *Service) instanceValuesWithIncompleteInputs(p catalog.Package, pr config.Instance, key state.Key, q InstanceRequest, allowIncomplete bool) (catalog.Package, config.Instance, map[string]any, map[string]any, error) {
	p = pr.WithVaultInputMappings(p)
	if p.InstanceMapping() == "shared" {
		pr.Raw = withoutTargetInstanceInputs(p, pr.Raw)
		policy := make(map[string]string, len(pr.InputPolicy))
		for name, value := range pr.InputPolicy {
			policy[name] = value
		}
		for _, input := range p.Inputs {
			if input.Scope == "instance" {
				delete(policy, input.Name)
			}
		}
		pr.InputPolicy = policy
	}
	known := map[string]bool{}
	for _, d := range p.Inputs {
		known[d.Name] = true
	}
	for name := range q.Inputs {
		if !known[name] {
			return p, pr, nil, nil, invalid(fmt.Errorf("unknown input %q", name))
		}
	}
	saved, err := s.Store.Answers(key)
	if err != nil {
		return p, pr, nil, nil, err
	}
	saved, err = s.instanceAnswers(p, key, saved)
	if err != nil {
		return p, pr, nil, nil, err
	}
	bindings, err := s.Store.VaultInputBindings(key)
	if err != nil {
		return p, pr, nil, nil, err
	}
	bindings, _, err = resolveVaultInputBindings(key, p, bindings, q.SharedApprovals)
	if err != nil {
		return p, pr, nil, nil, err
	}
	privateSecrets, err := s.Store.SecretInputsWithBindings(key, bindings)
	if err != nil {
		return p, pr, nil, nil, err
	}
	privateSecrets, err = s.instanceSecrets(p, key, privateSecrets)
	if err != nil {
		return p, pr, nil, nil, err
	}
	if err := decodeVaultLists(p, privateSecrets); err != nil {
		return p, pr, nil, nil, err
	}
	resetInputs := make(map[string]bool, len(q.ResetInputs))
	for _, name := range q.ResetInputs {
		resetInputs[name] = true
	}
	for _, definition := range p.Inputs {
		if !vaultBackedInput(definition) {
			continue
		}
		if definition.PrivateVaultFallback != nil && (bindings[definition.Name].SharedApproved || !definition.Shared) {
			delete(saved, definition.Name)
		}
		selectedExternalSource := false
		for _, mcpDefinition := range p.MCPDefinitions() {
			if mcpDefinition.VaultAuthEnv == "" || mcpDefinition.VaultSecretEnvInputs[mcpDefinition.VaultAuthEnv] != definition.Name {
				continue
			}
			for _, source := range []string{mcpDefinition.TokenFileInput, mcpDefinition.TokenEnvInput} {
				value, exists := q.Inputs[source]
				if !exists {
					value = saved[source]
				}
				if text, ok := value.(string); ok && strings.TrimSpace(text) != "" {
					selectedExternalSource = true
				}
			}
		}
		if value, exists := privateSecrets[definition.Name]; exists && !selectedExternalSource {
			saved[definition.Name] = value
		}
		if definition.Type == "secret" && !resetInputs[definition.Name] && blankSecretValue(q.Inputs[definition.Name]) {
			// A blank password field means leave the saved credential alone.
			if _, submitted := q.Inputs[definition.Name]; submitted {
				copyInputs := make(map[string]any, len(q.Inputs))
				for name, value := range q.Inputs {
					copyInputs[name] = value
				}
				delete(copyInputs, definition.Name)
				q.Inputs = copyInputs
			}
		}
	}
	for _, name := range q.ResetInputs {
		if !known[name] {
			return p, pr, nil, nil, invalid(fmt.Errorf("unknown reset input %q", name))
		}
		delete(saved, name)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return p, pr, nil, nil, err
	}
	defaults := map[string]any{}
	for _, def := range p.Inputs {
		if def.Default != nil {
			defaults[def.Name] = def.Default
		}
	}
	packFile := s.Source.ManifestPath
	if packFile == "" {
		packFile = filepath.Join(s.Source.Root, "aact.toml")
	}
	layers := []map[string]any{defaults, s.Source.PackageDefaults[p.ID], pr.Raw, saved, q.Inputs}
	files := []string{filepath.Join(p.Dir, "package.toml"), packFile, pr.Path, filepath.Join(s.Store.Root(), "answers", key.ID()+".json"), filepath.Join(cwd, ".aact-inputs")}
	for n := range layers {
		if n < 3 {
			layers[n] = withoutInputExpressions(p.Inputs, layers[n])
		}
		layers[n], err = config.ResolveInputPaths(p.Inputs, layers[n], files[n])
		if err != nil {
			return p, pr, nil, nil, invalid(err)
		}
	}
	saved = layers[3]
	submitted := layers[4]
	var inherited map[string]any
	seedDefs := append([]catalog.Input(nil), p.Inputs...)
	for i := range seedDefs {
		if expressions.ReferencesRoot(fmt.Sprint(seedDefs[i].Default), "inputs") {
			seedDefs[i].Default = nil
		}
	}
	seedInherited, err := forms.ResolvePartial(seedDefs, layers[0], layers[1], layers[2])
	if err != nil {
		return p, pr, nil, nil, invalid(err)
	}
	fixedBefore := map[string]any{}
	for name, policy := range pr.InputPolicy {
		if policy == "fixed" {
			fixedBefore[name] = nil
		}
	}
	unlocked := map[string]any{}
	for _, layer := range []map[string]any{layers[3], layers[4]} {
		for key, value := range layer {
			if _, locked := fixedBefore[key]; !locked {
				unlocked[key] = value
			}
		}
	}
	seed, err := forms.ResolvePartial(seedDefs, seedInherited, unlocked)
	if err != nil {
		return p, pr, nil, nil, invalid(err)
	}
	inputDefs, err := catalog.ResolveInputDefinitions(p, seed, pr.Ref.Name)
	if err != nil {
		return p, pr, nil, nil, invalid(err)
	}
	p.Inputs = inputDefs
	p = pr.WithVaultInputMappings(p)
	defaults = map[string]any{}
	for _, def := range p.Inputs {
		if def.Default != nil {
			defaults[def.Name] = def.Default
		}
	}
	layers[0], err = config.ResolveInputPaths(p.Inputs, defaults, files[0])
	if err != nil {
		return p, pr, nil, nil, invalid(err)
	}
	pr, err = config.ResolveExpressions(pr, seed, p.Inputs)
	if err != nil {
		return p, pr, nil, nil, invalid(err)
	}
	if p.InstanceMapping() == "shared" {
		pr.Raw = withoutTargetInstanceInputs(p, pr.Raw)
		for _, input := range p.Inputs {
			if input.Scope == "instance" {
				delete(pr.InputPolicy, input.Name)
			}
		}
	}
	layers[2], err = config.ResolveInputPaths(p.Inputs, pr.Raw, files[2])
	if err != nil {
		return p, pr, nil, nil, invalid(err)
	}
	inherited, err = forms.ResolvePartial(p.Inputs, layers[0], layers[1], layers[2])
	if err != nil {
		return p, pr, nil, nil, invalid(err)
	}
	fixed, err := fixedTargetInputs(p.Inputs, config.Target{Path: pr.Path, InputPolicy: pr.InputPolicy}, pr.Raw)
	if err != nil {
		return p, pr, nil, nil, invalid(err)
	}
	input := map[string]any{}
	for k, v := range saved {
		if _, locked := fixed[k]; !locked {
			input[k] = v
		}
	}
	for k, v := range submitted {
		if _, locked := fixed[k]; !locked {
			input[k] = v
		}
	}
	values, err := forms.ResolvePartial(p.Inputs, inherited, input, fixed)
	if err != nil {
		return p, pr, values, inherited, invalid(err)
	}
	if s.Store.ConfiguredSecretBackend() == nil {
		for _, definition := range p.Inputs {
			if definition.Type != "secret" {
				continue
			}
			if hasSecretValue(values[definition.Name]) || resetInputs[definition.Name] && hasSecretValue(privateSecrets[definition.Name]) {
				return p, pr, nil, nil, invalid(errors.New("secret inputs require an unlocked KeePass vault"))
			}
		}
	}
	pr, err = config.ResolveExpressions(pr, values, p.Inputs)
	if err != nil {
		return p, pr, nil, inherited, invalid(err)
	}
	if p.InstanceMapping() == "shared" {
		pr.Raw = withoutTargetInstanceInputs(p, pr.Raw)
		for _, input := range p.Inputs {
			if input.Scope == "instance" {
				delete(pr.InputPolicy, input.Name)
			}
		}
	}
	resolvedPackage, resolveErr := catalog.ResolveExpressions(p, values, pr.Ref.Name)
	if resolveErr != nil {
		// Previews must render required controls before runtime expressions have
		// all their inputs. Apply remains strict and reports the CEL diagnostic.
		if allowIncomplete && forms.Validate(p.Inputs, values) != nil {
			return p, pr, values, inherited, nil
		}
		return p, pr, nil, inherited, invalid(resolveErr)
	}
	p = pr.WithVaultInputMappings(resolvedPackage)
	return p, pr, values, inherited, nil
}

func blankSecretValue(value any) bool {
	if value == nil {
		return true
	}
	text, ok := value.(string)
	return ok && strings.TrimSpace(text) == ""
}

func withoutInputExpressions(defs []catalog.Input, values map[string]any) map[string]any {
	out, _ := cloneExpressionTree(values).(map[string]any)
	for _, def := range defs {
		removeInputExpression(out, []string{def.Name})
		removeInputExpression(out, []string{"inputs", def.Name})
		if def.ConfigKey != "" {
			removeInputExpression(out, []string{def.ConfigKey})
			removeInputExpression(out, strings.Split(def.ConfigKey, "."))
		}
	}
	return out
}

func cloneExpressionTree(value any) any {
	switch node := value.(type) {
	case map[string]any:
		copy := make(map[string]any, len(node))
		for key, child := range node {
			copy[key] = cloneExpressionTree(child)
		}
		return copy
	case []any:
		copy := make([]any, len(node))
		for index, child := range node {
			copy[index] = cloneExpressionTree(child)
		}
		return copy
	default:
		return value
	}
}

func removeInputExpression(values map[string]any, path []string) {
	if len(path) == 0 {
		return
	}
	current := values
	for _, part := range path[:len(path)-1] {
		nested, ok := current[part].(map[string]any)
		if !ok {
			return
		}
		current = nested
	}
	last := path[len(path)-1]
	text, ok := current[last].(string)
	if ok && expressions.ReferencesRoot(text, "inputs") {
		delete(current, last)
	}
}

// effectiveActiveInputGroups resolves UI method metadata from declared
// exclusive groups. Fixed profile values take precedence over submitted UI
// metadata; legacy records fall back to a unique populated declared input.
func effectiveActiveInputGroups(defs []catalog.Input, values, fixed map[string]any, explicit, saved map[string]string) map[string]string {
	members := map[string]map[string]bool{}
	for _, def := range defs {
		if def.ExclusiveGroup != "" {
			if members[def.ExclusiveGroup] == nil {
				members[def.ExclusiveGroup] = map[string]bool{}
			}
			members[def.ExclusiveGroup][def.Name] = true
		}
	}
	out := map[string]string{}
	for group, groupMembers := range members {
		for _, def := range defs {
			if def.ExclusiveGroup == group {
				if _, isFixed := fixed[def.Name]; isFixed && formsValueFilled(fixed[def.Name]) {
					out[group] = def.Name
					break
				}
			}
		}
		if out[group] != "" {
			continue
		}
		if candidate, specified := explicit[group]; specified {
			if groupMembers[candidate] {
				if _, isFixed := fixed[candidate]; !isFixed || formsValueFilled(fixed[candidate]) {
					out[group] = candidate
					continue
				}
			}
			if candidate == "" {
				populated := ""
				ambiguous := false
				for _, def := range defs {
					if def.ExclusiveGroup == group && formsValueFilled(values[def.Name]) {
						if populated != "" {
							ambiguous = true
							break
						}
						populated = def.Name
					}
				}
				if !ambiguous && populated != "" {
					out[group] = populated
				}
				continue
			}
		}
		populated := ""
		ambiguous := false
		for _, def := range defs {
			if def.ExclusiveGroup == group && formsValueFilled(values[def.Name]) {
				if populated != "" {
					ambiguous = true
					break
				}
				populated = def.Name
			}
		}
		if !ambiguous && populated != "" {
			out[group] = populated
			continue
		}
		if candidate := saved[group]; groupMembers[candidate] {
			if _, isFixed := fixed[candidate]; !isFixed || formsValueFilled(fixed[candidate]) {
				out[group] = candidate
			}
		}
	}
	return out
}

// validateProfileValuesForActiveGroups keeps type and ordinary input checks
// for every value, while applying exclusive-group validation only to the
// selected member. Inactive methods may retain older populated values so a
// method switch does not erase saved answers or let stale defaults block it.
func validateProfileValuesForActiveGroups(defs []catalog.Input, values map[string]any, active map[string]string) error {
	return forms.ValidateActiveGroups(defs, values, active)
}

// activeInputValues preserves saved alternatives while passing only the selected
// credential method to actions and runtimes.
func activeInputValues(defs []catalog.Input, values map[string]any, active map[string]string) map[string]any {
	selected := make(map[string]any, len(values))
	for name, value := range values {
		selected[name] = value
	}
	for _, def := range defs {
		if choice := active[def.ExclusiveGroup]; def.ExclusiveGroup != "" && choice != "" && choice != def.Name {
			delete(selected, def.Name)
		}
	}
	return selected
}

func submittedInputGroups(defs []catalog.Input, inputs map[string]any, explicit map[string]string) (map[string]string, error) {
	groups := make(map[string]string, len(explicit))
	for group, name := range explicit {
		groups[group] = name
	}
	submitted := map[string]string{}
	for _, def := range defs {
		if def.ExclusiveGroup == "" || !formsValueFilled(inputs[def.Name]) {
			continue
		}
		if previous := submitted[def.ExclusiveGroup]; previous != "" && previous != def.Name {
			return nil, fmt.Errorf("inputs %s and %s are mutually exclusive", previous, def.Name)
		}
		submitted[def.ExclusiveGroup] = def.Name
	}
	for group, name := range submitted {
		if _, exists := groups[group]; !exists {
			groups[group] = name
		}
	}
	return groups, nil
}

func formsValueFilled(value any) bool {
	switch v := value.(type) {
	case string:
		return strings.TrimSpace(v) != ""
	case []string:
		return len(v) > 0
	case bool:
		return v
	case nil:
		return false
	default:
		return true
	}
}

func validateActiveInputGroups(defs []catalog.Input, groups map[string]string) error {
	declared := map[string]map[string]bool{}
	for _, def := range defs {
		if def.ExclusiveGroup == "" {
			continue
		}
		if declared[def.ExclusiveGroup] == nil {
			declared[def.ExclusiveGroup] = map[string]bool{}
		}
		declared[def.ExclusiveGroup][def.Name] = true
	}
	for group, input := range groups {
		if input == "" {
			continue
		}
		if !declared[group][input] {
			return fmt.Errorf("active input %q is not a member of declared group %q", input, group)
		}
	}
	return nil
}
func invalidIf(err error) error {
	if err != nil {
		return invalid(err)
	}
	return nil
}
func (s *Service) PreviewInstance(ctx context.Context, q InstanceRequest) (viewmodel.SetupPreview, error) {
	if err := ctx.Err(); err != nil {
		return viewmodel.SetupPreview{}, err
	}
	p, pr, key, err := s.loadInstance(q.Ref)
	if err != nil {
		return viewmodel.SetupPreview{}, err
	}
	return s.previewLoadedInstance(ctx, q, p, pr, key)
}

func (s *Service) loadSharedInstance(ctx context.Context, capabilityID string) (catalog.Package, config.Instance, state.Key, error) {
	if err := ctx.Err(); err != nil {
		return catalog.Package{}, config.Instance{}, state.Key{}, err
	}
	p, err := s.packageByID(capabilityID)
	if err != nil {
		return catalog.Package{}, config.Instance{}, state.Key{}, err
	}
	if p.InstanceMapping() != "shared" {
		return catalog.Package{}, config.Instance{}, state.Key{}, invalid(errors.New("capability does not use a shared instance"))
	}
	key, err := s.Store.LocalInstanceKey(s.Source.ID, p.ID, p.ID)
	if err != nil {
		return catalog.Package{}, config.Instance{}, state.Key{}, err
	}
	records, err := s.Store.Instances()
	if err != nil {
		return catalog.Package{}, config.Instance{}, state.Key{}, err
	}
	found := false
	for _, record := range records {
		if record.Key == key {
			found = true
			break
		}
	}
	if !found {
		return catalog.Package{}, config.Instance{}, state.Key{}, invalid(errors.New("shared instance has not been created"))
	}
	instanceInputs := []catalog.Input{}
	for _, input := range p.Inputs {
		if input.Scope == "instance" {
			instanceInputs = append(instanceInputs, input)
		}
	}
	// Retain the instance declarations for the normal expression resolver,
	// while removing inputs belonging to targets that do not exist yet.
	manifest, _ := cloneExpressionTree(p.RawManifest).(map[string]any)
	delete(manifest, "inputs")
	delete(manifest, "shared")
	delete(manifest, "target")
	p.Inputs, p.RawManifest, p.Target, p.Shared, p.UI = instanceInputs, manifest, nil, nil, nil
	ref := config.InstanceRef{PackID: s.Source.ID, CapabilityID: p.ID, Name: p.ID, InstanceID: key.InstanceID}
	pr := config.Instance{Ref: ref, Raw: map[string]any{}}
	return p, pr, key, nil
}

func (s *Service) PreviewSharedInstance(ctx context.Context, capabilityID string) (viewmodel.SetupPreview, error) {
	p, pr, key, err := s.loadSharedInstance(ctx, capabilityID)
	if err != nil {
		return viewmodel.SetupPreview{}, err
	}
	return s.previewLoadedInstance(ctx, InstanceRequest{Ref: pr.Ref, InstanceOnly: true}, p, pr, key)
}

func (s *Service) loadRequestedInstance(ctx context.Context, q InstanceRequest) (catalog.Package, config.Instance, state.Key, error) {
	if q.InstanceOnly {
		p, pr, key, err := s.loadSharedInstance(ctx, q.Ref.CapabilityID)
		if err == nil && q.Ref.InstanceID != "" && q.Ref.InstanceID != key.InstanceID {
			err = invalid(errors.New("instance belongs to another AACT installation"))
		}
		return p, pr, key, err
	}
	return s.loadInstance(q.Ref)
}

func (s *Service) previewLoadedInstance(ctx context.Context, q InstanceRequest, p catalog.Package, pr config.Instance, key state.Key) (viewmodel.SetupPreview, error) {
	p, pr, values, inherited, err := s.instanceValuesForPreview(p, pr, key, q)
	credentialState, credentialNote := s.credentialObservation(p, key)
	mcpDefinitions := p.MCPDefinitions()
	mcpDefinitionKeys := make(map[string]state.Key, len(mcpDefinitions))
	for _, definition := range mcpDefinitions {
		mcpDefinitionKeys[definition.Name] = mcpDefinitionKey(key, p, definition)
	}
	preview := viewmodel.SetupPreview{Key: key, PackageName: p.Name, PackRoot: s.Source.Root, InstancePath: pr.Path, ProfilePath: pr.Path, InstanceOrigin: "local", ProfileOrigin: "local", MCP: p.HasMCP(), MCPDefinitions: mcpDefinitions, MCPDefinitionKeys: mcpDefinitionKeys, PluginDefinitions: p.PluginDefinitions(), CredentialState: credentialState, CredentialNote: credentialNote}
	if err != nil {
		return preview, err
	}
	if p.HasMCP() {
		preview.RuntimeShared, err = s.Store.RuntimeSharing(key)
		if err != nil {
			return preview, err
		}
	}
	storedGroups, err := s.Store.ActiveInputGroups(key)
	if err != nil {
		return preview, err
	}
	fixed, err := fixedTargetInputs(p.Inputs, config.Target{Path: pr.Path, InputPolicy: pr.InputPolicy}, pr.Raw)
	if err != nil {
		return preview, invalid(err)
	}
	if err = validateActiveInputGroups(p.Inputs, q.ActiveInputGroups); err != nil {
		return preview, invalid(err)
	}
	preview.ActiveInputGroups = effectiveActiveInputGroups(p.Inputs, values, fixed, q.ActiveInputGroups, storedGroups)
	if p.UI != nil {
		preview.Sections = p.UI.Sections
		preview.UI = p.UI
		preview.TableEdits, err = s.Store.TableEdits(key)
		if err != nil {
			return preview, err
		}
		preview.HasManifestUI = len(p.UI.Sections) > 0
	}
	if pr.Path != "" {
		preview.InstanceOrigin = "pack"
		preview.ProfileOrigin = "pack"
		b, e := os.ReadFile(pr.Path)
		if e != nil {
			return preview, e
		}
		preview.InstanceTOML = string(b)
		preview.ProfileTOML = string(b)
	}
	installations, err := s.Store.Installations()
	if err != nil {
		return preview, err
	}
	currentRegistration := activeRegistrationName(p, installations, key)
	registrationInput := ""
	if definitions := p.MCPDefinitions(); len(definitions) == 1 {
		registrationInput = definitions[0].RegistrationNameInput
	}
	if currentRegistration != "" && registrationInput != "" {
		if _, hasValue := values[registrationInput]; !hasValue {
			values[registrationInput] = currentRegistration
		}
	}
	if e := validateProfileValuesForActiveGroups(p.Inputs, values, preview.ActiveInputGroups); e == nil {
		preview.Configured = true
	} else {
		preview.ValidationIssues = append(preview.ValidationIssues, e.Error())
	}
	saved, err := s.Store.Answers(key)
	if err != nil {
		return preview, err
	}
	saved, err = s.instanceAnswers(p, key, saved)
	if err != nil {
		return preview, err
	}
	previewBindings, err := s.Store.VaultInputBindings(key)
	if err != nil {
		return preview, err
	}
	previewBindings, _, err = resolveVaultInputBindings(key, p, previewBindings, q.SharedApprovals)
	if err != nil {
		return preview, err
	}
	privateSecrets, err := s.Store.SecretInputsWithBindings(key, previewBindings)
	if err != nil {
		return preview, err
	}
	privateSecrets, err = s.instanceSecrets(p, key, privateSecrets)
	if err != nil {
		return preview, err
	}
	if err := decodeVaultLists(p, privateSecrets); err != nil {
		return preview, err
	}
	for _, def := range p.Inputs {
		if def.OptionsFrom != "" {
			def.Options, err = targetInputChoices(pr.Raw, def.OptionsFrom)
			if err != nil {
				return preview, invalid(err)
			}
		}
		v, ok := values[def.Name]
		iv, iok := inherited[def.Name]
		origin := "Capability definition"
		if _, yes := s.Source.PackageDefaults[p.ID][def.Name]; yes {
			origin = "Capability Pack default"
		}
		profileInputs, _ := pr.Raw["inputs"].(map[string]any)
		if _, yes := profileInputs[def.Name]; yes {
			origin = "Instance default"
		}
		editable := pr.InputPolicy[def.Name] != "fixed"
		provenance := origin
		if _, yes := saved[def.Name]; yes && editable {
			provenance = "Saved override"
		}
		if !editable {
			provenance = "Instance fixed"
		} else if def.Name == registrationInput && currentRegistration != "" {
			if _, configured := inherited[def.Name]; !configured {
				if _, savedValue := saved[def.Name]; !savedValue {
					provenance = "registration"
				}
			}
		}
		if def.Name == registrationInput && currentRegistration != "" {
			current := "Currently registered as: " + currentRegistration
			if def.Hint == "" {
				def.Hint = current
			} else {
				def.Hint += " " + current
			}
		}
		ui := s.Source.PackageUI[p.ID]
		input := viewmodel.SetupInput{Definition: def, Value: v, HasValue: ok, Editable: editable, Provenance: provenance, ProvenancePath: pr.Path, InheritedValue: iv, HasInheritedValue: iok, InheritedOrigin: origin, InheritedPath: pr.Path, Hidden: slices.Contains(ui.HideInputs, def.Name), HiddenChoices: append([]string(nil), ui.HideChoices[def.Name]...)}
		if def.Shared {
			input.SharedPath = previewBindings[def.Name].RequestedSharedPath
			input.SharedApproved = previewBindings[def.Name].SharedApproved
		}
		if def.Type == "secret" {
			if secret, stored := privateSecrets[def.Name]; stored && hasSecretValue(secret) {
				input.SecretSaved = true
			}
			if !input.SecretSaved && hasSecretValue(input.Value) {
				input.SecretSaved = true
			}
		}
		preview.Inputs = append(preview.Inputs, input)
	}
	records, _ := s.Store.Instances()
	selectionKey := key.Parent()
	ids := q.ItemIDs
	defaultSelection := q.DefaultSelection
	for _, r := range records {
		if r.Key == selectionKey && r.Selection != nil && ids == nil {
			defaultSelection = r.Selection.DefaultSelection
			if !defaultSelection {
				ids = normalizePersistedItemIDs(p, r.Selection.ItemIDs)
			}
		}
	}
	if ids == nil {
		defaultSelection = true
	}
	if defaultSelection {
		ids = nil
	}
	selectedItems, selectedItemIDs, err := componentSelection(p, values, ids, q.SkillsOnly)
	if err != nil {
		return preview, invalid(err)
	}
	preview.SelectedItemIDs = selectedItemIDs
	preview.DefaultSelection = defaultSelection
	selectedNeedsMCP := false
	selectedNeedsPlugin := false
	for _, item := range selectedItems {
		selectedNeedsMCP = selectedNeedsMCP || len(item.MCPs) > 0
		selectedNeedsPlugin = selectedNeedsPlugin || len(item.Plugins) > 0
	}
	preview.Items, err = catalog.InstallationItems(p, p.Sets)
	if err != nil {
		return preview, err
	}
	destinationIDs := q.DestinationIDs
	hadSelection := false
	for _, record := range records {
		if record.Key == selectionKey && record.Selection != nil {
			hadSelection = true
			if destinationIDs == nil {
				destinationIDs = record.Selection.DestinationIDs
			}
		}
	}
	if destinationIDs == nil && !hadSelection {
		settings, e := s.UISettings(ctx)
		if e != nil {
			return preview, e
		}
		for _, id := range strings.Split(settings["default_agents"], ",") {
			if id != "" {
				destinationIDs = append(destinationIDs, id)
			}
		}
		if len(destinationIDs) == 0 && !selectedNeedsMCP && !selectedNeedsPlugin {
			destinationIDs = []string{"generic"}
		}
	}
	achievedRows := installations
	for _, a := range s.adapterRegistry().Adapters() {
		features := a.Features()
		if a.ID() == "generic" && (selectedNeedsMCP || selectedNeedsPlugin) {
			continue
		}
		nativeScope := s.agentScope(a.ID())
		nativeScope.ID = a.ID()
		scope := nativeScope
		recorded, hasRecorded := profileRegistrationConfig(achievedRows, key, a.ID())
		if hasRecorded {
			scope.ConfigPathOverride = recorded.Destination
			if recorded.AgentHome != "" {
				scope.Home = recorded.AgentHome
				scope.ExplicitHome = true
			}
		}
		d, e := a.Detect(ctx, scope)
		hasDetectedConfig := false
		for _, file := range d.ConfigFiles {
			if file.Exists {
				hasDetectedConfig = true
				break
			}
		}
		row := viewmodel.SetupDestination{
			Name: a.Name(), ID: a.ID(), Kind: a.ID(), Home: d.Home, SkillsPath: d.SkillsPath,
			Detection: d.State, Note: d.Reason, Features: features, Selected: slices.Contains(destinationIDs, a.ID()),
			Detected:                 e == nil && d.Installed,
			MCPRegistrationAvailable: e == nil && d.Installed && features.MCPs && d.MCPDisabledReason == "" && (d.CanCreateConfig || hasDetectedConfig),
		}
		if e != nil {
			row.DisabledReason = e.Error()
		} else if selectedNeedsMCP && d.MCPDisabledReason != "" {
			row.DisabledReason = d.MCPDisabledReason
		} else if selectedNeedsMCP && !features.MCPs {
			row.DisabledReason = "This agent does not support MCP registration"
		} else if !d.Installed {
			row.DisabledReason = "Agent is not detected"
			if d.Reason != "" {
				row.DisabledReason += ": " + d.Reason
			}
		} else if selectedNeedsMCP && !d.CanCreateConfig && !hasDetectedConfig {
			row.DisabledReason = "Adapter cannot create the missing MCP config file"
		}
		row.ConfigPath = d.ConfigPath
		if row.ConfigPath == "" {
			for _, file := range d.ConfigFiles {
				if file.Precedence == "effective" {
					row.ConfigPath = file.Path
					break
				}
			}
		}
		if hasRecorded && recorded.Destination != "" {
			defaultPath := ""
			if defaultDetection, detectErr := a.Detect(ctx, nativeScope); detectErr == nil {
				defaultPath = defaultDetection.ConfigPath
			}
			if recorded.AgentHome != "" {
				row.Home = recorded.AgentHome
			}
			if row.Note != "" {
				row.Note += "; "
			}
			row.Note += "Using recorded profile MCP config " + recorded.Destination + " (adapter write path " + row.ConfigPath + "; native path " + defaultPath + ")"
		}
		for _, id := range destinationIDs {
			selectedAdapter, e := s.adapterRegistry().Adapter(id)
			if e == nil && selectedAdapter.ID() == a.ID() {
				row.Selected = true
				if hadSelection {
					scope := s.agentScope(id)
					scope.ID = id
					if recorded, ok := profileRegistrationConfig(achievedRows, key, id); ok {
						scope.ConfigPathOverride = recorded.Destination
						if recorded.AgentHome != "" {
							scope.Home = recorded.AgentHome
							scope.ExplicitHome = true
						}
					}
					observation, e := a.Observe(ctx, scope, agents.ObservationRequest{IncludeInventory: true, Key: key, Managed: profileManagedRows(achievedRows, key, id)})
					row.Selected = e == nil && s.observedSelectionComplete(p, preview.SelectedItemIDs, values, key, observation)
				}
			}
		}
		preview.Destinations = append(preview.Destinations, row)
	}
	knownDestinationIDs := map[string]bool{}
	for _, adapter := range s.adapterRegistry().Adapters() {
		knownDestinationIDs[adapter.ID()] = true
	}
	for _, id := range destinationIDs {
		if knownDestinationIDs[id] {
			continue
		}
		if _, adapterErr := s.adapterRegistry().Adapter(id); adapterErr == nil {
			continue
		}
		preview.Destinations = append(preview.Destinations, viewmodel.SetupDestination{
			Name: id, ID: id, Kind: id, Detection: "unverified",
			Note:           "Historical saved destination; no adapter is available for agent ID " + id,
			DisabledReason: "No adapter can handle saved agent ID " + id + "; this historical destination is excluded",
		})
	}
	for index := range preview.Destinations {
		current := &preview.Destinations[index]
		if current.SkillsPath == "" {
			continue
		}
		for otherIndex := range preview.Destinations {
			other := preview.Destinations[otherIndex]
			if other.ID != current.ID && other.SkillsPath == current.SkillsPath {
				if current.Note != "" {
					current.Note += "; "
				}
				current.Note += "Shares skill directory with " + other.Name + ": " + current.SkillsPath
				break
			}
		}
	}
	return preview, nil
}

func hasSecretValue(value any) bool {
	if value == nil {
		return false
	}
	if text, ok := value.(string); ok {
		return text != ""
	}
	return true
}

// PreviewProfile is retained for source compatibility; selected capability
// configuration is exposed through PreviewInstance.
func (s *Service) PreviewProfile(ctx context.Context, q InstanceRequest) (viewmodel.SetupPreview, error) {
	return s.PreviewInstance(ctx, q)
}

func (s *Service) ApplyInstance(ctx context.Context, q InstanceRequest) (out viewmodel.OperationResult, err error) {
	if observer := viewmodel.OperationProgressObserver(ctx); observer != nil && ctx.Value(operationProgressScopeContextKey{}) != true {
		scoped, progress := s.withOperationProgress(ctx, observer)
		return scoped.ApplyInstance(progress, q)
	}
	if ctx.Value(instanceOperationLockKey{}) != s.Store {
		err = s.Store.WithLock(ctx, func() error {
			out, err = s.ApplyInstance(context.WithValue(ctx, instanceOperationLockKey{}, s.Store), q)
			return err
		})
		if err != nil && len(out.Errors) == 0 && !ordinaryCancellation(err) {
			out.Errors = append(out.Errors, err.Error())
		}
		return out, cancellationError(out.Errors, err)
	}
	out.SavedApplicable = true
	out.Changes = []state.Installation{}
	out.Errors = []string{}
	if q.InstallOnly {
		q.SharedApprovals = nil
	}
	defer func() {
		if err != nil && !ordinaryCancellation(err) {
			out.Errors = append(out.Errors, err.Error())
		}
	}()
	var p catalog.Package
	var pr config.Instance
	var key state.Key
	var values map[string]any
	if q.observedForeign == nil {
		p, pr, key, err = s.loadRequestedInstance(ctx, q)
		if err != nil {
			return out, err
		}
	} else {
		p, err = s.packageByID(q.Ref.CapabilityID)
		if err != nil {
			return out, err
		}
		key = q.observedForeign.Parent
		if key.Source != s.Source.ID || key.Package != p.ID || key.Instance != q.Ref.Name || (q.Ref.InstanceID != "" && key.InstanceID != q.Ref.InstanceID) {
			return out, invalid(errors.New("observed runtime no longer matches the selected Pack Capability Instance"))
		}
		pr = config.Instance{Ref: config.InstanceRef{PackID: key.Source, CapabilityID: key.Package, Name: key.Instance, InstanceID: key.InstanceID}, Raw: map[string]any{}}
	}
	if !q.InstallOnly {
		if err := s.rejectForeignRuntimeMutation(ctx, key); err != nil {
			return out, err
		}
	}
	out.Target = s.Source.ID + "/" + p.ID + " — " + pr.Ref.Name
	if q.observedForeign == nil {
		p, pr, values, _, err = s.instanceValues(p, pr, key, q)
		if err != nil {
			return out, err
		}
	} else {
		values = map[string]any{}
		observedKey, live, found, observeErr := s.observedForeignParent(ctx, key.Source, key.Package, key.Instance, key.InstanceID)
		if observeErr != nil {
			return out, observeErr
		}
		if !found || observedKey != key {
			return out, invalid(errors.New("the foreign runtime is no longer running; refresh the Capability Instance before installing agent bindings"))
		}
		for name, expected := range q.observedForeign.Runtimes {
			matched := false
			for _, current := range live {
				if current.Key == expected.Key && current.ID == expected.ID && current.URL == expected.URL && current.RegistrationName == expected.RegistrationName && current.RuntimeShared {
					matched = true
					break
				}
			}
			if !matched {
				return out, invalid(fmt.Errorf("observed runtime for MCP %q changed; refresh before installing agent bindings", name))
			}
		}
		q.InstallOnly = true
		q.Interactive = false
		q.ExternalURLs = make(map[string]string, len(q.observedForeign.Runtimes))
		for name, runtime := range q.observedForeign.Runtimes {
			q.ExternalURLs[name] = runtime.URL
			for _, definition := range p.MCPDefinitions() {
				if definition.Name != name {
					continue
				}
				if definition.RegistrationNameInput != "" {
					values[definition.RegistrationNameInput] = runtime.RegistrationName
				}
				if definition.EnabledInput != "" {
					values[definition.EnabledInput] = true
				}
			}
		}
	}
	var records []state.ProfileRecord
	if q.observedForeign == nil {
		records, err = s.Store.Instances()
		if err != nil {
			return out, err
		}
	}
	ids := q.ItemIDs
	destIDs := q.DestinationIDs
	defaultSelection := q.DefaultSelection
	local := pr.Path == ""
	for _, r := range records {
		if q.observedForeign != nil {
			break
		}
		if r.Key == key.Parent() && r.Selection != nil {
			if ids == nil {
				defaultSelection = r.Selection.DefaultSelection
				if !defaultSelection {
					ids = normalizePersistedItemIDs(p, r.Selection.ItemIDs)
				}
			}
			if destIDs == nil {
				destIDs = r.Selection.DestinationIDs
			}
		}
	}
	if ids == nil {
		defaultSelection = true
	}
	if defaultSelection {
		ids = nil
	}
	items, selected, err := componentSelection(p, values, ids, q.SkillsOnly)
	if err != nil {
		return out, invalid(err)
	}
	var fixed map[string]any
	var activeGroups map[string]string
	var previousGroups map[string]string
	if q.observedForeign == nil {
		fixed, err = fixedTargetInputs(p.Inputs, config.Target{Path: pr.Path, InputPolicy: pr.InputPolicy}, pr.Raw)
		if err != nil {
			return out, invalid(err)
		}
		previousGroups, err = s.Store.ActiveInputGroups(key)
		if err != nil {
			return out, err
		}
		submittedGroups, groupErr := submittedInputGroups(p.Inputs, q.Inputs, q.ActiveInputGroups)
		if groupErr != nil {
			return out, invalid(groupErr)
		}
		activeGroups = effectiveActiveInputGroups(p.Inputs, values, fixed, submittedGroups, previousGroups)
	} else {
		activeGroups = map[string]string{}
	}
	if q.Interactive {
		if s.Options.Editor == nil && s.Options.PresentationEditor == nil {
			return out, invalid(errors.New("interactive editor is unavailable"))
		}
		prepare := selectedPrepareMCPs(p, values, items)
		if len(q.ExternalURLs) > 0 {
			localPrepare := prepare[:0]
			for _, definition := range prepare {
				if q.ExternalURLs[definition.Name] == "" && definition.ExternalURL == "" {
					localPrepare = append(localPrepare, definition)
				}
			}
			prepare = localPrepare
		}
		for _, definition := range prepare {
			if e := validateAgentRegistrationCredentialSafety(definition); e != nil {
				return out, invalid(e)
			}
		}
		seedInputs := append([]catalog.Input(nil), p.Inputs...)
		if len(prepare) > 0 {
			for i := range seedInputs {
				if isDynamicChoice(seedInputs[i]) {
					seedInputs[i].Required = false
					seedInputs[i].MinItems = nil
				}
			}
		}
		if err = editProfileInputs(ctx, s.Options.Editor, s.Options.PresentationEditor, seedInputs, values, fixed, s.Source.PackageUI[p.ID]); err != nil {
			return out, err
		}
		activeGroups = effectiveActiveInputGroups(p.Inputs, values, fixed, q.ActiveInputGroups, previousGroups)
		if len(prepare) > 0 {
			if err = validateProfileValuesForActiveGroups(seedInputs, values, activeGroups); err != nil {
				return out, invalid(err)
			}
			choices := map[string][]catalog.Choice{}
			for _, definition := range prepare {
				cp := p
				cp.MCP = &definition
				cp.MCPs = nil
				imageSource, releaseImage, choiceErr := s.mcpImageChoice(ctx, definition)
				if choiceErr != nil {
					return out, choiceErr
				}
				result, runErr := s.runMCPAction(ctx, &mcp.ActionRunner{Executor: s.Options.Runner, OnStderr: s.Options.OnStderr}, cp, mcp.ActionRequest{Action: "prepare", Instance: pr, Inputs: activeInputValues(p.Inputs, values, activeGroups), StateDir: s.Store.AuthDir(mcpDefinitionKey(key, p, definition)), Interactive: false, ImageSource: imageSource, ReleaseImage: releaseImage})
				if runErr != nil {
					return out, runErr
				}
				for name, options := range result.Choices {
					choices[name] = append(choices[name], options...)
				}
			}
			if len(choices) > 0 {
				choiceInputs := withChoices(p.Inputs, choices)
				if err = editProfileInputs(ctx, s.Options.Editor, s.Options.PresentationEditor, choiceInputs, values, fixed, s.Source.PackageUI[p.ID]); err != nil {
					return out, err
				}
				if err = validateProfileValuesForActiveGroups(choiceInputs, values, activeGroups); err != nil {
					return out, invalid(err)
				}
			}
		}
	}
	if q.observedForeign == nil {
		if err = validateProfileValuesForActiveGroups(p.Inputs, values, activeGroups); err != nil {
			return out, invalid(err)
		}
	}
	items, selected, err = componentSelection(p, values, ids, q.SkillsOnly)
	if err != nil {
		return out, invalid(err)
	}
	skills, mcps, plugins := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, item := range items {
		for _, v := range item.Skills {
			skills[v] = true
		}
		for _, v := range item.MCPs {
			mcps[v] = true
		}
		for _, v := range item.Plugins {
			plugins[v] = true
		}
	}
	publishOneSkill := q.Generated != nil && q.GeneratedSkill != ""
	if publishOneSkill {
		if !skills[q.GeneratedSkill] {
			return out, invalid(fmt.Errorf("skill %q is not selected for agent access", q.GeneratedSkill))
		}
		skills = map[string]bool{q.GeneratedSkill: true}
		mcps = map[string]bool{}
		plugins = map[string]bool{}
		q.ExternalURLs = nil
	}
	if q.observedForeign != nil {
		for name := range q.ExternalURLs {
			if !mcps[name] {
				delete(q.ExternalURLs, name)
			}
		}
	}
	authenticationRequired := map[string]bool{}
	authenticationComplete := map[string]bool{}
	for _, definition := range p.MCPDefinitions() {
		if mcps[definition.Name] {
			if _, hasAuth := definition.Actions["authenticate"]; hasAuth || definition.HealthPath != "" {
				authenticationRequired[definition.Name] = true
			}
		}
	}
	markAuthenticationComplete := func(name string) {
		authenticationComplete[name] = true
		if len(authenticationRequired) > 0 && len(authenticationComplete) == len(authenticationRequired) && out.AuthenticationStatus != viewmodel.AuthenticationFailed {
			out.AuthenticationStatus = viewmodel.AuthenticationComplete
		}
	}
	if !q.InstallOnly {
		if len(authenticationRequired) == 0 {
			out.AuthenticationStatus = viewmodel.AuthenticationNotRequired
		} else {
			out.AuthenticationStatus = viewmodel.AuthenticationNotCheckedThisRun
		}
	}

	if destIDs == nil {
		settings, e := s.UISettings(ctx)
		if e != nil {
			return out, e
		}
		for _, id := range strings.Split(settings["default_agents"], ",") {
			if id != "" {
				destIDs = append(destIDs, id)
			}
		}
	}
	allowEmptySkillSave := p.HasSkill() && !p.HasMCP() && len(p.Plugins) == 0 && len(p.Inputs) == 0 && !q.Uninstall
	if len(items) > 0 && len(destIDs) == 0 && q.DestinationIDs == nil && !allowEmptySkillSave {
		return out, invalid(errors.New("select an agent destination"))
	}
	if len(items) > 0 && len(destIDs) == 0 && q.DestinationIDs != nil && !q.Uninstall && !allowEmptySkillSave {
		return out, invalid(errors.New("Install requires at least one agent; use Uninstall to remove registrations"))
	}
	adapters := map[string]agents.Adapter{}
	foreignSkillProofs := map[string]*agents.ForeignSkillProof{}
	foreignMCPProofs := map[string]map[string]*agents.ForeignMCPRegistrationProof{}
	for _, id := range destIDs {
		a, e := s.adapterRegistry().Adapter(id)
		if e != nil {
			return out, invalid(e)
		}
		d, e := a.Detect(ctx, s.agentScope(id))
		if e != nil {
			return out, e
		}
		if len(mcps) > 0 && d.MCPDisabledReason != "" {
			return out, invalid(errors.New(d.MCPDisabledReason))
		}
		if !d.Installed {
			return out, invalid(fmt.Errorf("agent %s is not detected: %s", id, d.Reason))
		}
		f := a.Features()
		if (len(skills) > 0 && !f.Skills) || (len(mcps) > 0 && !f.MCPs) {
			return out, invalid(fmt.Errorf("agent %s cannot install every selected capability component", id))
		}
		if q.observedForeign != nil {
			observation, observeErr := a.Observe(ctx, s.agentScope(id), agents.ObservationRequest{IncludeInventory: true, Key: key})
			if observeErr != nil {
				return out, fmt.Errorf("inspect %s MCP bindings before installing foreign Capability Instance components: %w", id, observeErr)
			}
			var proof *agents.ForeignSkillProof
			mcpProofs := map[string]*agents.ForeignMCPRegistrationProof{}
			for name, runtime := range q.observedForeign.Runtimes {
				for _, component := range observation.Components {
					if component.Kind != "mcp" || component.RegistrationName != runtime.RegistrationName {
						continue
					}
					if component.Status != "installed" || component.URL != runtime.URL {
						if mcps[name] && !q.Uninstall {
							return out, invalid(fmt.Errorf("agent %s already has MCP registration %q with a different or unavailable endpoint; resolve it before installing foreign Capability Instance components", id, runtime.RegistrationName))
						}
						continue
					}
					if len(skills) > 0 {
						proof = &agents.ForeignSkillProof{ParentKeyID: key.ID(), RegistrationName: runtime.RegistrationName, URL: runtime.URL}
					}
					if mcps[name] && !q.Uninstall {
						mcpProofs[name] = &agents.ForeignMCPRegistrationProof{ParentKeyID: key.ID(), RegistrationName: runtime.RegistrationName, URL: runtime.URL}
					}
				}
			}
			if len(skills) > 0 && !q.Uninstall {
				foreignSkillProofs[id] = proof
			}
			if len(mcpProofs) > 0 {
				foreignMCPProofs[id] = mcpProofs
			}
		}
		for _, plugin := range p.Plugins {
			if plugins[plugin.Name] && !slices.Contains(f.PluginFormats, plugin.Format) {
				return out, invalid(fmt.Errorf("agent %s does not support plugin format %s", id, plugin.Format))
			}
		}
		adapters[id] = a
	}
	if q.observedForeign == nil {
		if err = s.validateRegistrationNames(p, packageMCPProfiles(p, values), key, values, nil); err != nil {
			return out, invalid(err)
		}
	}
	for _, definition := range p.MCPDefinitions() {
		if !mcps[definition.Name] {
			continue
		}
		if q.observedForeign == nil {
			if _, e := profileRegistrationHeaders(definition, values); e != nil {
				return out, invalid(e)
			}
		}
		if endpoint := q.ExternalURLs[definition.Name]; endpoint != "" {
			if e := validateEndpointURL(endpoint); e != nil {
				return out, invalid(e)
			}
		}
		if e := validateAgentRegistrationCredentialSafety(definition); e != nil {
			return out, invalid(e)
		}
	}
	for name := range q.ExternalURLs {
		if !mcps[name] {
			return out, invalid(fmt.Errorf("external endpoint supplied for unselected MCP %q", name))
		}
	}
	previousAnswers := map[string]any{}
	previousSecrets := map[string]any{}
	previousBindings := map[string]state.VaultInputBinding{}
	if !q.InstallOnly {
		out.Step = "save"
		reportOperationStep(ctx, out.Step)
		previousAnswers, err = s.Store.Answers(key)
		if err != nil {
			return out, err
		}
		previousAnswers, err = s.instanceAnswers(p, key, previousAnswers)
		if err != nil {
			return out, err
		}
		previousSecrets, err = s.Store.SecretInputs(key)
		if err != nil {
			return out, err
		}
		previousSecrets, err = s.instanceSecrets(p, key, previousSecrets)
		if err != nil {
			return out, err
		}
		previousBindings, err = s.Store.VaultInputBindings(key)
		if err != nil {
			return out, err
		}
	}
	if q.observedForeign == nil {
		if err = validateActiveInputGroups(p.Inputs, q.ActiveInputGroups); err != nil {
			return out, invalid(err)
		}
	}
	old, err := s.Store.Installations()
	if err != nil {
		return out, err
	}
	if !q.InstallOnly {
		bindingSnapshot, snapshotErr := s.snapshotVaultBindings(p, key)
		if snapshotErr != nil {
			return out, snapshotErr
		}
		err = func() error {
			if e := s.saveAnswersWithActiveGroups(key, p, values, q.SkillsOnly, q.ResetInputs, activeGroups, q.SharedApprovals, q.Inputs); e != nil {
				return errors.Join(e, s.restoreVaultBindings(bindingSnapshot))
			}
			if e := s.recordInstanceSelection(key, local, selected, destIDs, defaultSelection); e != nil {
				bindingsErr := s.restoreVaultBindings(bindingSnapshot)
				answersErr := s.saveScopedAnswers(p, key, previousAnswers, previousGroups)
				secretsErr := s.restoreSecretInputs(key, p, previousSecrets)
				return errors.Join(e, bindingsErr, answersErr, secretsErr)
			}
			return nil
		}()
		if err != nil {
			return out, err
		}
		out.Saved = true
		if err = s.refreshRunningVaultAccess(ctx, p, key, previousBindings); err != nil {
			restoreErr := s.restoreVaultBindings(bindingSnapshot)
			if restoreErr == nil {
				restoreErr = s.refreshRunningVaultAccess(ctx, p, key, previousBindings)
			}
			out.Saved = false
			return out, errors.Join(fmt.Errorf("running Vault access could not be updated; shared access changes were not saved: %w", err), restoreErr)
		}
	} else if q.observedForeign == nil {
		if err = s.recordInstanceSelection(key, local, selected, destIDs, defaultSelection); err != nil {
			return out, err
		}
	}
	values = activeInputValues(p.Inputs, values, activeGroups)
	stages := map[string]string{}
	pluginStages := map[string]string{}
	out.Step = "generate"
	reportOperationStep(ctx, out.Step)
	packManifest := s.Source.ManifestPath
	if packManifest == "" {
		packManifest = filepath.Join(s.Source.Root, "aact.toml")
	}
	renderer := render.Renderer{
		Generator:    &render.Generator{Executor: s.Options.Runner, OnStderr: s.Options.OnStderr},
		PackManifest: packManifest,
	}
	for _, skill := range p.SkillDefinitions() {
		if q.Uninstall || !skills[skill.Name] {
			continue
		}
		if q.observedForeign != nil {
			if e := validateObservedSkillInputs(p, skill, values); e != nil {
				return out, invalid(e)
			}
		}
		skillRenderer := renderer
		if q.GeneratedSkill == "" || q.GeneratedSkill == skill.Name {
			skillRenderer.Generated = q.Generated
		}
		stage, e := skillRenderer.StageSkill(ctx, p, skill, values, pr, s.Store.GeneratedDir(key.Parent()))
		if e != nil {
			return out, e
		}
		if q.Generated == nil && s.hasSkillReader(p.ID, skill.Name) {
			if e := s.publishSkillReaderArtifact(ctx, key, skill.Name, stage); e != nil {
				os.RemoveAll(stage)
				return out, e
			}
		}
		if len(destIDs) == 0 {
			os.RemoveAll(stage)
			continue
		}
		published := filepath.Join(filepath.Dir(stage), "output-"+strings.TrimPrefix(filepath.Base(stage), ".aact-stage-"))
		if e = render.Publish(stage, published); e != nil {
			os.RemoveAll(stage)
			return out, e
		}
		stages[skill.Name] = published
	}
	for _, plugin := range p.Plugins {
		if !q.Uninstall && plugins[plugin.Name] {
			stage, e := render.StagePlugin(ctx, p, plugin, s.Store.GeneratedDir(key.Parent()))
			if e != nil {
				return out, e
			}
			pluginStages[plugin.Name] = stage
		}
	}
	urls := map[string]string{}
	if q.InstallOnly {
		var observedRuntimes []mcp.Instance
		observedRuntimesLoaded := false
		for _, definition := range p.MCPDefinitions() {
			if !mcps[definition.Name] {
				continue
			}
			if endpoint := q.ExternalURLs[definition.Name]; endpoint != "" {
				urls[definition.Name] = endpoint
				continue
			}
			if definition.ExternalURL != "" {
				urls[definition.Name] = definition.ExternalURL
				continue
			}
			// Uninstalling the last agent registration does not need a URL. When
			// another selected agent remains, Install still needs a stable URL for
			// the registration it is creating.
			if q.Uninstall && len(destIDs) == 0 {
				continue
			}
			// A locally running runtime may have received a different actual host
			// port after Docker resolved a conflict. Reuse that endpoint only when
			// it was launched for the same configured port.
			if definition.HostPortInput != "" {
				if !observedRuntimesLoaded {
					// Inventory can supply Docker's actual port after a conflict
					// fallback. If Docker is unavailable, the declared host endpoint
					// below remains a usable install-time fallback.
					observedRuntimes, _ = s.Options.Runtime.List(ctx)
					observedRuntimesLoaded = true
				}
				configuredPort, portErr := resolvePortInputValue(definition.HostPortInput, values[definition.HostPortInput])
				if portErr != nil {
					return out, invalid(portErr)
				}
				child := mcpDefinitionKey(key, p, definition)
				for _, runtime := range observedRuntimes {
					if runtime.Key == child && runtime.Ownership == "local" && runtime.Status == "running" && runtime.ConfiguredHostPort == configuredPort && runtime.URL != "" {
						urls[definition.Name] = runtime.URL
						break
					}
				}
				if urls[definition.Name] != "" {
					continue
				}
			}
			// Use the same declared host/port values as Start whenever the pack
			// declares them. This keeps the registration current after an input
			// change. A previously observed exact-child endpoint is a fallback only
			// for older definitions that have no declared host port at all.
			if definition.HostPortInput == "" {
				child := mcpDefinitionKey(key, p, definition)
				for _, row := range old {
					if row.Key == child && row.Component == "runtime" && row.URL != "" {
						urls[definition.Name] = row.URL
						break
					}
				}
				if urls[definition.Name] == "" {
					for _, row := range old {
						if row.Key == child && row.Component == "mcp" && row.URL != "" {
							urls[definition.Name] = row.URL
							break
						}
					}
				}
				if urls[definition.Name] != "" {
					continue
				}
			}
			endpoint, endpointErr := configuredMCPRegistrationURL(definition, values)
			if endpointErr != nil {
				return out, invalid(endpointErr)
			}
			urls[definition.Name] = endpoint
		}
	} else {
		for _, definition := range p.MCPDefinitions() {
			if !mcps[definition.Name] {
				continue
			}
			child := mcpDefinitionKey(key, p, definition)
			externalURL := q.ExternalURLs[definition.Name]
			if externalURL == "" {
				externalURL = definition.ExternalURL
			}
			if externalURL != "" {
				if e := validateEndpointURL(externalURL); e != nil {
					return out, invalid(e)
				}
				urls[definition.Name] = externalURL
				if definition.HealthPath == "" {
					continue
				}
			}
			if externalURL == "" {
				cp := p
				cp.MCP = &definition
				cp.MCPs = nil
				containerAuthentication := definition.Actions["authenticate"].Target == "container"
				needsOwnedInstance := externalURL == ""
				var instance mcp.Instance
				if needsOwnedInstance && containerAuthentication {
					out.Step = "start"
					reportOperationStep(ctx, out.Step)
					instance, err = s.startConfigurationProfile(ctx, cp, pr, key, child, values, q.Interactive, profileStartOptions{deferProtocolHealth: definition.HealthPath != ""})
					if err != nil {
						var authFailure authenticationRequiredFailure
						if definition.HealthPath == "" && errors.As(err, &authFailure) {
							out.AuthenticationStatus = viewmodel.AuthenticationNotConfirmed
						}
						var failure operationFailure
						if errors.As(err, &failure) {
							out.Step = failure.step
						}
						return out, err
					}
					urls[definition.Name] = instance.URL
				}
				if _, yes := definition.Actions["authenticate"]; yes {
					changes := changedActiveInputGroups(p.Inputs, previousGroups, activeGroups)
					if len(changes) > 0 {
						if e := s.Store.UpdatePendingAuthInputGroups(key, child.ID(), changes); e != nil {
							return out, e
						}
					}
					pendingGroups, e := s.Store.PendingAuthInputGroups(key, child.ID())
					if e != nil {
						return out, e
					}
					authenticated := false
					authenticateOnApply := definition.ShouldAuthenticateOnApply() && (containerAuthentication && definition.HealthPath != "" || needsProfileAuthentication(s, cp, child, values, previousAnswers, pendingGroups, activeGroups))
					if authenticateOnApply {
						out.Step = "authenticate"
						reportOperationStep(ctx, out.Step)
						result, e := s.runMCPAction(ctx, &mcp.ActionRunner{Executor: s.Options.Runner, ContainerExecutor: s.containerActionExecutor(child), OnStderr: s.Options.OnStderr}, cp, mcp.ActionRequest{Action: "authenticate", Instance: pr, Inputs: values, StateDir: s.Store.AuthDir(child), Interactive: q.Interactive})
						if e != nil {
							if containerAuthentication {
								if saveErr := s.Store.SaveAnswers(key, previousAnswers); saveErr != nil {
									return out, saveErr
								}
								if clearErr := s.Store.ClearPendingAuthInputGroups(key, child.ID(), activeGroups); clearErr != nil {
									return out, clearErr
								}
							}
							return out, e
						}
						if result.AuthRequired && definition.HealthPath == "" {
							out.AuthenticationStatus = viewmodel.AuthenticationNotConfirmed
							diagnostic := strings.TrimSpace(result.Diagnostic)
							if diagnostic != "" && !containerAuthentication {
								return out, errors.New(authenticationRequiredMessage(cp.ID, diagnostic))
							}
							if containerAuthentication {
								out.Errors = append(out.Errors, "authentication required")
							}
							out.Errors = append(out.Errors, authenticationRequiredMessage(cp.ID, ""))
							return out, nil
						}
						if result.LoginURL != "" {
							reportOperationOutput(ctx, result.LoginURL)
						}
						authenticated = true
						if e = s.Store.ClearPendingAuthInputGroups(key, child.ID(), activeGroups); e != nil {
							return out, e
						}
					}
					if authenticated {
						remaining, pendingErr := s.Store.PendingAuthInputGroups(key, child.ID())
						if pendingErr != nil {
							return out, pendingErr
						}
						if len(remaining) > 0 && definition.HealthPath == "" {
							out.AuthenticationStatus = viewmodel.AuthenticationNotConfirmed
							out.Errors = append(out.Errors, authenticationRequiredMessage(cp.ID, ""))
							return out, nil
						}
						if definition.HealthPath == "" {
							markAuthenticationComplete(definition.Name)
						}
					}
				}
				if needsOwnedInstance && !containerAuthentication {
					out.Step = "start"
					reportOperationStep(ctx, out.Step)
					instance, startErr := s.startConfigurationProfile(ctx, cp, pr, key, child, values, q.Interactive, profileStartOptions{deferProtocolHealth: definition.HealthPath != ""})
					if startErr != nil {
						var authFailure authenticationRequiredFailure
						if definition.HealthPath == "" && errors.As(startErr, &authFailure) {
							out.AuthenticationStatus = viewmodel.AuthenticationNotConfirmed
						}
						var failure operationFailure
						if errors.As(startErr, &failure) {
							out.Step = failure.step
						}
						return out, startErr
					}
					urls[definition.Name] = instance.URL
				}
			}
			if definition.HealthPath != "" && q.observedForeign == nil {
				headers, headerErr := profileRegistrationHeaders(definition, values)
				if headerErr != nil {
					return out, headerErr
				}
				healthHeaders := make(http.Header, len(headers))
				for name, value := range headers {
					healthHeaders.Set(name, value)
				}
				waitForAuthentication := mcp.WaitForAuthentication
				if definition.BrowserController != nil && len(definition.BrowserController.When) > 0 && catalog.InputVisible(catalog.Input{VisibleWhen: definition.BrowserController.When}, values) {
					waitForAuthentication = mcp.WaitForBrowserAuthentication
				}
				authenticated, e := waitForAuthentication(ctx, urls[definition.Name], definition.HealthPath, healthHeaders)
				if e != nil {
					out.AuthenticationStatus = viewmodel.AuthenticationFailed
					if saveErr := s.Store.SaveAnswers(key, previousAnswers); saveErr != nil {
						return out, saveErr
					}
					if clearErr := s.Store.ClearPendingAuthInputGroups(key, child.ID(), activeGroups); clearErr != nil {
						return out, clearErr
					}
					return out, e
				}
				if authenticated {
					if e := s.Store.ClearPendingAuthInputGroups(key, child.ID(), activeGroups); e != nil {
						return out, e
					}
					remaining, pendingErr := s.Store.PendingAuthInputGroups(key, child.ID())
					if pendingErr != nil {
						return out, pendingErr
					}
					if len(remaining) > 0 {
						out.AuthenticationStatus = viewmodel.AuthenticationNotConfirmed
						out.Errors = append(out.Errors, authenticationRequiredMessage(p.ID, ""))
						return out, nil
					}
					markAuthenticationComplete(definition.Name)
				} else {
					// A successful false health response means the MCP is running but
					// unauthenticated. Keep the requested credentials and let install
					// effects proceed; only the later UI health poll waits for login.
					out.AuthenticationStatus = viewmodel.AuthenticationFailed
				}
				if authenticated {
					if e := mcp.HealthWithHeaders(ctx, urls[definition.Name], definition.Transport, healthHeaders); e != nil {
						return out, fmt.Errorf("MCP health check failed: %w", e)
					}
				}
			}
		}
	}
	record := func(row state.Installation) error {
		out.Changes = append(out.Changes, row)
		if e := s.recordRegistration(row); e != nil {
			out.Step = "record"
			return e
		}
		return nil
	}
	// Remove only bindings previously owned by this logical capability/profile.
	// Marketplace ownership outlives an individual plugin. Remove installed
	// plugin rows first, then remove an otherwise-empty owned marketplace.
	slices.SortStableFunc(old, func(a, b state.Installation) int {
		if a.Component == "plugin-marketplace" && b.Component != "plugin-marketplace" {
			return 1
		}
		if b.Component == "plugin-marketplace" && a.Component != "plugin-marketplace" {
			return -1
		}
		return 0
	})
	for _, row := range old {
		if publishOneSkill {
			continue
		}
		belongs := sameCapabilityKey(row.Key, key)
		if !belongs || row.Component == "runtime" {
			continue
		}
		want := slices.Contains(destIDs, row.AgentID)
		switch row.Component {
		case "skill":
			want = want && skills[filepath.Base(row.Destination)]
		case "mcp":
			found := false
			for _, d := range p.MCPDefinitions() {
				child := mcpDefinitionKey(key, p, d)
				if q.observedForeign != nil {
					child = q.observedForeign.Runtimes[d.Name].Key
				}
				if mcps[d.Name] && child == row.Key {
					found = true
				}
			}
			want = want && found
		case "plugin":
			found := false
			for _, d := range p.Plugins {
				if plugins[d.Name] && strings.HasPrefix(row.ReleaseID, d.Name+"@") {
					found = true
				}
			}
			want = want && found
		case "plugin-marketplace":
			found := false
			for _, d := range p.Plugins {
				if plugins[d.Name] && strings.HasPrefix(row.ReleaseID, "aact-") && strings.HasSuffix(row.ReleaseID, "-"+d.Name) {
					found = true
				}
			}
			want = want && found
		default:
			continue
		}
		if want {
			continue
		}
		out.Step = "remove"
		reportOperationStep(ctx, out.Step)
		if e := s.removeProfileBinding(ctx, row); e != nil {
			return out, e
		}
		out.Changes = append(out.Changes, row)
	}
	for _, id := range destIDs {
		if q.Uninstall {
			continue
		}
		a := adapters[id]
		scope := s.agentScope(id)
		for _, skill := range p.SkillDefinitions() {
			if !skills[skill.Name] {
				continue
			}
			out.Step = "skill"
			reportOperationStep(ctx, out.Step)
			row, e := a.(agents.SkillManager).InstallSkill(ctx, scope, agents.SkillRequest{Key: key.Parent(), Package: p, Skill: skill, StagedDir: stages[skill.Name], VerifiedForeignSkill: foreignSkillProofs[id]})
			if e != nil {
				return out, e
			}
			if e = record(row); e != nil {
				if rollbackErr := install.RollbackMissingSkill(context.WithoutCancel(ctx), row); rollbackErr != nil {
					return out, fmt.Errorf("record skill: %v; rollback: %w", e, rollbackErr)
				}
				return out, e
			}
		}
		for _, d := range p.MCPDefinitions() {
			if !mcps[d.Name] {
				continue
			}
			out.Step = "register"
			reportOperationStep(ctx, out.Step)
			child := mcpDefinitionKey(key, p, d)
			name := ""
			var headers map[string]string
			var e error
			if q.observedForeign != nil {
				runtime, exists := q.observedForeign.Runtimes[d.Name]
				if !exists {
					return out, invalid(fmt.Errorf("observed Docker runtime for MCP %q is unavailable; refresh before installing agent bindings", d.Name))
				}
				child = runtime.Key
				name = runtime.RegistrationName
			} else {
				name, e = s.declaredRegistrationName(d, child, values)
				if e != nil {
					return out, invalid(e)
				}
				headers, e = profileRegistrationHeaders(d, values)
				if e != nil {
					return out, invalid(e)
				}
			}
			for _, r := range old {
				if r.Component == "mcp" && r.Key == child && r.AgentID == id && r.RegistrationName != name {
					if e = s.removeProfileBinding(ctx, r); e != nil {
						return out, e
					}
				}
			}
			var verifiedForeign *agents.ForeignMCPRegistrationProof
			if foreignMCPProofs[id] != nil {
				verifiedForeign = foreignMCPProofs[id][d.Name]
			}
			registrationResult, e := a.(agents.MCPManager).Register(ctx, scope, agents.MCPRequest{
				Key:                         child,
				Registration:                agents.Registration{Name: name, URL: urls[d.Name], Transport: d.Transport, TimeoutMS: registrationTimeoutMS(&d), Headers: headers},
				VerifiedForeignRegistration: verifiedForeign,
			})
			for _, removed := range registrationResult.Removed {
				out.Changes = append(out.Changes, removed)
				if removeErr := s.removeRegistration(removed); removeErr != nil {
					return out, removeErr
				}
			}
			for _, effect := range registrationResult.Effects {
				if recordErr := record(effect); recordErr != nil {
					return out, recordErr
				}
			}
			if e != nil {
				return out, e
			}
			row := registrationResult.Installation
			row.ExternalRegistration = q.ExternalURLs[d.Name] != "" || d.ExternalURL != ""
			if e = record(row); e != nil {
				return out, e
			}
		}
		for _, plugin := range p.Plugins {
			if !plugins[plugin.Name] {
				continue
			}
			out.Step = "plugin"
			reportOperationStep(ctx, out.Step)
			marketplaceConfigured := false
			var existingPlugin *state.Installation
			var existingMarketplace *state.Installation
			for _, existing := range old {
				if existing.Key == key.Parent() && existing.AgentID == id && existing.Component == "plugin-marketplace" && strings.HasPrefix(existing.ReleaseID, "aact-") && strings.HasSuffix(existing.ReleaseID, "-"+plugin.Name) {
					marketplaceConfigured = true
					copy := existing
					existingMarketplace = &copy
				}
				if existing.Key == key.Parent() && existing.AgentID == id && existing.Component == "plugin" && strings.HasPrefix(existing.ReleaseID, plugin.Name+"@") {
					copy := existing
					existingPlugin = &copy
					marketplaceConfigured = true
				}
			}
			pluginResult, e := a.(agents.PluginManager).InstallPlugin(ctx, scope, agents.PluginRequest{Key: key.Parent(), Plugin: plugin, StagedDir: pluginStages[plugin.Name], MarketplaceConfigured: marketplaceConfigured, Existing: existingPlugin, ExistingMarketplace: existingMarketplace})
			for _, removed := range pluginResult.Removed {
				out.Changes = append(out.Changes, removed)
				if removeErr := s.removeRegistration(removed); removeErr != nil {
					return out, removeErr
				}
			}
			for _, effect := range pluginResult.Effects {
				if recordErr := record(effect); recordErr != nil {
					return out, recordErr
				}
			}
			if e != nil {
				return out, e
			}
			if e = record(pluginResult.Installation); e != nil {
				return out, e
			}
		}
	}
	out.Step = "complete"
	return out, nil
}

// ApplyProfile is retained for source compatibility; new callers should use
// ApplyInstance.
func (s *Service) ApplyProfile(ctx context.Context, q InstanceRequest) (viewmodel.OperationResult, error) {
	return s.ApplyInstance(ctx, q)
}
func (s *Service) removeProfileBinding(ctx context.Context, row state.Installation) error {
	a, err := s.registrationAdapterFor(row.AgentID, row.AgentKind)
	if err != nil {
		return err
	}
	scope := agents.Scope{ID: row.AgentID, Home: row.AgentHome, ConfigPathOverride: row.Destination, ExplicitHome: true}
	switch row.Component {
	case "skill":
		scope.ConfigPathOverride = ""
		manager, ok := a.(agents.SkillManager)
		if !ok {
			return errors.New("adapter cannot remove skill")
		}
		err = manager.RemoveSkill(ctx, scope, row)
	case "mcp":
		manager, ok := a.(agents.MCPManager)
		if !ok {
			return errors.New("adapter cannot remove MCP")
		}
		err = manager.Unregister(ctx, scope, row)
	case "plugin":
	case "plugin-marketplace":
		scope.ConfigPathOverride = ""
		manager, ok := a.(agents.PluginManager)
		if !ok {
			return errors.New("adapter cannot remove plugin")
		}
		err = manager.RemovePlugin(ctx, scope, row)
	}
	if err != nil {
		return err
	}
	return s.removeRegistration(row)
}

func validateEndpointURL(value string) error {
	u, err := url.Parse(value)
	if err != nil {
		return err
	}
	if u.User != nil {
		return errors.New("MCP endpoint must not contain embedded credentials")
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("MCP endpoint %q must be an absolute HTTP(S) URL", value)
	}
	return nil
}

func (s *Service) RemoveInstance(ctx context.Context, q InstanceRequest) (out viewmodel.OperationResult, err error) {
	if ctx.Value(instanceOperationLockKey{}) != s.Store {
		err = s.Store.WithLock(ctx, func() error {
			out, err = s.RemoveInstance(context.WithValue(ctx, instanceOperationLockKey{}, s.Store), q)
			return err
		})
		return out, err
	}
	p, pr, key, err := s.loadInstance(q.Ref)
	if err != nil {
		return out, err
	}
	if err := s.rejectForeignRuntimeMutation(ctx, key); err != nil {
		return out, err
	}
	out.Target = s.Source.ID + "/" + p.ID + " — " + pr.Ref.Name
	out.Step = "remove"
	rows, err := s.Store.Installations()
	if err != nil {
		return out, err
	}
	instanceRecords, err := s.Store.Instances()
	if err != nil {
		return out, err
	}
	localInstance := false
	for _, record := range instanceRecords {
		if record.Key == key && record.Local {
			localInstance = true
			break
		}
	}
	// Removing a target of a shared instance leaves its other targets and
	// the common instance registrations and runtime intact.
	sharedTarget := p.InstanceMapping() == "shared" && key.Target != ""
	keys := map[state.Key]bool{key: true}
	if !sharedTarget {
		keys[key.Parent()] = true
		for _, row := range rows {
			if sameCapabilityKey(row.Key, key) {
				keys[row.Key] = true
			}
		}
	}
	for _, row := range rows {
		if !keys[row.Key] || (q.DestinationIDs != nil && !slices.Contains(q.DestinationIDs, row.AgentID)) {
			continue
		}
		if row.Component == "runtime" {
			continue
		}
		if err = s.removeProfileBinding(ctx, row); err != nil {
			out.Errors = append(out.Errors, err.Error())
			return out, err
		}
		out.Changes = append(out.Changes, row)
	}
	if q.DestinationIDs == nil {
		for _, row := range rows {
			if row.Component == "runtime" && keys[row.Key] && !row.ExternalRegistration {
				out.Step = "stop"
				if err = s.Options.Runtime.Stop(ctx, row.Key); err != nil {
					return out, err
				}
			}
		}
	}
	if localInstance {
		if err = s.removeInstanceConfiguration(pr.Ref, pr.Path); err != nil {
			out.Errors = append(out.Errors, err.Error())
			return out, err
		}
	}
	for child := range keys {
		if err = s.Store.ForgetInstanceState(child); err != nil {
			out.Errors = append(out.Errors, err.Error())
			return out, err
		}
	}
	out.Step = "complete"
	return out, nil
}

func (s *Service) removeInstanceConfiguration(ref config.InstanceRef, path string) error {
	if path == "" {
		return nil
	}
	root := s.Source.InstanceRoot
	if root == "" {
		root = s.Source.ProfileRoot
	}
	if root == "" {
		return errors.New("instance directory is unavailable")
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return fmt.Errorf("resolve instance directory: %w", err)
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return err
	}
	if filepath.Base(path) != ref.Name+".toml" {
		return errors.New("instance configuration path does not match the exact instance name")
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return fmt.Errorf("resolve instance configuration directory: %w", err)
	}
	path = filepath.Join(parent, filepath.Base(path))
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return errors.New("instance configuration path must be inside the instance directory")
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// ResetInstanceToPreset removes exact AACT-managed registrations and saved
// state for a pack-provided instance. It removes a runtime only after a fresh
// observation confirms that exact ID is still locally owned.
func (s *Service) ResetInstanceToPreset(ctx context.Context, q InstanceRequest) (out viewmodel.OperationResult, err error) {
	if ctx.Value(instanceOperationLockKey{}) != s.Store {
		err = s.Store.WithLock(ctx, func() error {
			out, err = s.ResetInstanceToPreset(context.WithValue(ctx, instanceOperationLockKey{}, s.Store), q)
			return err
		})
		return out, err
	}
	p, preset, key, err := s.loadInstance(q.Ref)
	if err != nil {
		return out, err
	}
	if err := s.rejectForeignRuntimeMutation(ctx, key); err != nil {
		return out, err
	}
	if preset.Path == "" {
		return out, invalid(fmt.Errorf("instance %q has no pack preset to restore", q.Ref.Name))
	}
	out.Target = s.Source.ID + "/" + p.ID + "  " + preset.Ref.Name
	out.Step = "reset to preset"
	rows, err := s.Store.Installations()
	if err != nil {
		return out, err
	}
	var runtimes []mcp.Instance
	observedRuntimes := false
	keys := map[state.Key]bool{key: true}
	sharedTarget := p.InstanceMapping() == "shared" && key.Target != ""
	if !sharedTarget {
		keys[key.Parent()] = true
	}
	for _, row := range rows {
		if !sameCapabilityKey(row.Key, key) || (sharedTarget && row.Key.Target != key.Target) {
			continue
		}
		keys[row.Key] = true
		if row.Component == "runtime" {
			if !observedRuntimes {
				runtimes, err = s.Options.Runtime.List(ctx)
				if err != nil {
					return out, fmt.Errorf("refresh runtime observation before resetting instance: %w", err)
				}
				observedRuntimes = true
			}
			var observed *mcp.Instance
			for i := range runtimes {
				if runtimes[i].ID == row.SourcePath {
					copy := runtimes[i]
					observed = &copy
					break
				}
			}
			if observed != nil && observed.Key != row.Key {
				return out, fmt.Errorf("refusing to reset runtime %s: observed under a different instance key", row.SourcePath)
			}
			if observed != nil && observed.Status != "missing" && observed.Ownership == "local" {
				exact, ok := s.Options.Runtime.(interface {
					StopExact(context.Context, state.Key, string) error
				})
				if !ok {
					return out, fmt.Errorf("cannot safely reset runtime %s: runtime does not support exact-ID removal", row.SourcePath)
				}
				if err := exact.StopExact(ctx, row.Key, row.SourcePath); err != nil {
					return out, fmt.Errorf("stop exact locally owned runtime %s before reset: %w", row.SourcePath, err)
				}
			} else {
				// A missing, external, or unknown runtime is never stopped by reset.
				// Only its exact local ledger metadata is discarded.
				if err := s.Store.Remove(row); err != nil {
					return out, err
				}
			}
			out.Changes = append(out.Changes, row)
			continue
		}
		if row.ExternalRegistration {
			continue
		}
		if err := s.removeProfileBinding(ctx, row); err != nil {
			out.Errors = append(out.Errors, err.Error())
			return out, err
		}
		out.Changes = append(out.Changes, row)
	}
	for child := range keys {
		if err := s.Store.ForgetInstanceState(child); err != nil {
			out.Errors = append(out.Errors, err.Error())
			return out, err
		}
	}
	out.Step = "complete"
	out.Message = fmt.Sprintf("Reset instance %s to its pack preset. AACT-managed registrations and saved inputs were cleared; external registrations were left unchanged, and an unknown runtime may remain running.", preset.Ref.Name)
	return out, nil
}

// RemoveProfile is retained for callers built against the previous API name.
func (s *Service) RemoveProfile(ctx context.Context, q InstanceRequest) (viewmodel.OperationResult, error) {
	return s.RemoveInstance(ctx, q)
}

func (s *Service) RunInstanceMCP(ctx context.Context, action string, q InstanceRequest, mcpName string) (out Result, err error) {
	if ctx.Value(instanceOperationLockKey{}) != s.Store && action != "list" && action != "status" && action != "logs" {
		err = s.Store.WithLock(ctx, func() error {
			out, err = s.RunInstanceMCP(context.WithValue(ctx, instanceOperationLockKey{}, s.Store), action, q, mcpName)
			return err
		})
		return out, err
	}
	if action == "list" || action == "status" {
		out.Instances, err = s.Options.Runtime.List(ctx)
		return out, err
	}
	p, pr, key, err := s.loadRequestedInstance(ctx, q)
	if err != nil {
		return out, err
	}
	definition, err := selectMCPProfile(p, mcpName)
	if err != nil {
		return out, invalid(err)
	}
	child := mcpDefinitionKey(key, p, definition)
	if action == "start" || action == "prepare" || action == "authenticate" || action == "stop" {
		if err := s.rejectForeignRuntimeMutation(ctx, child); err != nil {
			return out, err
		}
	}
	out.Target = s.Source.ID + "/" + p.ID + " — " + pr.Ref.Name + " / " + definition.Name
	out.Step = action
	switch action {
	case "stop":
		err = s.Options.Runtime.Stop(ctx, child)
	case "logs":
		var r io.ReadCloser
		r, err = s.Options.Runtime.Logs(ctx, child)
		if err == nil {
			defer r.Close()
			b, e := io.ReadAll(io.LimitReader(r, 1<<20))
			out.Logs = string(b)
			err = e
		}
	case "start", "prepare", "authenticate":
		q.SharedApprovals = nil
		p, pr, values, _, e := s.instanceValues(p, pr, key, q)
		if e != nil {
			return out, e
		}
		definition, e = selectMCPProfile(p, mcpName)
		if e != nil {
			return out, invalid(e)
		}
		child = mcpDefinitionKey(key, p, definition)
		if e = validateActiveInputGroups(p.Inputs, q.ActiveInputGroups); e != nil {
			return out, invalid(e)
		}
		savedGroups, e := s.Store.ActiveInputGroups(key)
		if e != nil {
			return out, e
		}
		fixed, e := fixedTargetInputs(p.Inputs, config.Target{Path: pr.Path, InputPolicy: pr.InputPolicy}, pr.Raw)
		if e != nil {
			return out, invalid(e)
		}
		submittedGroups, e := submittedInputGroups(p.Inputs, q.Inputs, q.ActiveInputGroups)
		if e != nil {
			return out, invalid(e)
		}
		active := effectiveActiveInputGroups(p.Inputs, values, fixed, submittedGroups, savedGroups)
		if e = validateProfileValuesForActiveGroups(p.Inputs, values, active); e != nil {
			return out, invalid(e)
		}
		values = activeInputValues(p.Inputs, values, active)
		cp := p
		cp.MCP = &definition
		cp.MCPs = nil
		browserSelected := definition.BrowserController != nil && len(definition.BrowserController.When) > 0 && catalog.InputVisible(catalog.Input{VisibleWhen: definition.BrowserController.When}, values)
		browserAuthenticate := action == "authenticate" && browserSelected
		if action == "start" || browserAuthenticate {
			instance, e := s.startConfigurationProfile(ctx, cp, pr, key, child, values, q.Interactive, profileStartOptions{deferProtocolHealth: definition.HealthPath != ""})
			if e != nil {
				return out, e
			}
			out.Instances = []mcp.Instance{instance}
			browserAttention := func(cause error) (Result, error) {
				var err error
				out.LoginURL, err = s.browserAuthenticationAttention(ctx, child, cause)
				return out, err
			}
			if !browserAuthenticate {
				if err := s.refreshRuntimeRegistrations(ctx, child, definition, values, instance.URL); err != nil {
					return out, fmt.Errorf("MCP started at %s but its existing agent registrations could not be refreshed: %w", instance.URL, err)
				}
			}
			if definition.HealthPath != "" {
				headers, headerErr := profileRegistrationHeaders(definition, values)
				if headerErr != nil {
					return out, headerErr
				}
				healthHeaders := make(http.Header, len(headers))
				for name, value := range headers {
					healthHeaders.Set(name, value)
				}
				waitForAuthentication := mcp.WaitForAuthentication
				if browserSelected {
					waitForAuthentication = mcp.WaitForBrowserAuthentication
				}
				_, upgrading := ctx.Value(upgradeReplacementKey{}).(string)
				if upgrading {
					waitForAuthentication = mcp.WaitForUpgradeAuthentication
				}
				authenticated, healthErr := waitForAuthentication(ctx, instance.URL, definition.HealthPath, healthHeaders)
				if healthErr != nil {
					if browserAuthenticate {
						return browserAttention(healthErr)
					}
					return out, fmt.Errorf("MCP authentication health check failed: %w", healthErr)
				}
				if authenticated {
					if protocolErr := mcp.HealthWithHeaders(ctx, instance.URL, definition.Transport, healthHeaders); protocolErr != nil {
						return out, fmt.Errorf("MCP health check failed: %w", protocolErr)
					}
				} else if browserAuthenticate {
					return browserAttention(errors.New("authentication was not confirmed"))
				} else if upgrading {
					return out, errors.New("MCP authentication was not confirmed")
				}
			} else if browserAuthenticate {
				return out, errors.New("browser authentication could not be verified: MCP health endpoint is not configured")
			}
			if browserAuthenticate {
				agentID, err := s.staleRuntimeRegistration(child, definition, values, instance.URL)
				if err != nil {
					return out, fmt.Errorf("authenticated, but agent registrations could not be checked: %w", err)
				}
				if agentID != "" {
					return out, fmt.Errorf("authenticated, but its %s agent registration needs refreshing; start the MCP to refresh it", agentID)
				}
			}
		} else {
			var result mcp.ActionResult
			var instance mcp.Instance
			var startErr error
			actionCommand, _ := mcp.ResolveActionCommand(definition, action, "")
			if action == "authenticate" && actionCommand.Target == "container" {
				instance, startErr = s.startConfigurationProfile(ctx, cp, pr, key, child, values, q.Interactive, profileStartOptions{skipProtocolHealthForExisting: definition.HealthPath != ""})
				if startErr != nil {
					return out, startErr
				}
				out.Instances = []mcp.Instance{instance}
			}
			imageSource, releaseImage, choiceErr := s.mcpImageChoice(ctx, definition)
			if choiceErr != nil {
				return out, choiceErr
			}
			result, err = s.runMCPAction(ctx, &mcp.ActionRunner{Executor: s.Options.Runner, ContainerExecutor: s.containerActionExecutor(child), OnStderr: s.Options.OnStderr}, cp, mcp.ActionRequest{Action: action, Instance: pr, Inputs: values, StateDir: s.Store.AuthDir(child), Interactive: q.Interactive, ImageSource: imageSource, ReleaseImage: releaseImage})
			if err == nil {
				out.LoginURL = result.LoginURL
				if result.AuthRequired {
					err = errors.New(authenticationRequiredMessage(cp.ID, result.Diagnostic))
				}
			}
		}
	default:
		err = invalid(fmt.Errorf("unknown MCP action %q", action))
	}
	return out, err
}

// RunProfileMCP is retained for source compatibility; use RunInstanceMCP.
func (s *Service) RunProfileMCP(ctx context.Context, action string, q InstanceRequest, mcpName string) (Result, error) {
	return s.RunInstanceMCP(ctx, action, q, mcpName)
}

func profileManagedRows(rows []state.Installation, key state.Key, id string) []state.Installation {
	result := []state.Installation{}
	for _, r := range rows {
		if r.AgentID == id && sameCapabilityKey(r.Key, key) {
			result = append(result, r)
		}
	}
	return result
}
func (s *Service) observedSelectionComplete(p catalog.Package, ids []string, values map[string]any, key state.Key, o agents.Observation) bool {
	items, _, err := componentSelection(p, values, ids, false)
	if err != nil || len(items) == 0 {
		return false
	}
	installed := func(kind, name string) bool {
		for _, c := range o.Components {
			if c.Kind == kind && c.Status == "installed" && (c.Name == name || c.RegistrationName == name) {
				return true
			}
		}
		return false
	}
	for _, item := range items {
		for _, name := range item.Skills {
			if !installed("skill", name) {
				return false
			}
		}
		for _, name := range item.MCPs {
			for _, d := range p.MCPDefinitions() {
				if d.Name == name {
					registration, e := s.declaredRegistrationName(d, mcpDefinitionKey(key, p, d), values)
					if e != nil || !installed("mcp", registration) {
						return false
					}
				}
			}
		}
		for _, name := range item.Plugins {
			present := false
			for _, c := range o.Components {
				present = present || (c.Kind == "plugin" && c.Status == "installed" && (c.Name == name || strings.HasPrefix(c.Name, name+"@")))
			}
			if !present {
				return false
			}
		}
	}
	return true
}

func needsProfileAuthentication(s *Service, p catalog.Package, key state.Key, values, previous map[string]any, pendingGroups, activeGroups map[string]string) bool {
	status, _ := s.credentialObservation(p, key)
	if status != "present" {
		return true
	}
	for group, method := range activeGroups {
		if method != "" && pendingGroups[group] == method {
			return true
		}
	}
	return hasSubmittedAuthentication(s, p, key, values, previous)
}

func changedActiveInputGroups(defs []catalog.Input, previous, current map[string]string) map[string]string {
	changes := map[string]string{}
	groups := map[string]bool{}
	for _, def := range defs {
		if def.ExclusiveGroup != "" {
			groups[def.ExclusiveGroup] = true
		}
	}
	for group := range groups {
		if previous[group] != current[group] {
			changes[group] = current[group]
		}
	}
	return changes
}
