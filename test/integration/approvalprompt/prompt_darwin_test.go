package approvalprompt_test

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/approvalprompt"
)

func TestMacPromptWorkerRetractsOnCancellation(t *testing.T) {
	const retractionMarker = "AACT_TEST_MAC_PROMPT_RETRACTION"
	if marker := os.Getenv(retractionMarker); marker != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		message := "Verify a test operation"
		// Retract only after the worker has received the displayed text.
		watcher := make(chan struct{})
		go func() {
			defer close(watcher)
			ticker := time.NewTicker(5 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					text, err := os.ReadFile(marker + ".message")
					if err == nil && string(text) == message {
						cancel()
						return
					}
				}
			}
		}()
		outcome, err := approvalprompt.Prompt(ctx, message)
		cancel()
		<-watcher
		if outcome != approvalprompt.Cancelled || !errors.Is(err, context.Canceled) {
			t.Fatalf("retracted request returned %s, %v", outcome, err)
		}
		if _, err := os.Stat(marker); err != nil {
			t.Fatalf("prompt returned before the worker handled EOF: %v", err)
		}
		return
	}

	dir := t.TempDir()
	path, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	source, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	target := filepath.Join(dir, "check-prompt")
	targetFile, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0700)
	if err != nil {
		t.Fatal(err)
	}
	_, copyErr := io.Copy(targetFile, source)
	if err := errors.Join(copyErr, targetFile.Close()); err != nil {
		t.Fatal(err)
	}
	// The fake companion records the reason, then emulates LAContext
	// invalidation by acknowledging the parent's EOF before exiting.
	const companion = `#!/bin/sh
exec 2>"$AACT_TEST_MAC_PROMPT_RETRACTION.error"
set -eu
/bin/dd bs=1 count=2 of=/dev/null
/bin/dd bs=1 count=23 of="$AACT_TEST_MAC_PROMPT_RETRACTION.message"
/bin/cat >/dev/null
: > "$AACT_TEST_MAC_PROMPT_RETRACTION"
exit 11
`
	if err := os.WriteFile(filepath.Join(dir, "aact-approval-prompt"), []byte(companion), 0700); err != nil {
		t.Fatal(err)
	}
	launcher := filepath.Join(t.TempDir(), "check-prompt")
	if err := os.Symlink(target, launcher); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	check := exec.CommandContext(ctx, launcher, "-test.run=^TestMacPromptWorkerRetractsOnCancellation$")
	check.Env = append(os.Environ(), retractionMarker+"="+filepath.Join(dir, "retracted"))
	if output, err := check.CombinedOutput(); err != nil {
		details, _ := os.ReadFile(filepath.Join(dir, "retracted.error"))
		t.Fatalf("prompt test subprocess failed: %v\n%s\n%s", err, output, details)
	}
}
