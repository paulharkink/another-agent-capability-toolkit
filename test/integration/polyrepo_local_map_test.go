package integration_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/polyrepo"
)

func TestPolyrepoLocalMapRead(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "repo-map.md")
	if _, err := polyrepo.ReadLocalRepositoryMap(path); err == nil {
		t.Fatal("missing local map was treated as complete")
	}
	if err := os.WriteFile(path, []byte("# unrelated\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := polyrepo.ReadLocalRepositoryMap(path); err == nil {
		t.Fatal("malformed local map was accepted")
	}
	content := "| Host | Repository | Local path | Notes |\n| --- | --- | --- | --- |\n| `git.example` | `team/project` | `/home/test` | Windows &#124; build<br>test |\n"
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := polyrepo.ReadLocalRepositoryMap(path)
	if err != nil || len(got) != 1 || got[0].Path != "/home/test" || got[0].Note != "Windows | build\ntest" {
		t.Fatalf("local map: %+v %v", got, err)
	}
	if data, err := os.ReadFile(path); err != nil || !strings.Contains(string(data), "&#124;") {
		t.Fatalf("local map modified: %v", err)
	}
}
