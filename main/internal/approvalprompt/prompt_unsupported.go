//go:build !darwin && !linux && !windows

package approvalprompt

import (
	"context"
	"errors"
)

func prompt(context.Context, string) (Outcome, error) {
	return Unavailable, errors.New("operating system verification is unavailable")
}
