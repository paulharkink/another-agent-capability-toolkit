package config

import (
	"fmt"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/catalog"
)

// RuntimeInstance describes one runtime and the targets it serves.
type RuntimeInstance struct {
	Name    string        `json:"name"`
	Targets []InstanceRef `json:"targets"`
}

// TargetInstances maps configured targets to runtime instances using the
// capability's declared mapping. Target configurations remain independent.
func TargetInstances(capability catalog.Package, targets []InstanceRef) ([]RuntimeInstance, error) {
	for _, target := range targets {
		if target.CapabilityID != capability.ID {
			return nil, fmt.Errorf("target %q belongs to capability %q, not %q", target.Name, target.CapabilityID, capability.ID)
		}
	}
	switch capability.InstanceMapping() {
	case "per-target":
		instances := make([]RuntimeInstance, 0, len(targets))
		for _, target := range targets {
			instances = append(instances, RuntimeInstance{Name: target.Name, Targets: []InstanceRef{target}})
		}
		return instances, nil
	case "shared":
		if len(targets) == 0 {
			return []RuntimeInstance{}, nil
		}
		return []RuntimeInstance{{Name: capability.Name, Targets: append([]InstanceRef(nil), targets...)}}, nil
	default:
		return nil, fmt.Errorf("invalid instances mapping %q", capability.InstanceMapping())
	}
}
