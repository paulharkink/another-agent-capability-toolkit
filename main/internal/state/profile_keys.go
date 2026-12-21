package state

import "fmt"

// LocalInstanceKey creates the stable identity for a locally configured instance.
func (s *Store) LocalInstanceKey(packID, capabilityID, instanceName string) (Key, error) {
	if packID == "" || capabilityID == "" || instanceName == "" {
		return Key{}, fmt.Errorf("Capability Pack, capability and instance names are required")
	}
	owner, err := s.InstallationID()
	if err != nil {
		return Key{}, err
	}
	return NewInstanceKey(owner, packID, capabilityID, instanceName), nil
}

// ResolveInstanceKey resolves a configured target to its local Capability
// Instance. Pack presets whose target has not been configured yet use the
// ordinary one-target instance identity.
func (s *Store) ResolveInstanceKey(packID, capabilityID, targetName string) (Key, error) {
	instance, err := s.LocalInstanceKey(packID, capabilityID, targetName)
	if err != nil {
		return Key{}, err
	}
	owner, err := s.InstallationID()
	if err != nil {
		return Key{}, err
	}
	profiles, err := s.Instances()
	if err != nil {
		return Key{}, err
	}
	installations, err := s.Installations()
	if err != nil {
		return Key{}, err
	}
	matched := map[Key]bool{}
	consider := func(key Key) {
		if key.Source != packID || key.Package != capabilityID || key.Target != targetName || key.InstanceID != InstanceID(owner, packID, capabilityID, key.Instance) {
			return
		}
		key.MCPDefinition = ""
		matched[key] = true
	}
	for _, record := range profiles {
		consider(record.Key)
	}
	for _, record := range installations {
		consider(record.Key)
	}
	if len(matched) > 1 {
		return Key{}, fmt.Errorf("target %s/%s/%s belongs to multiple local instances", packID, capabilityID, targetName)
	}
	for key := range matched {
		return key, nil
	}
	instance.Target = targetName
	return instance, nil
}

// ResolveProfileKey is retained for source compatibility.
func (s *Store) ResolveProfileKey(packID, capabilityID, name string) (Key, error) {
	return s.ResolveInstanceKey(packID, capabilityID, name)
}
