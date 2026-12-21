package integration_test

import (
	tea "charm.land/bubbletea/v2"
	"context"
	"encoding/json"
	"fmt"
	"github.com/charmbracelet/x/ansi"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/agents"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/app"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/catalog"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/config"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/mcp"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/state"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/tui"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/viewmodel"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Runtime is injected; all skill/config/state files are real isolated native files.
type integratedRuntime struct {
	store     *state.Store
	instances []mcp.Instance
}

func fixtureTargetKey(t *testing.T, store *state.Store, pack, capability, target string) state.Key {
	t.Helper()
	key, err := store.ResolveInstanceKey(pack, capability, target)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func fixtureRuntimeKey(t *testing.T, store *state.Store, pack, capability, target, definition string) state.Key {
	t.Helper()
	key := fixtureTargetKey(t, store, pack, capability, target)
	key.MCPDefinition = definition
	return key
}

type rotatingRuntime struct {
	store     *state.Store
	instances []mcp.Instance
	starts    int
}

type failingListRuntime struct{}

func (*failingListRuntime) Start(context.Context, state.Key, mcp.RunSpec) (mcp.Instance, error) {
	return mcp.Instance{}, fmt.Errorf("unexpected runtime start")
}
func (*failingListRuntime) Stop(context.Context, state.Key) error { return nil }
func (*failingListRuntime) List(context.Context) ([]mcp.Instance, error) {
	return nil, fmt.Errorf("Docker inventory unavailable")
}
func (*failingListRuntime) Logs(context.Context, state.Key) (io.ReadCloser, error) {
	return nil, fmt.Errorf("unexpected runtime logs")
}

func (r *rotatingRuntime) Start(_ context.Context, key state.Key, spec mcp.RunSpec) (mcp.Instance, error) {
	r.starts++
	port := 42000 + r.starts
	instance := mcp.Instance{Key: key, ID: fmt.Sprintf("runtime-%d", r.starts), Name: "reference-api", Status: "running", Ownership: "local", URL: fmt.Sprintf("http://127.0.0.1:%d/mcp", port), ConfiguredHostPort: spec.HostPort}
	r.instances = []mcp.Instance{instance}
	if err := r.store.Record(state.Installation{Key: key, AgentID: "docker", Component: "runtime", URL: instance.URL, Destination: instance.ID, SourcePath: instance.ID, Mode: "docker"}); err != nil {
		return mcp.Instance{}, err
	}
	return instance, nil
}
func (r *rotatingRuntime) Stop(context.Context, state.Key) error { return nil }
func (r *rotatingRuntime) List(context.Context) ([]mcp.Instance, error) {
	return append([]mcp.Instance(nil), r.instances...), nil
}
func (r *rotatingRuntime) Logs(context.Context, state.Key) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("synthetic runtime logs")), nil
}
func (r *rotatingRuntime) StartBrowser(context.Context, state.Key) (string, error) {
	return "http://localhost:49001", nil
}

func (r *integratedRuntime) Start(_ context.Context, key state.Key, spec mcp.RunSpec) (mcp.Instance, error) {
	i := mcp.Instance{Key: key, ID: key.ID(), Status: "running", Ownership: "local", URL: "http://127.0.0.1:39991/mcp"}
	found := false
	for n, old := range r.instances {
		if old.Key == key {
			r.instances[n] = i
			found = true
		}
	}
	if !found {
		r.instances = append(r.instances, i)
	}
	return i, r.store.Record(state.Installation{Key: key, Component: "runtime", URL: i.URL, Destination: i.ID})
}
func (r *integratedRuntime) Stop(_ context.Context, key state.Key) error {
	for n, i := range r.instances {
		if i.Key == key {
			r.instances[n].Status = "stopped"
		}
	}
	return nil
}
func (r *integratedRuntime) List(context.Context) ([]mcp.Instance, error) { return r.instances, nil }
func (r *integratedRuntime) Logs(context.Context, state.Key) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("native fixture logs")), nil
}

