package integration_test

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/app"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/catalog"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/config"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/mcp"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/state"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/viewmodel"
)

type skillReaderRuntime struct{ specs []mcp.RunSpec }

func (r *skillReaderRuntime) Start(_ context.Context, key state.Key, spec mcp.RunSpec) (mcp.Instance, error) {
	r.specs = append(r.specs, spec)
	return mcp.Instance{Key: key, ID: "fixture", Status: "running", Ownership: "local", URL: "http://127.0.0.1:12345/mcp"}, nil
}
func (*skillReaderRuntime) Stop(context.Context, state.Key) error        { return nil }
func (*skillReaderRuntime) List(context.Context) ([]mcp.Instance, error) { return nil, nil }
func (*skillReaderRuntime) Logs(context.Context, state.Key) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("")), nil
}

func TestSkillReaderUsesSavedArtifactWithoutAgentOrRescan(t *testing.T) {
	root := t.TempDir()
	producerDir := filepath.Join(root, "producer")
	if err := os.Mkdir(producerDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(producerDir, "skill.mustache"), []byte("# Map\n{{generated.note}}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	producer := catalog.Package{SchemaVersion: 2, ID: "producer", Name: "Producer", Dir: producerDir, Skill: &catalog.Skill{Name: "map"}, Generator: &catalog.Command{Argv: []string{"/generator-must-not-run"}}, Templates: []catalog.Template{{Source: "skill.mustache", Destination: "SKILL.md"}}, Inputs: []catalog.Input{{Name: "option", Type: "string", Scope: "instance"}}}
	consumer := catalog.Package{SchemaVersion: 2, ID: "consumer", Name: "Consumer", Dir: root, Inputs: []catalog.Input{{Name: "port", Type: "integer", Default: int64(14567)}}, MCP: &catalog.MCP{Name: "service", Runtime: "docker", Image: "fixture", Transport: "streamable-http", ContainerPort: 8080, HostPortInput: "port", EndpointPath: "/mcp", SkillReaders: []catalog.SkillReader{{Capability: "producer", Skill: "map", Destination: "/run/maps/local"}}}}
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runtime := &skillReaderRuntime{}
	svc := app.New(config.Pack{ID: "fixture", Root: root, ProfileRoot: filepath.Join(root, "environments"), Catalog: []catalog.Package{producer, consumer}}.LegacySource(), store, app.Options{Runtime: runtime})
	ctx := context.Background()
	pr := config.InstanceRef{PackID: "fixture", CapabilityID: "producer", Name: "main"}
	cr := config.InstanceRef{PackID: "fixture", CapabilityID: "consumer", Name: "main"}
	if err := svc.CreateInstance(ctx, pr); err != nil {
		t.Fatal(err)
	}
	if err := svc.CreateInstance(ctx, cr); err != nil {
		t.Fatal(err)
	}
	start := func() error {
		_, err := svc.RunInstanceMCP(ctx, "start", app.InstanceRequest{Ref: cr}, "service")
		return err
	}
	if err := start(); err == nil {
		t.Fatal("consumer started before its skill reader was saved")
	}
	save := func(note string) {
		t.Helper()
		if err := svc.UISaveInputs(ctx, viewmodel.SetupInstallRequest{SetupRequest: viewmodel.SetupRequest{Ref: pr}, Inputs: map[string]any{"option": "saved"}, Generated: map[string]any{"note": note}, GeneratedSkill: "map", TableEdits: map[string]map[string]map[string]any{}}); err != nil {
			t.Fatal(err)
		}
	}
	save("first saved map")
	if err := start(); err != nil {
		t.Fatal(err)
	}
	if len(runtime.specs) != 1 {
		t.Fatalf("starts=%d", len(runtime.specs))
	}
	var mount mcp.Mount
	for _, m := range runtime.specs[0].Mounts {
		if m.Destination == "/run/maps/local" {
			mount = m
		}
	}
	if !mount.ReadOnly || mount.Source == "" {
		t.Fatalf("reader is not a read-only mount: %+v", mount)
	}
	container := ""
	if os.Getenv("AACT_TEST_DOCKER") == "1" {
		output, err := exec.Command("docker", "run", "--detach", "--rm", "--mount", "type=bind,src="+mount.Source+",dst=/reader,readonly", "alpine:3.23", "sleep", "60").CombinedOutput()
		if err != nil {
			t.Fatalf("start isolated reader fixture: %v: %s", err, output)
		}
		container = strings.TrimSpace(string(output))
		t.Cleanup(func() { _ = exec.Command("docker", "rm", "--force", container).Run() })
		if err := exec.Command("docker", "exec", container, "sh", "-c", "echo denied > /reader/SKILL.md").Run(); err == nil {
			t.Fatal("reader mount allowed a container write")
		}
	}
	data, err := os.ReadFile(filepath.Join(mount.Source, "SKILL.md"))
	if err != nil || !strings.Contains(string(data), "first saved map") {
		t.Fatalf("first artifact %q: %v", data, err)
	}
	save("updated saved map")
	data, err = os.ReadFile(filepath.Join(mount.Source, "SKILL.md"))
	if err != nil || !strings.Contains(string(data), "updated saved map") {
		t.Fatalf("mounted directory did not see updated artifact %q: %v", data, err)
	}
	if container != "" {
		output, err := exec.Command("docker", "exec", container, "cat", "/reader/SKILL.md").CombinedOutput()
		if err != nil || !strings.Contains(string(output), "updated saved map") {
			t.Fatalf("running container saw stale skill %q: %v", output, err)
		}
	}
	if len(runtime.specs) != 1 {
		t.Fatalf("saving restarted runtime: %d", len(runtime.specs))
	}
	legacyKey := state.Key{Source: "fixture", Package: "producer", Target: "older"}
	if err := store.RecordInstance(state.InstanceRecord{Key: legacyKey, Name: "older", Local: true}); err != nil {
		t.Fatal(err)
	}
	if err := start(); err == nil || !strings.Contains(err.Error(), "exactly one") {
		t.Fatalf("ambiguous producer was accepted: %v", err)
	}
	if len(runtime.specs) != 1 {
		t.Fatal("ambiguous producer started a runtime")
	}
	if err := store.RemoveInstance(legacyKey); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RemoveInstance(ctx, app.InstanceRequest{Ref: pr}); err != nil {
		t.Fatal(err)
	}
	if err := svc.CreateInstance(ctx, pr); err != nil {
		t.Fatal(err)
	}
	if err := start(); err == nil {
		t.Fatal("recreated producer exposed a deleted instance's old saved skill")
	}
}

func TestSkillReaderManifestV2(t *testing.T) {
	dir := t.TempDir()
	manifest := "schema_version=2\nid='consumer'\n[mcp]\nname='service'\n[[mcp.skill_readers]]\ncapability='producer'\nskill='map'\ndestination='/run/maps/local'\n"
	file := filepath.Join(dir, "package.toml")
	if err := os.WriteFile(file, []byte(manifest), 0600); err != nil {
		t.Fatal(err)
	}
	p, err := catalog.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if p.MCP == nil || len(p.MCP.SkillReaders) != 1 || p.MCP.SkillReaders[0].Destination != "/run/maps/local" {
		t.Fatalf("skill reader was not parsed: %+v", p.MCP)
	}
	if err := os.WriteFile(file, []byte(strings.Replace(manifest, "schema_version=2", "schema_version=1", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := catalog.Load(dir); err == nil {
		t.Fatal("version 1 accepted a skill reader")
	}
}

func TestSkillReaderAcceptsSavedStaticSkillWithoutAgent(t *testing.T) {
	root := t.TempDir()
	producerDir := filepath.Join(root, "producer")
	if err := os.Mkdir(producerDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(producerDir, "SKILL.md"), []byte("# Static skill\n"), 0600); err != nil {
		t.Fatal(err)
	}
	producer := catalog.Package{SchemaVersion: 2, ID: "producer", Name: "Producer", Dir: producerDir, Skill: &catalog.Skill{Name: "map"}, Inputs: []catalog.Input{{Name: "option", Type: "string", Scope: "instance"}}}
	consumer := catalog.Package{SchemaVersion: 2, ID: "consumer", Name: "Consumer", Dir: root, Inputs: []catalog.Input{{Name: "port", Type: "integer", Default: int64(14567)}}, MCP: &catalog.MCP{Name: "service", Runtime: "docker", Image: "fixture", Transport: "streamable-http", ContainerPort: 8080, HostPortInput: "port", EndpointPath: "/mcp", SkillReaders: []catalog.SkillReader{{Capability: "producer", Skill: "map", Destination: "/run/maps/local"}}}}
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runtime := &skillReaderRuntime{}
	svc := app.New(config.Pack{ID: "fixture", Root: root, ProfileRoot: filepath.Join(root, "environments"), Catalog: []catalog.Package{producer, consumer}}.LegacySource(), store, app.Options{Runtime: runtime})
	ctx := context.Background()
	pr := config.InstanceRef{PackID: "fixture", CapabilityID: "producer", Name: "main"}
	cr := config.InstanceRef{PackID: "fixture", CapabilityID: "consumer", Name: "main"}
	if err := svc.CreateInstance(ctx, pr); err != nil {
		t.Fatal(err)
	}
	if err := svc.CreateInstance(ctx, cr); err != nil {
		t.Fatal(err)
	}
	if err := svc.UISaveInputs(ctx, viewmodel.SetupInstallRequest{SetupRequest: viewmodel.SetupRequest{Ref: pr}, Inputs: map[string]any{"option": "saved"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RunInstanceMCP(ctx, "start", app.InstanceRequest{Ref: cr}, "service"); err != nil {
		t.Fatal(err)
	}
	for _, mount := range runtime.specs[0].Mounts {
		if mount.Destination == "/run/maps/local" {
			data, err := os.ReadFile(filepath.Join(mount.Source, "SKILL.md"))
			if err != nil || string(data) != "# Static skill\n" {
				t.Fatalf("static skill %q: %v", data, err)
			}
			return
		}
	}
	t.Fatal("static skill reader mount missing")
}

func TestSkillReaderAcceptsSavedZeroInputStaticSkill(t *testing.T) {
	root := t.TempDir()
	producerDir := filepath.Join(root, "producer")
	if err := os.Mkdir(producerDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(producerDir, "SKILL.md"), []byte("# Zero input skill\n"), 0600); err != nil {
		t.Fatal(err)
	}
	producer := catalog.Package{SchemaVersion: 2, ID: "producer", Name: "Producer", Dir: producerDir, Skill: &catalog.Skill{Name: "map"}}
	consumer := catalog.Package{SchemaVersion: 2, ID: "consumer", Name: "Consumer", Dir: root, Inputs: []catalog.Input{{Name: "port", Type: "integer", Default: int64(14567)}}, MCP: &catalog.MCP{Name: "service", Runtime: "docker", Image: "fixture", Transport: "streamable-http", ContainerPort: 8080, HostPortInput: "port", EndpointPath: "/mcp", SkillReaders: []catalog.SkillReader{{Capability: "producer", Skill: "map", Destination: "/run/maps/local"}}}}
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runtime := &skillReaderRuntime{}
	svc := app.New(config.Pack{ID: "fixture", Root: root, ProfileRoot: filepath.Join(root, "environments"), Catalog: []catalog.Package{producer, consumer}}.LegacySource(), store, app.Options{Runtime: runtime})
	ctx := context.Background()
	pr := config.InstanceRef{PackID: "fixture", CapabilityID: "producer", Name: "default"}
	cr := config.InstanceRef{PackID: "fixture", CapabilityID: "consumer", Name: "main"}
	if _, err := svc.ApplyInstance(ctx, app.InstanceRequest{Ref: pr}); err != nil {
		t.Fatal(err)
	}
	if err := svc.CreateInstance(ctx, cr); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RunInstanceMCP(ctx, "start", app.InstanceRequest{Ref: cr}, "service"); err != nil {
		t.Fatal(err)
	}
	for _, mount := range runtime.specs[0].Mounts {
		if mount.Destination == "/run/maps/local" {
			data, err := os.ReadFile(filepath.Join(mount.Source, "SKILL.md"))
			if err != nil || string(data) != "# Zero input skill\n" {
				t.Fatalf("static skill %q: %v", data, err)
			}
			return
		}
	}
	t.Fatal("static skill reader mount missing")
}
