package mcp

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/browsercontroller"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/process"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/state"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/vault"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

type Mount struct {
	Source      string `json:"source"`
	Destination string `json:"destination"`
	ReadOnly    bool   `json:"read_only"`
}
type PortMapping struct {
	HostPort      int `json:"host_port"`
	ContainerPort int `json:"container_port"`
}
type SharedTarget struct {
	Name                string            `json:"name"`
	Inputs              map[string]any    `json:"inputs"`
	VaultNamespaceID    string            `json:"vault_namespace,omitempty"`
	VaultSecretInputs   map[string]string `json:"vault_secret_inputs,omitempty"`
	VaultSecretRevision string            `json:"vault_secret_revision,omitempty"`
	VaultInputPaths     map[string]string `json:"vault_input_paths,omitempty"`
}
type RunSpec struct {
	// ReplaceRunningID requests a transactional replacement of this exact
	// locally owned running container during an AACT upgrade.
	ReplaceRunningID  string                 `json:"-"`
	RuntimeShared     bool                   `json:"runtime_shared"`
	SharedTargets     []SharedTarget         `json:"shared_targets,omitempty"`
	BrowserController *BrowserControllerSpec `json:"browser_controller,omitempty"`
	BrowserVaultKey   *state.Key             `json:"-"`
	User              string                 `json:"user,omitempty"`
	NoNewPrivileges   bool                   `json:"no_new_privileges,omitempty"`
	Image             string                 `json:"image"`
	BuildContext      string                 `json:"build_context,omitempty"`
	Args              []string               `json:"args,omitempty"`
	Env               map[string]string      `json:"env,omitempty"`
	SecretEnv         map[string]string      `json:"secret_env,omitempty"`
	Mounts            []Mount                `json:"mounts,omitempty"`
	BindIP            string                 `json:"bind_ip,omitempty"`
	AdvertisedHost    string                 `json:"advertised_host,omitempty"`
	RegistrationName  string                 `json:"registration_name,omitempty"`
	// Host is retained for actions and saved specs written before bind and
	// advertised endpoint addressing were separated.
	Host                string        `json:"host"`
	HostPort            int           `json:"host_port"`
	ContainerPort       int           `json:"container_port"`
	AdditionalPorts     []PortMapping `json:"additional_ports,omitempty"`
	Transport           string        `json:"transport"`
	EndpointPath        string        `json:"endpoint_path"`
	DeferProtocolHealth bool          `json:"-"`
	// SkipProtocolHealthForExisting skips only the repeat probe for an exact
	// running instance with the same spec. New or replaced instances still check readiness.
	SkipProtocolHealthForExisting bool                    `json:"-"`
	VaultHandoff                  *vault.ContainerHandoff `json:"-"`
	VaultHandoffEnabled           bool                    `json:"-"`
	VaultHandoffRevoke            func() error            `json:"-"`
	VaultSecretInputs             map[string]string       `json:"-"`
	VaultEntryPaths               [][]string              `json:"vault_entry_paths,omitempty"`
	VaultInputPaths               map[string]string       `json:"vault_input_paths,omitempty"`
	VaultSecretRevision           string                  `json:"vault_secret_revision,omitempty"`
	VaultNamespaceID              string                  `json:"vault_namespace,omitempty"`
}
type BrowserControllerSpec struct {
	AdapterSource    string `json:"adapter_source,omitempty"`
	ProfileVolume    string `json:"profile_volume"`
	AccessConfigJSON string `json:"access_config_json,omitempty"`
	StartupURL       string `json:"startup_url,omitempty"`
}

type Instance struct {
	Key                state.Key `json:"key"`
	ID                 string    `json:"id"`
	Name               string    `json:"name"`
	RegistrationName   string    `json:"registration_name,omitempty"`
	Status             string    `json:"status"`
	URL                string    `json:"url"`
	ConfiguredHostPort int       `json:"configured_host_port,omitempty"`
	Ownership          string    `json:"ownership"`
	OwnerID            string    `json:"owner_id,omitempty"`
	RuntimeShared      bool      `json:"runtime_shared"`
	LastAction         string    `json:"last_action,omitempty"`
	LastActionAt       time.Time `json:"last_action_at,omitempty"`
}
type Runtime struct {
	Store                  *state.Store
	Executor               process.Executor
	OnStderr               func([]byte)
	SkipHealth             bool
	VaultHandoffHelperPath string
	VaultTokenIssuer       vault.ContainerHandoffIssuer
	vaultRevokers          *sync.Map
}

var ErrRunningWithDifferentSettings = errors.New("MCP is running with different settings")

func NewDockerRuntime(s *state.Store) *Runtime {
	r := &Runtime{Store: s, Executor: process.OSExecutor{}, vaultRevokers: &sync.Map{}, VaultHandoffHelperPath: os.Getenv("AACT_VAULT_HANDOFF_HELPER")}
	if s != nil {
		if issuer, ok := s.ConfiguredSecretBackend().(vault.ContainerHandoffIssuer); ok {
			r.VaultTokenIssuer = issuer
		}
	}
	return r
}
func bundledVaultHandoffHelper(arch string) string {
	executable, err := os.Executable()
	if err != nil {
		return ""
	}
	name := "aact-vault-handoff-linux-" + arch
	dir := filepath.Dir(executable)
	candidates := []string{filepath.Join(dir, name), filepath.Join(dir, "..", "dist", "helpers", name)}
	for _, candidate := range candidates {
		if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() {
			return candidate
		}
	}
	return candidates[0]
}

func (r *Runtime) resolveVaultHandoffHelper(ctx context.Context, image string) (string, error) {
	path := r.VaultHandoffHelperPath
	if path == "" {
		inspectArgs := []string{"image", "inspect", "--format", "{{.Architecture}}", image}
		output, err, diagnostics := r.runCapture(ctx, inspectArgs, false)
		if err != nil && strings.HasPrefix(strings.TrimSpace(string(diagnostics)), "Error response from daemon: No such image:") {
			if _, pullErr := r.run(ctx, []string{"pull", image}); pullErr != nil {
				return "", fmt.Errorf("pull image for vault handoff: %w", pullErr)
			}
			output, err, diagnostics = r.runCapture(ctx, inspectArgs, false)
		}
		if err != nil {
			return "", fmt.Errorf("vault handoff requires image architecture inspection: %w", dockerCommandError("image", err, diagnostics))
		}
		arch := strings.TrimSpace(string(output))
		if arch != "amd64" && arch != "arm64" {
			return "", fmt.Errorf("vault handoff does not support Linux image architecture %q", arch)
		}
		path = bundledVaultHandoffHelper(arch)
	}
	if path == "" {
		return "", errors.New("vault handoff helper is not bundled; set AACT_VAULT_HANDOFF_HELPER to a matching Linux helper")
	}
	if strings.Contains(path, ",") {
		return "", errors.New("vault handoff helper path cannot contain commas")
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("inspect vault handoff helper: %w", err)
	}
	// On Unix the host mode must make the mounted Linux helper executable. On
	// Windows, os.Stat's POSIX mode does not represent executable bits in the
	// Linux VM; the container's docker exec is the authoritative check there.
	if !info.Mode().IsRegular() || (runtime.GOOS != "windows" && info.Mode().Perm()&0111 == 0) {
		return "", errors.New("vault handoff helper must be a regular executable file")
	}
	return path, nil
}

func (r *Runtime) revokeVaultHandoff(containerID, namespace string) error {
	if r.VaultTokenIssuer != nil {
		if err := r.VaultTokenIssuer.RevokeContainerHandoff(namespace, containerID); err != nil {
			return fmt.Errorf("revoke container vault token: %w", err)
		}
		if r.vaultRevokers != nil {
			r.vaultRevokers.Delete(containerID)
		}
		return nil
	}
	return r.revokeKnownVaultHandoff(containerID, namespace)
}

