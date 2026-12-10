package catalog

import (
	"bytes"
	"fmt"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/browsercontroller"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/expressions"
	"github.com/pelletier/go-toml/v2"
)

var identifier = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*$`)
var environmentName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func validateMCPHealthPath(value string) error {
	parsed, err := url.Parse(value)
	if err != nil || !strings.HasPrefix(value, "/") || strings.HasPrefix(value, "//") || parsed.IsAbs() || parsed.Host != "" || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" || parsed.RawFragment != "" || strings.Contains(value, "#") {
		return fmt.Errorf("must be an absolute path without origin, query, or fragment")
	}
	if strings.Contains(value, `\`) {
		return fmt.Errorf("must not contain path traversal or escaping segments")
	}
	for _, segment := range strings.Split(parsed.Path, "/") {
		if segment == "." || segment == ".." {
			return fmt.Errorf("must not contain path traversal or escaping segments")
		}
	}
	return nil
}

func validateMCPExternalURL(value string) error {
	parsed, err := url.Parse(value)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.User != nil {
		return fmt.Errorf("must be an absolute HTTP(S) URL without embedded credentials")
	}
	return nil
}

func Load(dir string) (Package, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return Package{}, err
	}
	path := filepath.Join(abs, "package.toml")
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		info, e := os.Stat(filepath.Join(abs, "SKILL.md"))
		if e != nil || info.IsDir() {
			return Package{}, fmt.Errorf("%s: neither package.toml nor SKILL.md found", abs)
		}
		name := filepath.Base(abs)
		p := Package{SchemaVersion: 1, ID: name, ManifestID: name, Name: name, Dir: abs, Skill: &Skill{Name: name}}
		return p, Validate(p)
	}
	if err != nil {
		return Package{}, err
	}
	var document map[string]any
	if err = toml.Unmarshal(data, &document); err != nil {
		return Package{}, fmt.Errorf("%s: %w", path, err)
	}
	var evaluated any
	if version, _ := document["schema_version"].(int64); version == 2 {
		evaluated, err = expressions.EvaluateTreeDeferringRoots(document, expressions.DocumentEnvironment(document), path, "inputs", "target")
	} else {
		evaluated, err = expressions.EvaluateTreeDeferringRoot(document, expressions.DocumentEnvironment(document), path, "inputs")
	}
	if err != nil {
		return Package{}, err
	}
	decodeTree := deferRuntimeForSchema(evaluated, reflect.TypeOf(Package{}))
	p, err := decodePackage(decodeTree)
	if err != nil {
		if strict, ok := err.(*toml.StrictMissingError); ok {
			return Package{}, fmt.Errorf("%s: %s", path, strict.String())
		}
		return Package{}, fmt.Errorf("%s: %w", path, err)
	}
	p.Dir = abs
	p.ManifestID = p.ID
	p.RawManifest = document
	evaluatedBytes, err := toml.Marshal(evaluated)
	if err != nil {
		return Package{}, fmt.Errorf("%s: %w", path, err)
	}
	if err = validateDeclaredTimeouts(evaluatedBytes); err != nil {
		// Runtime expressions are checked after a selected input map is available.
		if !hasDeferredInputTimeout(evaluated) {
			return Package{}, fmt.Errorf("%s: %w", path, err)
		}
	}
	return finalizePackage(p)
}

// deferRuntimeForSchema substitutes only a discovery-time placeholder where a
// runtime HCL string cannot be decoded into its eventual TOML type. The raw
// tree is retained and fully reevaluated before use; this is not the value the
// application receives.
func deferRuntimeForSchema(value any, typ reflect.Type) any {
	if typ.Kind() == reflect.Ptr {
		typ = typ.Elem()
	}
	if text, ok := value.(string); ok && expressions.ReferencesRoot(text, "inputs") {
		switch typ.Kind() {
		case reflect.Bool:
			return false
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			return int64(0)
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			return uint64(0)
		case reflect.Float32, reflect.Float64:
			return float64(0)
		case reflect.Slice:
			return []any{}
		case reflect.Map:
			return map[string]any{}
		case reflect.Struct:
			return map[string]any{}
		}
		return value
	}
	switch node := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(node))
		if typ.Kind() == reflect.Struct {
			fields := map[string]reflect.Type{}
			for i := 0; i < typ.NumField(); i++ {
				field := typ.Field(i)
				name := strings.Split(field.Tag.Get("toml"), ",")[0]
				if name == "" {
					name = field.Name
				}
				if name != "-" {
					fields[name] = field.Type
				}
			}
			for key, child := range node {
				fieldType := reflect.TypeOf((*any)(nil)).Elem()
				if known, ok := fields[key]; ok {
					fieldType = known
				}
				out[key] = deferRuntimeForSchema(child, fieldType)
			}
			return out
		}
		valueType := reflect.TypeOf((*any)(nil)).Elem()
		if typ.Kind() == reflect.Map {
			valueType = typ.Elem()
		}
		for key, child := range node {
			out[key] = deferRuntimeForSchema(child, valueType)
		}
		return out
	case []any:
		out := make([]any, len(node))
		elemType := reflect.TypeOf((*any)(nil)).Elem()
		if typ.Kind() == reflect.Slice || typ.Kind() == reflect.Array {
			elemType = typ.Elem()
		}
		for i, child := range node {
			out[i] = deferRuntimeForSchema(child, elemType)
		}
		return out
	default:
		return value
	}
}

// ResolveExpressions evaluates retained manifest expressions against selected
// profile inputs and returns a resolved copy. Package discovery can therefore
// finish before a profile exists without losing expressions in runtime fields.
func ResolveExpressions(p Package, inputs map[string]any, target ...string) (Package, error) {
	if len(p.RawManifest) == 0 {
		return p, nil
	}
	environment := expressions.DocumentEnvironment(p.RawManifest)
	environment["inputs"] = inputs
	if p.SchemaVersion == 2 && len(target) > 0 {
		environment["target"] = target[0]
	}
	evaluated, err := expressions.EvaluateTree(p.RawManifest, environment, filepath.Join(p.Dir, "package.toml"))
	if err != nil {
		return Package{}, err
	}
	resolved, err := decodePackage(evaluated)
	if err != nil {
		return Package{}, fmt.Errorf("%s: %w", filepath.Join(p.Dir, "package.toml"), err)
	}
	resolved.Dir, resolved.ManifestID, resolved.RawManifest = p.Dir, p.ManifestID, p.RawManifest
	resolved.ID, resolved.Sets = p.ID, p.Sets
	evaluatedBytes, err := toml.Marshal(evaluated)
	if err != nil {
		return Package{}, err
	}
	if err := validateDeclaredTimeouts(evaluatedBytes); err != nil {
		return Package{}, fmt.Errorf("%s: %w", filepath.Join(p.Dir, "package.toml"), err)
	}
	return finalizePackage(resolved)
}

// ResolveInputDefinitions evaluates input declarations that depend on the
// selected profile's already-resolved values, without evaluating runtime
// capability fields prematurely.
func ResolveInputDefinitions(p Package, inputs map[string]any, target ...string) ([]Input, error) {
	if len(p.RawManifest) == 0 {
		return p.Inputs, nil
	}
	working := []any{}
	if rawInputs, exists := p.RawManifest["inputs"]; exists {
		items, ok := rawInputs.([]any)
		if !ok {
			return nil, fmt.Errorf("%s: inputs must be an array", filepath.Join(p.Dir, "package.toml"))
		}
		working = append(working, items...)
	}
	type inputKind struct {
		scope  string
		shared bool
	}
	kinds := make([]inputKind, len(working))
	appendInputs := func(section map[string]any, scope string, shared bool) {
		if items, ok := section["inputs"].([]any); ok {
			working = append(working, items...)
			for range items {
				kinds = append(kinds, inputKind{scope: scope, shared: shared})
			}
		}
	}
	if shared, ok := p.RawManifest["shared"].(map[string]any); ok {
		appendInputs(shared, "", true)
	}
	if instance, ok := p.RawManifest["instance"].(map[string]any); ok {
		appendInputs(instance, "instance", false)
	}
	if targetSection, ok := p.RawManifest["target"].(map[string]any); ok {
		appendInputs(targetSection, "target", false)
		if shared, ok := targetSection["shared"].(map[string]any); ok {
			appendInputs(shared, "target", true)
		}
	}
	working = cloneManifestValue(working).([]any)
	values := make(map[string]any, len(inputs))
	for name, value := range inputs {
		values[name] = value
	}
	pendingError := error(nil)
	for attempts := 0; attempts <= len(working); attempts++ {
		progress := false
		for i, item := range working {
			field, ok := item.(map[string]any)
			if !ok {
				continue
			}
			name, _ := field["name"].(string)
			text, isText := field["default"].(string)
			if !isText || !expressions.ReferencesRoot(text, "inputs") {
				continue
			}
			if _, supplied := values[name]; supplied {
				field["default"] = nil
				continue
			}
			environment := expressions.DocumentEnvironment(p.RawManifest)
			environment["inputs"] = values
			value, evalErr := expressions.Evaluate(text, environment, filepath.Join(p.Dir, "package.toml"), fmt.Sprintf("inputs[%d].default", i))
			if evalErr != nil {
				pendingError = evalErr
				continue
			}
			field["default"], values[name], progress = value, value, true
		}
		if !progress {
			break
		}
	}
	for _, item := range working {
		if field, ok := item.(map[string]any); ok {
			if text, isText := field["default"].(string); isText && expressions.ReferencesRoot(text, "inputs") {
				if pendingError != nil {
					return nil, pendingError
				}
				return nil, fmt.Errorf("%s: unresolved input default expression %q", filepath.Join(p.Dir, "package.toml"), text)
			}
		}
	}
	environment := expressions.DocumentEnvironment(p.RawManifest)
	environment["inputs"] = values
	if p.SchemaVersion == 2 && len(target) > 0 {
		environment["target"] = target[0]
	}
	resolved, err := expressions.EvaluateTree(working, environment, filepath.Join(p.Dir, "package.toml"))
	if err != nil {
		return nil, err
	}
	encoded, err := toml.Marshal(map[string]any{"inputs": resolved})
	if err != nil {
		return nil, err
	}
	var decoded struct {
		Inputs []Input `toml:"inputs"`
	}
	if err := toml.Unmarshal(encoded, &decoded); err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Join(p.Dir, "package.toml"), err)
	}
	for i := range decoded.Inputs {
		decoded.Inputs[i].Scope, decoded.Inputs[i].Shared = kinds[i].scope, kinds[i].shared
	}
	return decoded.Inputs, nil
}

func cloneManifestValue(value any) any {
	switch node := value.(type) {
	case map[string]any:
		copy := make(map[string]any, len(node))
		for key, child := range node {
			copy[key] = cloneManifestValue(child)
		}
		return copy
	case []any:
		copy := make([]any, len(node))
		for index, child := range node {
			copy[index] = cloneManifestValue(child)
		}
		return copy
	default:
		return value
	}
}

func hasDeferredInputTimeout(value any) bool {
	// This is only the discovery-time exception for an expression whose runtime
	// input is not selected yet. The resolved copy always gets strict validation.
	data, err := toml.Marshal(value)
	if err != nil {
		return false
	}
	var raw map[string]any
	if toml.Unmarshal(data, &raw) != nil {
		return false
	}
	var walk func(any) bool
	walk = func(node any) bool {
		switch n := node.(type) {
		case map[string]any:
			if text, ok := n["timeout_seconds"].(string); ok && expressions.ReferencesRoot(text, "inputs") {
				return true
			}
			for _, child := range n {
				if walk(child) {
					return true
				}
			}
		case []any:
			for _, child := range n {
				if walk(child) {
					return true
				}
			}
		}
		return false
	}
	return walk(raw)
}

func decodePackage(value any) (Package, error) {
	data, err := toml.Marshal(value)
	if err != nil {
		return Package{}, err
	}
	var p Package
	err = toml.NewDecoder(bytes.NewReader(data)).DisallowUnknownFields().Decode(&p)
	return p, err
}

func finalizePackage(p Package) (Package, error) {
	if p.Shared != nil {
		for _, input := range p.Shared.Inputs {
			input.Shared = true
			p.Inputs = append(p.Inputs, input)
		}
	}
	if p.Instance != nil {
		for _, input := range p.Instance.Inputs {
			input.Scope = "instance"
			p.Inputs = append(p.Inputs, input)
		}
	}
	if p.Target != nil {
		for _, input := range p.Target.Inputs {
			input.Scope = "target"
			p.Inputs = append(p.Inputs, input)
		}
		if p.Target.Shared != nil {
			for _, input := range p.Target.Shared.Inputs {
				input.Scope = "target"
				input.Shared = true
				p.Inputs = append(p.Inputs, input)
			}
		}
	}
	if err := Validate(p); err != nil {
		return Package{}, fmt.Errorf("%s: %w", filepath.Join(p.Dir, "package.toml"), err)
	}
	if p.Generator != nil {
		defaultCommand(p.Generator)
	}
	for i := range p.Skills {
		if p.Skills[i].Source == "" {
			p.Skills[i].Source = p.Dir
		} else if !strings.Contains(p.Skills[i].Source, "${") && !filepath.IsAbs(p.Skills[i].Source) {
			p.Skills[i].Source = filepath.Join(p.Dir, p.Skills[i].Source)
		}
		if p.Skills[i].Generator != nil {
			defaultCommand(p.Skills[i].Generator)
		}
	}
	for i := range p.Plugins {
		if !strings.Contains(p.Plugins[i].Source, "${") && !filepath.IsAbs(p.Plugins[i].Source) {
			p.Plugins[i].Source = filepath.Join(p.Dir, p.Plugins[i].Source)
		}
	}
	if p.MCP != nil {
		for name, c := range p.MCP.Actions {
			defaultCommand(&c)
			p.MCP.Actions[name] = c
		}
	}
	for i := range p.MCPs {
		for name, c := range p.MCPs[i].Actions {
			defaultCommand(&c)
			p.MCPs[i].Actions[name] = c
		}
	}
	return p, nil
}
func defaultCommand(c *Command) {
	if c.TimeoutSeconds == 0 {
		c.TimeoutSeconds = 300
	}
	if c.Windows != nil {
		defaultCommand(c.Windows)
	}
}
func Validate(p Package) error {
	if p.SchemaVersion != 1 && p.SchemaVersion != 2 {
		return fmt.Errorf("unsupported schema_version %d", p.SchemaVersion)
	}
	if p.SchemaVersion == 1 {
		if p.Instances != nil || p.Instance != nil || p.Target != nil || p.Targets != nil || p.Shared != nil {
			return fmt.Errorf("instance, target, shared and instances declarations require schema_version 2")
		}
		for _, input := range p.Inputs {
			if input.VaultPath != "" {
				return fmt.Errorf("input %q vault_path requires schema_version 2", input.Name)
			}
		}
		if p.UI != nil {
			for _, section := range p.UI.Sections {
				if len(section.Actions) > 0 || len(section.Tables) > 0 {
					return fmt.Errorf("ui section actions and tables require schema_version 2")
				}
			}
		}
	}
	if p.Instances != nil && p.Instances.Mapping != "" && p.Instances.Mapping != "per-target" && p.Instances.Mapping != "shared" {
		return fmt.Errorf("invalid instances mapping %q: expected per-target or shared", p.Instances.Mapping)
	}
	if p.Targets != nil {
		seen := map[string]bool{}
		for _, name := range p.Targets.ReservedNames {
			if !identifier.MatchString(name) || seen[name] {
				return fmt.Errorf("invalid or duplicate reserved target name %q", name)
			}
			seen[name] = true
		}
	}
	if !identifier.MatchString(p.ID) {
		return fmt.Errorf("invalid package id %q", p.ID)
	}
	if !p.HasSkill() && !p.HasMCP() && len(p.Plugins) == 0 {
		return fmt.Errorf("package must declare skill, mcp or plugin")
	}
	if p.Skill != nil && len(p.Skills) > 0 {
		return fmt.Errorf("cannot mix [skill] and [[skills]] declarations")
	}
	skillNames := map[string]bool{}
	for _, s := range p.SkillDefinitions() {
		if !identifier.MatchString(s.Name) {
			return fmt.Errorf("invalid skill name %q", s.Name)
		}
		if skillNames[s.Name] {
			return fmt.Errorf("duplicate skill name %q", s.Name)
		}
		skillNames[s.Name] = true
		if s.Generator != nil {
			if err := validateCommand(*s.Generator); err != nil {
				return fmt.Errorf("skill %s generator: %w", s.Name, err)
			}
		}
	}
	pluginNames := map[string]bool{}
	for _, plugin := range p.Plugins {
		if !identifier.MatchString(plugin.Name) || !identifier.MatchString(plugin.Format) {
			return fmt.Errorf("invalid plugin name or format %q", plugin.Name)
		}
		if pluginNames[plugin.Name] {
			return fmt.Errorf("duplicate plugin name %q", plugin.Name)
		}
		pluginNames[plugin.Name] = true
		if plugin.Source == "" {
			return fmt.Errorf("plugin %s source is required", plugin.Name)
		}
	}
	if p.MCP != nil && len(p.MCPs) > 0 {
		return fmt.Errorf("cannot mix [mcp] and [[mcps]] declarations")
	}
	if p.Skill != nil && !identifier.MatchString(p.Skill.Name) {
		return fmt.Errorf("invalid skill name %q", p.Skill.Name)
	}
	if p.MCP != nil && !identifier.MatchString(p.MCP.Name) {
		return fmt.Errorf("invalid mcp name %q", p.MCP.Name)
	}
	if p.MCP != nil && p.MCP.RegistrationTimeoutMS < 0 {
		return fmt.Errorf("mcp registration_timeout_ms must be positive")
	}
	mcpNames := map[string]bool{}
	for _, mcp := range p.MCPDefinitions() {
		readerDestinations := map[string]bool{}
		for _, reader := range mcp.SkillReaders {
			if p.SchemaVersion != 2 {
				return fmt.Errorf("mcp skill readers require schema_version 2")
			}
			if !identifier.MatchString(reader.Capability) || !identifier.MatchString(reader.Skill) {
				return fmt.Errorf("mcp %s skill reader requires valid capability and skill IDs", mcp.Name)
			}
			if !strings.HasPrefix(reader.Destination, "/") || strings.Contains(reader.Destination, `\`) || strings.Contains(reader.Destination, ",") || reader.Destination == "/" {
				return fmt.Errorf("mcp %s skill reader destination must be an absolute container directory", mcp.Name)
			}
			for _, segment := range strings.Split(reader.Destination, "/") {
				if segment == "." || segment == ".." {
					return fmt.Errorf("mcp %s skill reader destination must not traverse directories", mcp.Name)
				}
			}
			if readerDestinations[reader.Destination] {
				return fmt.Errorf("mcp %s has duplicate skill reader destination %q", mcp.Name, reader.Destination)
			}
			readerDestinations[reader.Destination] = true
		}
		if !identifier.MatchString(mcp.Name) {
			return fmt.Errorf("invalid mcp name %q", mcp.Name)
		}
		if mcpNames[mcp.Name] {
			return fmt.Errorf("duplicate mcp name %q", mcp.Name)
		}
		mcpNames[mcp.Name] = true
		if mcp.RegistrationTimeoutMS < 0 {
			return fmt.Errorf("mcp registration_timeout_ms must be positive")
		}
		if mcp.ExternalURL != "" {
			if err := validateMCPExternalURL(mcp.ExternalURL); err != nil {
				return fmt.Errorf("mcp %s external_url: %w", mcp.Name, err)
			}
		}
		if mcp.HealthPath != "" {
			if err := validateMCPHealthPath(mcp.HealthPath); err != nil {
				return fmt.Errorf("mcp %s health_path: %w", mcp.Name, err)
			}
		}
	}
	seen := map[string]bool{}
	inputsByName := map[string]Input{}
	allInputs := append([]Input(nil), p.Inputs...)
	if p.Shared != nil {
		for _, input := range p.Shared.Inputs {
			found := false
			for _, existing := range p.Inputs {
				if existing.Shared && existing.Name == input.Name {
					found = true
					break
				}
			}
			if !found {
				allInputs = append(allInputs, input)
			}
		}
	}
	for _, in := range allInputs {
		if !identifier.MatchString(in.Name) {
			return fmt.Errorf("invalid input name %q", in.Name)
		}
		if in.Regex != "" {
			if _, err := regexp.Compile(in.Regex); err != nil {
				return fmt.Errorf("input %s regex %q: %w", in.Name, in.Regex, err)
			}
		}
		if seen[in.Name] {
			return fmt.Errorf("duplicate input %q", in.Name)
		}
		seen[in.Name] = true
		inputsByName[in.Name] = in
		if in.ExclusiveGroup != "" && !identifier.MatchString(in.ExclusiveGroup) {
			return fmt.Errorf("input %s: invalid exclusive_group %q", in.Name, in.ExclusiveGroup)
		}
		switch in.Type {
		case "string", "secret", "integer", "number", "float", "boolean", "choice", "multichoice", "multiple-choice", "file", "directory":
		default:
			return fmt.Errorf("input %s: unsupported type %q", in.Name, in.Type)
		}
		if in.OptionsFrom != "" {
			if in.Type != "multichoice" && in.Type != "multiple-choice" {
				return fmt.Errorf("input %s: options_from requires multichoice type", in.Name)
			}
			hasWildcard := false
			validPath := true
			for _, part := range strings.Split(in.OptionsFrom, ".") {
				if part == "*" {
					hasWildcard = true
				} else if part == "" || strings.Contains(part, "*") {
					validPath = false
				}
			}
			if !hasWildcard || !validPath {
				return fmt.Errorf("input %s: options_from must be a dotted target path with a wildcard", in.Name)
			}
		}
		if in.Min != nil && in.Max != nil && *in.Min > *in.Max {
			return fmt.Errorf("input %s: min exceeds max", in.Name)
		}
		if in.MinItems != nil && *in.MinItems < 0 || in.MaxItems != nil && *in.MaxItems < 0 || in.MinItems != nil && in.MaxItems != nil && *in.MinItems > *in.MaxItems {
			return fmt.Errorf("input %s: invalid item bounds", in.Name)
		}
	}
	for _, mcp := range p.MCPDefinitions() {
		usedContainerPorts := map[int]bool{}
		for _, port := range mcp.AdditionalPorts {
			if len(port.When) == 0 {
				return fmt.Errorf("mcp %s additional port condition is required", mcp.Name)
			}
			if port.ContainerPortInput == "" {
				if port.ContainerPort < 1 || port.ContainerPort > 65535 {
					return fmt.Errorf("mcp %s additional port must be within 1..65535", mcp.Name)
				}
				if usedContainerPorts[port.ContainerPort] {
					return fmt.Errorf("mcp %s additional port %d is declared more than once", mcp.Name, port.ContainerPort)
				}
				usedContainerPorts[port.ContainerPort] = true
			} else if port.ContainerPort != 0 {
				return fmt.Errorf("mcp %s additional port must use either container_port or container_port_input", mcp.Name)
			}
			hostPortInput, ok := inputsByName[port.HostPortInput]
			if !ok || hostPortInput.Type != "integer" {
				return fmt.Errorf("mcp %s additional port host_port_input %q must reference a declared integer input", mcp.Name, port.HostPortInput)
			}
			if port.ContainerPortInput != "" {
				containerPortInput, ok := inputsByName[port.ContainerPortInput]
				if !ok || containerPortInput.Type != "integer" {
					return fmt.Errorf("mcp %s additional port container_port_input %q must reference a declared integer input", mcp.Name, port.ContainerPortInput)
				}
				if containerPortInput.Min == nil || containerPortInput.Max == nil || *containerPortInput.Min < 1 || *containerPortInput.Max > 65535 {
					return fmt.Errorf("mcp %s additional port container_port_input %q must be bounded within 1..65535", mcp.Name, port.ContainerPortInput)
				}
				if !InputVisible(containerPortInput, port.When) {
					return fmt.Errorf("mcp %s additional port container_port_input %q must be visible whenever its condition matches", mcp.Name, port.ContainerPortInput)
				}
			}
			for inputName, expected := range port.When {
				input, ok := inputsByName[inputName]
				if !ok {
					return fmt.Errorf("mcp %s additional port condition references undeclared input %q", mcp.Name, inputName)
				}
				if !validInputEquality(input, expected) {
					return fmt.Errorf("mcp %s additional port condition for %s must use a scalar value compatible with the input", mcp.Name, inputName)
				}
				if input.Type == "choice" {
					found := false
					for _, option := range input.Options {
						if option.Value == expected {
							found = true
							break
						}
					}
					if !found {
						return fmt.Errorf("mcp %s additional port condition for %s must match a declared choice", mcp.Name, inputName)
					}
				}
			}
		}
		if mcp.EnabledInput != "" {
			input, ok := inputsByName[mcp.EnabledInput]
			if !ok {
				return fmt.Errorf("mcp %s enabled_input %q does not name a package input", mcp.Name, mcp.EnabledInput)
			}
			if input.Type != "boolean" {
				return fmt.Errorf("mcp %s enabled_input %q must be boolean", mcp.Name, mcp.EnabledInput)
			}
		}
		if mcp.BrowserController != nil {
			for controller, expected := range mcp.BrowserController.When {
				if _, ok := inputsByName[controller]; !ok {
					return fmt.Errorf("mcp %s browser_controller when references unknown input %q", mcp.Name, controller)
				}
				switch expected.(type) {
				case string, int64, float64, bool:
				default:
					return fmt.Errorf("mcp %s browser_controller when values must be scalar", mcp.Name)
				}
			}
			if err := browsercontroller.ValidateStartupURL(mcp.BrowserController.StartupURL); err != nil {
				return fmt.Errorf("mcp %s browser_controller startup_url is invalid: %w", mcp.Name, err)
			}
			inputName := mcp.BrowserController.ProfileVolumeInput
			input, ok := inputsByName[inputName]
			if inputName != "" && (!ok || input.Type != "string" || !input.Required || len(input.VisibleWhen) > 0) {
				return fmt.Errorf("mcp %s browser_controller profile_volume_input %q must reference a required, unconditionally visible string input", mcp.Name, inputName)
			}
			if inputName := mcp.BrowserController.AccessConfigInput; inputName != "" {
				input, ok := inputsByName[inputName]
				if !ok || input.Type != "string" || input.Required || len(input.VisibleWhen) > 0 {
					return fmt.Errorf("mcp %s browser_controller access_config_input %q must reference an optional, unconditionally visible string input", mcp.Name, inputName)
				}
			}
			if len(mcp.BrowserController.DefaultPopupAllowedURLs) > 0 && mcp.BrowserController.AccessConfigInput == "" {
				return fmt.Errorf("mcp %s browser_controller default_popup_allowed_urls requires access_config_input", mcp.Name)
			}
			if mcp.Runtime != "docker" {
				return fmt.Errorf("mcp %s browser_controller requires the docker runtime", mcp.Name)
			}
		}
		for _, ref := range []struct{ field, name, wantType string }{
			{"bind_ip_input", mcp.BindIPInput, "string"},
			{"advertised_host_input", mcp.AdvertisedHostInput, "string"},
			{"token_input", mcp.TokenInput, "secret"},
			{"token_file_input", mcp.TokenFileInput, "file"},
			{"token_env_input", mcp.TokenEnvInput, "string"},
			{"token_auth_mode_input", mcp.TokenAuthModeInput, "choice"},
			{"token_username_input", mcp.TokenUsernameInput, "string"},
		} {
			if ref.name == "" {
				continue
			}
			input, ok := inputsByName[ref.name]
			if !ok || input.Type != ref.wantType {
				return fmt.Errorf("mcp %s %s %q must reference a declared %s input", mcp.Name, ref.field, ref.name, ref.wantType)
			}
		}
		if mcp.TokenAuthModeInput != "" {
			if mcp.TokenInput == "" || mcp.TokenHeader == "" || mcp.TokenUsernameInput == "" {
				return fmt.Errorf("mcp %s token auth mode requires token_input, token_header, and token_username_input", mcp.Name)
			}
			modeInput := inputsByName[mcp.TokenAuthModeInput]
			modes := map[string]bool{}
			for _, option := range modeInput.Options {
				modes[option.Value] = true
			}
			if !modes["service_account"] || !modes["personal"] {
				return fmt.Errorf("mcp %s token_auth_mode_input must offer service_account and personal choices", mcp.Name)
			}
			usernameInput := inputsByName[mcp.TokenUsernameInput]
			if !usernameInput.Required || usernameInput.VisibleWhen[mcp.TokenAuthModeInput] != "personal" {
				return fmt.Errorf("mcp %s token_username_input must be required when token auth mode is personal", mcp.Name)
			}
		} else if mcp.TokenUsernameInput != "" {
			return fmt.Errorf("mcp %s token_username_input requires token_auth_mode_input", mcp.Name)
		}
		if mcp.TokenHeader != "" && mcp.TokenContainerEnv != "" {
			return fmt.Errorf("mcp %s cannot set both token_header and token_container_env", mcp.Name)
		}
		if mcp.TokenHeader != "" && mcp.TokenInput == "" && mcp.TokenFileInput == "" && mcp.TokenEnvInput == "" {
			return fmt.Errorf("mcp %s token_header requires a token source input", mcp.Name)
		}
		if mcp.TokenHeader != "" && !strings.Contains(mcp.TokenHeader, "${") && (strings.TrimSpace(mcp.TokenHeader) != mcp.TokenHeader || strings.ContainsAny(mcp.TokenHeader, ":\r\n\x00")) {
			return fmt.Errorf("mcp %s token_header must be a valid HTTP header name", mcp.Name)
		}
		if strings.ContainsAny(mcp.TokenPrefix, "\r\n\x00") {
			return fmt.Errorf("mcp %s token_prefix cannot contain line breaks or NUL", mcp.Name)
		}
		if mcp.TokenContainerEnv != "" {
			if mcp.TokenInput == "" && mcp.TokenFileInput == "" && mcp.TokenEnvInput == "" {
				return fmt.Errorf("mcp %s token_container_env requires a token source input", mcp.Name)
			}
			if !environmentName.MatchString(mcp.TokenContainerEnv) {
				return fmt.Errorf("mcp %s token_container_env has invalid environment variable name %q", mcp.Name, mcp.TokenContainerEnv)
			}
		}
		usedEnvironment := map[string]bool{}
		for name := range mcp.Env {
			if !environmentName.MatchString(name) {
				return fmt.Errorf("mcp %s env has invalid environment variable name %q", mcp.Name, name)
			}
			usedEnvironment[name] = true
		}
		for name, inputName := range mcp.EnvInputs {
			if !environmentName.MatchString(name) || usedEnvironment[name] {
				return fmt.Errorf("mcp %s env_inputs has invalid or duplicate environment variable %q", mcp.Name, name)
			}
			usedEnvironment[name] = true
			input, ok := inputsByName[inputName]
			if !ok || input.Type == "secret" || input.Type == "file" || input.Type == "directory" || input.Type == "multichoice" || input.Type == "multiple-choice" {
				return fmt.Errorf("mcp %s env_inputs %s must reference a declared non-secret scalar input", mcp.Name, name)
			}
		}
		for name, inputName := range mcp.VaultSecretEnvInputs {
			if !environmentName.MatchString(name) || usedEnvironment[name] {
				return fmt.Errorf("mcp %s vault_secret_env_inputs has invalid or duplicate environment variable %q", mcp.Name, name)
			}
			usedEnvironment[name] = true
			input, ok := inputsByName[inputName]
			if !ok || input.Type != "secret" {
				return fmt.Errorf("mcp %s vault_secret_env_inputs %s must reference a declared secret input", mcp.Name, name)
			}
		}
		if mcp.VaultAuthEnv != "" {
			if !environmentName.MatchString(mcp.VaultAuthEnv) {
				return fmt.Errorf("mcp %s vault_auth_env has invalid environment variable name %q", mcp.Name, mcp.VaultAuthEnv)
			}
			if _, ok := mcp.VaultSecretEnvInputs[mcp.VaultAuthEnv]; !ok {
				return fmt.Errorf("mcp %s vault_auth_env must name an environment in vault_secret_env_inputs", mcp.Name)
			}
		}
		for name, inputName := range mcp.SecretEnvInputs {
			if !environmentName.MatchString(name) || usedEnvironment[name] {
				return fmt.Errorf("mcp %s secret_env_inputs has invalid or duplicate environment variable %q", mcp.Name, name)
			}
			usedEnvironment[name] = true
			input, ok := inputsByName[inputName]
			if !ok || input.Type != "secret" {
				return fmt.Errorf("mcp %s secret_env_inputs %s must reference a declared secret input", mcp.Name, name)
			}
		}
		if mcp.RegistrationNameInput == "" {
			continue
		}
		input, ok := inputsByName[mcp.RegistrationNameInput]
		if !ok {
			return fmt.Errorf("mcp %s: registration_name_input %q is not declared", mcp.Name, mcp.RegistrationNameInput)
		}
		if input.Type != "string" {
			return fmt.Errorf("mcp %s: registration_name_input %q must reference a string input", mcp.Name, mcp.RegistrationNameInput)
		}
		if len(input.VisibleWhen) > 0 {
			return fmt.Errorf("mcp %s: registration_name_input %q must be unconditionally visible", mcp.Name, mcp.RegistrationNameInput)
		}
	}
	for _, plugin := range p.Plugins {
		if plugin.EnabledInput != "" {
			in, ok := inputsByName[plugin.EnabledInput]
			if !ok || in.Type != "boolean" {
				return fmt.Errorf("plugin %s enabled_input %q must reference a declared boolean input", plugin.Name, plugin.EnabledInput)
			}
		}
	}
	for _, in := range allInputs {
		for controller, expected := range in.VisibleWhen {
			if !seen[controller] {
				return fmt.Errorf("input %s: unknown controller %q in visible_when", in.Name, controller)
			}
			switch expected.(type) {
			case string, int64, float64, bool:
			default:
				return fmt.Errorf("input %s: visible_when values must be scalar equality values", in.Name)
			}
		}
	}
	if p.UI != nil {
		actions := map[string]bool{}
		for i := range p.UI.Actions {
			action := p.UI.Actions[i]
			if p.SchemaVersion != 2 {
				return fmt.Errorf("ui actions require schema_version 2")
			}
			if !identifier.MatchString(action.ID) || action.Label == "" || actions[action.ID] {
				return fmt.Errorf("invalid or duplicate ui action %q", action.ID)
			}
			if action.Type == "run_generator" || action.PublishSkill {
				skills := p.SkillDefinitions()
				if action.Skill == "" && len(skills) == 1 {
					action.Skill = skills[0].Name
					p.UI.Actions[i].Skill = action.Skill
				}
				if action.Skill == "" && len(skills) != 1 {
					return fmt.Errorf("ui action %q must name a skill when the capability does not have exactly one", action.ID)
				}
				found := false
				for _, skill := range skills {
					if action.Skill == "" || action.Skill == skill.Name {
						found = true
						if action.Type == "run_generator" && skill.Generator == nil {
							return fmt.Errorf("ui action %q requires a generator for skill %q", action.ID, skill.Name)
						}
					}
				}
				if !found {
					return fmt.Errorf("ui action %q references unknown skill %q", action.ID, action.Skill)
				}
			}
			switch action.Type {
			case "run_generator":
				if action.PublishSkill || action.GeneratorResult != "" {
					return fmt.Errorf("ui action %q cannot publish a skill", action.ID)
				}
			case "save":
				if action.GeneratorResult != "" && action.GeneratorResult != "current" {
					return fmt.Errorf("ui action %q has unsupported generator result %q", action.ID, action.GeneratorResult)
				}
				if action.PublishSkill != (action.GeneratorResult == "current") {
					return fmt.Errorf("ui action %q requires publish_skill and generator_result = current together", action.ID)
				}
			default:
				return fmt.Errorf("ui action %q has unsupported type %q", action.ID, action.Type)
			}
			actions[action.ID] = true
		}
		tables := map[string]bool{}
		for _, table := range p.UI.Tables {
			if p.SchemaVersion != 2 {
				return fmt.Errorf("ui tables require schema_version 2")
			}
			if !identifier.MatchString(table.ID) || tables[table.ID] || !strings.HasPrefix(table.RowsFrom, "generated.") || strings.TrimPrefix(table.RowsFrom, "generated.") == "" || len(table.RowKey) == 0 || len(table.Columns) == 0 {
				return fmt.Errorf("invalid or duplicate ui table %q", table.ID)
			}
			keys := map[string]bool{}
			for _, field := range table.RowKey {
				if field == "" || keys[field] {
					return fmt.Errorf("invalid or duplicate row key %q in ui table %q", field, table.ID)
				}
				keys[field] = true
			}
			columns := map[string]bool{}
			for _, column := range table.Columns {
				if !identifier.MatchString(column.Field) || column.Label == "" || columns[column.Field] || (column.Editable && column.Type != "string" && column.Type != "boolean") {
					return fmt.Errorf("invalid or duplicate column %q in ui table %q", column.Field, table.ID)
				}
				if column.Editable && keys[column.Field] {
					return fmt.Errorf("ui table %q row key %q cannot be editable", table.ID, column.Field)
				}
				columns[column.Field] = true
			}
			tables[table.ID] = true
		}
		sectionIDs := map[string]bool{}
		assigned := map[string]bool{}
		sharedNames := map[string]bool{}
		for _, input := range allInputs {
			if input.Shared {
				sharedNames[input.Name] = true
			}
		}
		for _, section := range p.UI.Sections {
			if section.ID == "" || section.Title == "" {
				return fmt.Errorf("ui section id and title are required")
			}
			if sectionIDs[section.ID] {
				return fmt.Errorf("duplicate ui section %q", section.ID)
			}
			sectionIDs[section.ID] = true
			for _, action := range section.Actions {
				if !actions[action] {
					return fmt.Errorf("ui section %q references unknown action %q", section.ID, action)
				}
			}
			for _, table := range section.Tables {
				if !tables[table] {
					return fmt.Errorf("ui section %q references unknown table %q", section.ID, table)
				}
			}
			for _, field := range section.Fields {
				if !seen[field] {
					return fmt.Errorf("ui section %s: unknown input %q", section.ID, field)
				}
				if assigned[field] {
					return fmt.Errorf("ui input %q is assigned more than once", field)
				}
				assigned[field] = true
			}
		}
		for name := range seen {
			if !assigned[name] && !sharedNames[name] {
				return fmt.Errorf("ui input %q is unassigned", name)
			}
		}
	}
	if p.Generator != nil {
		if err := validateCommand(*p.Generator); err != nil {
			return fmt.Errorf("generator: %w", err)
		}
	}
	if p.MCP != nil {
		for name, c := range p.MCP.Actions {
			if err := validateCommand(c); err != nil {
				return fmt.Errorf("mcp action %s: %w", name, err)
			}
		}
	}
	for _, mcp := range p.MCPs {
		for name, c := range mcp.Actions {
			if err := validateCommand(c); err != nil {
				return fmt.Errorf("mcp %s action %s: %w", mcp.Name, name, err)
			}
		}
	}
	return nil
}
func validInputEquality(input Input, value any) bool {
	switch input.Type {
	case "boolean":
		_, ok := value.(bool)
		return ok
	case "integer":
		switch value.(type) {
		case int, int64:
			return true
		default:
			return false
		}
	case "number", "float":
		switch value.(type) {
		case int, int64, float64:
			return true
		default:
			return false
		}
	case "string", "secret", "choice":
		_, ok := value.(string)
		return ok
	default:
		return false
	}
}

func validateCommand(c Command) error {
	if c.Target != "" && c.Target != "host" && c.Target != "container" {
		return fmt.Errorf("target must be host or container")
	}
	if len(c.Argv) == 0 || c.Argv[0] == "" {
		return fmt.Errorf("command is required")
	}
	if c.TimeoutSeconds < 0 {
		return fmt.Errorf("timeout_seconds must be positive")
	}
	if c.Windows != nil {
		return validateCommand(*c.Windows)
	}
	return nil
}

// A missing timeout receives a default, while an explicitly declared timeout must be positive.
func validateDeclaredTimeouts(data []byte) error {
	var raw map[string]any
	if err := toml.Unmarshal(data, &raw); err != nil {
		return err
	}
	if generator, ok := raw["generator"].(map[string]any); ok {
		if err := declaredTimeout(generator); err != nil {
			return fmt.Errorf("generator: %w", err)
		}
	}
	if skills, ok := raw["skills"].([]any); ok {
		for i, value := range skills {
			if skill, ok := value.(map[string]any); ok {
				if generator, ok := skill["generator"].(map[string]any); ok {
					if err := declaredTimeout(generator); err != nil {
						return fmt.Errorf("skill %d generator: %w", i+1, err)
					}
				}
			}
		}
	}
	if mcp, ok := raw["mcp"].(map[string]any); ok {
		if actions, ok := mcp["actions"].(map[string]any); ok {
			for name, value := range actions {
				if command, ok := value.(map[string]any); ok {
					if err := declaredTimeout(command); err != nil {
						return fmt.Errorf("mcp action %s: %w", name, err)
					}
				}
			}
		}
	}
	if mcps, ok := raw["mcps"].([]any); ok {
		for i, value := range mcps {
			mcp, ok := value.(map[string]any)
			if !ok {
				continue
			}
			if actions, ok := mcp["actions"].(map[string]any); ok {
				for name, value := range actions {
					if command, ok := value.(map[string]any); ok {
						if err := declaredTimeout(command); err != nil {
							return fmt.Errorf("mcp %d action %s: %w", i+1, name, err)
						}
					}
				}
			}
		}
	}
	return nil
}
func declaredTimeout(command map[string]any) error {
	if value, ok := command["timeout_seconds"]; ok {
		if seconds, ok := value.(int64); !ok || seconds <= 0 {
			return fmt.Errorf("timeout_seconds must be positive")
		}
	}
	if windows, ok := command["windows"].(map[string]any); ok {
		return declaredTimeout(windows)
	}
	return nil
}

func hasPathEscape(value string) bool {
	for _, part := range strings.Split(filepath.ToSlash(value), "/") {
		if part == ".." {
			return true
		}
	}
	return false
}
