package integration_test

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestPolyrepoCommandsPersistNodeInventory(t *testing.T) {
	stateDir := t.TempDir()
	root := t.TempDir()
	repository := filepath.Join(root, "demo")
	if err := os.Mkdir(repository, 0700); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-q"}, {"remote", "add", "origin", "https://github.com/acme/demo.git"}} {
		command := exec.Command("git", args...)
		command.Dir = repository
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, output)
		}
	}
	command := exec.Command("git", "-C", repository, "-c", "user.name=AACT", "-c", "user.email=aact@example.invalid", "commit", "--allow-empty", "-m", "initial")
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("initial commit: %v\n%s", err, output)
	}
	command = exec.Command("git", "-C", repository, "branch", "-m", "detached@foo")
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("rename branch: %v\n%s", err, output)
	}
	separateGitDirRepo := filepath.Join(root, "separate-git-dir")
	if err := os.Mkdir(separateGitDirRepo, 0700); err != nil {
		t.Fatal(err)
	}
	separateGitDir := filepath.Join(t.TempDir(), "separate-git-metadata")
	command = exec.Command("git", "init", "-q", "--separate-git-dir", separateGitDir)
	command.Dir = separateGitDirRepo
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("init separate git dir: %v\n%s", err, output)
	}
	for _, args := range [][]string{{"remote", "add", "origin", "https://github.com/acme/separate.git"}, {"-c", "user.name=AACT", "-c", "user.email=aact@example.invalid", "commit", "--allow-empty", "-m", "initial"}} {
		command = exec.Command("git", append([]string{"-C", separateGitDirRepo}, args...)...)
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, output)
		}
	}
	detachedMain := filepath.Join(root, "detached-main")
	if err := os.Mkdir(detachedMain, 0700); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-q"}, {"remote", "add", "origin", "https://github.com/acme/detached.git"}} {
		command := exec.Command("git", args...)
		command.Dir = detachedMain
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, output)
		}
	}
	command = exec.Command("git", "-C", detachedMain, "-c", "user.name=AACT", "-c", "user.email=aact@example.invalid", "commit", "--allow-empty", "-m", "initial")
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("detached repo commit: %v\n%s", err, output)
	}
	linked := filepath.Join(root, "detached-main-linked")
	command = exec.Command("git", "-C", detachedMain, "worktree", "add", "-b", "side", linked)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("add linked worktree: %v\n%s", err, output)
	}
	command = exec.Command("git", "-C", detachedMain, "checkout", "--detach", "HEAD")
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("detach main checkout: %v\n%s", err, output)
	}
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) ([]byte, error) {
		t.Helper()
		commandArgs := append([]string{"run", "./main/cmd/aact", "--state-dir", stateDir}, args...)
		command := exec.Command("go", commandArgs...)
		command.Dir = repoRoot
		var stdout, stderr bytes.Buffer
		command.Stdout = &stdout
		command.Stderr = &stderr
		err := command.Run()
		return append(stdout.Bytes(), stderr.Bytes()...), err
	}
	if output, err := run("polyrepo", "configure", "--root", root, "--host", "github.com"); err != nil {
		t.Fatalf("configure failed: %v\n%s", err, output)
	}
	stdout, err := run("polyrepo", "list")
	if err != nil {
		t.Fatalf("list failed: %v\n%s", err, stdout)
	}
	var inventory struct {
		Version      int    `json:"version"`
		NodeID       string `json:"nodeId"`
		Repositories []struct {
			Host      string `json:"host"`
			Name      string `json:"name"`
			Path      string `json:"path"`
			Worktrees []struct {
				WorktreeID string `json:"worktreeId"`
				Branch     string `json:"branch"`
				Kind       string `json:"kind"`
			} `json:"worktrees"`
		} `json:"repositories"`
		Peers []struct {
			AllowedRoots []string `json:"allowedRoots"`
		} `json:"peers"`
	}
	if err := json.Unmarshal(stdout, &inventory); err != nil {
		t.Fatalf("decode inventory: %v\n%s", err, stdout)
	}
	if inventory.Version != 1 || inventory.NodeID == "" {
		t.Fatalf("inventory identity missing: %#v", inventory)
	}
	if len(inventory.Repositories) != 2 {
		t.Fatalf("got %d repositories, want two attached main checkouts: %#v", len(inventory.Repositories), inventory.Repositories)
	}
	rowIndex := -1
	separateMain := false
	for i := range inventory.Repositories {
		item := inventory.Repositories[i]
		if item.Name == "acme/demo" {
			rowIndex = i
		}
		if item.Name == "acme/separate" && len(item.Worktrees) == 1 && item.Worktrees[0].Kind == "main" {
			separateMain = true
		}
	}
	if rowIndex < 0 || !separateMain {
		t.Fatalf("separate-git-dir main checkout was not classified correctly: %#v", inventory.Repositories)
	}
	row := inventory.Repositories[rowIndex]
	realRepository, err := filepath.EvalSymlinks(repository)
	if err != nil {
		t.Fatal(err)
	}
	if row.Host != "github.com" || row.Name != "acme/demo" || row.Path != realRepository || len(row.Worktrees) != 1 || row.Worktrees[0].WorktreeID == "" || row.Worktrees[0].Branch != "detached@foo" {
		t.Fatalf("unexpected inventory row: %#v", row)
	}
	secret := filepath.Join(root, "peer.secret")
	if err := os.WriteFile(secret, []byte("synthetic-secret"), 0600); err != nil {
		t.Fatal(err)
	}
	if output, err := run("polyrepo", "peer", "add", "--peer-id", "peer.example_1", "--peer-url", "https://peer.example", "--secret-file", secret); err != nil {
		t.Fatalf("peer add failed: %v\n%s", err, output)
	}
	for _, invalidURL := range []string{"https://peer.example?token=bad", "https://peer.example#fragment"} {
		if output, err := run("polyrepo", "peer", "add", "--peer-id", "bad_peer", "--peer-url", invalidURL, "--secret-file", secret); err == nil {
			t.Fatalf("accepted invalid URL %q: %s", invalidURL, output)
		}
	}
	stdout, err = run("polyrepo", "list")
	if err != nil {
		t.Fatalf("refreshed list failed: %v\n%s", err, stdout)
	}
	if err := json.Unmarshal(stdout, &inventory); err != nil {
		t.Fatal(err)
	}
	if len(inventory.Peers) != 1 || inventory.Peers[0].AllowedRoots == nil {
		t.Fatalf("peer inventory omitted allowedRoots array: %+v", inventory.Peers)
	}
	stateDir = t.TempDir()
	if output, err := run("polyrepo", "configure", "--root", linked, "--host", "github.com"); err != nil {
		t.Fatalf("configure linked-only root: %v\n%s", err, output)
	}
	stdout, err = run("polyrepo", "list")
	if err != nil {
		t.Fatalf("linked-only list failed: %v\n%s", err, stdout)
	}
	if err := json.Unmarshal(stdout, &inventory); err != nil {
		t.Fatal(err)
	}
	if len(inventory.Repositories) != 0 {
		t.Fatalf("linked-only trusted root exposed a repository without its canonical main: %+v", inventory.Repositories)
	}
}
