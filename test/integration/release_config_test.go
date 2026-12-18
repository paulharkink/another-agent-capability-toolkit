//go:build !windows

package integration

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestReleaseDraftRecovery(t *testing.T) {
	const sha = "0123456789012345678901234567890123456789"
	for _, tc := range []struct {
		name, mode, drafts string
		fails              bool
	}{
		{name: "new draft", mode: "true", drafts: `[]`},
		{name: "matching draft", mode: "true", drafts: `[{"draft":true,"name":"v1.2.3","tag_name":"v1.2.3","target_commitish":"` + sha + `"}]`},
		{name: "different target", mode: "true", drafts: `[{"draft":true,"name":"v1.2.3","tag_name":"v1.2.3","target_commitish":"other"}]`, fails: true},
		{name: "same name different tag", mode: "true", drafts: `[{"draft":true,"name":"v1.2.3","tag_name":"v1.2.4","target_commitish":"` + sha + `"}]`, fails: true},
		{name: "same tag different name", mode: "true", drafts: `[{"draft":true,"name":"other","tag_name":"v1.2.3","target_commitish":"` + sha + `"}]`, fails: true},
		{name: "duplicate drafts", mode: "true", drafts: `[{"draft":true,"name":"v1.2.3","tag_name":"v1.2.3","target_commitish":"` + sha + `"},{"draft":true,"name":"v1.2.3","tag_name":"v1.2.3","target_commitish":"` + sha + `"}]`, fails: true},
		{name: "api failure", mode: "true", drafts: "FAIL", fails: true},
		{name: "existing tag recovery", mode: "false", drafts: "FAIL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			bin := filepath.Join(dir, "bin")
			if err := os.Mkdir(bin, 0700); err != nil {
				t.Fatal(err)
			}
			fake := "#!/bin/sh\nif [ \"$DRAFTS\" = FAIL ]; then exit 1; fi\nprintf '%s\\n' \"$DRAFTS\"\n"
			if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(fake), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, ".goreleaser.yaml"), []byte("version: 2\nrelease:\n  replace_existing_artifacts: true\n"), 0600); err != nil {
				t.Fatal(err)
			}
			script, err := filepath.Abs("../../tools/prepare-release-config.sh")
			if err != nil {
				t.Fatal(err)
			}
			output := filepath.Join(dir, "release.yaml")
			cmd := exec.Command("bash", script, "v1.2.3", sha, tc.mode, output)
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "DRAFTS="+tc.drafts, "GITHUB_REPOSITORY=fixture/repository")
			got, err := cmd.CombinedOutput()
			if (err != nil) != tc.fails {
				t.Fatalf("error %v, output %s", err, strings.TrimSpace(string(got)))
			}
			if !tc.fails {
				if _, err := os.Stat(output); err != nil {
					t.Fatalf("missing configuration: %v", err)
				}
			}
		})
	}
}
