package state

// This file is the only state decoder for pre-instance-ID releases. After the
// migration commits, the ordinary store reads only its version 2 identities.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/render"
)

// LegacyIdentityKey is the wire identity used before instance IDs. The type is
// deliberately separate from Key and only used by migration entry points.
type LegacyIdentityKey struct {
	Source         string `json:"source"`
	Package        string `json:"package"`
	Environment    string `json:"environment"`
	Target         string `json:"target"`
	MCP            string `json:"mcp,omitempty"`
	MCPDefinition  string `json:"mcp_definition,omitempty"`
	SharedInstance bool   `json:"shared_instance,omitempty"`
}

func (k *LegacyIdentityKey) UnmarshalJSON(data []byte) error {
	type alias LegacyIdentityKey
	var row struct {
		alias
		LegacyProfile string `json:"profile,omitempty"`
	}
	if err := json.Unmarshal(data, &row); err != nil {
		return err
	}
	*k = LegacyIdentityKey(row.alias)
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	hasMCPDefinition := false
	for name := range fields {
		if strings.EqualFold(name, "mcp_definition") {
			hasMCPDefinition = true
			break
		}
	}
	if !hasMCPDefinition && k.MCPDefinition == "" {
		k.MCPDefinition = row.LegacyProfile
	}
	return nil
}

// ID reproduces the old address only to find records and verify old Docker
// labels during migration.
func (k LegacyIdentityKey) ID() string {
	parts := []string{k.Source, k.Package, k.Environment, k.Target}
	if k.MCP != "" {
		parts = append(parts, k.MCP)
	}
	if k.MCPDefinition != "" {
		parts = append(parts, k.MCPDefinition)
	}
	if k.SharedInstance {
		parts = append(parts, "shared-instance")
	}
	h := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(h[:])
}

func (k LegacyIdentityKey) parent() LegacyIdentityKey {
	k.MCP, k.MCPDefinition = "", ""
	return k
}

func (k LegacyIdentityKey) definition() (string, error) {
	if k.MCP != "" && k.MCPDefinition != "" && k.MCP != k.MCPDefinition {
		return "", fmt.Errorf("legacy MCP discriminators disagree for %s", k.ID())
	}
	if k.MCPDefinition != "" {
		return k.MCPDefinition, nil
	}
	return k.MCP, nil
}

// RuntimeKey maps a legacy Docker runtime to its new identity. Single-MCP
// capabilities omitted the MCP discriminator and need their manifest name.
func (k LegacyIdentityKey) RuntimeKey(ownerID string, definition ...string) (Key, error) {
	name := k.Target
	if k.SharedInstance {
		name = k.Package
		if k.Target != "" {
			return Key{}, errors.New("shared legacy runtime unexpectedly identifies a target")
		}
	}
	if ownerID == "" || k.Source == "" || k.Package == "" || name == "" {
		return Key{}, errors.New("legacy runtime is missing owner or instance identity")
	}
	mcp, err := k.definition()
	if err != nil {
		return Key{}, err
	}
	if len(definition) > 0 && definition[0] != "" {
		if mcp != "" && mcp != definition[0] {
			return Key{}, fmt.Errorf("legacy MCP %q differs from resolved MCP %q", mcp, definition[0])
		}
		mcp = definition[0]
	}
	if mcp == "" {
		return Key{}, fmt.Errorf("legacy runtime %s/%s/%s requires its MCP definition", k.Source, k.Package, name)
	}
	return Key{Source: k.Source, Package: k.Package, Instance: name, InstanceID: InstanceID(ownerID, k.Source, k.Package, name), Target: k.Target, MCPDefinition: mcp}, nil
}

// IdentityMigrationCapability supplies names from remembered Pack manifests,
// including presets with answer files but without instance ledger entries.
type IdentityMigrationCapability struct {
	Source, Package string
	SharedTargets   bool
	MCPDefinitions  []string
	Targets         []string
}

// IdentityMigrationRuntime represents one exact Docker observation. A legacy
// observation carries its old identity and may supply the resolved definition in
// Reference.Key.MCPDefinition. Modern observations carry the full reference.
type IdentityMigrationRuntime struct {
	LegacyKey *LegacyIdentityKey
	Reference RuntimeReference
	Running   bool
}

type legacyIdentityInstance struct {
	InstanceRecord
	Key LegacyIdentityKey `json:"key"`
}

type legacyIdentityInstallation struct {
	Installation
	Key LegacyIdentityKey `json:"key"`
}

type legacyIdentityInstances struct {
	Version   int                      `json:"version"`
	Instances []legacyIdentityInstance `json:"instances"`
	Profiles  []legacyIdentityInstance `json:"profiles"`
}

type legacyIdentityInstallations struct {
	Version       int                          `json:"version"`
	Installations []legacyIdentityInstallation `json:"installations"`
}

type identityMigrationMove struct {
	From, To string
}

type identityMigrationWrite struct {
	Path string
	Data json.RawMessage
}

type identityMigrationLink struct {
	Path, Old, New, Backup string
}

type identityMigrationPlan struct {
	Moves           []identityMigrationMove
	Copies          []identityMigrationMove
	Writes          []identityMigrationWrite
	Links           []identityMigrationLink
	References      []RuntimeReference
	RetainedSources []string
}

const identityMigrationVersion = 2

func (s *Store) identityMarker() string {
	return filepath.Join(s.root, "manager", "identity-version.json")
}

func (s *Store) identityJournal() string {
	return filepath.Join(s.root, "manager", "identity-migration.json")
}

// IdentitiesMigrated reports whether an ordinary state reader may open the
// new identity format. It does not interpret any legacy records.
func (s *Store) IdentitiesMigrated() (bool, error) {
	if _, err := os.Stat(s.identityJournal()); err == nil {
		return false, nil
	} else if !os.IsNotExist(err) {
		return false, err
	}
	var version int
	if err := readJSON(s.identityMarker(), &version); os.IsNotExist(err) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	if version != identityMigrationVersion {
		return false, fmt.Errorf("unsupported identity version %d", version)
	}
	return true, nil
}