func TestCapabilityProfilesIntegratedImportApplyObserveRemove(t *testing.T) {
	ctx := context.Background()
	sourceRoot, err := filepath.Abs("../../examples/capability-pack")
	if err != nil {
		t.Fatal(err)
	}
	root := copyCapabilityPackTree(t, sourceRoot)
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	pack, err := config.DiscoverPack(root, filepath.Join(root, "aact.toml"), "", store.Root())
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	probe := agents.DiscoveryProbe{Home: home, GOOS: "linux", Getenv: func(string) string { return "" }, LookPath: func(name string) (string, error) {
		if name == "opencode" {
			return "injected-detection-evidence", nil
		}
		return "", fmt.Errorf("not installed")
	}}
	rt := &integratedRuntime{store: store}
	svc := app.New(pack.LegacySource(), store, app.Options{Runtime: rt, DiscoveryProbe: &probe, AgentScopes: map[string]agents.Scope{"opencode": {ID: "opencode", Home: home, ExplicitHome: true}}})
	ref := config.ProfileRef{PackID: pack.ID, CapabilityID: "company-guidance", Name: "ota"}
	before, err := svc.ProfileSnapshot(ctx, ref.CapabilityID)
	if err != nil || len(before.Profiles) != 2 {
		t.Fatalf("discovery: %+v %v", before, err)
	}
	q := app.ProfileRequest{Ref: ref, DestinationIDs: []string{"opencode"}, ItemIDs: []string{"set:reference", "skill:review"}, Inputs: map[string]any{"project": "INVALID", "enabled": false}}
	out, err := svc.ApplyProfile(ctx, q)
	if err != nil || len(out.Changes) != 3 {
		t.Fatalf("apply: %+v %v", out, err)
	}
	for _, name := range []string{"guide", "review"} {
		data, err := os.ReadFile(filepath.Join(home, ".config", "opencode", "skills", name, "SKILL.md"))
		if err != nil || !strings.Contains(string(data), "example-project") {
			t.Fatalf("rendered %s: %s %v", name, data, err)
		}
	}
	snapshot, err := svc.ProfileSnapshot(ctx, ref.CapabilityID)
	if err != nil {
		t.Fatal(err)
	}
	row := snapshot.Profiles[0]
	if row.ConfigStatus != "configured" || len(row.Components) != 3 || len(row.MCPs) != 1 || row.MCPs[0].Status != "running" {
		t.Fatalf("actual snapshot: %+v", row)
	}
	for _, c := range row.Components {
		if c.Status != "installed" {
			t.Fatalf("not observed: %+v", c)
		}
	}
	// Deselect the independent review skill, keeping linked guide + MCP together.
	q.ItemIDs = []string{"set:reference"}
	if _, err := svc.ApplyProfile(ctx, q); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, ".config", "opencode", "skills", "review")); !os.IsNotExist(err) {
		t.Fatalf("deselected skill remains: %v", err)
	}
	// Unrelated user config/skills survive removal.
	unrelated := filepath.Join(home, ".config", "opencode", "skills", "other")
	os.MkdirAll(unrelated, 0700)
	os.WriteFile(filepath.Join(unrelated, "SKILL.md"), []byte("untouched"), 0600)
	if _, err := svc.RemoveProfile(ctx, app.ProfileRequest{Ref: ref}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "environments", "company-guidance", "ota.toml")); err != nil {
		t.Fatalf("deleting the instance removed the pack-authored environment TOML: %v", err)
	}
	if _, err := os.Stat(filepath.Join(unrelated, "SKILL.md")); err != nil {
		t.Fatal("unrelated skill removed:", err)
	}
	snapshot, err = svc.ProfileSnapshot(ctx, ref.CapabilityID)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Profiles[0].MCPs[0].Status != "stopped" {
		t.Fatalf("runtime removal: %+v", snapshot.Profiles[0])
	}
	// Local profiles have editable inputs, unlike these pack-fixed project names.
	q.Ref.Name = "local"
	if err := svc.CreateProfile(ctx, q.Ref); err != nil {
		t.Fatal(err)
	}
	q.Inputs = map[string]any{"project": "BAD VALUE", "enabled": false}
	prior := len(rt.instances)
	if _, err := svc.ApplyProfile(ctx, q); err == nil || !strings.Contains(err.Error(), "BAD VALUE") || len(rt.instances) != prior {
		t.Fatalf("regex acceptance: %v", err)
	}
	q.Inputs = map[string]any{"project": "local-team", "enabled": false}
	q.SkillsOnly = true
	if _, err := svc.ApplyProfile(ctx, q); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(pack.ProfileRoot, ref.CapabilityID, "local.toml")); !os.IsNotExist(err) {
		t.Fatal("wrote pack profile")
	}
}

