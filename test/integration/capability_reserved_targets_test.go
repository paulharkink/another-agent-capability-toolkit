package integration_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestReservedTargetNamesAreCapabilitySpecific(t *testing.T) {
	root := t.TempDir()
	exe := filepath.Join(root, "aact")
	if runtime.GOOS == "windows" {
		exe += ".exe"
	}
	build := exec.Command("go", "build", "-o", exe, "./main/cmd/aact")
	build.Dir = filepath.Join("..", "..")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v: %s", err, out)
	}
	for _, dir := range []string{"reserved", "other", "state"} {
		if err := os.Mkdir(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	pack := "schema_version=1\npack_id='fixture'\n[[catalog]]\nid='reserved'\nsource='./reserved'\n[[catalog]]\nid='other'\nsource='./other'\n"
	common := "schema_version=2\n[skill]\nname='fixture'\n[[target.inputs]]\nname='address'\ntype='string'\n"
	files := map[string]string{"aact.toml": pack, "reserved/package.toml": "id='reserved'\n" + common + "[targets]\nreserved_names=['local']\n", "other/package.toml": "id='other'\n" + common, "reserved/SKILL.md": "# Reserved\n", "other/SKILL.md": "# Other\n"}
	for path, data := range files {
		if err := os.WriteFile(filepath.Join(root, path), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	args := []string{"--config", filepath.Join(root, "aact.toml"), "--state-dir", filepath.Join(root, "state")}
	t.Cleanup(func() {
		stop := exec.Command(exe, "daemon", "stop")
		stop.Env = append(os.Environ(), "AACT_STATE_DIR="+filepath.Join(root, "state"), "AACT_VAULT_PASSWORD=fixture")
		if out, err := stop.CombinedOutput(); err != nil {
			t.Errorf("stop isolated daemon: %v: %s", err, out)
		}
	})
	create := func(capability, name string) ([]byte, error) {
		cmd := exec.Command(exe, append([]string{"instance", "create", capability, name}, args...)...)
		cmd.Env = append(os.Environ(), "AACT_VAULT_PASSWORD=fixture")
		return cmd.CombinedOutput()
	}
	if out, err := create("reserved", "local"); err == nil || !strings.Contains(string(out), `target name "local" is reserved`) {
		t.Fatalf("reserved name accepted or unclear: %v %s", err, out)
	}
	if out, err := create("reserved", "remote"); err != nil {
		t.Fatalf("ordinary name rejected: %v %s", err, out)
	}
	if out, err := create("other", "local"); err != nil {
		t.Fatalf("name was restricted for an unrelated capability: %v %s", err, out)
	}
}