// LegacyRuntimeRecordsExist reports whether migration of recorded Docker or
// external MCP registrations depends on an observation of their owner. A
// previously journaled plan can complete without contacting Docker again.
func (s *Store) LegacyRuntimeRecordsExist() (bool, error) {
	if _, err := os.Stat(s.identityJournal()); err == nil {
		return false, nil
	} else if !os.IsNotExist(err) {
		return false, err
	}
	_, ledger, _, err := s.readLegacyIdentityLedgers()
	if err != nil {
		return false, err
	}
	if ledger.Version == identityMigrationVersion {
		return false, nil
	}
	for _, row := range ledger.Installations {
		if row.Component == "runtime" || (row.Component == "mcp" && row.ExternalRegistration) {
			return true, nil
		}
	}
	return false, nil
}

// MigrateIdentities commits a versioned, resumable state migration. All
// conflicting identities and paths are detected before the first state move.
// A journal can be replayed if a previously verified operation is interrupted.
func (s *Store) MigrateIdentities(ctx context.Context, observed []IdentityMigrationRuntime, capabilities ...IdentityMigrationCapability) error {
	if s.readonly {
		return ErrReadOnly
	}
	return s.WithLock(ctx, func() error {
		var plan identityMigrationPlan
		err := readJSON(s.identityJournal(), &plan)
		if err == nil {
			return s.applyIdentityMigration(ctx, plan)
		}
		if !os.IsNotExist(err) {
			return err
		}
		done, err := s.IdentitiesMigrated()
		if err != nil || done {
			return err
		}
		plan, err = s.planIdentityMigration(observed, capabilities)
		if err != nil {
			return err
		}
		if err := WriteJSON(s.identityJournal(), plan); err != nil {
			return err
		}
		return s.applyIdentityMigration(ctx, plan)
	})
}

type migrationCapabilityID struct{ source, capability string }

type identityMigrationIndex struct {
	owner       string
	shared      map[migrationCapabilityID]bool
	definitions map[migrationCapabilityID][]string
	names       map[LegacyIdentityKey]string
	parents     map[Key]LegacyIdentityKey
	data        map[string]Key
	legacy      map[string]LegacyIdentityKey

	runtimes map[string]Key
}

func (i *identityMigrationIndex) parent(k LegacyIdentityKey) LegacyIdentityKey {
	parent := k.parent()
	if i.shared[migrationCapabilityID{k.Source, k.Package}] {
		parent.Target = ""
		parent.Environment = ""
		parent.SharedInstance = true
	}
	return parent
}

func (i *identityMigrationIndex) key(k LegacyIdentityKey, owner string) (Key, error) {
	parent := i.parent(k)
	name := ""
	if owner == i.owner {
		name = i.names[parent]
	}
	if name == "" {
		name = parent.Target
		if parent.SharedInstance {
			name = parent.Package
		}
	}
	if owner == "" || k.Source == "" || k.Package == "" || name == "" {
		return Key{}, fmt.Errorf("legacy instance %s lacks an identity", k.ID())
	}
	definition, err := k.definition()
	if err != nil {
		return Key{}, err
	}
	key := Key{Source: k.Source, Package: k.Package, Instance: name, InstanceID: InstanceID(owner, k.Source, k.Package, name), Target: k.Target, MCPDefinition: definition}
	if owner == i.owner {
		if old, exists := i.parents[key.Parent()]; exists && old != parent {
			return Key{}, fmt.Errorf("legacy instances %s and %s would have the same instance ID; resolve the conflicting records before upgrading", old.ID(), parent.ID())
		}
		i.parents[key.Parent()] = parent
	}
	return key, nil
}

func (i *identityMigrationIndex) runtimeKey(k LegacyIdentityKey, owner, definition string) (Key, error) {
	key, err := i.key(k, owner)
	if err != nil {
		return Key{}, err
	}
	if key.MCPDefinition == "" {
		key.MCPDefinition = definition
	} else if definition != "" && key.MCPDefinition != definition {
		return Key{}, fmt.Errorf("legacy MCP definition %q differs from observed definition %q", key.MCPDefinition, definition)
	}
	if key.MCPDefinition == "" {
		names := i.definitions[migrationCapabilityID{k.Source, k.Package}]
		if len(names) != 1 {
			return Key{}, fmt.Errorf("cannot resolve the MCP definition of legacy instance %s/%s/%s", k.Source, k.Package, key.Instance)
		}
		key.MCPDefinition = names[0]
	}
	if i.shared[migrationCapabilityID{k.Source, k.Package}] {
		key.Target = ""
	}
	return key, nil
}

func (i *identityMigrationIndex) addData(k LegacyIdentityKey, owner string) (Key, error) {
	key, err := i.key(k, owner)
	if err != nil {
		return Key{}, err
	}
	if previous, exists := i.data[k.ID()]; exists && previous != key {
		return Key{}, fmt.Errorf("legacy data %s maps to conflicting instances", k.ID())
	}
	i.data[k.ID()] = key
	i.legacy[k.ID()] = k
	return key, nil
}

func (s *Store) readLegacyIdentityLedgers() (legacyIdentityInstances, legacyIdentityInstallations, string, error) {
	var instances legacyIdentityInstances
	var installations legacyIdentityInstallations
	path := s.instancesPath()
	err := readJSON(path, &instances)
	if os.IsNotExist(err) {
		path = filepath.Join(s.root, "manager", "profiles.json")
		err = readJSON(path, &instances)
		if err == nil {
			instances.Instances = instances.Profiles
		}
	}
	if err != nil && !os.IsNotExist(err) {
		return instances, installations, path, err
	}
	if err := readJSON(filepath.Join(s.root, "manager", "installations.json"), &installations); err != nil && !os.IsNotExist(err) {
		return instances, installations, path, err
	}
	return instances, installations, path, nil
}

