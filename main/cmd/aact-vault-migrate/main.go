// Command aact-vault-migrate is a standalone, one-time conversion tool for
// AACT's former private-input JSON records. It is not part of the AACT CLI.
package main

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/config"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/state"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/vault"
	keepass "github.com/tobischo/gokeepasslib/v3"
	"golang.org/x/term"
)

const oldRecordName = "aact-private-inputs-v1"

type oldRecord struct {
	Version int            `json:"version"`
	Values  map[string]any `json:"values"`
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	root := flag.String("state-root", "", "AACT state directory")
	vaultPath := flag.String("vault", "", "KeePass database path")
	flag.Parse()
	if *root == "" || *vaultPath == "" {
		return errors.New("state-root and vault are required")
	}
	if info, err := os.Stat(*root); err != nil || !info.IsDir() {
		return errors.New("existing AACT state directory is required")
	}
	if info, err := os.Stat(*vaultPath); err != nil || !info.Mode().IsRegular() {
		return errors.New("existing KeePass vault is required")
	}
	var password []byte
	var err error
	if term.IsTerminal(int(os.Stdin.Fd())) {
		fmt.Fprint(os.Stderr, "Vault master password: ")
		password, err = term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(os.Stderr)
	} else {
		var line string
		line, err = bufio.NewReader(os.Stdin).ReadString('\n')
		if errors.Is(err, os.ErrClosed) {
			return err
		}
		password = []byte(strings.TrimRight(line, "\r\n"))
	}
	if err != nil && len(password) == 0 {
		return errors.New("vault password unavailable")
	}
	defer clear(password)
	database, err := state.OpenReadOnly(*root)
	if err != nil {
		return err
	}
	// Opening a Vault also secures its directory and creates a lock file. Use an
	// encrypted temporary copy while planning so a rejected migration cannot
	// change the original Vault's contents or filesystem metadata.
	copyDir, err := os.MkdirTemp("", "aact-vault-migration-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(copyDir)
	vaultBytes, err := os.ReadFile(*vaultPath)
	if err != nil {
		return err
	}
	copyPath := filepath.Join(copyDir, "credentials.kdbx")
	if err := os.WriteFile(copyPath, vaultBytes, 0600); err != nil {
		return err
	}
	secrets, err := vault.Open(copyPath, password)
	if err != nil {
		return err
	}
	instances, err := database.Instances()
	if err != nil {
		return err
	}
	installations, err := database.Installations()
	if err != nil {
		return err
	}
	keys := map[state.Key]bool{}
	for _, record := range instances {
		keys[record.Key] = true
	}
	for _, record := range installations {
		key := record.Key
		key.MCP = ""
		key.MCPDefinition = ""
		keys[key] = true
	}
	if err := addPackPresetKeys(*root, keys); err != nil {
		return err
	}
	known := map[string]bool{}
	for key := range keys {
		if key.Package != "" && key.Target != "" && !key.SharedInstance {
			known[key.ID()] = true
		}
	}
	if err := rejectUnmappedRecords(*vaultPath, password, known); err != nil {
		return err
	}
	if err := rejectUnmappedPlaintextRecords(*root, known); err != nil {
		return err
	}
	type migrationItem struct {
		key                   state.Key
		path                  []string
		legacyFile            string
		encoded, plaintext    []byte
		found, plaintextFound bool
		record                oldRecord
		bindings              map[string]state.VaultInputBinding
	}
	var plan []migrationItem
	destinations := map[string]state.Key{}
	for key := range keys {
		if key.Package == "" || key.Target == "" || key.SharedInstance {
			continue
		}
		encoded, found, err := secrets.Get(key.ID(), oldRecordName)
		if err != nil {
			return err
		}
		legacyFile := filepath.Join(database.AuthDir(key), "aact-private-inputs.json")
		plaintext, err := os.ReadFile(legacyFile)
		plaintextFound := err == nil
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if !found && !plaintextFound {
			continue
		}
		path := []string{key.Package, "target", key.Target}
		destination := strings.Join(path, "/")
		if previous, exists := destinations[destination]; exists && previous != key {
			return fmt.Errorf("destination collision: distinct old instances map to %s; no records were migrated", destination)
		}
		destinations[destination] = key
		plan = append(plan, migrationItem{key: key, path: path, legacyFile: legacyFile, encoded: encoded, plaintext: plaintext, found: found, plaintextFound: plaintextFound})
	}
	// Validate every record and destination before writing any migrated values.
	for i := range plan {
		item := &plan[i]
		encoded := item.encoded
		if !item.found {
			encoded = item.plaintext
		}
		decoder := json.NewDecoder(bytes.NewReader(encoded))
		decoder.UseNumber()
		if err := decoder.Decode(&item.record); err != nil || !json.Valid(encoded) || item.record.Version != 1 {
			return fmt.Errorf("invalid old input record for %s/%s", item.key.Package, item.key.Target)
		}
		if item.found && item.plaintextFound {
			var other oldRecord
			decoder := json.NewDecoder(bytes.NewReader(item.plaintext))
			decoder.UseNumber()
			if err := decoder.Decode(&other); err != nil || !json.Valid(item.plaintext) || !reflect.DeepEqual(item.record, other) {
				return fmt.Errorf("conflicting old input records for %s/%s", item.key.Package, item.key.Target)
			}
		}
		for name, value := range item.record.Values {
			text, ok := value.(string)
			if list, isList := value.([]any); isList {
				encoded, err := json.Marshal(list)
				if err != nil {
					return fmt.Errorf("encode old input %s/%s/%s: %w", item.key.Package, item.key.Target, name, err)
				}
				text, ok = string(encoded), true
				item.record.Values[name] = text
			}
			if !ok {
				return fmt.Errorf("unsupported old input type for %s/%s/%s", item.key.Package, item.key.Target, name)
			}
			if name == "" || name == "Title" || strings.ContainsAny(name, "/\\\x00") || text == "" {
				return fmt.Errorf("invalid old input for %s/%s/%s", item.key.Package, item.key.Target, name)
			}
		}
		bindings, err := database.VaultInputBindings(item.key)
		if err != nil {
			return err
		}
		for name := range item.record.Values {
			resolved := strings.Join(append(append([]string(nil), item.path...), name), "/")
			if previous, exists := bindings[name]; exists && previous.Path != resolved {
				return fmt.Errorf("destination binding conflict for %s/%s/%s", item.key.Package, item.key.Target, name)
			}
			bindings[name] = state.VaultInputBinding{Path: resolved}
		}
		item.bindings = bindings
		existing, err := secrets.EntryFields(item.path)
		if err != nil {
			return err
		}
		for name, value := range item.record.Values {
			if previous, exists := existing[name]; exists && previous != value {
				return fmt.Errorf("destination field conflict for %s/%s/%s", item.key.Package, item.key.Target, name)
			}
		}
	}
	if len(plan) == 0 {
		return nil
	}
	// Only after the entire plan is validated do we open either original for
	// writing. Operators must stop the daemon and containers during migration.
	database, err = state.Open(*root)
	if err != nil {
		return err
	}
	secrets, err = vault.Open(*vaultPath, password)
	if err != nil {
		return err
	}
	for _, item := range plan {
		if err := secrets.SaveEntryFields(item.path, item.record.Values, nil); err != nil {
			return err
		}
		migrated, err := secrets.EntryFields(item.path)
		if err != nil {
			return err
		}
		for name, value := range item.record.Values {
			if migrated[name] != value {
				return fmt.Errorf("cannot verify migrated field %s/%s/%s", item.key.Package, item.key.Target, name)
			}
		}
		if err := database.SaveVaultInputBindings(item.key, item.bindings); err != nil {
			return err
		}
		if item.found {
			if err := secrets.Delete(item.key.ID(), oldRecordName); err != nil {
				return err
			}
		}
		if item.plaintextFound {
			if err := os.Remove(item.legacyFile); err != nil {
				return err
			}
		}
	}
	return nil
}

func rejectUnmappedPlaintextRecords(root string, known map[string]bool) error {
	paths := map[string]string{}
	instancesRoot := filepath.Join(root, "instances")
	entries, err := os.ReadDir(instancesRoot)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() || len(entry.Name()) != 64 {
			continue
		}
		if _, err := hex.DecodeString(entry.Name()); err != nil {
			continue
		}
		paths[entry.Name()] = filepath.Join(instancesRoot, entry.Name(), "auth", "aact-private-inputs.json")
	}
	data, err := os.ReadFile(filepath.Join(root, "manager", "auth-aliases.json"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err == nil {
		aliases := map[string]string{}
		if err := json.Unmarshal(data, &aliases); err != nil {
			return err
		}
		for id, path := range aliases {
			paths[id] = filepath.Join(path, "aact-private-inputs.json")
		}
	}
	for id, path := range paths {
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("old input record for %s is not a regular file", id)
		}
		if !known[id] {
			return fmt.Errorf("old input record %s has no matching configured instance; migration stopped", id)
		}
	}
	return nil
}

func addPackPresetKeys(root string, keys map[state.Key]bool) error {
	data, err := os.ReadFile(filepath.Join(root, "manager", "sources.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var sources []struct {
		ID           string `json:"id"`
		Root         string `json:"root"`
		ManifestPath string `json:"manifest_path"`
		BundledRoot  string `json:"bundled_root"`
	}
	if err := json.Unmarshal(data, &sources); err != nil {
		return fmt.Errorf("read configured capability packs: %w", err)
	}
	for _, source := range sources {
		if source.Root == "" {
			continue
		}
		pack, err := config.DiscoverPreview(source.Root, source.ManifestPath, source.BundledRoot, root)
		if err != nil {
			continue
		}
		if pack.ID != source.ID {
			continue
		}
		for _, capability := range pack.Catalog {
			instances, err := config.DiscoverInstances(pack.CapabilityPack(), capability.ID)
			if err != nil {
				return err
			}
			for _, instance := range instances {
				keys[state.Key{Source: pack.ID, Package: capability.ID, Target: instance.Ref.Name}] = true
			}
		}
	}
	return nil
}

func rejectUnmappedRecords(path string, password []byte, known map[string]bool) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	db := keepass.NewDatabase()
	db.Credentials = keepass.NewPasswordCredentials(string(password))
	if err := keepass.NewDecoder(file).Decode(db); err != nil {
		return err
	}
	for i := range db.Content.Root.Groups {
		root := &db.Content.Root.Groups[i]
		if root.Name != "AACT" {
			continue
		}
		for j := range root.Groups {
			group := &root.Groups[j]
			if len(group.Name) != 64 {
				continue
			}
			if _, err := hex.DecodeString(group.Name); err != nil {
				continue
			}
			for k := range group.Entries {
				if group.Entries[k].GetTitle() == oldRecordName && !known[group.Name] {
					return fmt.Errorf("old Vault record %s has no matching configured instance; migration stopped", group.Name)
				}
			}
		}
	}
	return nil
}