// revokeKnownVaultHandoff revokes only the token recorded for one container.
// It is used after replacement so the new container's token stays active.
func (r *Runtime) revokeKnownVaultHandoff(containerID, namespace string) error {
	if r.VaultTokenIssuer != nil {
		return r.VaultTokenIssuer.RevokeContainerHandoff(namespace, containerID)
	}
	if r.vaultRevokers == nil {
		return nil
	}
	if revoker, ok := r.vaultRevokers.LoadAndDelete(containerID); ok {
		if err := revoker.(func() error)(); err != nil {
			return fmt.Errorf("revoke replaced container vault token: %w", err)
		}
	}
	return nil
}

func (r *Runtime) revokeVaultHandoffByContainer(containerID string) error {
	if issuer, ok := r.VaultTokenIssuer.(vault.ContainerHandoffContainerRevoker); ok {
		if err := issuer.RevokeContainerHandoffByContainer(containerID); err != nil {
			return fmt.Errorf("revoke container vault token by exact ID: %w", err)
		}
		if r.vaultRevokers != nil {
			r.vaultRevokers.Delete(containerID)
		}
		return nil
	}
	if r.VaultTokenIssuer != nil {
		return errors.New("vault token issuer cannot revoke by exact container ID")
	}
	if r.vaultRevokers != nil {
		if revoker, ok := r.vaultRevokers.LoadAndDelete(containerID); ok {
			if err := revoker.(func() error)(); err != nil {
				return fmt.Errorf("revoke container vault token by exact ID: %w", err)
			}
		}
	}
	return nil
}

// containerNameForRegistration produces a readable, deterministic Docker name.
// Non-ASCII letters and digits are encoded as u plus their lowercase codepoint
// so distinct names do not collapse merely because their characters were lost.
func containerNameForRegistration(registrationName string) (string, error) {
	registrationName = strings.TrimSpace(registrationName)
	if registrationName == "" {
		return "", errors.New("MCP registration name is required for Docker container naming")
	}
	var b strings.Builder
	lastDash := false
	for _, r := range registrationName {
		if r >= 'A' && r <= 'Z' {
			r += 'a' - 'A'
		}
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' || r == '.' || r == '-' {
			b.WriteRune(r)
			lastDash = r == '-'
			continue
		}
		if r > 127 && (unicode.IsLetter(r) || unicode.IsDigit(r)) {
			fmt.Fprintf(&b, "u%x", r)
			lastDash = false
			continue
		}
		if !lastDash && b.Len() > 0 {
			b.WriteByte('-')
			lastDash = true
		}
	}
	value := strings.Trim(b.String(), "-._")
	if value == "" {
		return "", errors.New("MCP registration name contains no Docker-name characters")
	}
	const maxName = 128
	const prefix = "aact-"
	if len(value) > maxName-len(prefix) {
		value = strings.TrimRight(value[:maxName-len(prefix)], "-._")
	}
	if value == "" {
		return "", errors.New("MCP registration name is too long to normalize safely")
	}
	return prefix + value, nil
}
func specURL(s RunSpec) string {
	h := s.AdvertisedHost
	if h == "" {
		h = s.Host
	}
	if h == "" {
		h = "localhost"
	}
	if strings.HasPrefix(h, "[") && strings.HasSuffix(h, "]") && net.ParseIP(strings.TrimSuffix(strings.TrimPrefix(h, "["), "]")) != nil {
		h = strings.TrimSuffix(strings.TrimPrefix(h, "["), "]")
	}
	return "http://" + net.JoinHostPort(h, strconv.Itoa(s.HostPort)) + s.EndpointPath
}

func effectiveBindIP(s RunSpec) string {
	if s.BindIP != "" {
		return s.BindIP
	}
	if ip := net.ParseIP(s.Host); ip != nil && ip.IsLoopback() {
		return ip.String()
	}
	return "127.0.0.1"
}

func effectiveAdvertisedHost(s RunSpec) string {
	if s.AdvertisedHost != "" {
		return s.AdvertisedHost
	}
	if s.Host != "" {
		return s.Host
	}
	return "localhost"
}

func validateAdvertisedHost(host string) error {
	if host == "" || strings.ContainsAny(host, "\r\n\x00 /\\?#@") {
		return errors.New("MCP advertised host must be a hostname or IP address without a scheme, port, path, or credentials")
	}
	if net.ParseIP(host) != nil {
		return nil
	}
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") && net.ParseIP(strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")) != nil {
		return nil
	}
	dnsName := strings.TrimSuffix(host, ".")
	if len(dnsName) == 0 || len(dnsName) > 253 {
		return errors.New("MCP advertised host must be a hostname or IP address without a scheme, port, path, or credentials")
	}
	for _, label := range strings.Split(dnsName, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return errors.New("MCP advertised host must be a hostname or IP address without a scheme, port, path, or credentials")
		}
		for _, c := range label {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
				return errors.New("MCP advertised host must be a hostname or IP address without a scheme, port, path, or credentials")
			}
		}
	}
	u, err := url.Parse("http://" + host)
	if err != nil || u.Scheme != "http" || u.Host != host || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.Hostname() == "" || u.Port() != "" {
		return errors.New("MCP advertised host must be a hostname or IP address without a scheme, port, path, or credentials")
	}
	return nil
}
func canonicalRunSpec(s RunSpec) RunSpec {
	s.AdditionalPorts = append([]PortMapping(nil), s.AdditionalPorts...)
	sort.Slice(s.AdditionalPorts, func(i, j int) bool {
		if s.AdditionalPorts[i].ContainerPort != s.AdditionalPorts[j].ContainerPort {
			return s.AdditionalPorts[i].ContainerPort < s.AdditionalPorts[j].ContainerPort
		}
		return s.AdditionalPorts[i].HostPort < s.AdditionalPorts[j].HostPort
	})
	return s
}

func labels(k state.Key, s RunSpec) map[string]string {
	b, _ := json.Marshal(canonicalRunSpec(s))
	h := sha256.Sum256(b)
	result := map[string]string{
		"aact.managed":              "1",
		"aact.metadata_version":     "2",
		"aact.source":               k.Source,
		"aact.package":              k.Package,
		"aact.instance_id":          k.InstanceID,
		"aact.instance_name":        k.Instance,
		"aact.mcp_definition":       k.MCPDefinition,
		"aact.runtime_shared":       "0",
		"aact.url":                  specURL(s),
		"aact.configured_host_port": strconv.Itoa(s.HostPort),
		"aact.container_port":       strconv.Itoa(s.ContainerPort),
		"aact.spec":                 hex.EncodeToString(h[:]),
	}
	if k.Target != "" {
		result["aact.target"] = k.Target
	}
	if s.RuntimeShared {
		result["aact.runtime_shared"] = "1"
	}
	if s.RegistrationName != "" {
		result["aact.registration_name"] = s.RegistrationName
	}
	if s.VaultNamespaceID != "" {
		result["aact.vault_namespace"] = s.VaultNamespaceID
	}
	if s.BrowserController != nil {
		result["aact.browser_auth"] = "1"
	}
	return result
}

type dockerConfig struct {
	Labels map[string]string `json:"Labels"`
}
type dockerState struct {
	Running bool   `json:"Running"`
	Status  string `json:"Status"`
}
type dockerPortBinding struct {
	HostIP   string `json:"HostIp"`
	HostPort string `json:"HostPort"`
}
type dockerNetworkSettings struct {
	Ports map[string][]dockerPortBinding `json:"Ports"`
}
type dockerInfo struct {
	ID              string                `json:"Id"`
	Name            string                `json:"Name"`
	Config          dockerConfig          `json:"Config"`
	State           dockerState           `json:"State"`
	NetworkSettings dockerNetworkSettings `json:"NetworkSettings"`
}

