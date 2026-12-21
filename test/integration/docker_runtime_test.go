//go:build docker_integration

package integration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/mcp"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/state"
)

func TestActualDockerRetriesReplacementAfterHealthFailure(t *testing.T) {
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := mcp.NewDockerRuntime(store)
	owner, err := store.InstallationID()
	if err != nil {
		t.Fatal(err)
	}
	k := state.NewInstanceKey(owner, fmt.Sprintf("rollback-fixture-%d", time.Now().UnixNano()), "fixture", "test")
	k.Target, k.MCPDefinition = "test", "fixture"
	image := "aact/rollback-" + k.ID()[:16] + ":test"
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	t.Cleanup(func() {
		cleanup, c := context.WithTimeout(context.Background(), 10*time.Second)
		defer c()
		_ = r.Stop(cleanup, k)
		_, _ = dockerCommand(cleanup, "image", "rm", image)
	})
	build, err := filepath.Abs("../../testdata/mcp-fixture")
	if err != nil {
		t.Fatal(err)
	}
	build = runtimeFixtureWithPrefetchedPythonBase(t, build)
	if _, err = dockerCommand(ctx, "build", "--quiet", "--tag", image, build); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()
	mount := t.TempDir()
	if err := os.WriteFile(filepath.Join(mount, "profile.txt"), []byte("rollback-fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	good := mcp.RunSpec{Image: image, Host: "127.0.0.1", HostPort: port, ContainerPort: 8765, Transport: "streamable-http", EndpointPath: "/mcp", Mounts: []mcp.Mount{{Source: mount, Destination: "/fixture", ReadOnly: true}}}
	old, err := r.Start(ctx, k, good)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = dockerCommand(ctx, "stop", old.ID); err != nil {
		t.Fatal(err)
	}
	bad := good
	bad.ContainerPort = 8766
	failureCtx, c := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	_, err = r.Start(failureCtx, k, bad)
	c()
	if err == nil {
		t.Fatal("bad endpoint accepted")
	}
	// Start returns the actual Docker container identity. The readable Docker
	// name may differ from the legacy key-derived name used by older runtimes.
	restored, err := dockerInspect(ctx, old.ID)
	if err != nil {
		t.Fatal(err)
	}
	if restored.ID != old.ID || restored.State.Running || !strings.HasPrefix(strings.TrimPrefix(restored.Name, "/"), "aact-previous-") {
		t.Fatalf("failed replacement should retain the old stopped container under its backup name: %+v", restored)
	}
	rows, err := store.Installations()
	if err != nil || len(rows) != 1 || rows[0].SourcePath != old.ID {
		t.Fatalf("prior ledger changed: %+v %v", rows, err)
	}
	items, err := r.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ownedCount := 0
	for _, item := range items {
		if item.Key == k {
			ownedCount++
		}
	}
	if ownedCount != 1 {
		t.Fatalf("failed replacement container remains: %+v", items)
	}
	replacement, err := r.Start(ctx, k, good)
	if err != nil {
		t.Fatal(err)
	}
	if replacement.ID == old.ID {
		t.Fatal("stopped old container reused instead of replacement")
	}
	if _, err = dockerInspect(ctx, old.ID); err == nil {
		t.Fatal("old stopped container retained after healthy commit")
	}
	rows, err = store.Installations()
	if err != nil || len(rows) != 1 || rows[0].SourcePath != replacement.ID {
		t.Fatalf("successful retry did not retire the exact old container record: %+v %v", rows, err)
	}
}

func TestActualDockerKeepsNamedMCPChildrenIndependent(t *testing.T) {
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := mcp.NewDockerRuntime(store)
	owner, err := store.InstallationID()
	if err != nil {
		t.Fatal(err)
	}
	parent := state.NewInstanceKey(owner, fmt.Sprintf("child-fixture-%d", time.Now().UnixNano()), "fixture", "test")
	parent.Target = "test"
	alpha := parent
	alpha.MCPDefinition = "alpha"
	beta := parent
	beta.MCPDefinition = "beta"
	image := "aact/child-fixture-" + parent.ID()[:16] + ":test"
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	t.Cleanup(func() {
		cleanup, c := context.WithTimeout(context.Background(), 15*time.Second)
		defer c()
		_ = r.Stop(cleanup, alpha)
		_ = r.Stop(cleanup, beta)
		_, _ = dockerCommand(cleanup, "image", "rm", image)
	})
	build, err := filepath.Abs("../../testdata/mcp-fixture")
	if err != nil {
		t.Fatal(err)
	}
	build = runtimeFixtureWithPrefetchedPythonBase(t, build)
	if _, err = dockerCommand(ctx, "build", "--quiet", "--tag", image, build); err != nil {
		t.Fatal(err)
	}
	nextPort := func() int {
		t.Helper()
		listener, listenErr := net.Listen("tcp", "127.0.0.1:0")
		if listenErr != nil {
			t.Fatal(listenErr)
		}
		port := listener.Addr().(*net.TCPAddr).Port
		if closeErr := listener.Close(); closeErr != nil {
			t.Fatal(closeErr)
		}
		return port
	}
	alphaPort, betaPort := nextPort(), nextPort()
	for alphaPort == betaPort {
		betaPort = nextPort()
	}
	mount := t.TempDir()
	if err := os.WriteFile(filepath.Join(mount, "profile.txt"), []byte("named-child-fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	spec := func(port int) mcp.RunSpec {
		return mcp.RunSpec{Image: image, Host: "127.0.0.1", HostPort: port, ContainerPort: 8765, Transport: "streamable-http", EndpointPath: "/mcp", Mounts: []mcp.Mount{{Source: mount, Destination: "/fixture", ReadOnly: true}}}
	}
	if _, err := r.Start(ctx, alpha, spec(alphaPort)); err != nil {
		t.Fatal(err)
	}
	betaRuntime, err := r.Start(ctx, beta, spec(betaPort))
	if err != nil {
		t.Fatal(err)
	}
	listed, err := r.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	found := map[state.Key]mcp.Instance{}
	for _, item := range listed {
		if item.Key == alpha || item.Key == beta {
			found[item.Key] = item
		}
	}
	if found[alpha].Key != alpha || found[beta].Key != beta || found[alpha].Ownership != "local" || found[beta].Ownership != "local" || found[alpha].Status != "running" || found[beta].Status != "running" {
		t.Fatalf("docker list did not reconstruct exact child identities: %+v", listed)
	}
	logs, err := r.Logs(ctx, alpha)
	if err != nil {
		t.Fatalf("logs for alpha child: %v", err)
	}
	if err := logs.Close(); err != nil {
		t.Fatal(err)
	}
	if err := r.Stop(ctx, alpha); err != nil {
		t.Fatal(err)
	}
	listed, err = r.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range listed {
		if item.Key == alpha && item.Status != "missing" {
			t.Fatalf("stopped child remains live: %+v", item)
		}
	}
	if _, err := dockerInspect(ctx, betaRuntime.ID); err != nil {
		t.Fatalf("stopping alpha affected beta child: %v", err)
	}
	if betaAfter, err := r.List(ctx); err != nil {
		t.Fatal(err)
	} else {
		for _, item := range betaAfter {
			if item.Key == beta && (item.Status != "running" || item.Ownership != "local") {
				t.Fatalf("beta child changed after stopping alpha: %+v", item)
			}
		}
	}
}

func TestActualDockerSharesOnlyOptedInRuntimesAcrossInstallations(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	newRuntime := func() (*mcp.Runtime, string) {
		t.Helper()
		store, err := state.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		owner, err := store.InstallationID()
		if err != nil {
			t.Fatal(err)
		}
		return mcp.NewDockerRuntime(store), owner
	}
	wsl, wslOwner := newRuntime()
	windows, windowsOwner := newRuntime()
	pack := fmt.Sprintf("sharing-fixture-%d", time.Now().UnixNano())
	wslKey := state.NewInstanceKey(wslOwner, pack, "polyrepo", "polyrepo")
	wslKey.MCPDefinition = "polyrepo"
	windowsKey := state.NewInstanceKey(windowsOwner, pack, "polyrepo", "polyrepo")
	windowsKey.MCPDefinition = "polyrepo"
	sharedKey := state.NewInstanceKey(wslOwner, pack, "cluster-inspector", "ap")
	sharedKey.Target, sharedKey.MCPDefinition = "ap", "cluster-inspector"
	image := "aact/sharing-fixture-" + wslKey.InstanceID[:16] + ":test"
	t.Cleanup(func() {
		cleanup, done := context.WithTimeout(context.Background(), 20*time.Second)
		defer done()
		_ = wsl.Stop(cleanup, wslKey)
		_ = windows.Stop(cleanup, windowsKey)
		_ = wsl.Stop(cleanup, sharedKey)
		_, _ = dockerCommand(cleanup, "image", "rm", image)
	})
	build, err := filepath.Abs("../../testdata/mcp-fixture")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dockerCommand(ctx, "build", "--quiet", "--tag", image, runtimeFixtureWithPrefetchedPythonBase(t, build)); err != nil {
		t.Fatal(err)
	}
	mount := t.TempDir()
	if err := os.WriteFile(filepath.Join(mount, "profile.txt"), []byte("sharing-fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	spec := func(k state.Key, shared bool) mcp.RunSpec {
		t.Helper()
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := listener.Addr().(*net.TCPAddr).Port
		if err := listener.Close(); err != nil {
			t.Fatal(err)
		}
		return mcp.RunSpec{
			Image: image, Host: "127.0.0.1", HostPort: port, ContainerPort: 8765,
			Transport: "streamable-http", EndpointPath: "/mcp", RuntimeShared: shared,
			RegistrationName: "sharing-fixture-" + k.InstanceID[:16],
			Mounts:           []mcp.Mount{{Source: mount, Destination: "/fixture", ReadOnly: true}},
		}
	}
	start := func(runtime *mcp.Runtime, key state.Key, spec mcp.RunSpec) mcp.Instance {
		t.Helper()
		result, err := runtime.Start(ctx, key, spec)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	wslGateway := start(wsl, wslKey, spec(wslKey, false))
	windowsGateway := start(windows, windowsKey, spec(windowsKey, false))
	sharedSpec := spec(sharedKey, true)
	sharedRuntime := start(wsl, sharedKey, sharedSpec)
	if wslGateway.ID == windowsGateway.ID || wslGateway.Key.InstanceID == windowsGateway.Key.InstanceID {
		t.Fatal("identical instance names across two owners produced the same runtime")
	}
	assertObservation := func(runtime *mcp.Runtime, want mcp.Instance, owner, ownership string, shared bool) {
		t.Helper()
		items, err := runtime.List(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range items {
			if item.ID != want.ID {
				continue
			}
			if item.Key != want.Key || item.OwnerID != owner || item.Ownership != ownership || item.RuntimeShared != shared || item.RegistrationName != want.RegistrationName || item.URL != want.URL || item.Status != "running" {
				t.Fatalf("unexpected runtime observation: %+v", item)
			}
			return
		}
		t.Fatalf("runtime %s was missing from inventory", want.ID)
	}
	assertObservation(wsl, wslGateway, wslOwner, "local", false)
	assertObservation(windows, wslGateway, wslOwner, "other-aact", false)
	assertObservation(windows, windowsGateway, windowsOwner, "local", false)
	assertObservation(wsl, windowsGateway, windowsOwner, "other-aact", false)
	assertObservation(windows, sharedRuntime, wslOwner, "other-aact", true)
	if err := windows.Stop(ctx, wslKey); err == nil {
		t.Fatal("Windows could stop the WSL gateway")
	}
	if err := windows.StopExact(ctx, sharedKey, sharedRuntime.ID); err == nil {
		t.Fatal("sharing granted Windows runtime management rights")
	}
	assertObservation(windows, sharedRuntime, wslOwner, "other-aact", true)
	output, err := dockerCommand(ctx, "inspect", "--format", "{{json .Config.Labels}}", wslGateway.ID)
	if err != nil {
		t.Fatal(err)
	}
	var labels map[string]string
	if err := json.Unmarshal(output, &labels); err != nil {
		t.Fatal(err)
	}
	if labels["aact.metadata_version"] != "2" || labels["aact.instance_id"] != wslKey.InstanceID || labels["aact.instance_name"] != "polyrepo" || labels["aact.mcp_definition"] != "polyrepo" || labels["aact.runtime_shared"] != "0" || labels["aact.owner"] != wslOwner {
		t.Fatalf("incorrect Docker identity and sharing metadata: %+v", labels)
	}
	for _, obsolete := range []string{"aact.key", "aact.environment", "aact.shared_instance", "aact.mcp"} {
		if _, present := labels[obsolete]; present {
			t.Fatalf("obsolete Docker identity label remains: %s", obsolete)
		}
	}
	sharedSpec.RuntimeShared = false
	if _, err := wsl.Start(ctx, sharedKey, sharedSpec); !errors.Is(err, mcp.ErrRunningWithDifferentSettings) {
		t.Fatalf("changing sharing should require runtime replacement: %v", err)
	}
	assertObservation(windows, sharedRuntime, wslOwner, "other-aact", true)
	if err := wsl.Stop(ctx, sharedKey); err != nil {
		t.Fatal(err)
	}
	privateRuntime := start(wsl, sharedKey, sharedSpec)
	assertObservation(windows, privateRuntime, wslOwner, "other-aact", false)
}

func TestActualDockerStaggeredInstanceIdentityMigration(t *testing.T) {
	t.Run("WSL first", func(t *testing.T) {
		runActualDockerStaggeredInstanceIdentityMigration(t, "wsl", "windows")
	})
	t.Run("Windows first", func(t *testing.T) {
		runActualDockerStaggeredInstanceIdentityMigration(t, "windows", "wsl")
	})
}

func runActualDockerStaggeredInstanceIdentityMigration(t *testing.T, firstName, secondName string) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pack := fmt.Sprintf("staggered-fixture-%d", time.Now().UnixNano())
	legacy := state.LegacyIdentityKey{Source: pack, Package: "polyrepo", SharedInstance: true}
	capability := state.IdentityMigrationCapability{Source: pack, Package: legacy.Package, SharedTargets: true, MCPDefinitions: []string{"polyrepo"}}
	image := "aact/" + pack + ":test"
	t.Cleanup(func() {
		cleanup, done := context.WithTimeout(context.Background(), 20*time.Second)
		defer done()
		_, _ = dockerCommand(cleanup, "image", "rm", image)
	})
	build, err := filepath.Abs("../../testdata/mcp-fixture")
	if err != nil {
		t.Fatal(err)
	}
	if output, err := dockerCommand(ctx, "build", "--quiet", "--tag", image, runtimeFixtureWithPrefetchedPythonBase(t, build)); err != nil {
		t.Fatalf("build fixture: %v: %s", err, output)
	}
	mount := t.TempDir()
	if err := os.WriteFile(filepath.Join(mount, "profile.txt"), []byte("staggered-fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	type installation struct {
		store       *state.Store
		runtime     *mcp.Runtime
		key         state.Key
		spec        mcp.RunSpec
		observation state.IdentityMigrationRuntime
	}
	startLegacy := func(name string) installation {
		t.Helper()
		store, err := state.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		ownerID, err := store.InstallationID()
		if err != nil {
			t.Fatal(err)
		}
		key := state.NewInstanceKey(ownerID, pack, legacy.Package, legacy.Package)
		key.MCPDefinition = "polyrepo"
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := listener.Addr().(*net.TCPAddr).Port
		listener.Close()
		registration := pack + "-" + name
		containerName := "aact-" + registration
		url := fmt.Sprintf("http://127.0.0.1:%d/mcp", port)
		args := []string{"run", "-d", "--name", containerName, "-p", fmt.Sprintf("127.0.0.1:%d:8765", port),
			"--mount", "type=bind,source=" + mount + ",destination=/fixture,readonly",
			"--label", "aact.managed=1", "--label", "aact.owner=" + ownerID,
			"--label", "aact.key=" + legacy.ID(), "--label", "aact.source=" + pack,
			"--label", "aact.package=polyrepo", "--label", "aact.shared_instance=1",
			"--label", "aact.url=" + url,
			"--label", "aact.configured_host_port=" + fmt.Sprint(port), "--label", "aact.container_port=8765",
			"--label", "aact.registration_name=" + registration, image}
		output, err := dockerCommand(ctx, args...)
		if err != nil {
			t.Fatalf("start legacy fixture: %v: %s", err, output)
		}
		containerID := strings.TrimSpace(string(output))
		t.Cleanup(func() {
			cleanup, done := context.WithTimeout(context.Background(), 10*time.Second)
			defer done()
			_, _ = dockerCommand(cleanup, "rm", "--force", containerID, containerName)
		})
		observation := state.IdentityMigrationRuntime{
			LegacyKey: &legacy, Running: true,
			Reference: state.RuntimeReference{
				ContainerID: containerID, OwnerID: ownerID, RegistrationName: registration, URL: url,
				Key: state.Key{MCPDefinition: "polyrepo"}, ConfiguredHostPort: port, VaultNamespace: legacy.ID(),
			},
		}
		return installation{store: store, runtime: mcp.NewDockerRuntime(store), key: key,
			spec: mcp.RunSpec{
				Image: image, Host: "127.0.0.1", HostPort: port, ContainerPort: 8765, Transport: "streamable-http",
				EndpointPath: "/mcp", RegistrationName: registration, RuntimeShared: true,
				Mounts: []mcp.Mount{{Source: mount, Destination: "/fixture", ReadOnly: true}},
			}, observation: observation}
	}
	first, second := startLegacy(firstName), startLegacy(secondName)
	capture := func(observer installation) []state.IdentityMigrationRuntime {
		t.Helper()
		observations, err := observer.runtime.IdentityMigrationObservations(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var fixtureObservations []state.IdentityMigrationRuntime
		for _, observation := range observations {
			if (observation.LegacyKey != nil && observation.LegacyKey.Source == pack) || observation.Reference.Key.Source == pack {
				fixtureObservations = append(fixtureObservations, observation)
			}
		}
		if len(fixtureObservations) != 2 {
			t.Fatalf("want two migration observations, got %+v", fixtureObservations)
		}
		return fixtureObservations
	}
	assertRuntime := func(observer installation, owner installation, id, ownership string, shared bool) {
		t.Helper()
		items, err := observer.runtime.List(ctx)
		if err != nil {
			t.Fatal(err)
		}
		matches := 0
		for _, item := range items {
			if item.Key != owner.key {
				continue
			}
			matches++
			if item.ID != id || item.Status != "running" || item.Ownership != ownership || item.RuntimeShared != shared {
				t.Fatalf("unexpected runtime observation: %+v", item)
			}
		}
		if matches != 1 {
			t.Fatalf("want exactly one runtime for %v, got %d", owner.key, matches)
		}
	}
	// Normal inventory must not reconstruct identity from unconverted labels.
	items, err := first.runtime.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		if item.ID == first.observation.Reference.ContainerID || item.ID == second.observation.Reference.ContainerID {
			t.Fatal("legacy container appeared without a converted migration reference")
		}
	}
	if err := first.store.MigrateIdentities(ctx, capture(first), capability); err != nil {
		t.Fatal(err)
	}
	assertRuntime(first, first, first.observation.Reference.ContainerID, "local", true)
	assertRuntime(first, second, second.observation.Reference.ContainerID, "other-aact", true)
	if err := first.runtime.StopExact(ctx, second.key, second.observation.Reference.ContainerID); err == nil {
		t.Fatal("migrated foreign reference granted runtime management")
	}
	replace := func(owner installation, shared bool) mcp.Instance {
		t.Helper()
		spec := owner.spec
		spec.ReplaceRunningID = owner.observation.Reference.ContainerID
		spec.RuntimeShared = shared
		runtime, err := owner.runtime.Start(ctx, owner.key, spec)
		if err != nil {
			t.Fatal(err)
		}
		if runtime.ID == spec.ReplaceRunningID {
			t.Fatal("upgrade reused legacy container instead of replacing its metadata")
		}
		if _, err := dockerInspect(ctx, spec.ReplaceRunningID); err == nil {
			t.Fatal("prior legacy container remains after healthy replacement")
		}
		return runtime
	}
	firstCurrent := replace(first, true)
	assertRuntime(first, first, firstCurrent.ID, "local", true)
	assertRuntime(first, second, second.observation.Reference.ContainerID, "other-aact", true)

	// The second installation's migration sees both a modern shared runtime
	// and its own legacy container. The first retains its exact converted
	// reference until the second publishes the new metadata.
	if err := second.store.MigrateIdentities(ctx, capture(second), capability); err != nil {
		t.Fatal(err)
	}
	assertRuntime(second, first, firstCurrent.ID, "other-aact", true)
	assertRuntime(second, second, second.observation.Reference.ContainerID, "local", true)
	secondCurrent := replace(second, false)
	assertRuntime(first, second, secondCurrent.ID, "other-aact", false)
	assertRuntime(second, second, secondCurrent.ID, "local", false)
	assertRuntime(second, first, firstCurrent.ID, "other-aact", true)
}

type dockerContainerInspection struct {
	ID    string `json:"Id"`
	Name  string `json:"Name"`
	State struct {
		Running bool `json:"Running"`
	} `json:"State"`
}

func dockerCommand(ctx context.Context, args ...string) ([]byte, error) {
	command := exec.CommandContext(ctx, "docker", args...)
	return command.CombinedOutput()
}

func dockerInspect(ctx context.Context, id string) (dockerContainerInspection, error) {
	output, err := dockerCommand(ctx, "inspect", id)
	if err != nil {
		return dockerContainerInspection{}, err
	}
	var records []dockerContainerInspection
	if err := json.Unmarshal(output, &records); err != nil {
		return dockerContainerInspection{}, err
	}
	if len(records) != 1 {
		return dockerContainerInspection{}, fmt.Errorf("expected one inspected container, got %d", len(records))
	}
	return records[0], nil
}

func runtimeFixtureWithPrefetchedPythonBase(t *testing.T, source string) string {
	t.Helper()
	const ecr = "public.ecr.aws/docker/library/python:3.14-alpine@sha256:f6a589d43c42b9e7f7dc67a12d37132491f362859a5d750607710cc56da3bc72"
	const hub = "docker.io/library/python:3.14-alpine@sha256:f6a589d43c42b9e7f7dc67a12d37132491f362859a5d750607710cc56da3bc72"
	selected := os.Getenv("AACT_PYTHON_BASE_IMAGE_3_14_ALPINE")
	if selected == "" {
		selected = ecr
	}
	if selected != ecr && selected != hub {
		t.Fatalf("refusing unverified Docker integration fixture base %q", selected)
	}
	context := t.TempDir()
	if err := os.CopyFS(context, os.DirFS(source)); err != nil {
		t.Fatal(err)
	}
	dockerfile := filepath.Join(context, "Dockerfile")
	data, err := os.ReadFile(dockerfile)
	if err != nil {
		t.Fatal(err)
	}
	defaultLine := "ARG PYTHON_BASE_IMAGE=" + ecr
	if !strings.Contains(string(data), defaultLine) {
		t.Fatal("Docker integration fixture lost its pinned ECR default")
	}
	if err := os.WriteFile(dockerfile, []byte(strings.Replace(string(data), defaultLine, "ARG PYTHON_BASE_IMAGE="+selected, 1)), 0600); err != nil {
		t.Fatal(err)
	}
	return context
}
