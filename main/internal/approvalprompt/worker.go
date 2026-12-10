//go:build darwin || windows

package approvalprompt

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
)

// The worker protocol uses only exit codes, so credentials and OS diagnostics
// never cross the process boundary.
const (
	workerApproved    = 0
	workerDenied      = 10
	workerFailed      = 11
	workerUnavailable = 12
)

func workerResult(ctx context.Context, err error) (Outcome, error) {
	if ctx.Err() != nil {
		return Cancelled, ctx.Err()
	}
	if err == nil {
		return Approved, nil
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		switch exit.ExitCode() {
		case workerDenied:
			return Denied, nil
		case workerFailed:
			return Failed, errors.New("operating system rejected the credentials")
		case workerUnavailable:
			return Unavailable, errors.New("operating system verification is unavailable")
		default:
			return Unavailable, fmt.Errorf("approval worker exited unexpectedly with status %d", exit.ExitCode())
		}
	}
	return Unavailable, fmt.Errorf("could not run the approval worker: %w", err)
}
