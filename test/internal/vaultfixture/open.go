// Package vaultfixture creates isolated, synthetic vaults for tests without
// paying the production vault's intentionally expensive creation KDF cost.
package vaultfixture

import (
	"os"
	"path/filepath"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/vault"
	keepass "github.com/tobischo/gokeepasslib/v3"
	"github.com/tobischo/gokeepasslib/v3/wrappers"
)

// Open creates a fresh KDBX 4.1 test database with a low-cost Argon2 KDF,
// then opens it through the public vault API. Use only for synthetic fixtures.
func Open(path string, password []byte) (*vault.Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	db := keepass.NewDatabase(keepass.WithDatabaseKDBXVersion41())
	db.Credentials = keepass.NewPasswordCredentials(string(password))
	db.Content.Meta.DatabaseName = "AACT test fixture"
	db.Content.Meta.MemoryProtection.ProtectPassword = wrappers.NewBoolWrapper(true)
	db.Header.FileHeaders.KdfParameters.Memory = 1 << 20
	db.Header.FileHeaders.KdfParameters.Iterations = 1
	db.Header.FileHeaders.KdfParameters.Parallelism = 1
	root := keepass.NewGroup()
	root.Name = "AACT"
	db.Content.Root.Groups = []keepass.Group{root}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	encodeErr := keepass.NewEncoder(file).Encode(db)
	closeErr := file.Close()
	if encodeErr != nil {
		_ = os.Remove(path)
		return nil, encodeErr
	}
	if closeErr != nil {
		_ = os.Remove(path)
		return nil, closeErr
	}
	return vault.Open(path, password)
}