func TestStartingMCPRefreshesExistingAgentRegistrationToActualRuntimeURL(t *testing.T) {
	for _, sourceLineEnding := range []struct {
		name string
		crlf bool
	}{{name: "LF"}, {name: "CRLF", crlf: true}} {
		t.Run(sourceLineEnding.name, func(t *testing.T) {
			testStartingMCPRefreshesExistingAgentRegistrationToActualRuntimeURL(t, sourceLineEnding.crlf)
		})
	}
}

func testStartingMCPRefreshesExistingAgentRegistrationToActualRuntimeURL(t *testing.T, crlf bool) {
	ctx := context.Background()
	root := copyCapabilityPackTree(t, "../../examples/capability-pack")
	packagePath := filepath.Join(root, "vendor", "neutral-tools", "guidance", "package.toml")
	manifest, err := os.ReadFile(packagePath)
	if err != nil {
		t.Fatal(err)
	}
	// Normalize the source first so either checkout line ending works. The CRLF
	// subtest models Windows while avoiding a second conversion of existing CRLF.
	manifestText := strings.ReplaceAll(string(manifest), "\r\n", "\n")
	if crlf {
		manifestText = strings.ReplaceAll(manifestText, "\n", "\r\n")
	}
	manifestText = strings.ReplaceAll(manifestText, "\r\n", "\n")
	manifestText = strings.Replace(manifestText, "[mcp]\n", "[[inputs]]\nname = \"local_port\"\nlabel = \"Local port\"\ntype = \"integer\"\nrequired = true\ndefault = 18871\n[mcp]\n", 1)
	manifestText = strings.Replace(manifestText, "container_port = 8080", "container_port = 8080\nhost_port_input = \"local_port\"", 1)
	manifestText = strings.Replace(manifestText, "fields = [\"project\", \"enabled\"]", "fields = [\"project\", \"enabled\", \"local_port\"]", 1)
	if err := os.WriteFile(packagePath, []byte(manifestText), 0600); err != nil {
		t.Fatal(err)
	}
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	pack, err := config.DiscoverPack(root, filepath.Join(root, "aact.toml"), "", store.Root())
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	otherHome := t.TempDir()
	probe := agents.DiscoveryProbe{Home: home, GOOS: "linux", Getenv: func(string) string { return "" }, LookPath: func(name string) (string, error) {
		if name == "opencode" {
			return "injected-detection-evidence", nil
		}
		return "", fmt.Errorf("not installed")
	}}
	runtime := &rotatingRuntime{store: store}
	svc := app.New(pack.LegacySource(), store, app.Options{Runtime: runtime, DiscoveryProbe: &probe, AgentScopes: map[string]agents.Scope{"opencode": {ID: "opencode", Home: home, ExplicitHome: true}}})
	ref := config.InstanceRef{PackID: pack.ID, CapabilityID: "company-guidance", Name: "ota"}
	initial, err := svc.ApplyInstance(ctx, app.InstanceRequest{Ref: ref, DestinationIDs: []string{"opencode"}, ItemIDs: []string{"set:reference"}, Inputs: map[string]any{"project": "example-project", "enabled": false, "local_port": 18871}})
	if err != nil {
		t.Fatalf("initial apply: %+v %v", initial, err)
	}
	configPath := filepath.Join(home, ".config", "opencode", "opencode.jsonc")
	readRegistration := func() string {
		t.Helper()
		data, err := os.ReadFile(configPath)
		if err != nil {
			rows, _ := store.Installations()
			t.Fatalf("read agent config: %v; apply=%+v; rows=%+v", err, initial, rows)
		}
		var document struct {
			MCP map[string]struct {
				URL string `json:"url"`
			} `json:"mcp"`
		}
		if err := json.Unmarshal(data, &document); err != nil {
			t.Fatal(err)
		}
		for _, registration := range document.MCP {
			return registration.URL
		}
		return ""
	}
	if got := readRegistration(); got != "http://127.0.0.1:42001/mcp" {
		t.Fatalf("initial registration URL = %q", got)
	}
	otherProbe := probe
	otherProbe.Home = otherHome
	otherSvc := app.New(pack.LegacySource(), store, app.Options{Runtime: runtime, DiscoveryProbe: &otherProbe, AgentScopes: map[string]agents.Scope{"opencode": {ID: "opencode", Home: otherHome, ExplicitHome: true}}})
	_, err = otherSvc.ApplyInstance(ctx, app.InstanceRequest{Ref: ref, InstallOnly: true, DestinationIDs: []string{"opencode"}, ItemIDs: []string{"set:reference"}, Inputs: map[string]any{"project": "example-project", "enabled": false, "local_port": 18871}})
	if err != nil {
		t.Fatalf("install second isolated agent destination: %v", err)
	}
	otherConfigPath := filepath.Join(otherHome, ".config", "opencode", "opencode.jsonc")
	readOtherRegistration := func() string {
		t.Helper()
		data, err := os.ReadFile(otherConfigPath)
		if err != nil {
			t.Fatal(err)
		}
		var document struct {
			MCP map[string]struct {
				URL string `json:"url"`
			} `json:"mcp"`
		}
		if err := json.Unmarshal(data, &document); err != nil {
			t.Fatal(err)
		}
		for _, registration := range document.MCP {
			return registration.URL
		}
		return ""
	}
	if got := readOtherRegistration(); got != "http://127.0.0.1:42001/mcp" {
		t.Fatalf("second destination initial registration URL = %q", got)
	}
	if _, err := otherSvc.RunInstanceMCP(ctx, "start", app.InstanceRequest{Ref: ref}, "reference-api"); err != nil {
		t.Fatalf("restart MCP: %v", err)
	}
	if got := readRegistration(); got != "http://127.0.0.1:42002/mcp" {
		t.Fatalf("registration after restart = %q, want actual runtime endpoint http://127.0.0.1:42002/mcp", got)
	}
	if got := readOtherRegistration(); got != "http://127.0.0.1:42002/mcp" {
		t.Fatalf("second destination registration after restart = %q, want actual runtime endpoint http://127.0.0.1:42002/mcp", got)
	}
	rows, err := store.Installations()
	if err != nil {
		t.Fatal(err)
	}
	seenDestinations := map[string]bool{}
	for _, row := range rows {
		if row.Component == "mcp" && row.AgentID == "opencode" {
			if row.URL != "http://127.0.0.1:42002/mcp" {
				t.Fatalf("registration ledger URL = %q", row.URL)
			}
			if row.Destination == "" {
				t.Fatalf("registration destination missing: %+v", row)
			}
			seenDestinations[row.Destination] = true
		}
	}
	if len(seenDestinations) != 2 {
		t.Fatalf("refreshed ledger destinations = %v, want both isolated agent homes", seenDestinations)
	}
}