var errDockerObjectNotFound = errors.New("expected Docker object-not-found probe")

type dockerObjectNotFoundError struct{ cause error }

func (e dockerObjectNotFoundError) Error() string { return e.cause.Error() }
func (e dockerObjectNotFoundError) Unwrap() error { return e.cause }
func (e dockerObjectNotFoundError) Is(target error) bool {
	return target == errDockerObjectNotFound
}

func (r *Runtime) run(ctx context.Context, args []string) ([]byte, error) {
	b, commandErr, diagnostics := r.runCapture(ctx, args, true)
	if commandErr != nil {
		return b, dockerCommandError(args[0], commandErr, diagnostics)
	}
	return b, nil
}
func (r *Runtime) runCapture(ctx context.Context, args []string, stream bool) ([]byte, error, []byte) {
	var diagnostics bytes.Buffer
	b, e := r.Executor.Run(ctx, append([]string{"docker"}, args...), "", nil, nil, func(p []byte) {
		if diagnostics.Len() < 8192 {
			diagnostics.Write(p)
		}
		if stream && r.OnStderr != nil {
			r.OnStderr(p)
		}
	})
	return b, e, diagnostics.Bytes()
}
func dockerCommandError(operation string, commandErr error, diagnostics []byte) error {
	return fmt.Errorf("Docker %s: %w: %s", operation, commandErr, strings.TrimSpace(string(diagnostics)))
}
func isHostPortConflict(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "port is already allocated") || strings.Contains(message, "address already in use") || strings.Contains(message, "only one usage of each socket address")
}
func (r *Runtime) inspect(ctx context.Context, name string) (dockerInfo, error) {
	// Inspect is a probe during first install. Keep its stderr buffered until
	// the result distinguishes an expected missing container from a real error.
	b, e, diagnostics := r.runCapture(ctx, []string{"inspect", name}, false)
	if e != nil {
		if isExpectedDockerNotFound(e, diagnostics) {
			e = dockerObjectNotFoundError{cause: dockerCommandError("inspect", e, diagnostics)}
		} else if r.OnStderr != nil && len(diagnostics) > 0 {
			r.OnStderr(diagnostics)
		}
		if !isDockerNotFound(e) {
			e = dockerCommandError("inspect", e, diagnostics)
		}
		return dockerInfo{}, e
	}
	var v []dockerInfo
	if e = json.Unmarshal(b, &v); e != nil {
		return dockerInfo{}, e
	}
	if len(v) != 1 {
		return dockerInfo{}, errors.New("Docker inspect expected one container")
	}
	return v[0], nil
}
func isDockerNotFound(err error) bool {
	return errors.Is(err, errDockerObjectNotFound)
}
func isExpectedDockerNotFound(exitErr error, diagnostics []byte) bool {
	if exitErr == nil {
		return false
	}
	var commandExit *exec.ExitError
	if errors.As(exitErr, &commandExit) {
		if commandExit.ExitCode() < 1 {
			return false
		}
	} else {
		// Executors can also return an exit-status diagnostic directly.
		// The native executor preserves exec.ExitError through its wrapper.
		message := strings.TrimSpace(exitErr.Error())
		message = strings.TrimPrefix(message, "command docker failed: ")
		message = strings.TrimPrefix(message, "command docker.exe failed: ")
		statusText, hasStatus := strings.CutPrefix(message, "exit status ")
		if !hasStatus {
			return false
		}
		status, err := strconv.Atoi(statusText)
		if err != nil || status < 1 {
			return false
		}
	}
	lines := strings.Split(strings.ReplaceAll(string(diagnostics), "\r\n", "\n"), "\n")
	matched := 0
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		lowerLine := strings.ToLower(line)
		knownNotFound := false
		for _, prefix := range []string{"error: no such object: ", "error: no such container: "} {
			if strings.HasPrefix(lowerLine, prefix) && strings.TrimSpace(line[len(prefix):]) != "" {
				knownNotFound = true
				break
			}
		}
		if knownNotFound {
			matched++
			continue
		}
		return false
	}
	return matched > 0
}
func runtimeOwnership(ownerID, localID string) string {
	if ownerID == localID {
		return "local"
	}
	return "other-aact"
}

func ownership(d dockerInfo, k state.Key, localID string) string {
	i, valid := instance(d)
	if !valid || i.Key != k {
		return "unknown"
	}
	return runtimeOwnership(i.OwnerID, localID)
}
func runtimeRecord(rows []state.Installation, k state.Key, id string) (state.Installation, bool) {
	for _, row := range rows {
		if row.Component == "runtime" && row.Key == k && row.SourcePath == id {
			return row, true
		}
	}
	return state.Installation{}, false
}
func (r *Runtime) recordAction(k state.Key, i Instance, action string) (Instance, error) {
	i.LastAction = action
	i.LastActionAt = time.Now().UTC()
	rows, err := r.Store.Installations()
	if err != nil {
		return i, err
	}
	var canonical state.Installation
	hasCanonical := false
	duplicates := []state.Installation{}
	for _, row := range rows {
		if row.Key != k || row.AgentID != "docker" || row.Component != "runtime" || row.SourcePath != i.ID {
			continue
		}
		if !hasCanonical {
			canonical, hasCanonical = row, true
		} else if row.Destination != canonical.Destination {
			duplicates = append(duplicates, row)
		}
	}
	destination := i.Name
	if hasCanonical {
		destination = canonical.Destination
	}
	for _, duplicate := range duplicates {
		if err := r.Store.Remove(duplicate); err != nil {
			return i, err
		}
	}
	if err := r.Store.Record(state.Installation{Key: k, AgentID: "docker", Component: "runtime", Destination: destination, SourcePath: i.ID, Mode: "docker", URL: i.URL, LastAction: action, LastActionAt: i.LastActionAt}); err != nil {
		return i, err
	}
	return i, nil
}
func vaultHandoffHostGatewayArgs(goos string) []string {
	if goos != "linux" {
		return nil
	}
	return []string{"--add-host", "host.docker.internal:host-gateway"}
}

