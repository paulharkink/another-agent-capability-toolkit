package integration_test

import (
	"context"
	"fmt"

	"path/filepath"
	"strings"
	"sync"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/app"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/catalog"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/config"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/state"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/tui"
)

func TestSkillOnlyCapabilityAllowsOneInstance(t *testing.T) {
	root := t.TempDir()
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p := catalog.Package{ID: "single", Name: "Single", Dir: root, Skill: &catalog.Skill{Name: "single"}, Inputs: []catalog.Input{{Name: "option", Type: "string"}}}
	svc := app.New(config.Pack{ID: "fixture", Root: root, ProfileRoot: filepath.Join(root, "environments"), Catalog: []catalog.Package{p}}.LegacySource(), store, app.Options{})
	ctx := context.Background()
	ref := config.InstanceRef{PackID: "fixture", CapabilityID: "single", Name: "first"}
	if err := svc.CreateInstance(ctx, ref); err != nil {
		t.Fatalf("create first instance: %v", err)
	}
	ref.Name = "second"
	if err := svc.CreateInstance(ctx, ref); err == nil {
		t.Fatal("created a second skill-only instance")
	}
	records, err := store.Instances()
	if err != nil {
		t.Fatal(err)
	}
	key, err := store.LocalInstanceKey("fixture", "single", "first")
	if err != nil {
		t.Fatal(err)
	}
	firstTarget := key
	firstTarget.Target = "first"
	want := map[state.Key]bool{key: true, firstTarget: true}
	for _, record := range records {
		if !want[record.Key] || record.Name != "first" {
			t.Fatalf("unexpected instance record: %+v", record)
		}
		delete(want, record.Key)
	}
	if len(want) != 0 {
		t.Fatalf("existing instance was changed: %+v", records)
	}
	model := tui.New(svc)
	command := model.Init()
	model, _ = model.Update(command())
	model, _ = model.Update(tea.WindowSizeMsg{Width: 140, Height: 45})
	view := ansi.Strip(model.View().Content)
	if strings.Contains(view, "Create instance") {
		t.Fatalf("TUI offers another instance after one exists:\n%s", view)
	}
}

func TestConcurrentSkillOnlyCreationAllowsOneInstance(t *testing.T) {
	root := t.TempDir()
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p := catalog.Package{ID: "single", Name: "Single", Dir: root, Skill: &catalog.Skill{Name: "single"}, Inputs: []catalog.Input{{Name: "option", Type: "string"}}}
	svc := app.New(config.Pack{ID: "fixture", Root: root, ProfileRoot: filepath.Join(root, "environments"), Catalog: []catalog.Package{p}}.LegacySource(), store, app.Options{})
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for _, name := range []string{"first", "second"} {
		wg.Add(1)
		go func(name string) {
			defer wg.Done()
			results <- svc.CreateInstance(context.Background(), config.InstanceRef{PackID: "fixture", CapabilityID: "single", Name: name})
		}(name)
	}
	wg.Wait()
	close(results)
	successes := 0
	for err := range results {
		if err == nil {
			successes++
		}
	}
	if successes != 1 {
		t.Fatalf("created %d instances concurrently, want one", successes)
	}
}

func TestSkillOnlySharedInstanceAllowsMultipleTargets(t *testing.T) {
	for _, withInputs := range []bool{false, true} {
		t.Run(fmt.Sprintf("with_inputs_%t", withInputs), func(t *testing.T) {
			root := t.TempDir()
			store, err := state.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			p := catalog.Package{ID: "shared", Name: "Shared", Dir: root, Skill: &catalog.Skill{Name: "shared"}, Instances: &catalog.Instances{Mapping: "shared"}, Inputs: []catalog.Input{{Name: "option", Type: "string", Scope: "target"}}}
			if !withInputs {
				p.Inputs = nil
			}
			svc := app.New(config.Pack{ID: "fixture", Root: root, ProfileRoot: filepath.Join(root, "environments"), Catalog: []catalog.Package{p}}.LegacySource(), store, app.Options{})
			ctx := context.Background()
			if err := svc.CreateSharedInstance(ctx, "shared"); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"first", "second"} {
				if err := svc.CreateInstance(ctx, config.InstanceRef{PackID: "fixture", CapabilityID: "shared", Name: name}); err != nil {
					t.Fatalf("create target %s: %v", name, err)
				}
			}
			if err := svc.CreateSharedInstance(ctx, "shared"); err == nil {
				t.Fatal("created a second shared instance")
			}
			snapshot, err := svc.InstanceSnapshot(ctx, "shared")
			if err != nil {
				t.Fatal(err)
			}
			if len(snapshot.ManagedInstances) != 1 || len(snapshot.ManagedInstances[0].Targets) != 2 {
				t.Fatalf("shared targets missing: %+v", snapshot.ManagedInstances)
			}
		})
	}
}

func TestExistingSkillOnlyInstancesRemainAvailable(t *testing.T) {
	root := t.TempDir()
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p := catalog.Package{ID: "single", Name: "Single", Dir: root, Skill: &catalog.Skill{Name: "single"}, Inputs: []catalog.Input{{Name: "option", Type: "string"}}}
	for _, name := range []string{"existing-a", "existing-b"} {
		key := fixtureTargetKey(t, store, "fixture", "single", name)
		if err := store.RecordInstance(state.InstanceRecord{Key: key, Name: name, Local: true}); err != nil {
			t.Fatal(err)
		}
	}
	svc := app.New(config.Pack{ID: "fixture", Root: root, ProfileRoot: filepath.Join(root, "environments"), Catalog: []catalog.Package{p}}.LegacySource(), store, app.Options{Runtime: &integratedRuntime{store: store}})
	snapshot, err := svc.InstanceSnapshot(context.Background(), "single")
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.ManagedInstances) != 2 {
		t.Fatalf("existing instances missing from snapshot: %+v", snapshot.ManagedInstances)
	}
	if err := svc.UICreateInstance(context.Background(), config.InstanceRef{PackID: "fixture", CapabilityID: "single", Name: "third"}); err == nil {
		t.Fatal("TUI creation accepted a third instance")
	}
	records, err := store.Instances()
	if err != nil || len(records) != 2 {
		t.Fatalf("existing records changed: %+v %v", records, err)
	}
}

func TestMCPEnabledCapabilityStillAllowsMultipleInstances(t *testing.T) {
	root := t.TempDir()
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p := catalog.Package{ID: "mixed", Name: "Mixed", Dir: root, Skill: &catalog.Skill{Name: "mixed"}, MCP: &catalog.MCP{Name: "service"}, Inputs: []catalog.Input{{Name: "option", Type: "string"}}}
	svc := app.New(config.Pack{ID: "fixture", Root: root, ProfileRoot: filepath.Join(root, "environments"), Catalog: []catalog.Package{p}}.LegacySource(), store, app.Options{Runtime: &integratedRuntime{store: store}})
	for _, name := range []string{"first", "second"} {
		if err := svc.CreateInstance(context.Background(), config.InstanceRef{PackID: "fixture", CapabilityID: "mixed", Name: name}); err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
	}
}
