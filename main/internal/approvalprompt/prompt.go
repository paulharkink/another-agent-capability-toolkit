// Package approvalprompt verifies a request with the local operating system.
package approvalprompt

import (
	"context"
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Outcome distinguishes an explicit denial from authentication failure or
// cancellation by the request owner.
type Outcome string

const (
	Approved    Outcome = "approved"
	Denied      Outcome = "denied"
	Failed      Outcome = "failed"
	Unavailable Outcome = "unavailable"
	Cancelled   Outcome = "cancelled"
)

const maxMessageBytes = 4096

// Prompt displays message and waits for operating system verification.
// Cancelling ctx retracts the active prompt. The helper owns request queuing.
func Prompt(ctx context.Context, message string) (Outcome, error) {
	if err := ctx.Err(); err != nil {
		return Cancelled, err
	}
	if err := validateMessage(message); err != nil {
		return Failed, err
	}
	outcome, err := prompt(ctx, message)
	if ctx.Err() != nil {
		return Cancelled, ctx.Err()
	}
	return outcome, err
}

func validateMessage(message string) error {
	if len(message) > maxMessageBytes || strings.TrimSpace(message) == "" || !utf8.ValidString(message) {
		return errors.New("approval text must contain between 1 and 4096 bytes of visible UTF-8 text")
	}
	for _, r := range message {
		if unicode.Is(unicode.Cf, r) || (unicode.IsControl(r) && r != '\n' && r != '\t') {
			return errors.New("approval text contains an unsupported control character")
		}
	}
	return nil
}
