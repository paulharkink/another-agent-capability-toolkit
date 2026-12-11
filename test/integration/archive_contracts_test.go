package integration_test

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"debug/elf"
	"debug/macho"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestArchiveContracts(t *testing.T) {
	dir := os.Getenv("AACT_ARCHIVE_DIR")
	if dir == "" {
		t.Skip("set AACT_ARCHIVE_DIR to a completed GoReleaser snapshot")
	}
	archives, _ := filepath.Glob(filepath.Join(dir, "aact_*.tar.gz"))
	windows, _ := filepath.Glob(filepath.Join(dir, "aact_*.zip"))
	archives = append(archives, windows...)
	if len(archives) != 6 {
		t.Fatalf("expected six OS/arch archives, found %d in %s", len(archives), dir)
	}
	checksums, err := os.ReadFile(filepath.Join(dir, "checksums.txt"))
	if err != nil {
		t.Fatal(err)
	}
	nativeRoot := t.TempDir()
	nativeFound := false
	for _, path := range archives {
		t.Run(filepath.Base(path), func(t *testing.T) {
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			digest := sha256.Sum256(data)
			if !strings.Contains(string(checksums), hex.EncodeToString(digest[:])+"  "+filepath.Base(path)) {
				t.Fatal("published archive checksum mismatch")
			}
			sizes := map[string]int64{}
			approvalBinaries := map[string]bool{}
			for _, name := range []string{"dist/helpers/approval-linux-amd64", "dist/helpers/approval-linux-arm64"} {
				approvalBinaries[name] = false
			}
			const macPrompt = "bin/aact-approval-prompt"
			darwin := strings.Contains(filepath.Base(path), "_darwin_")
			if darwin {
				approvalBinaries[macPrompt] = false
			}
			native := strings.Contains(filepath.Base(path), "_"+runtime.GOOS+"_"+runtime.GOARCH+".")
			extract := func(name string, mode os.FileMode, r io.Reader) error {
				name = strings.TrimPrefix(name, "./")
				if name == "" || strings.HasSuffix(name, "/") {
					return nil
				}
				clean := filepath.Clean(filepath.FromSlash(name))
				if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
					return fmt.Errorf("unsafe archive entry %q", name)
				}
				if expected, found := approvalBinaries[name]; found {
					if expected {
						return fmt.Errorf("duplicate approval executable %s", name)
					}
					if mode.Perm()&0111 != 0111 {
						return fmt.Errorf("missing execute permissions on %s", name)
					}
					b, err := io.ReadAll(r)
					if err != nil {
						return err
					}
					verifyArchiveApprovalBinary(t, name, b)
					approvalBinaries[name] = true
					r = bytes.NewReader(b)
				}
				if native {
					dest := filepath.Join(nativeRoot, clean)
					if err := os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
						return err
					}
					b, err := io.ReadAll(r)
					if err != nil {
						return err
					}
					return os.WriteFile(dest, b, mode)
				}
				return nil
			}
			if strings.HasSuffix(path, ".zip") {
				z, err := zip.OpenReader(path)
				if err != nil {
					t.Fatal(err)
				}
				defer z.Close()
				for _, f := range z.File {
					sizes[strings.TrimPrefix(f.Name, "./")] = int64(f.UncompressedSize64)
					r, err := f.Open()
					if err != nil {
						t.Fatal(err)
					}
					err = extract(f.Name, f.Mode(), r)
					r.Close()
					if err != nil {
						t.Fatal(err)
					}
				}
			} else {
				f, err := os.Open(path)
				if err != nil {
					t.Fatal(err)
				}
				defer f.Close()
				gz, err := gzip.NewReader(f)
				if err != nil {
					t.Fatal(err)
				}
				defer gz.Close()
				tr := tar.NewReader(gz)
				for {
					h, err := tr.Next()
					if err == io.EOF {
						break
					}
					if err != nil {
						t.Fatal(err)
					}
					sizes[strings.TrimPrefix(h.Name, "./")] = h.Size
					if h.Typeflag == tar.TypeReg {
						if err := extract(h.Name, os.FileMode(h.Mode), tr); err != nil {
							t.Fatal(err)
						}
					}
				}
			}
			for name, found := range approvalBinaries {
				if !found {
					t.Errorf("missing approval executable %s", name)
				}
			}
			if _, found := sizes[macPrompt]; found && !darwin {
				t.Errorf("unexpected macOS prompt in %s", filepath.Base(path))
			}
			suffix := ""
			if strings.Contains(filepath.Base(path), "_windows_") {
				suffix = ".exe"
			}
			for _, name := range []string{"bin/aact", "bin/inspector-helper", "bin/find-session", "bin/repo-map", "packages/cluster-inspector/bin/inspector-helper", "packages/grafana-inspector/bin/inspector-helper", "packages/azure-inspector/bin/inspector-helper", "packages/find-session/bin/find-session", "packages/git-repo-map/bin/repo-map"} {
				if sizes[name+suffix] <= 0 {
					t.Errorf("missing executable %s", name+suffix)
				}
			}
			for _, name := range []string{
				"README.md", "LICENSE", "install.sh", "install.ps1", "packages/cluster-inspector/package.toml", "packages/git-provider/package.toml",
				"packages/polyrepo/container/Dockerfile",
				"packages/polyrepo/container/LICENSE",
				"packages/polyrepo/container/THIRD_PARTY_NOTICES.md",
				"packages/polyrepo/container/bin/aact-polyrepo-linux-amd64",
				"packages/polyrepo/container/bin/aact-polyrepo-linux-arm64",
				"main/packages/git-provider/mcp/github/Dockerfile",
				"main/packages/git-provider/mcp/github/child_process_windows.go",
				"main/packages/git-provider/mcp/gitlab/Dockerfile",
				"main/packages/git-provider/mcp/bitbucket/Dockerfile",
				"main/packages/git-provider/mcp/bitbucket/search-client.integration.test.mjs",
				"main/packages/git-provider/mcp/bitbucket/search-client.patch",
				"images/browser-authentication-helper/Dockerfile",
				"images/browser-authentication-helper/README.md",
				"images/browser-authentication-helper/browser_auth.py",
				"images/browser-authentication-helper/browser-authentication-helper",
				"images/browser-authentication-helper/requirements.txt",
				"scripts/approval/README.md",
				"scripts/approval/org.aact.approval.policy.in",
			} {
				if sizes[name] <= 0 {
					t.Errorf("missing resource %s", name)
				}
			}
			nativeFound = nativeFound || native
		})
	}
	if !nativeFound {
		t.Skip("archives have no binary native to this verification host")
	}
	exe := filepath.Join(nativeRoot, "bin", "aact")
	if runtime.GOOS == "windows" {
		exe += ".exe"
	}
	home := t.TempDir()
	stateRoot := t.TempDir()
	cmd := exec.Command(exe, "catalog", "--state-dir", stateRoot, "--json")
	cmd.Dir = home
	cmd.Env = append(os.Environ(), "HOME="+home, "USERPROFILE="+home, "AACT_CONFIG=")
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "git-provider") {
		t.Fatalf("native unpacked archive catalog: %v %s", err, out)
	}
}

func verifyArchiveApprovalBinary(t *testing.T, name string, data []byte) {
	t.Helper()
	r := bytes.NewReader(data)
	if name == "bin/aact-approval-prompt" {
		prompt, err := macho.NewFatFile(r)
		if err != nil {
			t.Fatalf("read universal macOS prompt: %v", err)
		}
		cpus := map[macho.Cpu]bool{}
		for _, arch := range prompt.Arches {
			cpus[arch.Cpu] = true
		}
		if len(prompt.Arches) != 2 || !cpus[macho.CpuAmd64] || !cpus[macho.CpuArm64] {
			t.Fatalf("expected arm64 and amd64 prompt slices, got %v", cpus)
		}
		return
	}

	approval, err := elf.NewFile(r)
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	want := elf.EM_X86_64
	if strings.HasSuffix(name, "-arm64") {
		want = elf.EM_AARCH64
	}
	if approval.Machine != want {
		t.Errorf("%s machine = %v, want %v", name, approval.Machine, want)
	}
	for _, program := range approval.Progs {
		if program.Type == elf.PT_INTERP || program.Type == elf.PT_DYNAMIC {
			t.Errorf("%s contains dynamic program header %s", name, program.Type)
		}
	}
}
