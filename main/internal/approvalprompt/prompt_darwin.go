package approvalprompt

import (
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

const darwinWorkerName = "aact-approval-prompt"

func prompt(ctx context.Context, message string) (Outcome, error) {
	executable, err := os.Executable()
	if err != nil {
		return Unavailable, err
	}
	executable, err = filepath.EvalSymlinks(executable)
	if err != nil {
		return Unavailable, err
	}
	command := exec.CommandContext(ctx, filepath.Join(filepath.Dir(executable), darwinWorkerName))
	input, parent, err := os.Pipe()
	if err != nil {
		return Unavailable, err
	}
	defer input.Close()
	defer parent.Close()
	command.Stdin = input
	// EOF asks the worker to invalidate its live LAContext. The wait delay
	// bounds the fallback if the worker has stopped servicing requests.
	command.Cancel = parent.Close
	command.WaitDelay = 3 * time.Second

	if err := command.Start(); err != nil {
		return workerResult(ctx, err)
	}
	input.Close()
	frame := binary.BigEndian.AppendUint16(nil, uint16(len(message)))
	frame = append(frame, message...)
	if _, err := parent.Write(frame); err != nil {
		parent.Close()
		command.Wait()
		return Unavailable, fmt.Errorf("send approval text to macOS worker: %w", err)
	}
	return workerResult(ctx, command.Wait())
}