// Contains no calls to the current identity ledger readers. The complete plan
// is constructed from one snapshot of old records and explicit observations.
func (s *Store) planIdentityMigration(observed []IdentityMigrationRuntime, capabilities []IdentityMigrationCapability) (identityMigrationPlan, error) {
	var plan identityMigrationPlan
	instances, installations, instancesPath, err := s.readLegacyIdentityLedgers()
	if err != nil {
		return plan, err
	}
	if instances.Version == identityMigrationVersion || installations.Version == identityMigrationVersion {
		if (instances.Version == 0 || instances.Version == identityMigrationVersion) && (installations.Version == 0 || installations.Version == identityMigrationVersion) {
			return plan, nil
		}
		return plan, errors.New("mixed instance identity versions without a migration journal; restore the migration backup")
	}
	if instances.Version != 0 && instances.Version != 1 || installations.Version != 0 && installations.Version != 1 {
		return plan, errors.New("unsupported legacy instance or installation ledger version")
	}
	owner, err := s.InstallationID()
	if err != nil {
		return plan, err
	}
	i := &identityMigrationIndex{
		owner: owner, shared: map[migrationCapabilityID]bool{}, definitions: map[migrationCapabilityID][]string{},
		names: map[LegacyIdentityKey]string{}, parents: map[Key]LegacyIdentityKey{}, data: map[string]Key{}, legacy: map[string]LegacyIdentityKey{}, runtimes: map[string]Key{},
	}
	for _, capability := range capabilities {
		id := migrationCapabilityID{capability.Source, capability.Package}
		i.shared[id] = capability.SharedTargets
		i.definitions[id] = append([]string(nil), capability.MCPDefinitions...)
	}
	keys := map[LegacyIdentityKey]bool{}
	for _, row := range instances.Instances {
		keys[row.Key] = true
	}
	for _, row := range installations.Installations {
		keys[row.Key] = true
	}
	for _, item := range observed {
		if item.LegacyKey != nil && item.LegacyKey.SharedInstance {
			i.shared[migrationCapabilityID{item.LegacyKey.Source, item.LegacyKey.Package}] = true
		}
	}
	for k := range keys {
		if k.SharedInstance {
			i.shared[migrationCapabilityID{k.Source, k.Package}] = true
		}
	}
	for _, row := range instances.Instances {
		if row.Name == "" || row.Key.parent() != row.Key {
			continue
		}
		parent := i.parent(row.Key)
		// Target names on a shared instance identify children, not its name.
		if parent.SharedInstance && !row.Key.SharedInstance {
			continue
		}
		if previous := i.names[parent]; previous != "" && previous != row.Name {
			return plan, fmt.Errorf("conflicting names for legacy instance %s", parent.ID())
		}
		i.names[parent] = row.Name
	}
	// Legacy environment authentication adoption could record only a hash and
	// a directory of the form profiles/<environment>/<target>. Recover those
	// identities by comparing the original hash against the known Pack and
	// capability names, even if an instance had not been recorded yet.
	oldAliases := map[string]string{}
	if err := readJSON(filepath.Join(s.root, "manager", "auth-aliases.json"), &oldAliases); err != nil && !os.IsNotExist(err) {
		return plan, err
	}
	for _, capability := range capabilities {
		for _, target := range capability.Targets {
			k := LegacyIdentityKey{Source: capability.Source, Package: capability.Package, Target: target}
			if s.legacyDataPresent(k.ID()) || oldAliases[k.ID()] != "" {
				keys[k] = true
			}
		}
		// Early skill-only capabilities saved their default settings without a
		// preset or a persistent instance row. A populated answer for the
		// exact default key is sufficient evidence of that instance; a bare
		// empty answer left after removing a skill is not.
		defaultKey := LegacyIdentityKey{Source: capability.Source, Package: capability.Package, Target: "default"}
		if !keys[defaultKey] {
			path := filepath.Join(s.root, "answers", defaultKey.ID()+".json")
			empty, answerErr := emptyLegacyAnswer(path)
			if answerErr != nil && !os.IsNotExist(answerErr) {
				return plan, answerErr
			}
			artifacts, err := s.legacyIdentityArtifactsPresent(defaultKey.ID())
			if err != nil {
				return plan, err
			}
			if oldAliases[defaultKey.ID()] != "" || artifacts || (answerErr == nil && !empty) {
				keys[defaultKey] = true
			}
		}
		for id, path := range oldAliases {
			k := LegacyIdentityKey{Source: capability.Source, Package: capability.Package, Target: filepath.Base(path), Environment: filepath.Base(filepath.Dir(path))}
			if k.ID() == id {
				keys[k] = true
			}
		}
	}
	refs, err := s.convertMigrationObservations(i, observed, installations.Installations)
	if err != nil {
		return plan, err
	}
	legacyIDs := map[string]bool{}
	for _, item := range observed {
		if item.LegacyKey != nil {
			legacyIDs[item.Reference.ContainerID] = true
		}
	}
	for _, ref := range refs {
		if legacyIDs[ref.ContainerID] {
			plan.References = append(plan.References, ref)
		}
	}
	localParents := map[LegacyIdentityKey]bool{}
	for _, item := range observed {
		if item.LegacyKey != nil {
			for _, ref := range refs {
				if ref.ContainerID == item.Reference.ContainerID && ref.OwnerID == owner {
					keys[*item.LegacyKey] = true
					localParents[i.parent(*item.LegacyKey)] = true
				}
			}
		}
	}
	for _, row := range instances.Instances {
		localParents[i.parent(row.Key)] = true
	}
	for _, row := range installations.Installations {
		if row.Component == "runtime" || (row.Component == "mcp" && !row.ExternalRegistration) {
			localParents[i.parent(row.Key)] = true
		}
	}
	for k := range keys {
		if s.legacyAnswersPresent(k.ID()) || oldAliases[k.ID()] != "" {
			localParents[i.parent(k)] = true
		}
	}
	foreignByOldParent := map[LegacyIdentityKey]RuntimeReference{}
	foreignParents := map[LegacyIdentityKey]bool{}
	foreignRows := map[int]RuntimeReference{}
	for index, row := range installations.Installations {
		if row.Component != "mcp" || !row.ExternalRegistration {
			continue
		}
		match, found, err := matchingMigrationReference(i, row, refs)
		if err != nil {
			return plan, err
		}
		if !found || match.OwnerID == owner {
			continue
		}
		foreignRows[index] = match
		parent := i.parent(row.Key)
		if previous, exists := foreignByOldParent[parent]; exists && previous.Key.InstanceID != match.Key.InstanceID && !localParents[parent] {
			return plan, fmt.Errorf("legacy agent registrations refer to multiple owners for instance %s; resolve the conflict before upgrading", parent.ID())
		}
		foreignByOldParent[parent] = match
		foreignParents[parent] = true
	}
	// Use a single logical mapping for physical data that was keyed only by
	// the old identity. Local configuration is never reassigned to a foreign
	// owner. A foreign-only agent binding carries its observed owner's ID.
	for k := range keys {
		dataOwner := owner
		parent := i.parent(k)
		if !localParents[parent] && foreignParents[parent] {
			dataOwner = foreignByOldParent[parent].OwnerID
		}
		if _, err := i.addData(k, dataOwner); err != nil {
			return plan, err
		}
	}
	newInstances, err := s.migrateInstanceRecords(i, instances.Instances, keys, localParents)
	if err != nil {
		return plan, err
	}
	newInstallations := make([]Installation, 0, len(installations.Installations))
	for index, row := range installations.Installations {
		converted := row.Installation
		key := i.data[row.Key.ID()]
		switch row.Component {
		case "runtime":
			key, err = i.runtimeKey(row.Key, owner, "")
			if err != nil {
				// A captured runtime may supply a definition even when the Pack
				// is no longer available on disk.
				for _, ref := range refs {
					if ref.ContainerID == row.SourcePath && ref.OwnerID == owner {
						key, err = ref.Key, nil
						break
					}
				}
			}
		case "mcp":
			if foreign, ok := foreignRows[index]; ok {
				key = foreign.Key
			} else if runtime, ok := i.runtimes[row.Key.ID()]; ok {
				key = runtime
			} else {
				key, err = i.runtimeKey(row.Key, owner, "")
			}
		default:
			// Skills, plugins and destination selection belong to the parent.
			key = key.Parent()
		}
		if err != nil {
			return plan, err
		}
		converted.Key = key
		newInstallations = append(newInstallations, converted)
	}
	if err := s.planIdentityData(&plan, i, newInstallations); err != nil {
		return plan, err
	}
	if err := plan.write(instancesPath, filepath.Join(s.root, "manager", "instances.json"), instanceLedger{Version: identityMigrationVersion, Instances: newInstances}); err != nil {
		return plan, err
	}
	if err := plan.write(filepath.Join(s.root, "manager", "installations.json"), filepath.Join(s.root, "manager", "installations.json"), ledger{Version: identityMigrationVersion, Installations: newInstallations}); err != nil {
		return plan, err
	}
	if err := s.validateIdentityMigration(plan); err != nil {
		return plan, err
	}
	return plan, nil
}