func TestInstallOnlyExternalMCPRegistrationDoesNotRequireRuntimeInventory(t *testing.T) {
	ctx := context.Background()
	root := copyCapabilityPackTree(t, "../../examples/capability-pack")
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	pack, err := config.DiscoverPack(root, filepath.Join(root, "aact.toml"), "", store.Root())
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	probe := agents.DiscoveryProbe{Home: home, GOOS: "linux", Getenv: func(string) string { return "" }, LookPath: func(name string) (string, error) {
		if name == "opencode" {
			return "injected-detection-evidence", nil
		}
		return "", fmt.Errorf("not installed")
	}}
	runtime := &failingListRuntime{}
	svc := app.New(pack.LegacySource(), store, app.Options{Runtime: runtime, DiscoveryProbe: &probe, AgentScopes: map[string]agents.Scope{"opencode": {ID: "opencode", Home: home, ExplicitHome: true}}})
	ref := config.InstanceRef{PackID: pack.ID, CapabilityID: "company-guidance", Name: "ota"}
	_, err = svc.ApplyInstance(ctx, app.InstanceRequest{Ref: ref, InstallOnly: true, DestinationIDs: []string{"opencode"}, ItemIDs: []string{"set:reference"}, Inputs: map[string]any{"project": "example-project", "enabled": false}, ExternalURLs: map[string]string{"reference-api": "https://mcp.example.test/mcp"}})
	if err != nil {
		t.Fatalf("install external MCP registration: %v", err)
	}
	rows, err := store.Installations()
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.Component == "mcp" {
			if row.URL != "https://mcp.example.test/mcp" || !row.ExternalRegistration {
				t.Fatalf("external registration was not preserved: %+v", row)
			}
			return
		}
	}
	t.Fatal("external MCP registration was not recorded")
}

