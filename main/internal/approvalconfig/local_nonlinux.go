//go:build !linux

package approvalconfig

import (
	"context"
	"errors"
	"os/exec"
)

func wslBootstrapCommand(context.Context) (*exec.Cmd, []string, error) {
	return nil, nil, errors.New("WSL approval bootstrap requires Linux")
}