func (s *Store) legacyAnswersPresent(id string) bool {
	_, err := os.Stat(filepath.Join(s.root, "answers", id+".json"))
	return err == nil
}

func (s *Store) legacyDataPresent(id string) bool {
	if s.legacyAnswersPresent(id) {
		return true
	}
	_, err := os.Stat(filepath.Join(s.root, "instances", id))
	return err == nil
}

func (s *Store) legacyIdentityArtifactsPresent(id string) (bool, error) {
	for _, dir := range []string{"instances", "generated"} {
		if _, err := os.Lstat(filepath.Join(s.root, dir, id)); err == nil {
			return true, nil
		} else if !os.IsNotExist(err) {
			return false, err
		}
	}
	return false, nil
}

// Match only the actual v1 answers schema. Unknown fields, malformed records,
// symlinks, and any configured value or reference still require identification.
func emptyLegacyAnswer(path string) (bool, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false, err
	}
	var fields map[string]json.RawMessage
	if err := readJSON(path, &fields); err != nil {
		return false, err
	}
	var version int
	if err := json.Unmarshal(fields["version"], &version); err != nil || version != 1 || fields["values"] == nil {
		return false, nil
	}
	for name, raw := range fields {
		switch name {
		case "version":
			continue
		case "values", "active_input_groups", "pending_auth_input_groups", "vault_input_bindings", "table_edits":
			var values map[string]json.RawMessage
			if err := json.Unmarshal(raw, &values); err != nil || len(values) != 0 {
				return false, nil
			}
		default:
			return false, nil
		}
	}
	return true, nil
}

func (s *Store) convertMigrationObservations(i *identityMigrationIndex, observed []IdentityMigrationRuntime, installations []legacyIdentityInstallation) ([]RuntimeReference, error) {
	refs := make([]RuntimeReference, 0, len(observed))
	for _, item := range observed {
		ref := item.Reference
		if item.LegacyKey == nil {
			// Already migrated containers are useful for identifying pre-migration
			// foreign registrations. They need no saved legacy reference.
			if ref.Key.InstanceID != "" && ref.OwnerID != "" && ref.ContainerID != "" {
				refs = append(refs, ref)
			}
			continue
		}
		k := *item.LegacyKey
		if ref.OwnerID == "" {
			for _, row := range installations {
				if row.Component == "runtime" && row.AgentID == "docker" && row.SourcePath == ref.ContainerID && row.Key == k {
					ref.OwnerID = i.owner
					break
				}
			}
		}
		if ref.OwnerID == "" || ref.ContainerID == "" {
			continue
		}
		key, err := i.runtimeKey(k, ref.OwnerID, ref.Key.MCPDefinition)
		if err != nil {
			// A shared Docker engine may host unrelated foreign Pack runtimes.
			// An old label cannot identify their single MCP definition without
			// that Pack. Only this installation's own or registered runtimes
			// need to be resolved before committing its state migration.
			if ref.OwnerID != i.owner {
				relevant := false
				for _, row := range installations {
					if row.Component == "mcp" && row.ExternalRegistration && row.Key.Source == k.Source && row.Key.Package == k.Package && row.RegistrationName == ref.RegistrationName && row.URL == ref.URL {
						relevant = true
						break
					}
				}
				if !relevant {
					continue
				}
			}
			return nil, err
		}
		ref.Key = key
		ref.RuntimeShared = true
		if ref.VaultNamespace == "" {
			ref.VaultNamespace = k.ID()
		}
		refs = append(refs, ref)
		if ref.OwnerID == i.owner {
			i.runtimes[k.ID()] = key
			if _, err := i.addData(k, i.owner); err != nil {
				return nil, err
			}
		}
	}
	return refs, nil
}

