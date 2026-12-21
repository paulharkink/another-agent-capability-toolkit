//go:build integration

package integration

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/mcp"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/state"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/vault"
)

// A successful upgrade must replace a locally owned running MCP but must not
// resurrect an instance that the user had stopped before the upgrade.
func TestVersionInstallReplacesRunningMCPAndLeavesStoppedInstance(t *testing.T) {
	runVersionUpgradeMCPScenario(t, upgradeScenario{})
}

func TestVersionInstallReportsUnavailablePackWithoutStoppingItsMCP(t *testing.T) {
	runVersionUpgradeMCPScenario(t, upgradeScenario{unavailablePack: true})
}

func TestDirectInstallerReplacesRunningMCPs(t *testing.T) {
	runVersionUpgradeMCPScenario(t, upgradeScenario{directInstaller: true})
}

func TestDirectInstallerMigratesLegacyInstanceIdentity(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses the Unix installer")
	}
	const targetVersion = "1.2.3"
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	packID, registration := "identity-upgrade-"+suffix, "identity-upgrade-"+suffix
	imageBase := "aact-test/" + packID
	oldImage, newImage := imageBase+":0.9.3", imageBase+":"+targetVersion
	docker := func(args ...string) string {
		t.Helper()
		output, err := exec.CommandContext(t.Context(), "docker", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("docker %s: %v: %s", args[0], err, output)
		}
		return strings.TrimSpace(string(output))
	}
	t.Cleanup(func() {
		_ = exec.Command("docker", "rm", "-f", "aact-"+registration).Run()
		ids, _ := exec.Command("docker", "ps", "--all", "--quiet", "--filter", "label=aact.registration_name="+registration).Output()
		for _, id := range strings.Fields(string(ids)) {
			_ = exec.Command("docker", "rm", "-f", id).Run()
		}
		_ = exec.Command("docker", "image", "rm", oldImage, newImage).Run()
	})
	fixturePath, err := filepath.Abs("../../testdata/mcp-fixture")
	if err != nil {
		t.Fatal(err)
	}
	fixture := fixtureWithPrefetchedPythonBase(t, fixturePath)
	if err := os.WriteFile(filepath.Join(fixture, "profile.txt"), []byte("identity-upgrade-fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	dockerfile := filepath.Join(fixture, "Dockerfile")
	contents, err := os.ReadFile(dockerfile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dockerfile, append(contents, []byte("\nCOPY profile.txt /fixture/profile.txt\n")...), 0600); err != nil {
		t.Fatal(err)
	}
	docker("build", "-t", oldImage, fixture)
	docker("tag", oldImage, newImage)
	arch := map[string]string{"aarch64": "arm64", "x86_64": "amd64"}[docker("info", "--format", "{{.Architecture}}")]
	if arch == "" {
		t.Fatal("unsupported fixture Docker architecture")
	}
	helper := filepath.Join(t.TempDir(), "handoff")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", helper, "./main/cmd/aact-vault-handoff")
	build.Dir = filepath.Join("..", "..")
	build.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+arch, "CGO_ENABLED=0")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build handoff: %v: %s", err, output)
	}
	versionFlags := fmt.Sprintf("-X=github.com/paulharkink/another-agent-capability-toolkit/main/internal/cli.Version=%s -X=github.com/paulharkink/another-agent-capability-toolkit/main/internal/versioninfo.Version=%s -X=github.com/paulharkink/another-agent-capability-toolkit/main/internal/versioninfo.ImageVersion=%s", targetVersion, targetVersion, targetVersion)
	newBinary := buildIntegrationBinary(t, "identity-migration-installer-"+targetVersion, versionFlags)
	binaryContents, err := os.ReadFile(newBinary)
	if err != nil {
		t.Fatal(err)
	}
	_, root, _, _, releaseServer := startVersionInstallFixtureForVersion(t, targetVersion, "synthetic-identity-upgrade-password", true, binaryContents)
	defer releaseServer.Close()
	env := versionInstallEnvironment(t, root, releaseServer.URL+"/releases")
	env = append(env, "AACT_VAULT_API_BIND_IP=", "AACT_VAULT_HANDOFF_HELPER="+helper)
	store, err := state.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	owner, err := store.InstallationID()
	if err != nil {
		t.Fatal(err)
	}
	pack := t.TempDir()
	for _, path := range []string{filepath.Join(pack, "fixture"), filepath.Join(pack, "instances", "fixture")} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	write := func(path, contents string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(pack, "aact.toml"), fmt.Sprintf("schema_version = 1\npack_id = %q\n[instances]\nroot = \"./instances\"\n[[catalog]]\nid = \"fixture\"\nsource = \"./fixture\"\n", packID))
	write(filepath.Join(pack, "fixture", "package.toml"), fmt.Sprintf("schema_version = 1\nid = \"fixture\"\nname = \"Fixture\"\n[[inputs]]\nname = \"local_port\"\ntype = \"integer\"\nconfig_key = \"mcp.local_port\"\n[[inputs]]\nname = \"registration_name\"\ntype = \"string\"\nconfig_key = \"mcp.registration_name\"\n[mcp]\nname = \"fixture\"\nruntime = \"docker\"\nrelease_image = %q\ntransport = \"streamable-http\"\ncontainer_port = 8765\nhost_port_input = \"local_port\"\nregistration_name_input = \"registration_name\"\nendpoint_path = \"/mcp\"\n", imageBase+":{aact_version}"))
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()
	write(filepath.Join(pack, "instances", "fixture", "running.toml"), fmt.Sprintf("[mcp]\nlocal_port = %d\nregistration_name = %q\n", port, registration))
	legacy := state.LegacyIdentityKey{Source: packID, Package: "fixture", Target: "running"}
	endpoint := fmt.Sprintf("http://127.0.0.1:%d/mcp", port)
	oldContainer := docker("run", "-d", "--name", "aact-"+registration, "-p", fmt.Sprintf("127.0.0.1:%d:8765", port),
		"--label", "aact.managed=1", "--label", "aact.owner="+owner, "--label", "aact.key="+legacy.ID(),
		"--label", "aact.source="+packID, "--label", "aact.package=fixture", "--label", "aact.target=running",
		"--label", "aact.registration_name="+registration, "--label", "aact.url="+endpoint,
		"--label", "aact.configured_host_port="+fmt.Sprint(port), "--label", "aact.container_port=8765", oldImage)
	// This is the wire format saved by the old CLI, including its single-MCP
	// key whose definition name was omitted.
	if err := state.WriteJSON(filepath.Join(root, "manager", "instances.json"), map[string]any{
		"version": 1, "instances": []map[string]any{{"key": legacy, "local": true, "name": "running"}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := state.WriteJSON(filepath.Join(root, "manager", "installations.json"), map[string]any{
		"version": 1, "installations": []map[string]any{{
			"key": legacy, "agent_id": "docker", "component": "runtime", "mode": "docker",
			"destination": "aact-" + registration, "source_path": oldContainer, "url": endpoint, "last_action": "start",
		}},
	}); err != nil {
		t.Fatal(err)
	}
	archive := installerArchiveWithNative(t, binaryContents, "identity migration upgrade fixture")
	archiveName := fmt.Sprintf("aact_%s_%s_%s.tar.gz", targetVersion, runtime.GOOS, versionInstallerArch())
	archivePath := filepath.Join(t.TempDir(), archiveName)
	if err := os.WriteFile(archivePath, archive, 0600); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(archive)
	write(filepath.Join(filepath.Dir(archivePath), "checksums.txt"), hex.EncodeToString(digest[:])+"  "+archiveName+"\n")
	installer, err := filepath.Abs("../../install.sh")
	if err != nil {
		t.Fatal(err)
	}
	command := exec.CommandContext(t.Context(), "/bin/sh", installer, "--version", targetVersion, "--local-archive", archivePath, "--install-dir", root)
	command.Dir, command.Env = pack, env
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("direct installer failed: %v: %s", err, output)
	}
	current := docker("inspect", "--format", "{{.Id}}", "aact-"+registration)
	if current == oldContainer {
		t.Fatal("direct installer left legacy container running")
	}
	key := state.NewInstanceKey(owner, packID, "fixture", "running")
	wantLabels := map[string]string{"aact.instance_id": key.InstanceID, "aact.instance_name": key.Instance, "aact.mcp_definition": "fixture", "aact.metadata_version": "2"}
	var labels map[string]string
	if err := json.Unmarshal([]byte(docker("inspect", "--format", "{{json .Config.Labels}}", current)), &labels); err != nil {
		t.Fatal(err)
	}
	for label, want := range wantLabels {
		if labels[label] != want {
			t.Fatalf("replacement Docker label %s = %q, want %q", label, labels[label], want)
		}
	}
	if _, exists := labels["aact.key"]; exists {
		t.Fatal("replacement retained legacy identity label")
	}
	if err := mcp.Health(t.Context(), endpoint, "streamable-http"); err != nil {
		t.Fatalf("replacement MCP not healthy: %v", err)
	}
}

func TestVersionInstallContinuesWhenDefaultPackIsUnavailable(t *testing.T) {
	runVersionUpgradeMCPScenario(t, upgradeScenario{unavailableDefault: true})
}

func TestVersionInstallPreservesInstanceDirectoryOverride(t *testing.T) {
	runVersionUpgradeMCPScenario(t, upgradeScenario{overrideInstanceDir: true})
}

func TestVersionInstallRestoresRunningMCPAfterReplacementFailure(t *testing.T) {
	runVersionUpgradeMCPScenario(t, upgradeScenario{badImage: true})
}

func TestConcurrentVersionInstallsDoNotInterleaveMCPReplacement(t *testing.T) {
	runVersionUpgradeMCPScenario(t, upgradeScenario{concurrent: true})
}

func TestVersionInstallReportsLegacyTargetCannotUpdateMCPs(t *testing.T) {
	runVersionUpgradeMCPScenario(t, upgradeScenario{legacyTarget: true})
}

func TestVersionInstallReportsMissingLegacyVaultWithoutStoppingMCPs(t *testing.T) {
	runVersionUpgradeMCPScenario(t, upgradeScenario{legacyNoVault: true})
}

func TestVersionInstallReportsHistoricalTargetCannotUpdateMCPs(t *testing.T) {
	runVersionUpgradeMCPScenario(t, upgradeScenario{legacyNoDaemon: true})
}

func TestVersionInstallReusesManualVaultUnlockForMCPs(t *testing.T) {
	runVersionUpgradeMCPScenario(t, upgradeScenario{manualUnlock: true})
}

func TestVersionInstallPreservesMigratedVaultCredentials(t *testing.T) {
	runVersionUpgradeMCPScenario(t, upgradeScenario{nativeVault: true})
}

func TestVersionInstallReportsUnauthenticatedReplacement(t *testing.T) {
	runVersionUpgradeMCPScenario(t, upgradeScenario{nativeVault: true, rejectAuthentication: true})
}

func TestVersionInstallWaitsForAuthenticationDuringStartup(t *testing.T) {
	runVersionUpgradeMCPScenario(t, upgradeScenario{nativeVault: true, delayedAuthentication: true})
}

func TestVersionInstallRestoresMigratedVaultCredentialsAfterFailure(t *testing.T) {
	runVersionUpgradeMCPScenario(t, upgradeScenario{nativeVault: true, badImage: true})
}

type upgradeScenario struct {
	unavailablePack, directInstaller, unavailableDefault, overrideInstanceDir       bool
	badImage, concurrent, legacyTarget, legacyNoVault, legacyNoDaemon, manualUnlock bool
	nativeVault, rejectAuthentication, delayedAuthentication                        bool
}

func runVersionUpgradeMCPScenario(t *testing.T, scenario upgradeScenario) {
	unavailablePack, directInstaller := scenario.unavailablePack, scenario.directInstaller
	unavailableDefault, overrideInstanceDir := scenario.unavailableDefault, scenario.overrideInstanceDir
	badImage, concurrent, legacyTarget, legacyNoVault := scenario.badImage, scenario.concurrent, scenario.legacyTarget, scenario.legacyNoVault
	legacyNoDaemon := scenario.legacyNoDaemon
	manualUnlock := scenario.manualUnlock
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a Unix build environment")
	}
	if _, err := exec.Command("docker", "info").Output(); err != nil {
		t.Fatalf("Docker unavailable: %v", err)
	}
	targetVersion := "1.2.3"
	if scenario.nativeVault {
		targetVersion = "0.9.1"
	}
	fixture := t.TempDir()
	if !scenario.nativeVault {
		fixturePath, err := filepath.Abs("../../testdata/mcp-fixture")
		if err != nil {
			t.Fatal(err)
		}
		fixture = fixtureWithPrefetchedPythonBase(t, fixturePath)
		server := `import json
from http.server import BaseHTTPRequestHandler,ThreadingHTTPServer
class H(BaseHTTPRequestHandler):
 def do_POST(self):
  x=json.loads(self.rfile.read(int(self.headers['Content-Length'])))
  b=json.dumps({'jsonrpc':'2.0','id':x.get('id'),'result':{'protocolVersion':'2024-11-05','capabilities':{},'serverInfo':{'name':'fixture','version':'1'}}}).encode()
  self.send_response(200);self.send_header('Content-Type','application/json');self.send_header('Content-Length',str(len(b)));self.end_headers();self.wfile.write(b)
 def log_message(self,*a): pass
ThreadingHTTPServer(('0.0.0.0',8765),H).serve_forever()
`
		if err := os.WriteFile(filepath.Join(fixture, "server.py"), []byte(server), 0600); err != nil {
			t.Fatal(err)
		}
	}
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	image := "aact-test/upgrade-" + suffix + ":0.9.0"
	newImage := "aact-test/upgrade-" + suffix + ":" + targetVersion
	docker := func(args ...string) string {
		t.Helper()
		b, e := exec.Command("docker", args...).CombinedOutput()
		if e != nil {
			t.Fatalf("docker %s: %v: %s", args[0], e, b)
		}
		return strings.TrimSpace(string(b))
	}
	arch := docker("info", "--format", "{{.Architecture}}")
	goarch := map[string]string{"aarch64": "arm64", "x86_64": "amd64"}[arch]
	if goarch == "" {
		t.Skipf("unsupported Docker architecture %q", arch)
	}
	if scenario.nativeVault {
		build := exec.Command("go", "build", "-o", filepath.Join(fixture, "fixture"), "./testdata/vault-upgrade-fixture")
		build.Dir = ".."
		build.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+goarch, "CGO_ENABLED=0")
		if output, err := build.CombinedOutput(); err != nil {
			t.Fatalf("build Vault upgrade fixture: %v: %s", err, output)
		}
		if err := os.WriteFile(filepath.Join(fixture, "Dockerfile"), []byte("FROM scratch\nCOPY fixture /fixture\nENTRYPOINT [\"/fixture\"]\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	docker("build", "-t", image, fixture)
	docker("tag", image, newImage)
	if scenario.nativeVault {
		newDockerfile := "FROM " + image + "\nLABEL org.opencontainers.image.version=" + targetVersion + "\n"
		if scenario.rejectAuthentication {
			newDockerfile += "ENV FIXTURE_REJECT_AUTH=1\n"
		}
		if scenario.delayedAuthentication {
			newDockerfile += "ENV FIXTURE_AUTH_DELAY=3s\n"
		}
		if err := os.WriteFile(filepath.Join(fixture, "Dockerfile"), []byte(newDockerfile), 0600); err != nil {
			t.Fatal(err)
		}
		docker("build", "-t", newImage, fixture)
		if docker("image", "inspect", "--format", "{{.Id}}", image) == docker("image", "inspect", "--format", "{{.Id}}", newImage) {
			t.Fatal("upgrade fixture must use a different image")
		}
	}
	names := []string{"upgrade-running-" + suffix, "upgrade-stopped-" + suffix, "upgrade-other-pack-" + suffix, "upgrade-foreign-" + suffix}
	t.Cleanup(func() {
		for _, n := range names {
			_ = exec.Command("docker", "rm", "-f", "aact-"+n).Run()
			ids, _ := exec.Command("docker", "ps", "--all", "--quiet", "--filter", "label=aact.registration_name="+n).Output()
			for _, id := range strings.Fields(string(ids)) {
				_ = exec.Command("docker", "rm", "-f", id).Run()
			}
		}
		_ = exec.Command("docker", "image", "rm", image).Run()
		_ = exec.Command("docker", "image", "rm", newImage).Run()
	})
	helper := filepath.Join(t.TempDir(), "handoff")
	build := exec.Command("go", "build", "-o", helper, "./main/cmd/aact-vault-handoff")
	build.Dir = filepath.Join("..", "..")
	build.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+goarch, "CGO_ENABLED=0")
	if b, e := build.CombinedOutput(); e != nil {
		t.Fatalf("build handoff: %v: %s", e, b)
	}
	versionFlags := func(version string) string {
		return fmt.Sprintf("-X=github.com/paulharkink/another-agent-capability-toolkit/main/internal/cli.Version=%s -X=github.com/paulharkink/another-agent-capability-toolkit/main/internal/versioninfo.Version=%s -X=github.com/paulharkink/another-agent-capability-toolkit/main/internal/versioninfo.ImageVersion=%s", version, version, version)
	}
	newBinary := buildIntegrationBinary(t, "upgrade-target-"+targetVersion, versionFlags(targetVersion))
	newContents, err := os.ReadFile(newBinary)
	if err != nil {
		t.Fatal(err)
	}
	oldBinary := buildIntegrationBinary(t, "upgrade-source-0.9.0", versionFlags("0.9.0"))
	oldContents, err := os.ReadFile(oldBinary)
	if err != nil {
		t.Fatal(err)
	}
	if legacyTarget {
		newContents = []byte(fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = __upgrade-running-mcps ]; then echo unsupported >&2; exit 2; fi\nexec %q \"$@\"\n", oldBinary))
	}
	if legacyNoDaemon {
		targetVersion = "0.5.0"
	}
	var migrationBinary string
	if scenario.nativeVault {
		migrationBinary = filepath.Join(t.TempDir(), "aact-vault-migrate")
		build := exec.Command("go", "build", "-o", migrationBinary, "./main/cmd/aact-vault-migrate")
		build.Dir = filepath.Join("..", "..")
		if output, err := build.CombinedOutput(); err != nil {
			t.Fatalf("build isolated migration executable: %v: %s", err, output)
		}
	}
	binary, root, oldDaemon, _, releaseServer := startVersionInstallFixtureForVersion(t, targetVersion, "synthetic-upgrade-password", true, newContents)
	defer releaseServer.Close()
	if err := os.Rename(binary, binary+".previous"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binary, oldContents, 0755); err != nil {
		t.Fatal(err)
	}
	env := versionInstallEnvironment(t, root, releaseServer.URL+"/releases")
	env = append(env, "AACT_VAULT_API_BIND_IP=", "AACT_VAULT_HANDOFF_HELPER="+helper)
	pack := t.TempDir()
	pkg := filepath.Join(pack, "fixture")
	instanceRoot := filepath.Join(pack, "instances")
	if overrideInstanceDir {
		instanceRoot = t.TempDir()
	}
	if err := os.MkdirAll(filepath.Join(instanceRoot, "fixture"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(pkg, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(path, s string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(pack, "aact.toml"), "schema_version = 1\npack_id = \"upgrade-test-"+suffix+"\"\n[instances]\nroot = \"./instances\"\n[[catalog]]\nid = \"fixture\"\nsource = \"./fixture\"\n")
	manifest := fmt.Sprintf("schema_version = 1\nid = \"fixture\"\nname = \"Fixture\"\n[[inputs]]\nname = \"local_port\"\ntype = \"integer\"\nconfig_key = \"mcp.local_port\"\n[[inputs]]\nname = \"registration_name\"\ntype = \"string\"\nconfig_key = \"mcp.registration_name\"\n[mcp]\nname = \"fixture\"\nruntime = \"docker\"\nrelease_image = %q\ntransport = \"streamable-http\"\ncontainer_port = 8765\nhost_port_input = \"local_port\"\nregistration_name_input = \"registration_name\"\nendpoint_path = \"/mcp\"\n", "aact-test/upgrade-"+suffix+":{aact_version}")
	if scenario.nativeVault {
		manifest = strings.Replace(manifest, "[mcp]\n", "[[inputs]]\nname = \"credential\"\ntype = \"secret\"\nrequired = true\n[mcp]\n", 1)
		manifest += "health_path = \"/health\"\nenv_inputs = { EXPECTED_REGISTRATION = \"registration_name\" }\nvault_secret_env_inputs = { TOKEN = \"credential\" }\n"
	}
	write(filepath.Join(pkg, "package.toml"), manifest)
	for i, n := range []string{"running", "stopped"} {
		l, e := net.Listen("tcp", "127.0.0.1:0")
		if e != nil {
			t.Fatal(e)
		}
		p := l.Addr().(*net.TCPAddr).Port
		l.Close()
		write(filepath.Join(instanceRoot, "fixture", n+".toml"), fmt.Sprintf("[mcp]\nlocal_port = %d\nregistration_name = %q\n", p, names[i]))
	}
	run := func(args ...string) string {
		t.Helper()
		if overrideInstanceDir {
			args = append([]string{"--instance-directory", instanceRoot}, args...)
		}
		cmd := exec.Command(binary, args...)
		cmd.Dir = pack
		cmd.Env = env
		b, e := cmd.CombinedOutput()
		if e != nil {
			t.Fatalf("aact %v: %v: %s", args, e, b)
		}
		return string(b)
	}
	readStatus := func() []mcp.Instance {
		var data struct {
			Instances []mcp.Instance `json:"instances"`
		}
		if err := json.Unmarshal([]byte(run("mcp", "status", "--json")), &data); err != nil {
			t.Fatal(err)
		}
		return data.Instances
	}
	checkFixtureAuthentication := func(want bool) {
		t.Helper()
		checked := 0
		for _, instance := range readStatus() {
			if instance.RegistrationName != names[0] && instance.RegistrationName != names[2] {
				continue
			}
			authenticated, err := mcp.CheckAuthentication(context.Background(), instance.URL, "/health")
			if instance.Status != "running" || err != nil || authenticated != want {
				t.Fatalf("unexpected authentication for %s: running=%s, authenticated=%t, want=%t, err=%v", instance.RegistrationName, instance.Status, authenticated, want, err)
			}
			checked++
		}
		if checked != 2 {
			t.Fatalf("checked %d running Vault fixture instances; expected two", checked)
		}
	}
	if scenario.nativeVault {
		migrateUpgradeFixtureVault(t, migrationBinary, root, oldDaemon, suffix, names)
	}
	run("mcp", "start", "fixture", "--instance", "running")
	run("mcp", "start", "fixture", "--instance", "stopped")
	run("mcp", "stop", "fixture", "--instance", "stopped")
	otherPack := t.TempDir()
	if err := os.MkdirAll(filepath.Join(otherPack, "instances", "fixture"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(otherPack, "fixture"), 0700); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(otherPack, "aact.toml"), "schema_version = 1\npack_id = \"upgrade-other-"+suffix+"\"\n[instances]\nroot = \"./instances\"\n[[catalog]]\nid = \"fixture\"\nsource = \"./fixture\"\n")
	packageFile, err := os.ReadFile(filepath.Join(pkg, "package.toml"))
	if err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(otherPack, "fixture", "package.toml"), string(packageFile))
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	write(filepath.Join(otherPack, "instances", "fixture", "other.toml"), fmt.Sprintf("[mcp]\nlocal_port = %d\nregistration_name = %q\n", port, names[2]))
	otherStart := exec.Command(binary, "mcp", "start", "fixture", "--instance", "other")
	otherStart.Dir, otherStart.Env = otherPack, env
	if output, err := otherStart.CombinedOutput(); err != nil {
		t.Fatalf("start second Pack's MCP: %v: %s", err, output)
	}
	if scenario.nativeVault {
		checkFixtureAuthentication(true)
	}
	foreignOwner := "00000000000000000000000000000000"
	foreignKey := state.NewInstanceKey(foreignOwner, "foreign-"+suffix, "fixture", "foreign")
	foreignKey.Target, foreignKey.MCPDefinition = "foreign", "fixture"
	foreignBefore := docker("run", "--detach", "--name", "aact-"+names[3],
		"--label", "aact.managed=1", "--label", "aact.owner="+foreignOwner,
		"--label", "aact.metadata_version=2", "--label", "aact.runtime_shared=1",
		"--label", "aact.instance_id="+foreignKey.InstanceID, "--label", "aact.instance_name="+foreignKey.Instance,
		"--label", "aact.mcp_definition="+foreignKey.MCPDefinition, "--label", "aact.source="+foreignKey.Source,
		"--label", "aact.package=fixture", "--label", "aact.target=foreign", image)
	before := docker("inspect", "--format", "{{.Id}}", "aact-"+names[0])
	otherBefore := docker("inspect", "--format", "{{.Id}}", "aact-"+names[2])
	if legacyNoVault {
		stopDaemon := exec.Command(binary, "daemon", "stop")
		stopDaemon.Dir, stopDaemon.Env = pack, env
		if output, err := stopDaemon.CombinedOutput(); err != nil {
			t.Fatalf("stop isolated daemon: %v: %s", err, output)
		}
		if err := os.Remove(filepath.Join(root, "credentials.kdbx")); err != nil {
			t.Fatal(err)
		}
	}
	if badImage {
		badContext := t.TempDir()
		write(filepath.Join(badContext, "Dockerfile"), "FROM scratch\nCMD [\"/nonexistent-command\"]\n")
		docker("build", "-t", newImage, badContext)
	}
	if unavailablePack {
		if err := os.Rename(filepath.Join(otherPack, "aact.toml"), filepath.Join(otherPack, "unavailable.toml")); err != nil {
			t.Fatal(err)
		}
	}
	if unavailableDefault {
		if err := os.Rename(filepath.Join(pack, "aact.toml"), filepath.Join(pack, "unavailable.toml")); err != nil {
			t.Fatal(err)
		}
	}
	upgrade := exec.Command(binary, "version", "install", targetVersion)
	if scenario.nativeVault {
		upgrade = exec.Command(binary, "version", "upgrade")
	}
	if directInstaller {
		archive := installerArchiveWithNative(t, newContents, "upgrade fixture")
		archiveName := fmt.Sprintf("aact_1.2.3_%s_%s.tar.gz", runtime.GOOS, versionInstallerArch())
		archivePath := filepath.Join(t.TempDir(), archiveName)
		if err := os.WriteFile(archivePath, archive, 0600); err != nil {
			t.Fatal(err)
		}
		digest := sha256.Sum256(archive)
		if err := os.WriteFile(filepath.Join(filepath.Dir(archivePath), "checksums.txt"), []byte(hex.EncodeToString(digest[:])+"  "+archiveName+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		script, err := filepath.Abs(filepath.Join("..", "..", "install.sh"))
		if err != nil {
			t.Fatal(err)
		}
		upgrade = exec.Command("/bin/sh", script, "--version", "1.2.3", "--local-archive", archivePath, "--install-dir", root)
	}
	// The upgrade controller can obtain the unlock from the environment, but
	// the newly installed process must receive it through its private input.
	// Disable the saved credential hook to ensure that it cannot fall back to
	// the OS credential store after the daemon has restarted.
	upgrade.Dir = pack
	upgrade.Env = append(append([]string(nil), env...), "AACT_VAULT_PASSWORD=synthetic-upgrade-password", "AACT_VAULT_CREDENTIAL_HOOK="+filepath.Join(t.TempDir(), "missing-hook"))
	if manualUnlock {
		upgrade.Env = append(append([]string(nil), env...), "AACT_VAULT_CREDENTIAL_HOOK="+filepath.Join(t.TempDir(), "missing-hook"))
	}
	var marker, release string
	if concurrent {
		shimDir := t.TempDir()
		realDocker, err := exec.LookPath("docker")
		if err != nil {
			t.Fatal(err)
		}
		marker = filepath.Join(shimDir, "paused")
		release = filepath.Join(shimDir, "continue")
		shim := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = stop ] && [ \"$2\" = \"$AACT_TEST_HOLD_ID\" ]; then\n  : > \"$AACT_TEST_HOLD_MARKER\"\n  while [ ! -f \"$AACT_TEST_HOLD_RELEASE\" ]; do sleep 0.1; done\nfi\nexec %q \"$@\"\n", realDocker)
		if err := os.WriteFile(filepath.Join(shimDir, "docker"), []byte(shim), 0700); err != nil {
			t.Fatal(err)
		}
		upgrade.Env = append(upgrade.Env, "PATH="+shimDir+string(os.PathListSeparator)+os.Getenv("PATH"), "AACT_TEST_HOLD_ID="+before, "AACT_TEST_HOLD_MARKER="+marker, "AACT_TEST_HOLD_RELEASE="+release)
	}
	var output []byte
	var upgradeErr error
	if concurrent {
		var captured lockedOutput
		upgrade.Stdout, upgrade.Stderr = &captured, &captured
		if err := upgrade.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() {
			_ = os.WriteFile(release, []byte("continue"), 0600)
			if upgrade.ProcessState == nil {
				_ = upgrade.Process.Kill()
				_ = upgrade.Wait()
			}
		}()
		deadline := time.Now().Add(60 * time.Second)
		for {
			if _, err := os.Stat(marker); err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("first upgrade never began MCP replacement: %s", captured.String())
			}
			time.Sleep(100 * time.Millisecond)
		}
		secondCtx, cancelSecond := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancelSecond()
		second := exec.CommandContext(secondCtx, binary, "version", "install", "1.2.3")
		second.WaitDelay = 2 * time.Second
		second.Dir, second.Env = pack, upgrade.Env
		secondOutput, secondErr := second.CombinedOutput()
		if secondErr == nil || !strings.Contains(string(secondOutput), "another AACT upgrade") {
			t.Fatalf("concurrent upgrade was not explicitly rejected: %v: %s", secondErr, secondOutput)
		}
		if err := os.WriteFile(release, []byte("continue"), 0600); err != nil {
			t.Fatal(err)
		}
		upgradeErr = upgrade.Wait()
		output = []byte(captured.String())
	} else if manualUnlock {
		terminal, err := pty.StartWithSize(upgrade, &pty.Winsize{Rows: 30, Cols: 100})
		if err != nil {
			t.Fatal(err)
		}
		defer terminal.Close()
		defer func() {
			if upgrade.ProcessState == nil {
				_ = upgrade.Process.Kill()
				_ = upgrade.Wait()
			}
		}()
		var captured lockedOutput
		readDone := make(chan struct{})
		go func() { _, _ = io.Copy(&captured, terminal); close(readDone) }()
		waitDone := make(chan error, 1)
		go func() { waitDone <- upgrade.Wait() }()
		deadline := time.After(60 * time.Second)
		sentPassword, declinedSave := false, false
		for {
			seen := captured.String()
			if !sentPassword && strings.Contains(seen, "Vault master password:") {
				if _, err := io.WriteString(terminal, "synthetic-upgrade-password\n"); err != nil {
					t.Fatal(err)
				}
				sentPassword = true
			}
			if sentPassword && !declinedSave && strings.Contains(seen, "Save the vault password to the OS credential store") {
				if _, err := io.WriteString(terminal, "n\n"); err != nil {
					t.Fatal(err)
				}
				declinedSave = true
			}
			select {
			case upgradeErr = <-waitDone:
				_ = terminal.Close()
				<-readDone
				output = []byte(captured.String())
				if !sentPassword || !declinedSave {
					t.Fatalf("upgrade did not use the expected one-time vault unlock: %s", output)
				}
				goto upgradeFinished
			case <-deadline:
				t.Fatalf("manual-unlock upgrade timed out: %s", seen)
			case <-time.After(25 * time.Millisecond):
			}
		}
	} else {
		output, upgradeErr = upgrade.CombinedOutput()
	}
upgradeFinished:
	out := string(output)
	if strings.Contains(out, "synthetic-upgrade-password") {
		t.Fatal("vault password appeared in upgrade output")
	}
	if unavailablePack || unavailableDefault || badImage || legacyTarget || legacyNoVault || legacyNoDaemon {
		if legacyNoDaemon {
			if upgradeErr == nil || !strings.Contains(out, "has no AACT daemon") {
				t.Fatalf("historical target did not report incomplete MCP updates: %v: %s", upgradeErr, out)
			}
		} else if legacyNoVault {
			if upgradeErr == nil || !strings.Contains(out, "no shared vault") {
				t.Fatalf("missing legacy vault was not reported: %v: %s", upgradeErr, out)
			}
			if _, err := os.Stat(filepath.Join(root, "credentials.kdbx")); !os.IsNotExist(err) {
				t.Fatalf("upgrade unexpectedly created a new vault: %v", err)
			}
		} else if legacyTarget {
			if upgradeErr == nil || !strings.Contains(out, "does not support automatically updating running MCPs") {
				t.Fatalf("legacy release did not report its unsupported automatic update: %v: %s", upgradeErr, out)
			}
		} else {
			failedName := names[2]
			if unavailableDefault || badImage {
				failedName = names[0]
			}
			if upgradeErr == nil || !strings.Contains(out, failedName) || !strings.Contains(out, "AACT is installed") {
				t.Fatalf("upgrade did not report the unavailable Pack and successful installation: %v: %s", upgradeErr, out)
			}
		}
	} else if scenario.rejectAuthentication {
		if upgradeErr == nil || !strings.Contains(out, "replacement is running") || !strings.Contains(out, "authentication") {
			t.Fatalf("unauthenticated replacement was reported as a successful upgrade: %v: %s", upgradeErr, out)
		}
	} else if upgradeErr != nil {
		t.Fatalf("upgrade failed: %v: %s", upgradeErr, out)
	}
	after := docker("inspect", "--format", "{{.Id}}", "aact-"+names[0])
	if (before == after) != (unavailableDefault || badImage || legacyTarget || legacyNoVault || legacyNoDaemon) {
		t.Fatalf("version upgrade did not replace running MCP container; output=%s", out)
	}
	if foreignAfter := docker("inspect", "--format", "{{.Id}}", "aact-"+names[3]); foreignBefore != foreignAfter {
		t.Fatalf("upgrade changed a foreign container: %s", out)
	}
	if actual := docker("inspect", "--format", "{{.Config.Image}}", "aact-"+names[0]); !unavailableDefault && !badImage && !legacyTarget && !legacyNoVault && !legacyNoDaemon && actual != newImage {
		t.Fatalf("running MCP image = %s; want %s", actual, newImage)
	}
	if scenario.nativeVault && !badImage {
		wantImageID := docker("image", "inspect", "--format", "{{.Id}}", newImage)
		for _, name := range []string{names[0], names[2]} {
			if actual := docker("inspect", "--format", "{{.Image}}", "aact-"+name); actual != wantImageID {
				t.Fatalf("replacement %s is using image %s; expected %s", name, actual, wantImageID)
			}
		}
	}
	if containerEnv := docker("inspect", "--format", "{{json .Config.Env}}", "aact-"+names[0]); strings.Contains(containerEnv, "synthetic-upgrade-password") || strings.Contains(containerEnv, "AACT_VAULT_PASSWORD=") {
		t.Fatal("vault password leaked into the replacement MCP environment")
	}
	if otherAfter := docker("inspect", "--format", "{{.Id}}", "aact-"+names[2]); (otherBefore == otherAfter) != (unavailablePack || badImage || legacyTarget || legacyNoVault || legacyNoDaemon) {
		t.Fatalf("other Pack's container replacement was unexpected (unavailable=%v); output=%s", unavailablePack, out)
	}
	if badImage {
		for _, n := range []string{names[0], names[2]} {
			if status := docker("inspect", "--format", "{{.State.Status}}", "aact-"+n); status != "running" {
				t.Fatalf("old MCP %s was not restored after replacement failure: %s", n, status)
			}
		}
	}
	if unavailableDefault {
		if err := os.Rename(filepath.Join(pack, "unavailable.toml"), filepath.Join(pack, "aact.toml")); err != nil {
			t.Fatal(err)
		}
	}
	for _, i := range readStatus() {
		if i.RegistrationName == names[1] && i.Status == "running" {
			t.Fatal("upgrade restarted a stopped instance")
		}
		if badImage && (i.RegistrationName == names[0] || i.RegistrationName == names[2]) && i.Status == "running" {
			if err := mcp.Health(context.Background(), i.URL, "streamable-http"); err != nil {
				t.Fatalf("restored MCP %s is not responding: %v", i.RegistrationName, err)
			}
		}
	}
	if scenario.nativeVault {
		checkFixtureAuthentication(!scenario.rejectAuthentication)
	}
}

func migrateUpgradeFixtureVault(t *testing.T, executable, root string, info vault.DaemonInfo, suffix string, names []string) {
	t.Helper()
	password := []byte("synthetic-upgrade-password")
	path := filepath.Join(root, "credentials.kdbx")
	control, err := vault.ControlTokenForVault(path, password)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(control)
	if err := vault.StopDetached(info, control); err != nil {
		t.Fatal(err)
	}
	secrets, err := vault.Open(path, password)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := state.Open(root); err != nil {
		t.Fatal(err)
	}
	keys := []state.LegacyIdentityKey{
		{Source: "upgrade-test-" + suffix, Package: "fixture", Target: "running"},
		{Source: "upgrade-test-" + suffix, Package: "fixture", Target: "stopped"},
		{Source: "upgrade-other-" + suffix, Package: "fixture", Target: "other"},
	}
	instances := make([]map[string]any, 0, len(keys))
	for i, key := range keys {
		instances = append(instances, map[string]any{"key": key, "name": key.Target, "local": true})
		value, err := json.Marshal(map[string]any{"version": 1, "values": map[string]string{"credential": "synthetic-" + names[i]}})
		if err != nil {
			t.Fatal(err)
		}
		if err := secrets.Put(key.ID(), "aact-private-inputs-v1", value); err != nil {
			t.Fatal(err)
		}
	}
	if err := state.WriteJSON(filepath.Join(root, "manager", "instances.json"), map[string]any{"version": 1, "instances": instances}); err != nil {
		t.Fatal(err)
	}
	command := exec.Command(executable, "--state-root", root, "--vault", path)
	command.Stdin = strings.NewReader(string(password) + "\n")
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("migrate isolated fixture Vault: %v: %s", err, output)
	}
}