func TestTUIOffersGenericBrowserLoginAndShowsViewerURL(t *testing.T) {
	model, _ := browserLoginTUIWorkspace(t, `["sh", "-c", "printf '{}'"]`, false)
	if view := ansi.Strip(model.View().Content); !strings.Contains(view, "Log in to reference-api") || !strings.Contains(view, "Authenticate reference-api") {
		t.Fatalf("TUI did not show both generic browser login and pack authentication actions:\n%s", view)
	}
	model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyRight})
	model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	model, cmd := model.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if cmd == nil {
		t.Fatalf("activating the visible login action did not produce a UI event:\n%s", ansi.Strip(model.View().Content))
	}
	model, cmd = model.Update(cmd())
	if cmd == nil {
		t.Fatal("the login UI event did not invoke the backend")
	}
	model, _ = model.Update(cmd())
	if view := ansi.Strip(model.View().Content); !strings.Contains(view, "http://localhost:49001") {
		t.Fatalf("TUI did not show the helper viewer URL:\n%s", view)
	}
}

func TestTUIInvokesHostAuthenticationWhenBrowserMCPIsStopped(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "host-auth-invoked")
	helperSource := filepath.Join(t.TempDir(), "host_auth.go")
	if err := os.WriteFile(helperSource, []byte(fmt.Sprintf("package main\nimport (\"fmt\"; \"os\")\nfunc main() { if err := os.WriteFile(%q, []byte(\"invoked\"), 0600); err != nil { panic(err) }; fmt.Println(\"{}\") }\n", marker)), 0600); err != nil {
		t.Fatal(err)
	}
	goCommand, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	command := fmt.Sprintf("[%q, %q, %q]", goCommand, "run", helperSource)
	model, _ := browserLoginTUIWorkspace(t, command, true)
	if view := ansi.Strip(model.View().Content); !strings.Contains(view, "Log in to reference-api") || !strings.Contains(view, "Authenticate reference-api") {
		t.Fatalf("TUI did not expose both login actions for the stopped MCP:\n%s", view)
	}
	model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyRight})
	model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	model, cmd := model.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if cmd == nil {
		t.Fatalf("activating host authentication did not produce a UI event:\n%s", ansi.Strip(model.View().Content))
	}
	model, cmd = model.Update(cmd())
	if cmd == nil {
		t.Fatal("host authentication UI event did not invoke the backend")
	}
	model, _ = model.Update(cmd())
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("host authentication command was not invoked while MCP was stopped: %v\n%s", err, ansi.Strip(model.View().Content))
	}
}

func TestTUILoginStartsStoppedConditionalBrowserMCP(t *testing.T) {
	model, runtime := browserLoginTUIWorkspace(t, `["sh", "-c", "printf '{}' "]`, true, true)
	model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyRight})
	model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	model, cmd := model.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if cmd == nil {
		t.Fatalf("conditional browser login was unavailable for stopped MCP:\n%s", ansi.Strip(model.View().Content))
	}
	model, cmd = model.Update(cmd())
	if cmd == nil {
		t.Fatal("login action did not invoke the backend")
	}
	model, _ = model.Update(cmd())
	instances, err := runtime.List(context.Background())
	if err != nil || len(instances) != 1 || instances[0].Status != "running" {
		t.Fatalf("login did not start the conditional browser MCP: %+v %v", instances, err)
	}
}

type savedViewerAttention struct{}

func (savedViewerAttention) Error() string     { return "browser authentication needs attention" }
func (savedViewerAttention) InputsSaved() bool { return true }
func (savedViewerAttention) ViewerURL() string { return "http://localhost:19771" }

type attentionSaveBackend struct{ *app.Service }

func (b attentionSaveBackend) UISaveInputs(ctx context.Context, q viewmodel.SetupInstallRequest) error {
	if err := b.Service.UISaveInputs(ctx, q); err != nil {
		return err
	}
	return savedViewerAttention{}
}

func TestTUISavedBrowserAttentionShowsViewer(t *testing.T) {
	model, _ := browserLoginTUIWorkspaceWithBackend(t, `["sh", "-c", "printf '{}' "]`, false, func(s *app.Service) tui.Backend { return attentionSaveBackend{s} })
	model, _ = model.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyUp})
	model, cmd := model.Update(tea.KeyPressMsg{Code: 's', Mod: tea.ModCtrl})
	for i := 0; i < 4 && cmd != nil; i++ {
		model, cmd = model.Update(cmd())
	}
	view := ansi.Strip(model.View().Content)
	if !strings.Contains(view, "http://localhost:19771") || !strings.Contains(view, "Saved: yes") {
		t.Fatalf("saved browser attention did not show the viewer and saved state:\n%s", view)
	}
	model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	view = ansi.Strip(model.View().Content)
	if !strings.Contains(view, "Inputs: Saved") || strings.Contains(view, "Save changed inputs first") {
		t.Fatalf("saved input state was not retained after browser attention:\n%s", view)
	}
}

