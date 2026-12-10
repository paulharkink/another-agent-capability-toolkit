package state

import (
	"errors"
	"os"
)

// ProtectPrivateDirectory restricts an existing, real directory to the
// current account using the same policy as AACT's authentication storage.
func ProtectPrivateDirectory(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("private state path must be a directory")
	}
	return secureAuthDir(path)
}
