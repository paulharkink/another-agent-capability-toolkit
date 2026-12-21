package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/agents"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/catalog"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/config"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/mcp"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/state"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

type sourceRef struct {
	ID              string   `json:"id"`
	Root            string   `json:"root"`
	ManifestPath    string   `json:"manifest_path"`
	EnvironmentRoot string   `json:"environment_root"`
	BundledRoot     string   `json:"bundled_root"`
	PackageDirs     []string `json:"package_dirs"`
}

func (s *Service) sourceRefs() ([]sourceRef, error) {
	b, e := os.ReadFile(filepath.Join(s.Store.Root(), "manager", "sources.json"))
	if os.IsNotExist(e) {
		return []sourceRef{}, nil
	}
	if e != nil {
		return nil, e
	}
	var refs []sourceRef
	e = json.Unmarshal(b, &refs)
	return refs, e
}
func sameSourceLocation(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	ai, ae := os.Stat(a)
	bi, be := os.Stat(b)
	return ae == nil && be == nil && os.SameFile(ai, bi)
}
func (s *Service) rememberSource() error {
	refs, e := s.sourceRefs()
	if e != nil {
		return e
	}
	ref := sourceRef{ID: s.Source.ID, Root: s.Source.Root, ManifestPath: s.Source.ManifestPath, EnvironmentRoot: s.Source.EnvironmentRoot, BundledRoot: s.Options.BundledRoot}
	for _, p := range s.Source.Catalog {
		ref.PackageDirs = append(ref.PackageDirs, p.Dir)
	}
	found := false
	for n, r := range refs {
		if r.ID == ref.ID {
			refs[n] = ref
			found = true
		}
	}
	if !found {
		refs = append(refs, ref)
	}
	return state.WriteJSON(filepath.Join(s.Store.Root(), "manager", "sources.json"), refs)
}
func (s *Service) forSource(id string) (*Service, error) {
	return s.forSourceWithBundle(id, false)
}

func (s *Service) forSourceWithBundle(id string, currentBundle bool) (*Service, error) {
	if id == "" || (id == s.Source.ID && !currentBundle) {
		return s, nil
	}
	refs, e := s.sourceRefs()
	if e != nil {
		return nil, e
	}
	for _, ref := range refs {
		if ref.ID != id {
			continue
		}
		bundle := ref.BundledRoot
		if currentBundle {
			bundle = s.Options.BundledRoot
		}
		var src config.Source
		if ref.ManifestPath != "" {
			src, e = config.Discover(ref.Root, ref.ManifestPath, bundle, s.Store.Root())
			if e != nil {
				return nil, fmt.Errorf("Capability Pack %s unavailable: %w", id, e)
			}
			if src.ID != id {
				return nil, errors.New("Capability Pack identity changed; locate its directory again")
			}
			src.EnvironmentRoot = ref.EnvironmentRoot
			if currentBundle && ref.EnvironmentRoot != "" {
				src.InstanceRoot = ref.EnvironmentRoot
				src.ProfileRoot = ref.EnvironmentRoot
			}
		} else {
			src = config.Source{ID: id, Root: ref.Root, EnvironmentRoot: ref.EnvironmentRoot, PackageDefaults: map[string]map[string]any{}}
			for _, dir := range ref.PackageDirs {
				if currentBundle && ref.BundledRoot != "" && bundle != "" {
					relative, relErr := filepath.Rel(ref.BundledRoot, dir)
					if relErr == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) && !filepath.IsAbs(relative) {
						dir = filepath.Join(bundle, relative)
					}
				}
				p, e := catalog.Load(dir)
				if e != nil {
					return nil, fmt.Errorf("Capability Pack %s package unavailable: %w", id, e)
				}
				src.Catalog = append(src.Catalog, p)
			}
		}
		o := s.Options
		o.BundledRoot = bundle
		return New(src, s.Store, o), nil
	}
	if id == s.Source.ID {
		return s, nil
	}
	return nil, fmt.Errorf("Capability Pack %s is not registered; launch AACT with its directory", id)
}

// requireActivePack keeps UI actions bound to the one Pack the user is
// currently browsing. Remembered Pack catalogs remain available to explicit
// source-selection flows, but a stale or forged row must not switch the
// source behind an action implicitly.
func (s *Service) requireActivePack(id string) error {
	if id == "" || id != s.Source.ID {
		return fmt.Errorf("Capability Pack %q is not selected", id)
	}
	return nil
}

