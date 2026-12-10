package approvalprompt_test

import (
	"context"
	"errors"
	"testing"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/approvalprompt"
)

func TestWithdrawnRequestDoesNotStartPrompt(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	outcome, err := approvalprompt.Prompt(ctx, "Verify a test operation")
	if outcome != approvalprompt.Cancelled || !errors.Is(err, context.Canceled) {
		t.Fatalf("withdrawn request returned %s, %v", outcome, err)
	}
}

func TestPromptRejectsTextThatCannotBeDisplayedIntact(t *testing.T) {
	for _, message := range []string{"  ", "action\x00hidden suffix", "action\u202Ehidden suffix"} {
		outcome, err := approvalprompt.Prompt(context.Background(), message)
		if outcome != approvalprompt.Failed || err == nil {
			t.Fatalf("malformed request returned %s, %v", outcome, err)
		}
	}
}
