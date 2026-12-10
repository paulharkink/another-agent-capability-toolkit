//go:build !windows

package approvalprompt

// IsWorkerInvocation identifies the Windows executable's private prompt mode.
func IsWorkerInvocation(_ []string) bool {
	return false
}

// RunWorker implements the private Windows prompt mode.
func RunWorker() int {
	return 12
}