func browserLoginTUIWorkspace(t *testing.T, authenticateCommand string, stopped bool, conditional ...bool) (tea.Model, *rotatingRuntime) {
	return browserLoginTUIWorkspaceWithBackend(t, authenticateCommand, stopped, nil, conditional...)
}

func browserLoginTUIWorkspaceWithBackend(t *testing.T, authenticateCommand string, stopped bool, wrap func(*app.Service) tui.Backend, conditional ...bool) (tea.Model, *rotatingRuntime) {
	t.Helper()
	root := copyCapabilityPackTree(t, "../../examples/capability-pack")
	packagePath := filepath.Join(root, "vendor", "neutral-tools", "guidance", "package.toml")
	manifest, err := os.ReadFile(packagePath)
	if err != nil {
		t.Fatal(err)
	}
	manifestText := strings.Replace(string(manifest), "[[ui.sections]]", "[[inputs]]\nname = \"browser_volume\"\nlabel = \"Browser profile volume\"\ntype = \"string\"\nrequired = true\ndefault = \"aact-login-fixture\"\n[[ui.sections]]", 1)
	manifestText = strings.Replace(manifestText, "fields = [\"project\", \"enabled\"]", "fields = [\"project\", \"enabled\", \"browser_volume\"]", 1)
	manifestText = strings.Replace(manifestText, "endpoint_path = \"/mcp\"", "endpoint_path = \"/mcp\"\n[mcp.browser_controller]\nprofile_volume_input = \"browser_volume\"\nstartup_url = \"https://example.test\"", 1)
	if len(conditional) > 0 && conditional[0] {
		manifestText = strings.Replace(manifestText, "[mcp.browser_controller]\n", "[mcp.browser_controller]\nwhen = { enabled = false }\n", 1)
	}
	manifestText += "\n[mcp.actions.authenticate]\ncommand = " + authenticateCommand + "\n"
	if err := os.WriteFile(packagePath, []byte(manifestText), 0600); err != nil {
		t.Fatal(err)
	}
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	pack, err := config.DiscoverPack(root, filepath.Join(root, "aact.toml"), "", store.Root())
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	probe := agents.DiscoveryProbe{Home: home, GOOS: "linux", Getenv: func(string) string { return "" }, LookPath: func(name string) (string, error) {
		if name == "opencode" {
			return "injected-detection-evidence", nil
		}
		return "", fmt.Errorf("not installed")
	}}
	runtime := &rotatingRuntime{store: store, instances: []mcp.Instance{{Key: fixtureRuntimeKey(t, store, pack.ID, "company-guidance", "ota", "reference-api"), ID: "synthetic-runtime", Name: "reference-api", Status: "running", Ownership: "local", URL: "http://127.0.0.1:18871/mcp"}}}
	svc := app.New(pack.LegacySource(), store, app.Options{Runtime: runtime, DiscoveryProbe: &probe, AgentScopes: map[string]agents.Scope{"opencode": {ID: "opencode", Home: home, ExplicitHome: true}}})
	if _, err := svc.ApplyInstance(context.Background(), app.InstanceRequest{Ref: config.InstanceRef{PackID: pack.ID, CapabilityID: "company-guidance", Name: "ota"}, DestinationIDs: []string{"opencode"}, ItemIDs: []string{"set:reference"}, Inputs: map[string]any{"project": "example-project", "enabled": false, "browser_volume": "aact-login-fixture"}}); err != nil {
		t.Fatalf("prepare an installed running instance for the TUI login action: %v", err)
	}
	if stopped {
		// Model the public runtime observation after the MCP was stopped.
		runtime.instances[0].Status = "stopped"
	}
	var backend tui.Backend = svc
	if wrap != nil {
		backend = wrap(svc)
	}
	model := tui.New(backend)
	cmd := model.Init()
	if cmd == nil {
		t.Fatal("TUI did not load its initial catalog")
	}
	model, _ = model.Update(cmd())
	model, _ = model.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
	model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	model, cmd = model.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("opening the selected Capability Instance did not request its workspace")
	}
	model, _ = model.Update(cmd())
	model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	return model, runtime
}

