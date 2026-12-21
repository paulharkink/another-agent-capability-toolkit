package app

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/catalog"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/config"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/mcp"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/render"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/state"
)

func (s *Service) skillReaderArtifactDir(key state.Key, skill string) string {
	return filepath.Join(s.Store.KeyDir(key.Parent()), "saved-skills", skill)
}

func (s *Service) hasSkillReader(capability, skill string) bool {
	for _, consumer := range s.Source.Catalog {
		for _, definition := range consumer.MCPDefinitions() {
			for _, reader := range definition.SkillReaders {
				if reader.Capability == capability && reader.Skill == skill {
					return true
				}
			}
		}
	}
	return false
}

// saveSkillReaderArtifact publishes the displayed generator result without
// running a generator. The directory inode remains stable for running readers.
func (s *Service) saveSkillReaderArtifact(ctx context.Context, p catalog.Package, instance config.Instance, key state.Key, values map[string]any, skillName string, generated map[string]any) error {
	var selected *catalog.Skill
	for _, skill := range p.SkillDefinitions() {
		if skill.Name == skillName {
			copy := skill
			selected = &copy
			break
		}
	}
	if selected == nil {
		return fmt.Errorf("skill %q is not declared by capability %q", skillName, p.ID)
	}
	manifest := s.Source.ManifestPath
	if manifest == "" {
		manifest = filepath.Join(s.Source.Root, "aact.toml")
	}
	stage, err := (render.Renderer{Generated: generated, PackManifest: manifest}).StageSkill(ctx, p, *selected, values, instance, s.Store.GeneratedDir(key.Parent()))
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	return s.publishSkillReaderArtifact(ctx, key, skillName, stage)
}

func (s *Service) publishSkillReaderArtifact(ctx context.Context, key state.Key, skillName, stage string) error {
	destination := s.skillReaderArtifactDir(key, skillName)
	if err := os.MkdirAll(destination, 0755); err != nil {
		return err
	}
	retained := map[string]bool{".": true}
	if err := filepath.WalkDir(stage, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(stage, path)
		if err != nil {
			return err
		}
		retained[rel] = true
		dst := filepath.Join(destination, rel)
		if entry.IsDir() {
			return os.MkdirAll(dst, 0755)
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("saved skill contains unsupported file %q", rel)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return state.WriteAtomic(dst, data, 0644)
	}); err != nil {
		return err
	}
	var obsolete []string
	if err := filepath.WalkDir(destination, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(destination, path)
		if err != nil {
			return err
		}
		if !retained[rel] {
			obsolete = append(obsolete, path)
		}
		return nil
	}); err != nil {
		return err
	}
	sort.Slice(obsolete, func(i, j int) bool { return len(obsolete[i]) > len(obsolete[j]) })
	for _, path := range obsolete {
		if err := os.Remove(path); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) skillReaderMount(reader catalog.SkillReader) (mcp.Mount, error) {
	p, err := s.packageByID(reader.Capability)
	if err != nil {
		return mcp.Mount{}, fmt.Errorf("skill reader capability %q is unavailable: %w", reader.Capability, err)
	}
	found := false
	for _, skill := range p.SkillDefinitions() {
		if skill.Name == reader.Skill {
			found = true
			break
		}
	}
	if !found {
		return mcp.Mount{}, fmt.Errorf("skill reader %s/%s is not declared", reader.Capability, reader.Skill)
	}
	var key state.Key
	if p.InstanceMapping() == "shared" {
		key, err = s.Store.LocalInstanceKey(s.Source.ID, p.ID, p.ID)
		if err != nil {
			return mcp.Mount{}, err
		}
		records, err := s.Store.Instances()
		if err != nil {
			return mcp.Mount{}, err
		}
		exists := false
		for _, record := range records {
			if record.Key == key {
				exists = true
				break
			}
		}
		if !exists {
			return mcp.Mount{}, fmt.Errorf("configure and save the %q skill reader producer first", reader.Capability)
		}
	} else {
		instances, err := s.instancesForCapability(p.ID)
		if err != nil {
			return mcp.Mount{}, err
		}
		if len(instances) != 1 {
			return mcp.Mount{}, fmt.Errorf("skill reader %s/%s requires exactly one producer instance; found %d", reader.Capability, reader.Skill, len(instances))
		}
		key, err = s.Store.ResolveInstanceKey(s.Source.ID, p.ID, instances[0].Ref.Name)
		if err != nil {
			return mcp.Mount{}, err
		}
	}
	dir := s.skillReaderArtifactDir(key, reader.Skill)
	info, err := os.Stat(filepath.Join(dir, "SKILL.md"))
	if err != nil || !info.Mode().IsRegular() {
		return mcp.Mount{}, fmt.Errorf("skill reader %s/%s has no saved skill; configure, scan and save its producer", reader.Capability, reader.Skill)
	}
	if strings.TrimSpace(reader.Destination) == "" {
		return mcp.Mount{}, fmt.Errorf("skill reader destination is missing")
	}
	return mcp.Mount{Source: dir, Destination: reader.Destination, ReadOnly: true}, nil
}
