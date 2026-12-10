package integration_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

func TestRepoMapGeneratorGroupsWorktrees(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	worktree := filepath.Join(root, "worktree")
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	git("init", "-q", repo)
	git("-C", repo, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-q", "--allow-empty", "-m", "fixture")
	git("-C", repo, "remote", "add", "origin", "https://example.invalid/team/repo.git")
	git("-C", repo, "worktree", "add", "-q", "-b", "fixture-worktree", worktree)
	request, _ := json.Marshal(map[string]any{"protocol_version": 1, "inputs": map[string]any{"scan_roots": []string{root}}})
	cmd := exec.Command("go", "run", "./main/packages/git-repo-map/generators/repo-map", "--grouped")
	cmd.Dir = filepath.Join("..", "..")
	cmd.Stdin = strings.NewReader(string(request))
	output, err := cmd.Output()
	if err != nil {
		t.Fatalf("generator: %v", err)
	}
	var value struct {
		Repositories []struct {
			Host  string   `json:"host"`
			Name  string   `json:"name"`
			Paths []string `json:"paths"`
		} `json:"repositories"`
	}
	if err := json.Unmarshal(output, &value); err != nil {
		t.Fatal(err)
	}
	if len(value.Repositories) != 1 || value.Repositories[0].Host != "example.invalid" || value.Repositories[0].Name != "team/repo" || len(value.Repositories[0].Paths) != 2 {
		t.Fatalf("expected one repository with two checkouts: %s", output)
	}
	legacy := exec.Command("go", "run", "./main/packages/git-repo-map/generators/repo-map")
	legacy.Dir = filepath.Join("..", "..")
	legacy.Stdin = strings.NewReader(string(request))
	legacyOutput, err := legacy.Output()
	if err != nil {
		t.Fatalf("legacy generator: %v", err)
	}
	var flat struct {
		Repositories []struct {
			Path string `json:"path"`
		} `json:"repositories"`
	}
	if err := json.Unmarshal(legacyOutput, &flat); err != nil || len(flat.Repositories) != 2 || flat.Repositories[0].Path == "" {
		t.Fatalf("legacy output changed: %s, %v", legacyOutput, err)
	}
}

func TestRepoMapV2InstallsGroupedSkill(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	worktree := filepath.Join(root, "worktree")
	capDir := filepath.Join(root, "capability")
	agent := filepath.Join(root, "agent")
	stateDir := filepath.Join(root, "state")
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	git("init", "-q", repo)
	git("-C", repo, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-q", "--allow-empty", "-m", "fixture")
	git("-C", repo, "remote", "add", "origin", "https://example.invalid/team/repo.git")
	git("-C", repo, "worktree", "add", "-q", "-b", "fixture-worktree", worktree)
	for _, dir := range []string{capDir, filepath.Join(capDir, "bin"), agent, stateDir} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	projectRoot := filepath.Join("..", "..")
	for _, name := range []string{"package.toml", "SKILL.md.mustache"} {
		data, err := os.ReadFile(filepath.Join(projectRoot, "packages", "git-repo-map", name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(capDir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	binaryName := "repo-map"
	if runtime.GOOS == "windows" {
		binaryName += ".exe"
	}
	helper := exec.Command("go", "build", "-o", filepath.Join(capDir, "bin", binaryName), "./main/packages/git-repo-map/generators/repo-map")
	helper.Dir = projectRoot
	if out, err := helper.CombinedOutput(); err != nil {
		t.Fatalf("build generator: %v: %s", err, out)
	}
	exe := filepath.Join(root, "aact")
	if runtime.GOOS == "windows" {
		exe += ".exe"
	}
	build := exec.Command("go", "build", "-o", exe, "./main/cmd/aact")
	build.Dir = projectRoot
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build aact: %v: %s", err, out)
	}
	t.Cleanup(func() {
		stop := exec.Command(exe, "daemon", "stop")
		stop.Env = append(os.Environ(), "AACT_STATE_DIR="+stateDir, "AACT_VAULT_PASSWORD=fixture")
		if out, err := stop.CombinedOutput(); err != nil {
			t.Errorf("stop isolated daemon: %v: %s", err, out)
		}
	})
	pack := "schema_version = 1\npack_id = 'fixture'\n[[catalog]]\nid = 'git-repo-map'\nsource = './capability'\n"
	if err := os.WriteFile(filepath.Join(root, "aact.toml"), []byte(pack), 0600); err != nil {
		t.Fatal(err)
	}
	command := exec.Command(exe, "install", "git-repo-map", "--config", filepath.Join(root, "aact.toml"), "--state-dir", stateDir, "--agent", "all", "--agent-home", "all="+agent, "--set", "scan_roots="+root, "--skills-only")
	command.Env = append(os.Environ(), "AACT_VAULT_PASSWORD=fixture")
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("install: %v: %s", err, out)
	}
	skill, err := os.ReadFile(filepath.Join(agent, ".agents", "skills", "git-repo-map", "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"example.invalid", "team/repo", repo, worktree, "prefer its combined repository map"} {
		if !strings.Contains(string(skill), want) {
			t.Errorf("installed skill missing %q: %s", want, skill)
		}
	}
	fixtureOutput, err := json.Marshal(map[string]any{"repositories": []any{
		map[string]any{"host": "example.invalid", "name": "team/repo", "paths": []string{repo}, "note": "first|second\nthird"},
		map[string]any{"host": "example.invalid", "name": "team/hidden", "paths": []string{worktree}, "hidden": true},
	}})
	if err != nil {
		t.Fatal(err)
	}
	fakeSource := filepath.Join(root, "fixture-generator.go")
	if err := os.WriteFile(fakeSource, []byte("package main\nimport \"fmt\"\nfunc main(){fmt.Print("+strconv.Quote(string(fixtureOutput))+")}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	fake := exec.Command("go", "build", "-o", filepath.Join(capDir, "bin", binaryName), fakeSource)
	fake.Dir = projectRoot
	if out, err := fake.CombinedOutput(); err != nil {
		t.Fatalf("build fixture generator: %v: %s", err, out)
	}
	command = exec.Command(exe, "install", "git-repo-map", "--config", filepath.Join(root, "aact.toml"), "--state-dir", stateDir, "--agent", "all", "--agent-home", "all="+agent, "--set", "scan_roots="+root, "--skills-only")
	command.Env = append(os.Environ(), "AACT_VAULT_PASSWORD=fixture")
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("install fixture map: %v: %s", err, out)
	}
	skill, err = os.ReadFile(filepath.Join(agent, ".agents", "skills", "git-repo-map", "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(skill), "first&#124;second<br>third") || strings.Contains(string(skill), "team/hidden") {
		t.Fatalf("repo map did not escape the note or omit the hidden entry: %s", skill)
	}
}
