package integration_test

import (
	"path/filepath"
	"testing"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/polyrepo"
)

func TestPolyrepoCachesEachTargetRepositoryMap(t *testing.T) {
	path := filepath.Join(t.TempDir(), "maps.json")
	cache := polyrepo.NewRepositoryCache(path)
	wsl := []polyrepo.Repository{{Host: "git.example", Name: "team/project", Path: "/home/fixture/project"}}
	windows := []polyrepo.Repository{{Host: "git.example", Name: "team/project", Path: `C:\work\project`}}
	if err := cache.ReplaceForAddress("wsl", "http://wsl.example", wsl); err != nil {
		t.Fatal(err)
	}
	if err := cache.ReplaceForAddress("windows", "http://windows.example", windows); err != nil {
		t.Fatal(err)
	}
	reopened := polyrepo.NewRepositoryCache(path)
	maps, err := reopened.Read()
	if err != nil || len(maps) != 2 || len(maps["wsl"]) != 1 || maps["wsl"][0].Path != wsl[0].Path || maps["windows"][0].Path != windows[0].Path {
		t.Fatalf("target maps were not preserved: %+v %v", maps, err)
	}
	if err := reopened.ReplaceForAddress("wsl", "http://wsl.example", []polyrepo.Repository{}); err != nil {
		t.Fatal(err)
	}
	maps, err = reopened.Read()
	if err != nil || len(maps["wsl"]) != 0 || len(maps["windows"]) != 1 {
		t.Fatalf("refresh changed another target's map: %+v %v", maps, err)
	}
}
