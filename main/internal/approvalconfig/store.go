package approvalconfig

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unicode"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/state"
)

// Store is one daemon's or one helper's private pairing state.
type Store struct {
	Directory string
}

type Pairing struct {
	Key   ed25519.PublicKey `json:"public_key"`
	Label string            `json:"label"`
	URL   string            `json:"url,omitempty"`
	Local bool              `json:"local,omitempty"`
}

func (p Pairing) ID() string {
	digest := sha256.Sum256(p.Key)
	return hex.EncodeToString(digest[:])
}

func (s Store) Key() (ed25519.PrivateKey, error) {
	if err := prepareDirectory(s.Directory); err != nil {
		return nil, err
	}
	path := filepath.Join(s.Directory, "identity")
	if seed, err := readPrivate(path); err == nil {
		return expandSeed(seed)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	seed := key.Seed()
	defer clear(seed)
	file, err := writeTemp(s.Directory, seed)
	if err != nil {
		return nil, err
	}
	defer os.Remove(file)
	// Link publishes the complete key without changing the identity if another
	// process bootstrapped this same desktop concurrently.
	if err := os.Link(file, path); err != nil {
		clear(key)
		if !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		seed, err := readPrivate(path)
		if err != nil {
			return nil, err
		}
		return expandSeed(seed)
	}
	return key, nil
}

func expandSeed(seed []byte) (ed25519.PrivateKey, error) {
	defer clear(seed)
	if len(seed) != ed25519.SeedSize {
		return nil, errors.New("invalid approval identity")
	}
	return ed25519.NewKeyFromSeed(seed), nil
}

func (s Store) Save(peer Pairing) error {
	if err := validatePairing(peer); err != nil {
		return err
	}
	dir := filepath.Join(s.Directory, "paired")
	if err := prepareDirectory(dir); err != nil {
		return err
	}
	data, err := json.Marshal(peer)
	if err != nil {
		return err
	}
	file, err := writeTemp(dir, data)
	if err != nil {
		return err
	}
	defer os.Remove(file)
	return os.Rename(file, filepath.Join(dir, peer.ID()+".json"))
}

func (s Store) List() ([]Pairing, error) {
	dir := filepath.Join(s.Directory, "paired")
	files, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	pairs := make([]Pairing, 0, len(files))
	for _, entry := range files {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		var pair Pairing
		data, err := readPrivate(filepath.Join(dir, entry.Name()))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, err
		}
		if json.Unmarshal(data, &pair) != nil || validatePairing(pair) != nil || entry.Name() != pair.ID()+".json" {
			return nil, errors.New("invalid approval pairing")
		}
		pairs = append(pairs, pair)
	}
	return pairs, nil
}

func (s Store) Remove(id string) error {
	if len(id) != sha256.Size*2 {
		return errors.New("approval identity must be a full fingerprint")
	}
	if _, err := hex.DecodeString(id); err != nil {
		return errors.New("invalid approval identity")
	}
	return os.Remove(filepath.Join(s.Directory, "paired", id+".json"))
}

func validatePairing(p Pairing) error {
	if len(p.Key) != ed25519.PublicKeySize || !SafeLabel(p.Label) {
		return errors.New("invalid approval peer identity or label")
	}
	if p.URL != "" {
		_, err := HelperURL(p.URL)
		return err
	}
	return nil
}

func SafeLabel(label string) bool {
	return strings.TrimSpace(label) != "" && len(label) <= 120 && !strings.ContainsFunc(label, func(r rune) bool {
		return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029'
	})
}

func HelperURL(s string) (*url.URL, error) {
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("approval helper address must be an HTTP(S) origin")
	}
	return u, nil
}

func prepareDirectory(path string) error {
	if err := os.MkdirAll(path, 0700); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() || runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 {
		return errors.New("approval state directory must be private")
	}
	if runtime.GOOS == "windows" {
		return state.ProtectPrivateDirectory(path)
	}
	return nil
}

func readPrivate(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > 4096 || runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 {
		return nil, fmt.Errorf("approval state file is invalid: %s", filepath.Base(path))
	}
	return os.ReadFile(path)
}

func writeTemp(dir string, value []byte) (string, error) {
	file, err := os.CreateTemp(dir, ".approval-*")
	if err != nil {
		return "", err
	}
	name := file.Name()
	if _, err = file.Write(value); err == nil {
		err = file.Sync()
	}
	err = errors.Join(err, file.Close())
	if err != nil {
		_ = os.Remove(name)
		return "", err
	}
	return name, nil
}