func matchingMigrationReference(i *identityMigrationIndex, row legacyIdentityInstallation, refs []RuntimeReference) (RuntimeReference, bool, error) {
	parent := i.parent(row.Key)
	name := i.names[parent]
	if name == "" {
		name = parent.Target
		if parent.SharedInstance {
			name = parent.Package
		}
	}
	definition, err := row.Key.definition()
	if err != nil {
		return RuntimeReference{}, false, err
	}
	var match RuntimeReference
	for _, ref := range refs {
		if ref.Key.Source != row.Key.Source || ref.Key.Package != row.Key.Package || ref.Key.Instance != name || row.RegistrationName != ref.RegistrationName || row.URL != ref.URL || (definition != "" && definition != ref.Key.MCPDefinition) {
			continue
		}
		if match.ContainerID != "" && match.ContainerID != ref.ContainerID {
			return RuntimeReference{}, false, fmt.Errorf("multiple observed runtimes match external MCP %q; cannot migrate its owner", row.RegistrationName)
		}
		match = ref
	}
	return match, match.ContainerID != "", nil
}

func (s *Store) migrateInstanceRecords(i *identityMigrationIndex, records []legacyIdentityInstance, keys map[LegacyIdentityKey]bool, localParents map[LegacyIdentityKey]bool) ([]InstanceRecord, error) {
	byKey := map[Key]InstanceRecord{}
	sharedFallback := map[Key][]*InstanceSelection{}
	for _, row := range records {
		key, err := i.key(row.Key, i.owner)
		if err != nil {
			return nil, err
		}
		parent := key.Parent()
		record := byKey[parent]
		record.Key = parent
		record.Name = parent.Instance
		record.Local = record.Local || row.Local
		record.RuntimeShared = true
		if row.Selection != nil && (!i.parent(row.Key).SharedInstance || row.Key.SharedInstance) {
			if record.Selection != nil && !sameMigrationSelection(record.Selection, row.Selection) {
				return nil, fmt.Errorf("conflicting saved agent/component selections for instance %s", parent.Instance)
			}
			record.Selection = row.Selection
		} else if row.Selection != nil {
			sharedFallback[parent] = append(sharedFallback[parent], row.Selection)
		}
		byKey[parent] = record
		if key.Target != "" {
			key.MCPDefinition = ""
			child := byKey[key]
			child.Key, child.Name = key, key.Target
			child.Local = child.Local || row.Local
			byKey[key] = child
		}
	}
	for parent, selections := range sharedFallback {
		record := byKey[parent]
		if record.Selection != nil {
			continue
		}
		for _, selection := range selections {
			if record.Selection != nil && !sameMigrationSelection(record.Selection, selection) {
				return nil, fmt.Errorf("conflicting saved agent/component selections for shared instance %s", parent.Instance)
			}
			record.Selection = selection
		}
		byKey[parent] = record
	}
	for k := range keys {
		if !localParents[i.parent(k)] {
			continue
		}
		key, err := i.key(k, i.owner)
		if err != nil {
			return nil, err
		}
		parent := key.Parent()
		if _, exists := byKey[parent]; !exists {
			byKey[parent] = InstanceRecord{Key: parent, Name: parent.Instance, Local: true, RuntimeShared: true}
		}
		if key.Target != "" {
			key.MCPDefinition = ""
			if _, exists := byKey[key]; !exists {
				byKey[key] = InstanceRecord{Key: key, Name: key.Target, Local: byKey[parent].Local}
			}
		}
	}
	result := make([]InstanceRecord, 0, len(byKey))
	for _, record := range byKey {
		result = append(result, record)
	}
	sort.Slice(result, func(a, b int) bool { return result[a].Key.ID() < result[b].Key.ID() })
	return result, nil
}

func sameMigrationSelection(a, b *InstanceSelection) bool {
	return a.DefaultSelection == b.DefaultSelection && slices.Equal(a.ItemIDs, b.ItemIDs) && slices.Equal(a.DestinationIDs, b.DestinationIDs)
}