func copyCapabilityPackTree(t *testing.T, sourceRoot string) string {
	t.Helper()
	destinationRoot := filepath.Join(t.TempDir(), "capability-pack")
	err := filepath.WalkDir(sourceRoot, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		relative, err := filepath.Rel(sourceRoot, path)
		if err != nil {
			return err
		}
		destination := filepath.Join(destinationRoot, relative)
		if entry.IsDir() {
			return os.MkdirAll(destination, 0700)
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(target, destination)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(destination, data, info.Mode().Perm())
	})
	if err != nil {
		t.Fatalf("copy capability pack to isolated test tree: %v", err)
	}
	return destinationRoot
}

func TestSetupStartedMCPRemainsManageableFromAnotherPack(t *testing.T) {
	ctx := context.Background()
	source, err := filepath.Abs("../../examples/capability-pack")
	if err != nil {
		t.Fatal(err)
	}
	root := copyCapabilityPackTree(t, source)
	path := filepath.Join(root, "vendor", "neutral-tools", "guidance", "package.toml")
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Exercise Windows-style checkouts on every platform.
	contents = []byte(strings.ReplaceAll(strings.ReplaceAll(string(contents), "\r\n", "\n"), "\n", "\r\n"))
	manifestText := strings.ReplaceAll(string(contents), "\r\n", "\n")
	manifest := strings.Replace(manifestText, "[mcp]\n", "[[inputs]]\nname = \"local_port\"\nlabel = \"Local port\"\ntype = \"integer\"\nrequired = true\ndefault = 18871\n[mcp]\n", 1)
	manifest = strings.Replace(manifest, "container_port = 8080", "container_port = 8080\nhost_port_input = \"local_port\"", 1)
	manifest = strings.Replace(manifest, "fields = [\"project\", \"enabled\"]", "fields = [\"project\", \"enabled\", \"local_port\"]", 1)
	if err = os.WriteFile(path, []byte(manifest), 0600); err != nil {
		t.Fatal(err)
	}
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	pack, err := config.DiscoverPack(root, filepath.Join(root, "aact.toml"), "", store.Root())
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	probe := agents.DiscoveryProbe{Home: home, GOOS: "linux", Getenv: func(string) string { return "" }, LookPath: func(name string) (string, error) {
		if name == "opencode" {
			return "fixture", nil
		}
		return "", fmt.Errorf("not installed")
	}}
	rt := &rotatingRuntime{store: store}
	opts := app.Options{Runtime: rt, DiscoveryProbe: &probe, AgentScopes: map[string]agents.Scope{"opencode": {ID: "opencode", Home: home, ExplicitHome: true}}}
	svc := app.New(pack.LegacySource(), store, opts)
	ref := config.InstanceRef{PackID: pack.ID, CapabilityID: "company-guidance", Name: "ota"}
	if _, err = svc.ApplyInstance(ctx, app.InstanceRequest{Ref: ref, DestinationIDs: []string{"opencode"}, ItemIDs: []string{"set:reference"}, Inputs: map[string]any{"project": "example-project", "enabled": false, "local_port": 18871}}); err != nil {
		t.Fatal(err)
	}
	other := app.New(config.Source{ID: "another-pack"}, store, opts)
	if _, err = other.UIRun(ctx, "start", pack.ID, ref.CapabilityID, ref.Name, "", "", ""); err != nil {
		t.Fatalf("setup-started instance is not manageable from another Pack: %v", err)
	}
}

type imageObservingRuntime struct {
	*integratedRuntime
	image string
}

func (r *imageObservingRuntime) Start(ctx context.Context, key state.Key, spec mcp.RunSpec) (mcp.Instance, error) {
	r.image = spec.Image
	return r.integratedRuntime.Start(ctx, key, spec)
}

