package polyrepo

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"os"
	"strings"
	"sync"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/state"
)

type Repository struct {
	Host string `json:"host"`
	Name string `json:"name"`
	Path string `json:"path"`
	Note string `json:"note,omitempty"`
}

// ParseRepositoryMap reads the local inventory table from the generated skill body.
func ParseRepositoryMap(content string) ([]Repository, error) {
	scanner := bufio.NewScanner(strings.NewReader(content))
	scanner.Buffer(make([]byte, 4096), 16<<20)
	const header = "| Host | Repository | Local path | Notes |"
	found, separator := false, false
	repositories := []Repository{}
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !found {
			if line == header {
				found = true
			}
			continue
		}
		if !separator {
			if line != "| --- | --- | --- | --- |" {
				return nil, errors.New("repository map has an invalid table separator")
			}
			separator = true
			continue
		}
		if line == "" {
			break
		}
		if !strings.HasPrefix(line, "|") {
			return nil, errors.New("repository map has an invalid table row")
		}
		cells := strings.Split(line, "|")
		if len(cells) != 6 || strings.TrimSpace(cells[0]) != "" || strings.TrimSpace(cells[5]) != "" {
			return nil, errors.New("repository map has an invalid table row")
		}
		values := make([]string, 3)
		for i := range values {
			cell := strings.TrimSpace(cells[i+1])
			if len(cell) < 3 || cell[0] != '`' || cell[len(cell)-1] != '`' {
				return nil, errors.New("repository map has an invalid repository field")
			}
			values[i] = cell[1 : len(cell)-1]
			if strings.TrimSpace(values[i]) == "" {
				return nil, errors.New("repository map has an empty repository field")
			}
		}
		note := strings.TrimPrefix(strings.TrimSuffix(cells[4], " "), " ")
		note = html.UnescapeString(strings.ReplaceAll(note, "<br>", "\n"))
		repositories = append(repositories, Repository{Host: values[0], Name: values[1], Path: values[2], Note: note})
	}
	if err := scanner.Err(); err != nil {
		return nil, errors.New("repository map is too large or could not be read")
	}
	if !found || !separator {
		return nil, errors.New("repository map table was not found")
	}
	return repositories, nil
}

type RepositoryCache struct {
	path string
	mu   sync.Mutex
}

func NewRepositoryCache(path string) *RepositoryCache { return &RepositoryCache{path: path} }

type cachedRepositoryMap struct {
	Address      string       `json:"address"`
	Repositories []Repository `json:"repositories"`
}

func (c *RepositoryCache) read() (map[string]cachedRepositoryMap, error) {
	data, err := os.ReadFile(c.path)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]cachedRepositoryMap{}, nil
	}
	if err != nil {
		return nil, err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil || raw == nil {
		return nil, errors.New("repository map cache is invalid")
	}
	maps := make(map[string]cachedRepositoryMap, len(raw))
	for target, data := range raw {
		var entry cachedRepositoryMap
		if len(data) > 0 && data[0] == '[' {
			if err := json.Unmarshal(data, &entry.Repositories); err != nil {
				return nil, errors.New("repository map cache is invalid")
			}
		} else if err := json.Unmarshal(data, &entry); err != nil || entry.Repositories == nil {
			return nil, errors.New("repository map cache is invalid")
		}
		maps[target] = entry
	}
	return maps, nil
}

func (c *RepositoryCache) Read() (map[string][]Repository, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entries, err := c.read()
	if err != nil {
		return nil, err
	}
	maps := make(map[string][]Repository, len(entries))
	for name, entry := range entries {
		maps[name] = entry.Repositories
	}
	return maps, nil
}

// ReplaceForAddress binds a refreshed inventory to the OpenCode service that produced it.
func (c *RepositoryCache) ReplaceForAddress(target, address string, repos []Repository) error {
	if strings.TrimSpace(address) == "" {
		return errors.New("target address is required")
	}
	return c.replace(target, address, repos)
}

func (c *RepositoryCache) GetForAddress(target, address string) ([]Repository, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	maps, err := c.read()
	if err != nil {
		return nil, false, err
	}
	entry, ok := maps[target]
	if !ok {
		return nil, false, nil
	}
	if entry.Address == "" || entry.Address != address {
		return nil, false, fmt.Errorf("repository map for target %q is stale; refresh it explicitly", target)
	}
	return entry.Repositories, true, nil
}

func (c *RepositoryCache) replace(target, address string, repos []Repository) error {
	if strings.TrimSpace(target) == "" {
		return errors.New("target name is required")
	}
	for _, repo := range repos {
		if strings.TrimSpace(repo.Host) == "" || strings.TrimSpace(repo.Name) == "" || strings.TrimSpace(repo.Path) == "" {
			return errors.New("repository map contains an incomplete entry")
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	maps, err := c.read()
	if err != nil {
		return err
	}
	maps[target] = cachedRepositoryMap{Address: address, Repositories: append([]Repository{}, repos...)}
	data, err := json.Marshal(maps)
	if err != nil {
		return err
	}
	return state.WriteAtomic(c.path, data, 0600)
}