// UILocateSource explicitly updates the saved location for an existing source
// only when the candidate directory resolves to the same Capability Pack identity.
func (s *Service) UILocateSource(ctx context.Context, id, root string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if id == "" || root == "" {
		return errors.New("Capability Pack ID and directory are required")
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	info, err := os.Stat(root)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("Capability Pack location is not a directory: %s", root)
	}
	refs, err := s.sourceRefs()
	if err != nil {
		return err
	}
	index := -1
	for i := range refs {
		if refs[i].ID == id {
			index = i
			break
		}
	}
	if index < 0 {
		return fmt.Errorf("Capability Pack %s is not registered with AACT", id)
	}
	old := refs[index]
	manifest := filepath.Join(root, "aact.toml")
	source, err := config.Discover(root, manifest, old.BundledRoot, s.Store.Root())
	if err != nil {
		return fmt.Errorf("locate Capability Pack %s: %w", id, err)
	}
	if source.ID != id {
		return fmt.Errorf("Capability Pack identity mismatch: expected %s, found %s", id, source.ID)
	}
	updated := sourceRef{ID: source.ID, Root: source.Root, ManifestPath: source.ManifestPath, EnvironmentRoot: source.EnvironmentRoot, BundledRoot: old.BundledRoot}
	for _, pkg := range source.Catalog {
		updated.PackageDirs = append(updated.PackageDirs, pkg.Dir)
	}
	refs[index] = updated
	return state.WriteJSON(filepath.Join(s.Store.Root(), "manager", "sources.json"), refs)
}

func (s *Service) UICatalog(ctx context.Context) ([]catalog.Package, error) { return s.Catalog(ctx) }
func (s *Service) UIInventory(ctx context.Context) ([]state.Installation, error) {
	if e := ctx.Err(); e != nil {
		return nil, e
	}
	return s.Store.Installations()
}
func (s *Service) UIMCPs(ctx context.Context) ([]mcp.Instance, error) {
	return s.Options.Runtime.List(ctx)
}
func (s *Service) UIAgents(context.Context) ([]string, error) {
	out := []string{"all"}
	seen := map[string]bool{}
	for _, id := range out {
		seen[id] = true
	}
	for _, adapter := range s.adapterRegistry().Adapters() {
		id := adapter.ID()
		if id == "" || seen[id] {
			continue
		}
		out = append(out, id)
		seen[id] = true
	}
	rows, e := s.Store.Installations()
	if e != nil {
		return nil, e
	}
	for _, r := range rows {
		if r.Component != "runtime" && !seen[r.AgentID] {
			out = append(out, r.AgentID)
			seen[r.AgentID] = true
		}
	}
	return out, nil
}
func (s *Service) UISettings(context.Context) (map[string]string, error) {
	catalogFile := "Built-in catalog"
	if s.Source.ManifestPath != "" {
		catalogFile = filepath.Base(s.Source.ManifestPath)
	}
	out := map[string]string{"source": s.Source.ID, "checkout": s.Source.Root, "catalog-file": catalogFile, "instance-root": s.Source.InstanceRoot, "instance_root": s.Source.InstanceRoot, "environment-root": s.Source.InstanceRoot, "environment_root": s.Source.InstanceRoot, "state-dir": s.Store.Root(), "image_source": "release"}
	b, e := os.ReadFile(filepath.Join(s.Store.Root(), "manager", "settings.json"))
	if os.IsNotExist(e) {
		return out, nil
	}
	if e != nil {
		return nil, e
	}
	var settings struct {
		Agents      []string `json:"agents"`
		ImageSource string   `json:"image_source"`
	}
	if e = json.Unmarshal(b, &settings); e != nil {
		return nil, e
	}
	out["default_agents"] = strings.Join(settings.Agents, ",")
	if settings.ImageSource != "" {
		out["image_source"] = settings.ImageSource
	}
	return out, nil
}

// UISetDefaultAgents changes only the destinations proposed for future MCP setups.
// Existing registrations and installation records are unaffected.
func (s *Service) UISetDefaultAgents(ctx context.Context, ids []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	available, err := s.UIAgents(ctx)
	if err != nil {
		return err
	}
	known := make(map[string]bool, len(available))
	for _, id := range available {
		known[id] = true
	}
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		kind, _, _ := strings.Cut(id, ":")
		if id == "" || !known[id] || seen[id] {
			return invalid(fmt.Errorf("invalid default MCP agent %q", id))
		}
		adapter, err := s.adapterFor(id, kind)
		if err != nil {
			return invalid(fmt.Errorf("default MCP agent %q: %w", id, err))
		}
		if !adapter.Features().MCPs {
			return invalid(fmt.Errorf("default MCP agent %q does not support MCP registrations", id))
		}
		seen[id] = true
	}
	path := filepath.Join(s.Store.Root(), "manager", "settings.json")
	return s.Store.WithLock(ctx, func() error {
		settings := map[string]json.RawMessage{}
		b, err := os.ReadFile(path)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		if err == nil {
			if err := json.Unmarshal(b, &settings); err != nil {
				return fmt.Errorf("read settings: %w", err)
			}
			if settings == nil {
				return errors.New("settings must be a JSON object")
			}
		}
		agentsJSON, err := json.Marshal(ids)
		if err != nil {
			return err
		}
		settings["agents"] = agentsJSON
		return state.WriteJSON(path, settings)
	})
}