func (s *Store) planIdentityData(plan *identityMigrationPlan, i *identityMigrationIndex, installations []Installation) error {
	root := s.root
	aliasesPath := filepath.Join(root, "manager", "auth-aliases.json")
	oldAliases := map[string]string{}
	if err := readJSON(aliasesPath, &oldAliases); err != nil && !os.IsNotExist(err) {
		return err
	}
	// Recognize MCP child keys in pending-auth records and auth directories,
	// even when a runtime had not yet been registered. Older MCP manifests used
	// either the mcp or mcp_definition discriminator.
	for old, key := range i.legacy {
		if key.MCP != "" || key.MCPDefinition != "" {
			continue
		}
		names := i.definitions[migrationCapabilityID{key.Source, key.Package}]
		if i.shared[migrationCapabilityID{key.Source, key.Package}] && !key.SharedInstance {
			continue
		}
		mapped := i.data[old]
		if mapped.InstanceID != InstanceID(i.owner, mapped.Source, mapped.Package, mapped.Instance) {
			continue
		}
		if len(names) == 1 {
			runtime, err := i.runtimeKey(key, i.owner, names[0])
			if err != nil {
				return err
			}
			if oldRuntime, exists := i.runtimes[old]; !exists {
				i.runtimes[old] = runtime
			} else if oldRuntime != runtime {
				return fmt.Errorf("legacy runtime %s has inconsistent MCP definition", old)
			}
		}
		for _, name := range names {
			for _, field := range []bool{false, true} {
				child := key
				if field {
					child.MCPDefinition = name
				} else {
					child.MCP = name
				}
				childID := child.ID()
				runtime, err := i.runtimeKey(child, i.owner, name)
				if err != nil {
					return err
				}
				i.runtimes[childID] = runtime
				if _, present := oldAliases[childID]; present || s.legacyDataPresent(childID) {
					if _, err := i.addData(child, i.owner); err != nil {
						return err
					}
				}
			}
		}
	}
	for old, key := range i.data {
		if key.MCPDefinition != "" {
			i.runtimes[old] = key
		}
	}
	ids := make([]string, 0, len(i.data))
	for old := range i.data {
		ids = append(ids, old)
	}
	sort.Strings(ids)
	var movedDirs []identityMigrationMove
	var generatedDirs []identityMigrationMove
	for _, old := range ids {
		key := i.data[old]
		oldDir := filepath.Join(root, "instances", old)
		newDir := s.KeyDir(key)
		if oldDir != newDir {
			info, err := os.Lstat(oldDir)
			if err != nil && !os.IsNotExist(err) {
				return err
			}
			if err == nil {
				if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
					return fmt.Errorf("legacy instance data %s is not a directory", old)
				}
				if key.Parent() != key {
					oldSkills := filepath.Join(oldDir, "saved-skills")
					newSkills := filepath.Join(s.KeyDir(key.Parent()), "saved-skills")
					if _, err := os.Lstat(oldSkills); err == nil {
						plan.Moves = append(plan.Moves, identityMigrationMove{oldSkills, newSkills})
						movedDirs = append(movedDirs, identityMigrationMove{oldSkills, newSkills})
					} else if !os.IsNotExist(err) {
						return err
					}
				}
				move := identityMigrationMove{oldDir, newDir}
				plan.Moves = append(plan.Moves, move)
				movedDirs = append(movedDirs, move)
			}
		}
		oldGenerated := filepath.Join(root, "generated", old)
		newGenerated := s.GeneratedDir(key.Parent())
		if oldGenerated != newGenerated {
			entries, err := os.ReadDir(oldGenerated)
			if err != nil && !os.IsNotExist(err) {
				return err
			}
			if len(entries) != 0 {
				generatedDirs = append(generatedDirs, identityMigrationMove{oldGenerated, newGenerated})
				plan.RetainedSources = append(plan.RetainedSources, oldGenerated)
			}
			for _, item := range entries {
				// The original directory remains valid for an installation on
				// the other OS which has not migrated its links yet.
				plan.Copies = append(plan.Copies, identityMigrationMove{filepath.Join(oldGenerated, item.Name()), filepath.Join(newGenerated, item.Name())})
			}
		}
		oldAnswer := filepath.Join(root, "answers", old+".json")
		var answer answerRecord
		if err := readJSON(oldAnswer, &answer); err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return err
		}
		if answer.Version != 1 {
			return fmt.Errorf("unsupported legacy answers version %d in %s", answer.Version, oldAnswer)
		}
		if len(answer.PendingAuthInputGroups) > 0 {
			groups := map[string]map[string]string{}
			for child, pending := range answer.PendingAuthInputGroups {
				newChild, exists := i.runtimes[child]
				if !exists {
					return fmt.Errorf("cannot identify pending authentication group runtime %s", child)
				}
				if groups[newChild.ID()] == nil {
					groups[newChild.ID()] = map[string]string{}
				}
				for name, value := range pending {
					if prior, exists := groups[newChild.ID()][name]; exists && prior != value {
						return fmt.Errorf("conflicting pending authentication values for migrated runtime %s", newChild.ID())
					}
					groups[newChild.ID()][name] = value
				}
			}
			answer.PendingAuthInputGroups = groups
		}
		if err := plan.write(oldAnswer, filepath.Join(root, "answers", key.ID()+".json"), answer); err != nil {
			return err
		}
	}
	// The old default authentication directory may have shared a key with its
	// target input file. Keep its saved data under the migrated directory and
	// explicitly associate the new MCP child with the same authentication path.
	newAliases := map[string]string{}
	for old, path := range oldAliases {
		key, exists := i.data[old]
		if !exists {
			return fmt.Errorf("cannot identify legacy authentication directory reference %s", old)
		}
		path = migratedIdentityPath(path, movedDirs)
		newAliases[key.ID()] = path
		if runtime, found := i.runtimes[old]; found {
			newAliases[runtime.ID()] = path
		}
	}
	for old, runtime := range i.runtimes {
		oldData, exists := i.data[old]
		if !exists || oldData == runtime || newAliases[runtime.ID()] != "" {
			continue
		}
		if _, err := os.Stat(filepath.Join(root, "instances", old, "auth")); err == nil {
			newAliases[runtime.ID()] = filepath.Join(s.KeyDir(oldData), "auth")
		} else if !os.IsNotExist(err) {
			return err
		}
	}
	if len(oldAliases) != 0 || len(newAliases) != 0 {
		if err := plan.write(aliasesPath, aliasesPath, newAliases); err != nil {
			return err
		}
	}
	linked := map[string]identityMigrationLink{}
	for index, row := range installations {
		// A native plugin's external marketplace configuration continues using
		// the installed directory. Its generated source is retained, and later
		// refreshes reuse the recorded marketplace path.
		if row.Component == "plugin" || row.Component == "plugin-marketplace" {
			continue
		}
		newSource := migratedIdentityPath(row.SourcePath, generatedDirs)
		if row.Component == "runtime" || newSource == row.SourcePath {
			continue
		}
		installations[index].SourcePath = newSource
		if row.Component != "skill" || row.Mode != "symlink" {
			continue
		}
		oldTarget, err := os.Readlink(row.Destination)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("verify owned generated skill link %s: %w", row.Destination, err)
		}
		if !filepath.IsAbs(oldTarget) {
			oldTarget = filepath.Join(filepath.Dir(row.Destination), oldTarget)
		}
		if filepath.Clean(oldTarget) != filepath.Clean(row.SourcePath) {
			return fmt.Errorf("generated skill link %s was changed outside AACT; resolve it before migration", row.Destination)
		}
		link := identityMigrationLink{Path: row.Destination, Old: row.SourcePath, New: newSource, Backup: row.Destination + ".aact-v1-link"}
		if prev, found := linked[row.Destination]; found && prev != link {
			return fmt.Errorf("shared generated skill link %s would have conflicting destinations", row.Destination)
		}
		linked[row.Destination] = link
	}
	for _, link := range linked {
		plan.Links = append(plan.Links, link)
	}
	sort.Slice(plan.Links, func(a, b int) bool { return plan.Links[a].Path < plan.Links[b].Path })
	// An early release also stored empty answer records for skill-only
	// defaults. Archive those orphan records when there is no associated
	// authentication or generated state. Any unidentified data still blocks
	// migration instead of silently detaching settings from their instance.
	answers, err := os.ReadDir(filepath.Join(root, "answers"))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	for _, file := range answers {
		if file.IsDir() || filepath.Ext(file.Name()) != ".json" {
			continue
		}
		id := strings.TrimSuffix(file.Name(), ".json")
		if _, known := i.data[id]; !known {
			path := filepath.Join(root, "answers", file.Name())
			empty, err := emptyLegacyAnswer(path)
			if err != nil {
				return err
			}
			artifacts, err := s.legacyIdentityArtifactsPresent(id)
			if err != nil {
				return err
			}
			if !empty || artifacts || oldAliases[id] != "" {
				return fmt.Errorf("cannot identify legacy answers %s; restore the corresponding instance record before upgrading", file.Name())
			}
			plan.Moves = append(plan.Moves, identityMigrationMove{path, path + ".aact-v1-backup"})
		}
	}
	return nil
}

