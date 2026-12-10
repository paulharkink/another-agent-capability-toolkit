//go:build !windows

package integration_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/app"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/catalog"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/config"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/forms"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/state"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/tui"
)

func TestSharedTargetSwitchDoesNotDiscardTableDraft(t *testing.T) {
	root := t.TempDir()
	script := filepath.Join(root, "scan.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf '%s\\n' '{\"repositories\":[{\"name\":\"draft-repo\"}]}'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "SKILL.md"), []byte("# Fixture\n"), 0600); err != nil {
		t.Fatal(err)
	}
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p := catalog.Package{SchemaVersion: 2, ID: "fixture", Name: "Fixture", Dir: root, Skill: &catalog.Skill{Name: "fixture"}, Generator: &catalog.Command{Argv: []string{script}}, Instances: &catalog.Instances{Mapping: "shared"}, Inputs: []catalog.Input{{Name: "port", Label: "Port", Type: "integer", Scope: "instance", Default: int64(8765)}, {Name: "address", Label: "Address", Type: "string", Scope: "target"}}, MCP: &catalog.MCP{Name: "service", Runtime: "docker", Image: "fixture", Transport: "streamable-http", ContainerPort: 8080, HostPortInput: "port", EndpointPath: "/mcp"}, UI: &catalog.Presentation{Actions: []catalog.UIAction{{ID: "scan", Label: "Scan", Type: "run_generator", Skill: "fixture"}, {ID: "save", Label: "Save map", Type: "save", Skill: "fixture", PublishSkill: true, GeneratorResult: "current"}}, Tables: []catalog.UITable{{ID: "repos", RowsFrom: "generated.repositories", RowKey: []string{"name"}, Columns: []catalog.UITableColumn{{Field: "name", Label: "Name"}, {Field: "note", Label: "Note", Type: "string", Editable: true}}}}, Sections: []catalog.Section{{ID: "repos", Title: "Repositories", Fields: []string{"port"}, Actions: []string{"scan", "save"}, Tables: []string{"repos"}}}}}
	svc := app.New(config.Pack{ID: "fixture", Root: root, ProfileRoot: filepath.Join(root, "environments"), Catalog: []catalog.Package{p}}.LegacySource(), store, app.Options{Runtime: &integratedRuntime{store: store}})
	ctx := context.Background()
	if err := svc.CreateSharedInstance(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"windows", "wsl"} {
		if err := svc.CreateInstance(ctx, config.InstanceRef{PackID: "fixture", CapabilityID: p.ID, Name: name}); err != nil {
			t.Fatal(err)
		}
	}
	model := tui.New(svc)
	cmd := model.Init()
	model, _ = model.Update(cmd())
	model, _ = model.Update(tea.WindowSizeMsg{Width: 140, Height: 45})
	model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	model, cmd = model.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	for i := 0; i < 6 && cmd != nil; i++ {
		model, cmd = model.Update(cmd())
	}
	model, cmd = model.Update(forms.ActionMsg{ID: "manifest:scan", SectionID: "instance:settings"})
	if cmd == nil {
		t.Fatal("scan action unavailable")
	}
	model, _ = model.Update(cmd())
	if view := ansi.Strip(model.View().Content); !strings.Contains(view, "draft-repo") {
		t.Fatalf("scan result missing:\n%s", view)
	}
	for i := 0; i < 5; i++ {
		model, cmd = model.Update(tea.KeyPressMsg{Code: tea.KeyDown})
		for j := 0; j < 5 && cmd != nil; j++ {
			model, cmd = model.Update(cmd())
		}
		if strings.Contains(ansi.Strip(model.View().Content), "Unsaved changes") {
			break
		}
	}
	view := ansi.Strip(model.View().Content)
	if !strings.Contains(view, "Unsaved changes") || !strings.Contains(view, "Changed: table") {
		t.Fatalf("switching targets silently discarded the table draft:\n%s", view)
	}
	model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	for i := 0; i < 4; i++ {
		if strings.Contains(ansi.Strip(model.View().Content), "> Instance settings") {
			break
		}
		model, cmd = model.Update(tea.KeyPressMsg{Code: tea.KeyUp})
		for j := 0; j < 5 && cmd != nil; j++ {
			model, cmd = model.Update(cmd())
		}
	}
	view = ansi.Strip(model.View().Content)
	if !strings.Contains(view, "draft-repo") {
		t.Fatalf("keeping the draft lost the scan result:\n%s", view)
	}
	for i := 0; i < 5; i++ {
		model, cmd = model.Update(tea.KeyPressMsg{Code: tea.KeyDown})
		for j := 0; j < 5 && cmd != nil; j++ {
			model, cmd = model.Update(cmd())
		}
		if strings.Contains(ansi.Strip(model.View().Content), "Unsaved changes") {
			break
		}
	}
	model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyUp})
	model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyUp})
	model, cmd = model.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	for i := 0; i < 12 && cmd != nil; i++ {
		model, cmd = model.Update(cmd())
	}
	view = ansi.Strip(model.View().Content)
	if strings.Contains(view, "Unsaved changes") || !strings.Contains(view, "> Target: wsl") {
		t.Fatalf("saving before target switch did not open the requested target:\n%s", view)
	}
}