func (s *Service) UIAgentDefaultOptions(ctx context.Context) ([]string, error) {
	ids, err := s.UIAgents(ctx)
	if err != nil {
		return nil, err
	}
	options := make([]string, 0, len(ids))
	for _, id := range ids {
		kind, _, _ := strings.Cut(id, ":")
		if adapter, err := s.adapterFor(id, kind); err == nil && adapter.Features().MCPs {
			options = append(options, id)
		}
	}
	return options, nil
}
func (s *Service) UISourceLabels(context.Context) (map[string]string, error) {
	labels := map[string]string{s.Source.ID: s.Source.ID}
	for _, p := range s.Source.Catalog {
		labels[p.Dir] = s.Source.ID
	}
	refs, e := s.sourceRefs()
	if e != nil {
		return nil, e
	}
	for _, r := range refs {
		labels[r.ID] = r.ID
		for _, dir := range r.PackageDirs {
			labels[dir] = r.ID
		}
	}
	return labels, nil
}
func (s *Service) UIRun(ctx context.Context, action, sourceID, packageID, instance, agentID, environment, target string) (string, error) {
	if action == "locate-source" {
		if err := s.UILocateSource(ctx, sourceID, target); err != nil {
			return "", err
		}
		return "Located Capability Pack " + sourceID + " at " + target, nil
	}
	svc, e := s.forSource(sourceID)
	if e != nil {
		return "", e
	}
	if action == "set-instance-root" || action == "set-environment-root" {
		root, e := config.ResolvePath(target, filepath.Join(s.Source.Root, "aact.toml"))
		if e != nil {
			return "", e
		}
		info, e := os.Stat(root)
		if e != nil || !info.IsDir() {
			return "", fmt.Errorf("instance configuration directory must be an existing directory: %s", root)
		}
		e = s.Store.WithLock(ctx, func() error {
			if e := state.WriteAtomic(filepath.Join(s.Store.Root(), "config-root"), []byte(root+"\n"), 0600); e != nil {
				return e
			}
			svc.Source.InstanceRoot = root
			svc.Source.EnvironmentRoot = root
			svc.Source.ProfileRoot = root
			return svc.rememberSource()
		})
		return "Instance directory: " + root, e
	}
	if action == "agent-info" {
		kind, _, _ := strings.Cut(agentID, ":")
		adapter, e := svc.adapterFor(agentID, kind)
		if e != nil {
			return "", e
		}
		scope := svc.agentScope(agentID)
		scope.ID = agentID
		observed, e := adapter.Detect(ctx, scope)
		if e != nil {
			return "", e
		}
		b, _ := json.MarshalIndent(observed, "", "  ")
		return string(b), nil
	}
	var out Result
	if action == "install" || action == "uninstall" {
		if instance == "" {
			return "", invalid(errors.New("instance reference is required for capability install or uninstall"))
		}
		destinations := []string{}
		for _, id := range strings.Split(agentID, ",") {
			id = strings.TrimSpace(id)
			if id == "" {
				return "", invalid(errors.New("select an agent"))
			}
			destinations = append(destinations, id)
		}
		request := InstanceRequest{Ref: config.InstanceRef{PackID: sourceID, CapabilityID: packageID, Name: instance}, DestinationIDs: destinations}
		if action == "install" {
			result, applyErr := svc.ApplyInstance(ctx, request)
			out = Result{Changes: result.Changes, Errors: result.Errors, Saved: result.Saved, Message: result.Message, Step: result.Step, Target: result.Target}
			e = applyErr
		} else {
			request.ItemIDs = []string{}
			request.DestinationIDs = []string{}
			result, applyErr := svc.ApplyInstance(ctx, request)
			out = Result{Changes: result.Changes, Errors: result.Errors, Saved: result.Saved, Message: result.Message, Step: result.Step, Target: result.Target}
			e = applyErr
		}
	} else {
		out, e = svc.MCP(ctx, MCPRequest{Action: action, Ref: config.InstanceRef{PackID: sourceID, CapabilityID: packageID, Name: instance}, MCP: "", Interactive: false})
	}
	if out.Logs != "" {
		return out.Logs, e
	}
	b, _ := json.MarshalIndent(out, "", "  ")
	return string(b), e
}