func TestUpgradeUsesNewBundledPackageForRememberedPack(t *testing.T) {
	ctx := context.Background()
	oldBundle := t.TempDir()
	newBundle := t.TempDir()
	instances := t.TempDir()
	manifest := func(image string) string {
		return "schema_version = 1\nid = \"fixture\"\nname = \"Fixture\"\n[[inputs]]\nname = \"local_port\"\ntype = \"integer\"\ndefault = 18871\n[mcp]\nname = \"fixture\"\nruntime = \"docker\"\nimage = \"" + image + "\"\ntransport = \"streamable-http\"\ncontainer_port = 8080\nhost_port_input = \"local_port\"\nendpoint_path = \"/mcp\"\n"
	}
	for _, item := range []struct{ root, image string }{{oldBundle, "example/fixture:old"}, {newBundle, "example/fixture:new"}} {
		d := filepath.Join(item.root, "fixture")
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "package.toml"), []byte(manifest(item.image)), 0600); err != nil {
			t.Fatal(err)
		}
	}
	pkg, err := catalog.Load(filepath.Join(oldBundle, "fixture"))
	if err != nil {
		t.Fatal(err)
	}
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	key := fixtureTargetKey(t, store, "bundled-fixture", "fixture", "one")
	if err = store.RecordInstance(state.InstanceRecord{Key: key, Name: "one", Local: true}); err != nil {
		t.Fatal(err)
	}
	source := config.Source{ID: key.Source, Root: oldBundle, InstanceRoot: instances, EnvironmentRoot: instances, ProfileRoot: instances, Catalog: []catalog.Package{pkg}}
	rt := &imageObservingRuntime{integratedRuntime: &integratedRuntime{store: store}}
	old := app.New(source, store, app.Options{Runtime: rt, BundledRoot: oldBundle})
	if _, err = old.RunInstanceMCP(ctx, "start", app.InstanceRequest{Ref: config.InstanceRef{PackID: key.Source, CapabilityID: key.Package, Name: key.Target}}, ""); err != nil {
		t.Fatal(err)
	}
	captured, err := rt.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	current := app.New(config.Source{ID: "other-pack"}, store, app.Options{Runtime: rt, BundledRoot: newBundle})
	if err = current.RestartRunningAfterUpgrade(ctx, captured, nil); err != nil {
		t.Fatal(err)
	}
	if rt.image != "example/fixture:new" {
		t.Fatalf("upgrade started remembered bundled MCP using %q; want new release image", rt.image)
	}
}

func TestUpgradeReportsRunningReplacementWhenAgentRefreshFails(t *testing.T) {
	ctx := context.Background()
	root, err := filepath.Abs("../../examples/capability-pack")
	if err != nil {
		t.Fatal(err)
	}
	root = copyCapabilityPackTree(t, root)
	packagePath := filepath.Join(root, "vendor", "neutral-tools", "guidance", "package.toml")
	contents, err := os.ReadFile(packagePath)
	if err != nil {
		t.Fatal(err)
	}
	// Exercise Windows-style checkouts on every platform.
	contents = []byte(strings.ReplaceAll(strings.ReplaceAll(string(contents), "\r\n", "\n"), "\n", "\r\n"))
	manifestText := strings.ReplaceAll(string(contents), "\r\n", "\n")
	manifest := strings.Replace(manifestText, "[mcp]\n", "[[inputs]]\nname = \"local_port\"\nlabel = \"Local port\"\ntype = \"integer\"\nrequired = true\ndefault = 18871\n[mcp]\n", 1)
	manifest = strings.Replace(manifest, "container_port = 8080", "container_port = 8080\nhost_port_input = \"local_port\"", 1)
	manifest = strings.Replace(manifest, "fields = [\"project\", \"enabled\"]", "fields = [\"project\", \"enabled\", \"local_port\"]", 1)
	if err = os.WriteFile(packagePath, []byte(manifest), 0600); err != nil {
		t.Fatal(err)
	}
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	pack, err := config.DiscoverPack(root, filepath.Join(root, "aact.toml"), "", store.Root())
	if err != nil {
		t.Fatal(err)
	}
	rt := &rotatingRuntime{store: store}
	svc := app.New(pack.LegacySource(), store, app.Options{Runtime: rt})
	ref := config.InstanceRef{PackID: pack.ID, CapabilityID: "company-guidance", Name: "ota"}
	if _, err = svc.RunInstanceMCP(ctx, "start", app.InstanceRequest{Ref: ref, Inputs: map[string]any{"local_port": 18871}}, ""); err != nil {
		t.Fatal(err)
	}
	captured, err := rt.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	key := captured[0].Key
	if err = store.Record(state.Installation{Key: key, AgentID: "missing-test-agent", Component: "mcp", Destination: filepath.Join(t.TempDir(), "config"), URL: captured[0].URL}); err != nil {
		t.Fatal(err)
	}
	var reported error
	err = svc.RestartRunningAfterUpgrade(ctx, captured, func(_ mcp.Instance, e error) { reported = e })
	if err == nil || reported == nil || !strings.Contains(reported.Error(), "replacement is running") {
		t.Fatalf("running replacement was not distinguished from failed replacement: reported=%v error=%v", reported, err)
	}
}
