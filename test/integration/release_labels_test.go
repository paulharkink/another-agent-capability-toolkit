//go:build !windows

package integration

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestReleaseLabelSelection(t *testing.T) {
	script, err := filepath.Abs("../../tools/release-label.sh")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, labels, want string
		fails              bool
	}{
		{name: "unlabeled", labels: `["bug"]`, want: ""},
		{name: "patch", labels: `["bug","release:patch"]`, want: "patch"},
		{name: "minor", labels: `["release:minor"]`, want: "minor"},
		{name: "major", labels: `["release:major"]`, want: "major"},
		{name: "conflicting labels", labels: `["release:patch","release:minor"]`, fails: true},
		{name: "unknown release label", labels: `["release:surprise"]`, fails: true},
		{name: "invalid JSON", labels: `not json`, fails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command("bash", script)
			cmd.Stdin = strings.NewReader(tc.labels)
			output, err := cmd.CombinedOutput()
			if tc.fails {
				if err == nil {
					t.Fatalf("unexpected success: %s", output)
				}
				return
			}
			if err != nil || strings.TrimSpace(string(output)) != tc.want {
				t.Fatalf("result = %q, %v; want %q", output, err, tc.want)
			}
		})
	}
}