func (s *Service) uiEnvironment(id string, k state.Key) (agents.Environment, error) {
	scope := s.agentScope(id)
	home := scope.Home
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil {
			return agents.Environment{}, err
		}
	}
	kind, _, _ := strings.Cut(id, ":")
	rows, e := s.Store.Installations()
	if e != nil {
		return agents.Environment{}, e
	}
	matching := []state.Installation{}
	for _, r := range rows {
		if r.AgentID == id && sameCapabilityKey(r.Key, k) && r.Component != "runtime" {
			matching = append(matching, r)
		}
	}
	homes := map[string]bool{}
	configPaths := map[string]bool{}
	for _, r := range matching {
		if r.AgentHome != "" {
			homes[r.AgentHome] = true
		}
		if r.AgentKind != "" {
			kind = r.AgentKind
		}
		if r.Component == "mcp" && r.Destination != "" {
			configPaths[r.Destination] = true
		}
	}
	if len(homes) > 1 {
		return agents.Environment{}, fmt.Errorf("agent %s has multiple homes; use the CLI with --agent-home", id)
	}
	if len(configPaths) > 1 {
		return agents.Environment{}, fmt.Errorf("agent %s has multiple MCP config files for this instance; use an explicit config path outside the TUI", id)
	}
	for h := range homes {
		home = h
	}
	scope.ID = id
	scope.Home = home
	scope.ExplicitHome = scope.ExplicitHome || filepath.Clean(home) != filepath.Clean(mustUserHome())
	for _, r := range matching {
		if r.Component == "mcp" && r.Destination != "" {
			scope.ConfigPathOverride = r.Destination
		}
	}
	adapter, e := s.adapterFor(id, kind)
	if e != nil {
		return agents.Environment{}, e
	}
	detection, e := adapter.Detect(context.Background(), scope)
	if e != nil {
		return agents.Environment{}, e
	}
	configPath := detection.ConfigPath
	if configPath == "" {
		for _, file := range detection.ConfigFiles {
			if file.Precedence == "effective" {
				configPath = file.Path
				break
			}
		}
	}
	if configPath == "" && adapter.Features().MCPs {
		return agents.Environment{}, fmt.Errorf("agent adapter %s did not report an effective config path", adapter.ID())
	}
	kind = adapter.ID()
	if id == "all" {
		kind = "all"
	}
	env := agents.Environment{ID: id, Kind: kind, Home: detection.Home, SkillsDir: detection.SkillsPath, ConfigPath: configPath}
	for _, r := range matching {
		if r.Component == "skill" && r.Destination != "" {
			env.SkillsDir = filepath.Dir(r.Destination)
		}
		if r.Component == "mcp" && r.Destination != "" {
			env.ConfigPath = r.Destination
		}
	}
	return env, nil
}

func mustUserHome() string { home, _ := os.UserHomeDir(); return home }

func (s *Service) adapterFor(id, kind string) (agents.Adapter, error) {
	registry := s.adapterRegistry()
	adapter, err := registry.Adapter(id)
	if err == nil {
		return adapter, nil
	}
	if kind != "" && kind != id {
		return registry.Adapter(kind)
	}
	return nil, err
}

func (s *Service) registrationAdapterFor(id, kind string) (agents.Adapter, error) {
	if strings.TrimSpace(kind) != "" {
		return s.adapterRegistry().Adapter(kind)
	}
	return s.adapterFor(id, kind)
}

func (s *Service) Sources() ([]string, error) {
	refs, e := s.sourceRefs()
	if e != nil {
		return nil, e
	}
	out := []string{}
	for _, r := range refs {
		out = append(out, r.ID)
	}
	sort.Strings(out)
	return out, nil
}
func (s *Service) UISetMCPImageSource(ctx context.Context, source string) error {
	if source != "release" && source != "local" {
		return invalid(fmt.Errorf("MCP image source must be release or local"))
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	path := filepath.Join(s.Store.Root(), "manager", "settings.json")
	return s.Store.WithLock(ctx, func() error {
		settings := map[string]json.RawMessage{}
		b, err := os.ReadFile(path)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		if err == nil {
			if err := json.Unmarshal(b, &settings); err != nil {
				return fmt.Errorf("read settings: %w", err)
			}
			if settings == nil {
				return errors.New("settings must be a JSON object")
			}
		}
		value, err := json.Marshal(source)
		if err != nil {
			return err
		}
		settings["image_source"] = value
		return state.WriteJSON(path, settings)
	})
}