func (r *Runtime) Start(ctx context.Context, k state.Key, s RunSpec) (out Instance, startErr error) {
	if r.Store == nil {
		return Instance{}, errors.New("MCP runtime requires AACT runtime state")
	}
	installationID, err := r.Store.InstallationID()
	if err != nil {
		return Instance{}, err
	}
	if !validRuntimeKey(k, installationID) {
		return Instance{}, errors.New("MCP runtime requires a locally owned instance identity and MCP definition")
	}
	if s.BrowserController != nil {
		if strings.TrimSpace(s.BrowserController.ProfileVolume) == "" {
			return Instance{}, errors.New("browser controller profile volume is required")
		}
		if err := browsercontroller.ValidateAccessConfig(s.BrowserController.AccessConfigJSON); err != nil {
			return Instance{}, err
		}
		if err := browsercontroller.ValidateStartupURLAgainstAccessConfig(s.BrowserController.StartupURL, s.BrowserController.AccessConfigJSON); err != nil {
			return Instance{}, errors.New("browser controller startup URL is invalid or blocked by browser access policy")
		}
		browserKey := k
		if s.BrowserVaultKey != nil {
			browserKey = *s.BrowserVaultKey
		}
		if s.VaultNamespaceID != "" && s.VaultNamespaceID != browserKey.ID() {
			return Instance{}, errors.New("browser controller and MCP vault namespaces differ")
		}
		s.VaultNamespaceID = browserKey.ID()
		s.VaultHandoffEnabled = true
		var err error
		s.VaultSecretRevision, err = r.Store.SecretInputsRevision(browserKey)
		if err != nil {
			return Instance{}, errors.New("could not read browser vault revision")
		}

	}
	handoffCommitted := false
	issuedByRuntime := false
	needsEntries := len(s.VaultEntryPaths) > 0 || len(s.VaultSecretInputs) > 0 || s.BrowserController != nil
	scopedIssuer, hasScopedIssuer := r.VaultTokenIssuer.(vault.EntryContainerHandoffIssuer)
	daemonOnly := !s.VaultHandoffEnabled && s.VaultHandoff == nil && hasScopedIssuer
	if needsEntries || daemonOnly {
		s.VaultHandoffEnabled = true
		if s.VaultHandoff != nil {
			return Instance{}, errors.New("mapped private inputs require a scoped vault handoff")
		}
		if !hasScopedIssuer {
			return Instance{}, errors.New("mapped inputs require an entry-scoped vault token issuer")
		}
		namespace := s.VaultNamespaceID
		if namespace == "" {
			namespace = k.ID()
		}
		if needsEntries && len(s.VaultEntryPaths) == 0 && k.Package != "" && k.Target != "" {
			s.VaultEntryPaths = [][]string{{k.Package, "target", k.Target}}
		}
		handoff, revoke, err := scopedIssuer.IssueContainerHandoffForEntries(namespace, s.VaultEntryPaths, s.VaultInputPaths)
		if err != nil {
			return Instance{}, fmt.Errorf("issue scoped vault token: %w", err)
		}
		s.VaultHandoff = &handoff
		issuedByRuntime = true
		if s.VaultHandoffRevoke == nil {
			s.VaultHandoffRevoke = revoke
		}
	} else if s.VaultHandoff == nil && s.VaultHandoffEnabled && r.VaultTokenIssuer != nil {
		namespace := s.VaultNamespaceID
		if namespace == "" {
			namespace = k.ID()
		}
		handoff, revoke, err := r.VaultTokenIssuer.IssueContainerHandoff(namespace)
		if err != nil {
			return Instance{}, fmt.Errorf("issue instance-scoped vault token: %w", err)
		}
		s.VaultHandoff = &handoff
		issuedByRuntime = true
		if s.VaultHandoffRevoke == nil {
			s.VaultHandoffRevoke = revoke
		}
	}
	if s.VaultHandoffEnabled && s.VaultHandoff == nil {
		return Instance{}, errors.New("vault handoff was requested but no token issuer is configured")
	}
	if s.VaultHandoffRevoke != nil {
		defer func() {
			if !handoffCommitted {
				if revokeErr := s.VaultHandoffRevoke(); revokeErr != nil {
					startErr = errors.Join(startErr, fmt.Errorf("revoke failed container vault token: %w", revokeErr))
				}
			}
		}()
	}
	var handoffPayload []byte
	if s.VaultHandoff != nil {
		var payload bytes.Buffer
		if err := vault.WriteContainerHandoff(&payload, *s.VaultHandoff); err != nil {
			return Instance{}, err
		}
		handoffPayload = payload.Bytes()
		defer clear(handoffPayload)
	}

	secretValues := []string{}
	for _, v := range s.SecretEnv {
		if v != "" {
			secretValues = append(secretValues, v)
		}
	}
	if s.VaultHandoff != nil && s.VaultHandoff.Token != "" {
		secretValues = append(secretValues, s.VaultHandoff.Token)
	}
	local := *r
	local.Executor = redactingExecutor{base: r.Executor, values: secretValues}
	r = &local
	s.BindIP = effectiveBindIP(s)
	s.AdvertisedHost = effectiveAdvertisedHost(s)
	bindIP := net.ParseIP(s.BindIP)
	if bindIP == nil || !bindIP.IsLoopback() {
		return Instance{}, errors.New("MCP Docker bind IP must be a numeric loopback address")
	}
	if err := validateAdvertisedHost(s.AdvertisedHost); err != nil {
		return Instance{}, err
	}
	if s.HostPort < 1 || s.HostPort > 65535 || s.ContainerPort < 1 || s.ContainerPort > 65535 {
		return Instance{}, errors.New("MCP port outside 1..65535")
	}
	usedHostPorts := map[int]bool{s.HostPort: true}
	usedContainerPorts := map[int]bool{s.ContainerPort: true}
	for _, port := range s.AdditionalPorts {
		if port.HostPort < 1 || port.HostPort > 65535 || port.ContainerPort < 1 || port.ContainerPort > 65535 {
			return Instance{}, errors.New("MCP additional port outside 1..65535")
		}
		if usedHostPorts[port.HostPort] || usedContainerPorts[port.ContainerPort] {
			return Instance{}, errors.New("MCP additional port mappings must use unique host and container ports")
		}
		usedHostPorts[port.HostPort] = true
		usedContainerPorts[port.ContainerPort] = true
	}
	if s.Image == "" && s.BuildContext == "" {
		return Instance{}, errors.New("MCP image or build context required")
	}
	registrationName := s.RegistrationName
	if strings.TrimSpace(registrationName) == "" {
		registrationName = strings.Join([]string{k.Package, k.Instance, k.Target, k.MCPDefinition}, " ")
	}
	s.RegistrationName = registrationName
	name, err := containerNameForRegistration(registrationName)
	if err != nil {
		return Instance{}, err
	}
	expected := labels(k, s)
	var attempt [16]byte
	if _, e := rand.Read(attempt[:]); e != nil {
		return Instance{}, e
	}
	expected["aact.attempt"] = hex.EncodeToString(attempt[:])
	expected["aact.owner"] = installationID
	rows, e := r.Store.Installations()
	if e != nil {
		return Instance{}, e
	}
	var previous *dockerInfo
	var previousInstance Instance
	var previousNamespace string
	var replaceReference *state.RuntimeReference
	replacingRegistrationName := false
	forceUpgrade := s.ReplaceRunningID != ""
	if forceUpgrade {
		refs, err := r.Store.RuntimeReferences()
		if err != nil {
			return Instance{}, err
		}
		for i := range refs {
			ref := &refs[i]
			if ref.ContainerID != s.ReplaceRunningID {
				continue
			}
			if replaceReference != nil || ref.Key != k || ref.OwnerID != installationID {
				return Instance{}, errors.New("captured migrated runtime reference does not identify this local MCP")
			}
			replaceReference = ref
		}
	}
	old, inspectErr := r.inspect(ctx, name)
	if inspectErr != nil && isDockerNotFound(inspectErr) && replaceReference != nil {
		// Only the already-converted and captured migration reference can
		// authorize replacing a container with pre-migration labels.
		old, inspectErr = r.inspect(ctx, replaceReference.ContainerID)
		replacingRegistrationName = inspectErr == nil
	}
	if inspectErr != nil && isDockerNotFound(inspectErr) {
		// A registration rename changes the desired Docker name, but Docker's
		// immutable key/owner labels and container ID still identify our current
		// runtime. Resolve that current observation before attempting another bind.
		observed, listErr := r.List(ctx)
		if listErr != nil {
			return Instance{}, fmt.Errorf("refresh Docker inventory before registration-name replacement: %w", listErr)
		}
		var keyed []Instance
		for _, item := range observed {
			if item.Key == k && item.Status != "missing" && item.Status != "external" && item.ID != "" {
				keyed = append(keyed, item)
			}
		}
		if len(keyed) > 1 {
			return Instance{}, errors.New("multiple Docker runtime observations match this MCP profile; refusing ambiguous replacement")
		}
		if len(keyed) == 1 {
			candidate, candidateErr := r.inspect(ctx, keyed[0].ID)
			if candidateErr != nil {
				return Instance{}, candidateErr
			}
			if ownership(candidate, k, installationID) != "local" {
				return Instance{}, errors.New("container name collision: the current MCP runtime belongs to another installation or has unknown ownership")
			}
			registeredName := candidate.Config.Labels["aact.registration_name"]
			candidateName, nameErr := containerNameForRegistration(registeredName)
			actualName := strings.TrimPrefix(candidate.Name, "/")
			retainedBackup := actualName != name && strings.HasPrefix(actualName, "aact-previous-")
			sameRegistrationBackup := registeredName == s.RegistrationName && retainedBackup
			if registeredName == "" || nameErr != nil || (candidateName == name && registeredName != s.RegistrationName) || (registeredName == s.RegistrationName && !sameRegistrationBackup) {
				return Instance{}, errors.New("container name collision: existing runtime does not identify a distinct registration name")
			}
			old, inspectErr = candidate, nil
			replacingRegistrationName = true
		}
	}
	if forceUpgrade && (inspectErr != nil || old.ID != s.ReplaceRunningID || !old.State.Running) {
		return Instance{}, errors.New("the MCP captured before upgrade is no longer the same running container")
	}
	if inspectErr == nil {
		var valid bool
		previousInstance, valid = instance(old)
		if valid && previousInstance.Key == k && previousInstance.OwnerID == installationID {
			previousInstance.Ownership = "local"
			previousNamespace = old.Config.Labels["aact.vault_namespace"]
		} else if replaceReference != nil {
			previousInstance, valid = referenceInstance(old, *replaceReference, installationID)
			if !valid || previousInstance.Ownership != "local" {
				return Instance{}, errors.New("captured migrated runtime no longer matches its local container reference")
			}
			previousNamespace = replaceReference.VaultNamespace
		} else {
			return Instance{}, errors.New("container name collision: the readable name belongs to another installation, key, or an unknown owner")
		}
		if existingName := previousInstance.RegistrationName; !replacingRegistrationName && existingName != "" && existingName != s.RegistrationName {
			return Instance{}, errors.New("container name collision: different MCP registration names normalize to the same Docker name")
		}
		if old.State.Running && !replacingRegistrationName && !forceUpgrade {
			if old.Config.Labels["aact.spec"] != expected["aact.spec"] {
				return Instance{}, ErrRunningWithDifferentSettings
			}
			out := previousInstance
			if !s.DeferProtocolHealth && !s.SkipProtocolHealthForExisting {
				if e := r.checkHealth(ctx, out.URL, s.Transport); e != nil {
					return out, fmt.Errorf("existing MCP health check failed: %w", e)
				}
			}
			if out, e = r.recordAction(k, out, "start"); e != nil {
				return out, fmt.Errorf("MCP state recording failed: %w", e)
			}
			return out, nil
		}
		previous = &old
	} else if !isDockerNotFound(inspectErr) {
		return Instance{}, inspectErr
	}
	image := s.Image
	if s.BuildContext != "" {
		image = "aact/" + k.ID()[:24] + ":local"
		if _, e := r.run(ctx, []string{"build", "--tag", image, s.BuildContext}); e != nil {
			return Instance{}, e
		}
	}
	helperPath := ""
	if s.VaultHandoff != nil {
		helperPath, e = r.resolveVaultHandoffHelper(ctx, image)
		if e != nil {
			return Instance{}, e
		}
	}
	a := []string{"run", "--detach", "--name", name}
	if s.VaultHandoff != nil {
		a = append(a, vaultHandoffHostGatewayArgs(runtime.GOOS)...)
		a = append(a, "--tmpfs", vault.ContainerHandoffTmpfs)
		a = append(a, "--mount", "type=bind,src="+helperPath+",dst=/run/aact-vault-handoff,readonly")
	}
	if s.User != "" {
		a = append(a, "--user", s.User)
	}
	if s.NoNewPrivileges {
		a = append(a, "--security-opt", "no-new-privileges:true")
	}
	names := make([]string, 0, len(expected))
	for n := range expected {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		a = append(a, "--label", n+"="+expected[n])
	}
	a = append(a, "--publish", net.JoinHostPort(s.BindIP, strconv.Itoa(s.HostPort))+":"+strconv.Itoa(s.ContainerPort))
	for _, port := range canonicalRunSpec(s).AdditionalPorts {
		a = append(a, "--publish", net.JoinHostPort(s.BindIP, strconv.Itoa(port.HostPort))+":"+strconv.Itoa(port.ContainerPort))
	}
	for _, m := range s.Mounts {
		if strings.Contains(m.Source, ",") || strings.Contains(m.Destination, ",") {
			return Instance{}, errors.New("Docker mount paths cannot contain commas")
		}
		v := "type=bind,src=" + m.Source + ",dst=" + m.Destination
		if m.ReadOnly {
			v += ",readonly"
		}
		a = append(a, "--mount", v)
	}
	if len(s.Env)+len(s.SecretEnv) > 0 {
		f, e := os.CreateTemp(r.Store.Root(), ".aact-env-*")
		if e != nil {
			return Instance{}, e
		}
		defer os.Remove(f.Name())
		if e = f.Chmod(0600); e != nil {
			f.Close()
			return Instance{}, e
		}
		env := map[string]string{}
		for n, v := range s.Env {
			env[n] = v
		}
		for n, v := range s.SecretEnv {
			env[n] = v
		}
		ns := make([]string, 0, len(env))
		for n := range env {
			ns = append(ns, n)
		}
		sort.Strings(ns)
		for _, n := range ns {
			if strings.ContainsAny(n, "=\r\n") || strings.ContainsAny(env[n], "\r\n") {
				f.Close()
				return Instance{}, errors.New("invalid container environment entry")
			}
			if _, e = fmt.Fprintf(f, "%s=%s\n", n, env[n]); e != nil {
				f.Close()
				return Instance{}, e
			}
		}
		if e = f.Close(); e != nil {
			return Instance{}, e
		}
		a = append(a, "--env-file", f.Name())
	}
	a = append(a, image)
	a = append(a, s.Args...)
	committed, renamed, stoppedForUpgrade := false, false, false
	createdID := ""
	browserRegistered := false
	defer func() {
		if committed {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		var cleanupErr error
		if createdID == "" {
			if candidate, err := r.inspect(cleanupCtx, name); err == nil && ownership(candidate, k, installationID) == "local" && candidate.Config.Labels["aact.spec"] == expected["aact.spec"] && candidate.Config.Labels["aact.attempt"] == expected["aact.attempt"] && (previous == nil || candidate.ID != previous.ID) {
				createdID = candidate.ID
			}
		}
		if createdID != "" {
			if browserRegistered {
				cleanupErr = r.unregisterBrowserWithDaemon(createdID)
			}
			_, removeErr := r.run(cleanupCtx, []string{"rm", "--force", createdID})
			cleanupErr = errors.Join(cleanupErr, removeErr)
		}
		if stoppedForUpgrade && previous != nil {
			if renamed {
				if _, e := r.run(cleanupCtx, []string{"rename", previous.ID, previousInstance.Name}); e != nil {
					cleanupErr = errors.Join(cleanupErr, fmt.Errorf("restore old container name: %w", e))
				} else {
					renamed = false
				}
			}
			if !renamed {
				if _, e := r.run(cleanupCtx, []string{"start", previous.ID}); e != nil {
					cleanupErr = errors.Join(cleanupErr, fmt.Errorf("restart previous container: %w", e))
				} else if e := r.restoreUpgradeHandoff(cleanupCtx, k, s, *previous, previousInstance.Name, previousNamespace); e != nil {
					cleanupErr = errors.Join(cleanupErr, fmt.Errorf("restore previous container credentials: %w", e))
				} else if e := r.checkHealth(cleanupCtx, previousInstance.URL, s.Transport); e != nil {
					cleanupErr = errors.Join(cleanupErr, fmt.Errorf("check restored container: %w", e))
				}
			}
		}
		if cleanupErr != nil {
			startErr = errors.Join(startErr, fmt.Errorf("MCP startup cleanup failed: %w", cleanupErr))
		}
	}()
	if previous != nil {
		if previous.State.Running && (replacingRegistrationName || forceUpgrade) {
			if _, e := r.run(ctx, []string{"stop", previous.ID}); e != nil {
				return Instance{}, fmt.Errorf("stop prior MCP runtime before registration-name replacement: %w", e)
			}
			stoppedForUpgrade = forceUpgrade
		}
		if previous.Config.Labels["aact.browser_auth"] == "1" {
			if err := r.pauseBrowserWithDaemon(previous.ID); err != nil {
				return Instance{}, fmt.Errorf("pause prior browser: %w", err)
			}
		}
		backupName := "aact-previous-" + previous.ID[:min(12, len(previous.ID))] + "-" + strconv.FormatInt(time.Now().UnixNano(), 36)
		if _, e := r.run(ctx, []string{"rename", previous.ID, backupName}); e != nil {
			return Instance{}, e
		}
		renamed = true
	}
	dynamicHostPort := false
	b, e := r.run(ctx, a)
	if e != nil && s.HostPort > 0 && isHostPortConflict(e) {
		// Docker selects and binds an available host port atomically. Keep the
		// capability's container port and all configured inputs unchanged.
		// docker run can leave its container behind when binding fails. Remove
		// only the exact labeled attempt before retrying under the same name.
		candidate, inspectErr := r.inspect(ctx, name)
		if inspectErr == nil && candidate.Config.Labels["aact.attempt"] == expected["aact.attempt"] && candidate.Config.Labels["aact.spec"] == expected["aact.spec"] && ownership(candidate, k, installationID) == "local" {
			if _, cleanupErr := r.run(ctx, []string{"rm", "--force", candidate.ID}); cleanupErr == nil {
				fallback := append([]string(nil), a...)
				publishArg := net.JoinHostPort(s.BindIP, strconv.Itoa(s.HostPort)) + ":" + strconv.Itoa(s.ContainerPort)
				for i := 0; i+1 < len(fallback); i++ {
					if fallback[i] == "--publish" && fallback[i+1] == publishArg {
						fallback[i+1] = net.JoinHostPort(s.BindIP, "") + ":" + strconv.Itoa(s.ContainerPort)
						break
					}
				}
				b, e = r.run(ctx, fallback)
				dynamicHostPort = e == nil
			}
		}
	}
	if e != nil {
		return Instance{}, fmt.Errorf("start MCP on %s:%d: %w", s.BindIP, s.HostPort, e)
	}
	createdID = strings.TrimSpace(string(b))
	if s.VaultHandoff != nil {
		if issuedByRuntime {
			var bindErr error
			if binder, ok := r.VaultTokenIssuer.(vault.ContainerHandoffLabelBinder); ok {
				bindErr = binder.BindContainerHandoffWithLabel(createdID, s.VaultHandoff.Token, name)
			} else {
				bindErr = r.VaultTokenIssuer.BindContainerHandoff(createdID, s.VaultHandoff.Token)
			}
			if bindErr != nil {
				return Instance{}, fmt.Errorf("bind vault token to container: %w", bindErr)
			}
		}
		if s.BrowserController != nil {
			// Registration may succeed even when its response is lost; cleanup
			// must try to remove it on every subsequent startup failure.
			browserRegistered = true
			if err := r.registerBrowserWithDaemon(k, s, createdID); err != nil {
				return Instance{}, fmt.Errorf("register browser with daemon: %w", err)
			}
		}
		args := []string{"docker", "exec", "--interactive", createdID, "/run/aact-vault-handoff"}
		var diagnostics bytes.Buffer
		_, handoffErr := r.Executor.Run(ctx, args, "", handoffPayload, nil, func(p []byte) {
			if diagnostics.Len() < 8192 {
				diagnostics.Write(p)
			}
			if r.OnStderr != nil {
				r.OnStderr(p)
			}
		})
		if handoffErr != nil {
			return Instance{}, dockerCommandError("vault handoff", handoffErr, diagnostics.Bytes())
		}
	}
	observed, inspectErr := r.inspect(ctx, createdID)
	if inspectErr != nil {
		return Instance{}, fmt.Errorf("inspect started MCP for its actual endpoint: %w", inspectErr)
	}
	var valid bool
	out, valid = instance(observed)
	if !valid || out.Key != k || out.OwnerID != installationID || out.RuntimeShared != s.RuntimeShared {
		return Instance{}, errors.New("started MCP reports invalid instance metadata")
	}
	out.Ownership = "local"
	if dynamicHostPort {
		actualURL, parseErr := url.Parse(out.URL)
		actualPort, portErr := 0, error(nil)
		if parseErr == nil {
			actualPort, portErr = strconv.Atoi(actualURL.Port())
		}
		if parseErr != nil || portErr != nil || actualPort < 1 || actualPort > 65535 || actualPort == s.HostPort {
			return Instance{}, errors.New("Docker did not report the dynamically assigned MCP host port")
		}
	}
	if !s.DeferProtocolHealth {
		if e = r.checkHealth(ctx, out.URL, s.Transport); e != nil {
			return out, fmt.Errorf("MCP health check failed: %w", e)
		}
	}
	if out, e = r.recordAction(k, out, "start"); e != nil {
		return out, fmt.Errorf("MCP state recording failed: %w", e)
	}
	committed = true
	if s.VaultHandoffRevoke != nil {
		r.vaultRevokers.Store(createdID, s.VaultHandoffRevoke)
	}
	handoffCommitted = true
	if renamed {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, e = r.run(cleanupCtx, []string{"rm", previous.ID}); e != nil {
			return out, fmt.Errorf("MCP started but prior stopped container cleanup failed: %w", e)
		}
		if previousNamespace == "" {
			previousNamespace = k.ID()
		}
		if e = r.revokeKnownVaultHandoff(previous.ID, previousNamespace); e != nil {
			return out, fmt.Errorf("MCP replaced successfully but prior token revocation failed: %w", e)
		}
		if previous.Config.Labels["aact.browser_auth"] == "1" {
			if e = r.unregisterBrowserWithDaemon(previous.ID); e != nil {
				return out, fmt.Errorf("MCP started but prior browser cleanup failed: %w", e)
			}
		}
		for _, row := range rows {
			if row.Key == k && row.AgentID == "docker" && row.Component == "runtime" && row.SourcePath == previous.ID {
				// The old runtime remains a distinct ledger record until the
				// replacement has passed health and been recorded. Remove only
				// the exact previous container ID after successful replacement.
				if e = r.Store.Remove(row); e != nil {
					return out, fmt.Errorf("MCP started but prior runtime history cleanup failed: %w", e)
				}
			}
		}
		if replaceReference != nil {
			if e = r.Store.RemoveRuntimeReference(previous.ID); e != nil {
				return out, fmt.Errorf("MCP replaced successfully but migrated reference cleanup failed: %w", e)
			}
		}
	}
	return out, nil
}

func (r *Runtime) checkHealth(ctx context.Context, url, transport string) error {
	if r.SkipHealth {
		return nil
	}
	deadline, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for {
		err := Health(deadline, url, transport)
		if err == nil {
			return nil
		}
		select {
		case <-deadline.Done():
			return err
		case <-time.After(250 * time.Millisecond):
		}
	}
}

type redactingExecutor struct {
	base   process.Executor
	values []string
}

func (e redactingExecutor) Run(ctx context.Context, a []string, cwd string, in []byte, env map[string]string, cb func([]byte)) ([]byte, error) {
	scrub := func(s string) string {
		for _, v := range e.values {
			s = strings.ReplaceAll(s, v, "[redacted]")
		}
		return s
	}
	redactor := process.NewRedactor(e.values, cb)
	out, err := e.base.Run(ctx, a, cwd, in, env, redactor.Write)
	redactor.Flush()
	if err != nil {
		err = errors.New(scrub(err.Error()))
	}
	return out, err
}

// withDockerObservation fills in the live container status and published port
// for an already resolved identity. The identity can have been taken from the
// current labels or from an exact, previously migrated runtime reference.
func withDockerObservation(d dockerInfo, i Instance) Instance {
	i.ID = d.ID
	i.Name = strings.TrimPrefix(d.Name, "/")
	s := d.State.Status
	if s == "" && d.State.Running {
		s = "running"
	}
	i.Status = s
	if containerPort := d.Config.Labels["aact.container_port"]; containerPort != "" {
		if bindings := d.NetworkSettings.Ports[containerPort+"/tcp"]; len(bindings) > 0 {
			if port, err := strconv.Atoi(bindings[0].HostPort); err == nil && port > 0 {
				if parsed, err := url.Parse(i.URL); err == nil && parsed.Hostname() != "" {
					parsed.Host = net.JoinHostPort(parsed.Hostname(), strconv.Itoa(port))
					i.URL = parsed.String()
				}
			}
		}
	}
	return i
}

func validRuntimeKey(k state.Key, ownerID string) bool {
	ownerBytes, err := hex.DecodeString(ownerID)
	return err == nil && len(ownerBytes) == 16 && k.Source != "" && k.Package != "" && k.Instance != "" &&
		k.MCPDefinition != "" && k.InstanceID == state.InstanceID(ownerID, k.Source, k.Package, k.Instance)
}

func instance(d dockerInfo) (Instance, bool) {
	l := d.Config.Labels
	if l["aact.managed"] != "1" || l["aact.metadata_version"] != "2" ||
		(l["aact.runtime_shared"] != "0" && l["aact.runtime_shared"] != "1") {
		return Instance{}, false
	}
	ownerID := l["aact.owner"]
	key := state.Key{
		Source: l["aact.source"], Package: l["aact.package"],
		Instance: l["aact.instance_name"], InstanceID: l["aact.instance_id"],
		Target: l["aact.target"], MCPDefinition: l["aact.mcp_definition"],
	}
	if !validRuntimeKey(key, ownerID) {
		return Instance{}, false
	}
	configuredPort, _ := strconv.Atoi(l["aact.configured_host_port"])
	return withDockerObservation(d, Instance{
		Key: key, OwnerID: ownerID, RuntimeShared: l["aact.runtime_shared"] == "1",
		RegistrationName: l["aact.registration_name"], URL: l["aact.url"], ConfiguredHostPort: configuredPort,
	}), true
}

// referenceInstance observes an exact container whose old identity was already
// converted by the migration. It never interprets the previous identity labels.
func referenceInstance(d dockerInfo, ref state.RuntimeReference, localID string) (Instance, bool) {
	l := d.Config.Labels
	if d.ID == "" || d.ID != ref.ContainerID || l["aact.managed"] != "1" || l["aact.metadata_version"] != "" ||
		!validRuntimeKey(ref.Key, ref.OwnerID) {
		return Instance{}, false
	}
	owner := l["aact.owner"]
	if owner != ref.OwnerID && !(owner == "" && ref.OwnerID == localID) {
		return Instance{}, false
	}
	return withDockerObservation(d, Instance{
		Key: ref.Key, OwnerID: ref.OwnerID, Ownership: runtimeOwnership(ref.OwnerID, localID),
		RegistrationName: ref.RegistrationName, URL: ref.URL, ConfiguredHostPort: ref.ConfiguredHostPort,
		RuntimeShared: ref.RuntimeShared,
	}), true
}
func (r *Runtime) observedContainer(ctx context.Context, k state.Key) (Instance, error) {
	instances, err := r.List(ctx)
	if err != nil {
		return Instance{}, fmt.Errorf("refresh Docker observation before controlling runtime: %w", err)
	}
	var match *Instance
	for i := range instances {
		item := &instances[i]
		if item.Key != k || item.Status == "missing" || item.Status == "external" || item.ID == "" {
			continue
		}
		if match != nil {
			return Instance{}, fmt.Errorf("multiple Docker runtime observations match this MCP profile; refusing ambiguous control")
		}
		match = item
	}
	if match == nil {
		return Instance{}, errors.New("no current Docker runtime observation matches this MCP profile")
	}
	if match.Ownership != "local" {
		return Instance{}, fmt.Errorf("refusing to control a container owned by %s", match.Ownership)
	}
	return *match, nil
}

// UpdateVaultAccess changes an observed local container's existing token policy.
func (r *Runtime) UpdateVaultAccess(ctx context.Context, k state.Key, entries [][]string, inputs map[string]string) error {
	observed, err := r.observedContainer(ctx, k)
	if err != nil {
		return err
	}
	if observed.Status != "running" {
		return fmt.Errorf("cannot update Vault access for a non-running container")
	}
	updater, ok := r.VaultTokenIssuer.(vault.ContainerEntryAccessUpdater)
	if !ok {
		return errors.New("vault token issuer does not support live access updates")
	}
	return updater.UpdateContainerEntryAccess(observed.ID, entries, inputs)
}

// Exec sends an argv array to the exact running container currently observed as locally owned.
// Docker receives the arguments directly; no shell is inserted between the caller and executable.
func (r *Runtime) Exec(ctx context.Context, k state.Key, argv []string, stdin []byte, stderr func([]byte)) ([]byte, error) {
	if len(argv) == 0 || argv[0] == "" {
		return nil, errors.New("container action argv is required")
	}
	observed, err := r.observedContainer(ctx, k)
	if err != nil {
		return nil, err
	}
	if observed.Status != "running" {
		return nil, fmt.Errorf("refusing to execute in non-running container %s", observed.ID)
	}
	args := append([]string{"docker", "exec", "-i", observed.ID}, argv...)
	var diagnostics bytes.Buffer
	out, err := r.Executor.Run(ctx, args, "", stdin, nil, func(p []byte) {
		if diagnostics.Len() < 8192 {
			diagnostics.Write(p)
		}
		if stderr != nil {
			stderr(p)
		} else if r.OnStderr != nil {
			r.OnStderr(p)
		}
	})
	if err != nil {
		return out, dockerCommandError("exec", err, diagnostics.Bytes())
	}
	return out, nil
}

// StartBrowser opens the helper registered to one locally owned MCP runtime.
func (r *Runtime) StartBrowser(ctx context.Context, k state.Key) (string, error) {
	observed, err := r.observedContainer(ctx, k)
	if err != nil {
		return "", err
	}
	if observed.Status != "running" {
		return "", errors.New("start this MCP before opening its browser login")
	}
	info, err := r.inspect(ctx, observed.ID)
	if err != nil {
		return "", err
	}
	if info.Config.Labels["aact.browser_auth"] != "1" {
		return "", errors.New("this MCP does not have a browser login helper")
	}
	opener, ok := r.VaultTokenIssuer.(vault.BrowserConfigurationOpener)
	if !ok {
		return "", errors.New("daemon cannot open browser login")
	}
	return opener.StartBrowserConfiguration(observed.ID)
}

func (r *Runtime) Stop(ctx context.Context, k state.Key) error {
	observed, err := r.observedContainer(ctx, k)
	if err != nil {
		if err.Error() != "no current Docker runtime observation matches this MCP profile" {
			return err
		}
		rows, rowsErr := r.Store.Installations()
		if rowsErr != nil {
			return rowsErr
		}
		var stale *state.Installation
		for i := range rows {
			row := &rows[i]
			if row.Key != k || row.AgentID != "docker" || row.Component != "runtime" || row.Mode != "docker" || row.SourcePath == "" {
				continue
			}
			if stale != nil {
				return errors.New("multiple stale Docker runtime records match this MCP profile; refusing ambiguous cleanup")
			}
			stale = row
		}
		if stale == nil {
			return err
		}
		return r.StopExact(ctx, k, stale.SourcePath)
	}
	return r.StopExact(ctx, k, observed.ID)
}

// StopExact removes one container only after verifying its exact state key,
// exact container ID, and AACT ownership. A matching local ledger row is
// removed when present, but is not required when Docker labels prove ownership.
// It is intentionally
// separate from Stop, whose key-based lookup refuses ambiguous instances.
func (r *Runtime) StopExact(ctx context.Context, k state.Key, id string) error {
	if id == "" {
		return errors.New("runtime ID is required")
	}
	rows, err := r.Store.Installations()
	if err != nil {
		return err
	}
	record, recorded := runtimeRecord(rows, k, id)
	if recorded && record.AgentID != "docker" {
		return errors.New("exact runtime ID has a non-Docker ledger record")
	}
	installationID, err := r.Store.InstallationID()
	if err != nil {
		return err
	}
	if !validRuntimeKey(k, installationID) {
		return errors.New("refusing to delete a runtime outside this installation's instance identity")
	}
	refs, err := r.Store.RuntimeReferences()
	if err != nil {
		return err
	}
	var ref *state.RuntimeReference
	for i := range refs {
		if refs[i].ContainerID != id {
			continue
		}
		if ref != nil || refs[i].Key != k || refs[i].OwnerID != installationID {
			return errors.New("migrated runtime reference does not identify this local MCP")
		}
		ref = &refs[i]
	}
	info, err := r.inspect(ctx, id)
	if err != nil {
		if isDockerNotFound(err) {
			if err := r.revokeVaultHandoffByContainer(id); err != nil {
				return fmt.Errorf("missing container %s token revocation failed: %w", id, err)
			}
			if recorded {
				if err := r.Store.Remove(record); err != nil {
					return err
				}
			}
			if ref != nil {
				return r.Store.RemoveRuntimeReference(id)
			}
			return nil
		}
		return err
	}
	if info.ID != id {
		return errors.New("exact runtime ID does not match the requested MCP")
	}
	namespace := info.Config.Labels["aact.vault_namespace"]
	if owner := ownership(info, k, installationID); owner != "local" {
		if ref == nil {
			return fmt.Errorf("refusing to delete runtime %s: ownership is %s", id, owner)
		}
		observed, valid := referenceInstance(info, *ref, installationID)
		if !valid || observed.Ownership != "local" {
			return fmt.Errorf("refusing to delete runtime %s: migrated reference no longer matches", id)
		}
		namespace = ref.VaultNamespace
	}
	if _, err := r.run(ctx, []string{"rm", "--force", id}); err != nil {
		return err
	}
	if namespace == "" {
		namespace = k.ID()
	}
	if err := r.revokeVaultHandoff(id, namespace); err != nil {
		return fmt.Errorf("container %s was removed but token revocation failed: %w", id, err)
	}
	if info.Config.Labels["aact.browser_auth"] == "1" {
		if err := r.unregisterBrowserWithDaemon(id); err != nil {
			return fmt.Errorf("container was removed but browser cleanup failed: %w", err)
		}
	}
	for _, row := range rows {
		if row.Key != k || row.AgentID != "docker" || row.Component != "runtime" || row.SourcePath != id {
			continue
		}
		if err := r.Store.Remove(row); err != nil {
			return fmt.Errorf("container %s was removed but its exact ledger record remains: %w", id, err)
		}
	}
	if ref != nil {
		if err := r.Store.RemoveRuntimeReference(id); err != nil {
			return fmt.Errorf("container %s was removed but its migrated reference remains: %w", id, err)
		}
	}
	return nil
}
func (r *Runtime) List(ctx context.Context) ([]Instance, error) {
	installationID, e := r.Store.InstallationID()
	if e != nil {
		return nil, e
	}
	rows, e := r.Store.Installations()
	if e != nil {
		return nil, e
	}
	refs, e := r.Store.RuntimeReferences()
	if e != nil {
		return nil, e
	}
	refsByID := make(map[string]state.RuntimeReference, len(refs))
	for _, ref := range refs {
		if _, exists := refsByID[ref.ContainerID]; exists {
			return nil, errors.New("multiple migrated runtime references identify the same container")
		}
		refsByID[ref.ContainerID] = ref
	}
	b, e := r.run(ctx, []string{"ps", "--all", "--filter", "label=aact.managed=1", "--format", "{{.ID}}"})
	if e != nil {
		return nil, e
	}
	ids := strings.Fields(string(b))
	out := []Instance{}
	migrated := []Instance{}
	current := map[state.Key]bool{}
	present := map[string]bool{}
	for _, id := range ids {
		d, e := r.inspect(ctx, id)
		if isDockerNotFound(e) {
			// A container can be removed between the inventory and inspection.
			// Continue observing the remaining containers.
			continue
		}
		if e != nil {
			return nil, e
		}
		if d.Config.Labels["aact.managed"] != "1" {
			continue
		}
		i, valid := instance(d)
		if valid {
			i.Ownership = runtimeOwnership(i.OwnerID, installationID)
			current[i.Key] = true
		} else if ref, exists := refsByID[d.ID]; exists {
			i, valid = referenceInstance(d, ref, installationID)
			if !valid {
				continue
			}
		} else {
			continue
		}
		if row, ok := runtimeRecord(rows, i.Key, i.ID); ok {
			i.LastAction = row.LastAction
			i.LastActionAt = row.LastActionAt
		}
		present[i.ID] = true
		if d.Config.Labels["aact.metadata_version"] == "2" {
			out = append(out, i)
		} else {
			migrated = append(migrated, i)
		}
	}
	for _, i := range migrated {
		if !current[i.Key] {
			out = append(out, i)
		}
	}
	for _, row := range rows {
		if row.Component == "runtime" && !present[row.SourcePath] {
			out = append(out, Instance{Key: row.Key, ID: row.SourcePath, Name: row.Destination, Status: "missing", URL: row.URL, Ownership: "local", OwnerID: installationID, LastAction: row.LastAction, LastActionAt: row.LastActionAt})
		}
	}
	type registration struct {
		Key state.Key
		URL string
	}
	seen := map[registration]bool{}
	for _, item := range out {
		if item.Status != "missing" {
			seen[registration{item.Key, item.URL}] = true
		}
	}
	for _, row := range rows {
		identity := registration{row.Key, row.URL}
		if row.Component == "mcp" && row.ExternalRegistration && row.URL != "" && !seen[identity] {
			out = append(out, Instance{Key: row.Key, Name: row.RegistrationName, Status: "external", URL: row.URL, Ownership: "unknown"})
			seen[identity] = true
		}
	}
	return out, nil
}
func (r *Runtime) Logs(ctx context.Context, k state.Key) (io.ReadCloser, error) {
	observed, err := r.observedContainer(ctx, k)
	if err != nil {
		return nil, err
	}
	b, e := r.run(ctx, []string{"logs", "--tail", "200", observed.ID})
	if e != nil {
		return nil, e
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}