func migratedIdentityPath(path string, moves []identityMigrationMove) string {
	if path == "" {
		return path
	}
	for _, move := range moves {
		relative, err := filepath.Rel(move.From, path)
		if err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			return filepath.Join(move.To, relative)
		}
	}
	return path
}

func (plan *identityMigrationPlan) write(old, destination string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	if old != "" {
		if info, err := os.Lstat(old); err == nil {
			if !info.Mode().IsRegular() {
				return fmt.Errorf("legacy state file %s is not a regular file", old)
			}
			// Preserve each old ledger/answer as recovery data outside its
			// active location. Unlike generated sources, these are no longer
			// referenced by normal reads after conversion.
			plan.Moves = append(plan.Moves, identityMigrationMove{old, old + ".aact-v1-backup"})
		} else if !os.IsNotExist(err) {
			return err
		}
	}
	plan.Writes = append(plan.Writes, identityMigrationWrite{Path: destination, Data: data})
	return nil
}

func (s *Store) validateIdentityMigration(plan identityMigrationPlan) error {
	removed := map[string]bool{}
	destinations := map[string]string{}
	for _, move := range plan.Moves {
		if _, err := instanceRemovalRelativePath(s.root, move.From); err != nil {
			return err
		}
		if _, err := instanceRemovalRelativePath(s.root, move.To); err != nil {
			return err
		}
		if _, exists := destinations[move.To]; exists || removed[move.From] {
			return fmt.Errorf("conflicting identity migration paths at %s", move.To)
		}
		if _, err := os.Lstat(move.To); err == nil {
			return fmt.Errorf("identity migration destination already exists: %s", move.To)
		} else if !os.IsNotExist(err) {
			return err
		}
		removed[move.From] = true
		destinations[move.To] = move.From
	}
	for _, copy := range plan.Copies {
		if _, err := instanceRemovalRelativePath(s.root, copy.From); err != nil {
			return err
		}
		if _, err := instanceRemovalRelativePath(s.root, copy.To); err != nil {
			return err
		}
		if prev, exists := destinations[copy.To]; exists && prev != copy.From {
			return fmt.Errorf("conflicting generated artifacts at %s", copy.To)
		}
		if _, err := os.Lstat(copy.To); err == nil {
			return fmt.Errorf("generated migration destination already exists: %s", copy.To)
		} else if !os.IsNotExist(err) {
			return err
		}
		destinations[copy.To] = copy.From
	}
	for _, write := range plan.Writes {
		if _, err := instanceRemovalRelativePath(s.root, write.Path); err != nil {
			return err
		}
		if _, duplicate := destinations[write.Path]; duplicate {
			return fmt.Errorf("multiple converted records would use %s", write.Path)
		}
		if _, err := os.Lstat(write.Path); err == nil && !removed[write.Path] {
			return fmt.Errorf("converted state destination already exists: %s", write.Path)
		} else if err != nil && !os.IsNotExist(err) {
			return err
		}
		destinations[write.Path] = write.Path
	}
	for _, link := range plan.Links {
		if _, err := os.Lstat(link.Backup); err == nil {
			return fmt.Errorf("skill migration backup already exists: %s", link.Backup)
		} else if !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

func (s *Store) applyIdentityMigration(ctx context.Context, plan identityMigrationPlan) error {
	writes := map[string]json.RawMessage{}
	for _, write := range plan.Writes {
		writes[write.Path] = write.Data
	}
	for _, move := range plan.Moves {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := migrateIdentityMove(move, writes[move.From]); err != nil {
			return err
		}
	}
	for _, copy := range plan.Copies {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := migrateIdentityCopy(ctx, copy); err != nil {
			return err
		}
	}
	for _, link := range plan.Links {
		if err := migrateIdentityLink(link); err != nil {
			return err
		}
	}
	for _, write := range plan.Writes {
		if err := WriteAtomic(write.Path, write.Data, 0600); err != nil {
			return err
		}
	}
	if len(plan.References) > 0 {
		if err := s.SaveRuntimeReferences(plan.References); err != nil {
			return err
		}
	}
	if len(plan.RetainedSources) > 0 {
		if err := WriteJSON(filepath.Join(s.root, "manager", "identity-migration-report.json"), struct {
			Version         int      `json:"version"`
			RetainedSources []string `json:"retained_generated_sources"`
		}{identityMigrationVersion, plan.RetainedSources}); err != nil {
			return err
		}
	}
	if err := WriteJSON(s.identityMarker(), identityMigrationVersion); err != nil {
		return err
	}
	return os.Remove(s.identityJournal())
}

func migrateIdentityMove(move identityMigrationMove, replacement []byte) error {
	_, fromErr := os.Lstat(move.From)
	_, toErr := os.Lstat(move.To)
	if os.IsNotExist(fromErr) && toErr == nil {
		return nil
	}
	if fromErr == nil && toErr == nil && len(replacement) > 0 {
		current, err := os.ReadFile(move.From)
		var compactCurrent, compactReplacement bytes.Buffer
		if err == nil && json.Compact(&compactCurrent, current) == nil && json.Compact(&compactReplacement, replacement) == nil && bytes.Equal(compactCurrent.Bytes(), compactReplacement.Bytes()) {
			return nil
		}
	}
	if fromErr != nil {
		return fromErr
	}
	if !os.IsNotExist(toErr) {
		return fmt.Errorf("identity migration destination unavailable: %s", move.To)
	}
	if err := os.MkdirAll(filepath.Dir(move.To), 0700); err != nil {
		return err
	}
	return os.Rename(move.From, move.To)
}

func migrateIdentityCopy(ctx context.Context, copy identityMigrationMove) error {
	if _, err := os.Lstat(copy.To); err == nil {
		oldDigest, err := migrationDigest(ctx, copy.From)
		if err != nil {
			return err
		}
		newDigest, err := migrationDigest(ctx, copy.To)
		if err != nil || oldDigest != newDigest {
			return fmt.Errorf("copied generated artifact %s differs from its source", copy.To)
		}
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(copy.To), 0700); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(filepath.Dir(copy.To), ".identity-copy-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	staged := filepath.Join(stage, "artifact")
	if err := render.CopyTree(ctx, copy.From, staged); err != nil {
		return err
	}
	return os.Rename(staged, copy.To)
}

func migrateIdentityLink(link identityMigrationLink) error {
	if current, err := os.Readlink(link.Path); err == nil {
		if !filepath.IsAbs(current) {
			current = filepath.Join(filepath.Dir(link.Path), current)
		}
		if filepath.Clean(current) == filepath.Clean(link.New) {
			if err := os.Remove(link.Backup); err != nil && !os.IsNotExist(err) {
				return err
			}
			return nil
		}
		if filepath.Clean(current) != filepath.Clean(link.Old) {
			return fmt.Errorf("generated skill link changed during migration: %s", link.Path)
		}
		if err := os.Rename(link.Path, link.Backup); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	backup, err := os.Lstat(link.Backup)
	if err != nil || backup.Mode()&fs.ModeSymlink == 0 {
		return fmt.Errorf("migration link backup is missing or invalid: %s", link.Backup)
	}
	if err := os.Symlink(link.New, link.Path); err != nil {
		return errors.Join(err, os.Rename(link.Backup, link.Path))
	}
	return os.Remove(link.Backup)
}

// LegacyVaultMigrationKeys exposes the pre-instance-ID ledger only to the
// standalone legacy Vault migration command. That migration must run before
// instance identity conversion when upgrading releases with old Vault values.
func (s *Store) LegacyVaultMigrationKeys() ([]LegacyIdentityKey, bool, error) {
	instances, installations, _, err := s.readLegacyIdentityLedgers()
	if err != nil {
		return nil, false, err
	}
	if instances.Version == identityMigrationVersion || installations.Version == identityMigrationVersion {
		if (instances.Version == 0 || instances.Version == identityMigrationVersion) && (installations.Version == 0 || installations.Version == identityMigrationVersion) {
			return nil, false, nil
		}
		return nil, false, errors.New("mixed instance identity versions; complete the identity migration")
	}
	if instances.Version != 0 && instances.Version != 1 || installations.Version != 0 && installations.Version != 1 {
		return nil, false, errors.New("unsupported legacy instance or installation ledger version")
	}
	keys := make([]LegacyIdentityKey, 0, len(instances.Instances)+len(installations.Installations))
	for _, row := range instances.Instances {
		keys = append(keys, row.Key)
	}
	for _, row := range installations.Installations {
		keys = append(keys, row.Key.parent())
	}
	return keys, true, nil
}

func (s *Store) LegacyVaultMigrationAuthDir(key LegacyIdentityKey) (string, error) {
	var aliases map[string]string
	if err := readJSON(filepath.Join(s.root, "manager", "auth-aliases.json"), &aliases); err != nil && !os.IsNotExist(err) {
		return "", err
	}
	if path := aliases[key.ID()]; path != "" {
		return path, nil
	}
	return filepath.Join(s.root, "instances", key.ID(), "auth"), nil
}

func (s *Store) legacyVaultMigrationAnswers(key LegacyIdentityKey) (answerRecord, error) {
	var answer answerRecord
	if err := readJSON(filepath.Join(s.root, "answers", key.ID()+".json"), &answer); err != nil && !os.IsNotExist(err) {
		return answer, err
	}
	if answer.Version != 0 && answer.Version != 1 {
		return answer, errors.New("unsupported legacy answer version")
	}
	if answer.VaultInputBindings == nil {
		answer.VaultInputBindings = map[string]VaultInputBinding{}
	}
	return answer, nil
}

func (s *Store) LegacyVaultMigrationBindings(key LegacyIdentityKey) (map[string]VaultInputBinding, error) {
	answer, err := s.legacyVaultMigrationAnswers(key)
	return answer.VaultInputBindings, err
}

func (s *Store) SaveLegacyVaultMigrationBindings(key LegacyIdentityKey, bindings map[string]VaultInputBinding) error {
	if s.readonly {
		return ErrReadOnly
	}
	answer, err := s.legacyVaultMigrationAnswers(key)
	if err != nil {
		return err
	}
	answer.Version = 1
	answer.VaultInputBindings = bindings
	if answer.Values == nil {
		answer.Values = map[string]any{}
	}
	return WriteJSON(filepath.Join(s.root, "answers", key.ID()+".json"), answer)
}
