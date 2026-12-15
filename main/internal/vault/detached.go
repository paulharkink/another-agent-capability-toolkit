package vault

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/approvalconfig"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/browsercontroller"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/daemon"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/process"
)

const (
	daemonInfoFilename           = daemon.InfoFilename
	detachedDaemonStartupTimeout = daemon.DefaultStartupTimeout
	detachedDaemonPollInterval   = daemon.PollInterval
	detachedDaemonLogTailBytes   = daemon.LogTailBytes
)

type DaemonInfo = daemon.Info

type daemonBootstrap struct {
	StateRoot        string `json:"state_root"`
	Password         []byte `json:"password"`
	ControlToken     []byte `json:"control_token"`
	APIListenAddress string `json:"api_listen_address,omitempty"`
}

var errContainerRouteEndpointUnsupported = errors.New("vault daemon does not support automatic container route setup")

type controlStatusError struct{ statusCode int }

func (e *controlStatusError) Error() string {
	return fmt.Sprintf("vault daemon control request failed with HTTP %d", e.statusCode)
}

// StartDetached starts or reuses AACT's portable background vault process.
// Its bootstrap password is delivered only over the child process stdin pipe.
func StartDetached(executable, stateRoot string, password []byte) (DaemonInfo, error) {
	return StartDetachedWithAPIListenAddress(executable, stateRoot, password, "")
}

// StartDetachedWithAPIListenAddress starts or reuses the AACT daemon while
// binding its Vault API to a caller-selected address. An empty address uses
// the normal platform default.
func StartDetachedWithAPIListenAddress(executable, stateRoot string, password []byte, apiListenAddress string) (DaemonInfo, error) {
	return startDetached(executable, stateRoot, password, apiListenAddress, false, false)
}

// LockDaemonManager serializes daemon starts with an update lifecycle. The
// caller must release the returned function after any locked start completes.
func LockDaemonManager(stateRoot string) (func(), error) {
	return lockStateManager(stateRoot, "daemon-manager")
}

// LockUpgradeManager serializes the whole installation and runtime replacement
// without holding the daemon manager lock while MCPs are being restarted.
func LockUpgradeManager(stateRoot string) (func(), error) {
	return lockStateManager(stateRoot, "upgrade-manager")
}

func lockStateManager(stateRoot, name string) (func(), error) {
	root, err := filepath.Abs(stateRoot)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, err
	}
	if err := os.Chmod(root, 0700); err != nil {
		return nil, err
	}
	return lockVaultFile(filepath.Join(root, name))
}

// StartDetachedWithAPIListenAddressLocked starts the current daemon while the
// caller holds LockDaemonManager for the same state root.
func StartDetachedWithAPIListenAddressLocked(executable, stateRoot string, password []byte, apiListenAddress string) (DaemonInfo, error) {
	return startDetached(executable, stateRoot, password, apiListenAddress, false, true)
}

// StartLegacyDetached starts a historical AACT release that exposes the
// standalone __vault-daemon entrypoint instead of the multi-service daemon.
func StartLegacyDetached(executable, stateRoot string, password []byte, apiListenAddress string) (DaemonInfo, error) {
	return startDetached(executable, stateRoot, password, apiListenAddress, true, false)
}

// StartLegacyDetachedLocked starts a historical standalone vault daemon while
// the caller holds LockDaemonManager for the same state root.
func StartLegacyDetachedLocked(executable, stateRoot string, password []byte, apiListenAddress string) (DaemonInfo, error) {
	return startDetached(executable, stateRoot, password, apiListenAddress, true, true)
}

func startDetached(executable, stateRoot string, password []byte, apiListenAddress string, legacy, managerLocked bool) (DaemonInfo, error) {
	if executable == "" {
		return DaemonInfo{}, errors.New("AACT executable path is required")
	}
	if len(password) == 0 {
		return DaemonInfo{}, errors.New("vault master password must not be empty")
	}
	root, err := filepath.Abs(stateRoot)
	if err != nil {
		return DaemonInfo{}, err
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		return DaemonInfo{}, err
	}
	if err := os.Chmod(root, 0700); err != nil {
		return DaemonInfo{}, err
	}
	bindAddress := apiListenAddress
	if bindAddress == "" {
		bindAddress, err = vaultAPIListenAddress()
		if err != nil {
			return DaemonInfo{}, err
		}
	} else if err := validateAPIListenAddress(bindAddress); err != nil {
		return DaemonInfo{}, err
	}
	controlToken, err := ControlTokenForVault(filepath.Join(root, "credentials.kdbx"), password)
	if err != nil {
		return DaemonInfo{}, err
	}
	defer clear(controlToken)
	if !managerLocked {
		unlock, err := lockVaultFile(filepath.Join(root, "daemon-manager"))
		if err != nil {
			return DaemonInfo{}, err
		}
		defer unlock()
	}
	infoPath := filepath.Join(root, daemonInfoFilename)
	logPath := filepath.Join(root, daemon.LogFilename)
	var args []string
	var bootstrap any
	if legacy {
		infoPath = filepath.Join(root, daemon.LegacyInfoFilename)
		logPath = filepath.Join(root, daemon.LegacyLogFilename)
		args = []string{"__vault-daemon"}
	} else {
		args = []string{"__aact-daemon"}
	}
	executableValidated := false
	if info, err := readDaemonInfoState(root); err == nil {
		if daemonHealthy(info) {
			if legacy || slices.Contains(info.Services, "approvals") {
				updated, routeErr := EnsureContainerAPIReachable(info, controlToken)
				if routeErr == nil {
					return updated, nil
				}
				var statusErr *controlStatusError
				if errors.As(routeErr, &statusErr) && statusErr.statusCode == http.StatusServiceUnavailable && runtime.GOOS == "linux" && isLoopbackListenAddress(bindAddress) {
					if !canReuseLoopbackDaemon(info, bindAddress) {
						return DaemonInfo{}, fmt.Errorf("reuse vault daemon while Docker is unavailable: existing bind %q does not match requested loopback bind %q", info.APIListenIP, bindAddress)
					}
					// Containers retry route setup after Docker starts.
					return info, nil
				}
				if !errors.Is(routeErr, errContainerRouteEndpointUnsupported) && !(errors.As(routeErr, &statusErr) && statusErr.statusCode == http.StatusNotFound) {
					return DaemonInfo{}, routeErr
				}
			}
			if err := ensureCurrentManagedExecutable(executable); err != nil {
				return DaemonInfo{}, err
			}
			executableValidated = true
			// Older daemons lack approval or authenticated route management.
			// Use the durable control token to replace the process.
			previousPort := mustPort(info.APIAddress)
			if validPort(previousPort) {
				vaultStore, err := Open(filepath.Join(root, "credentials.kdbx"), password)
				if err != nil {
					return DaemonInfo{}, err
				}
				if err := vaultStore.Put(daemonSecretNamespace, daemonAPIPortName, []byte(previousPort)); err != nil {
					return DaemonInfo{}, fmt.Errorf("preserve prior AACT daemon API port: %w", err)
				}
			}
			if err := StopDetached(info, controlToken); err != nil {
				return DaemonInfo{}, fmt.Errorf("replace old AACT daemon: %w", err)
			}
		}
		_ = os.Remove(infoPath)
		_ = os.Remove(filepath.Join(root, daemon.LegacyInfoFilename))
	} else if !errors.Is(err, os.ErrNotExist) {
		return DaemonInfo{}, err
	}
	if !executableValidated {
		if err := ensureCurrentManagedExecutable(executable); err != nil {
			return DaemonInfo{}, err
		}
	}
	serviceBootstrap := daemonBootstrap{StateRoot: root, Password: append([]byte(nil), password...), ControlToken: append([]byte(nil), controlToken...), APIListenAddress: bindAddress}
	var servicePayload []byte
	if legacy {
		bootstrap = serviceBootstrap
	} else {
		servicePayload, err = json.Marshal(serviceBootstrap)
		if err != nil {
			clear(serviceBootstrap.Password)
			clear(serviceBootstrap.ControlToken)
			return DaemonInfo{}, err
		}
		bootstrap = daemon.Bootstrap{Services: []daemon.ServiceConfig{{Name: "vault", Configuration: servicePayload}}}
	}
	info, err := daemon.StartProcess(daemon.ProcessSpec{
		Executable:  executable,
		Args:        args,
		StateRoot:   root,
		InfoPath:    infoPath,
		LogPath:     logPath,
		Bootstrap:   bootstrap,
		Environment: daemonEnvironment(os.Environ()),
	})
	clear(serviceBootstrap.Password)
	clear(serviceBootstrap.ControlToken)
	clear(servicePayload)
	if err != nil {
		return DaemonInfo{}, err
	}
	return info, nil
}

func ensureCurrentManagedExecutable(executable string) error {
	resolvedExecutable, err := filepath.EvalSymlinks(executable)
	if err != nil {
		resolvedExecutable = executable
	}
	resolvedExecutable, err = filepath.Abs(resolvedExecutable)
	if err != nil {
		return err
	}
	name := filepath.Base(resolvedExecutable)
	if name != "aact" && name != "aact.exe" {
		return nil
	}
	bin := filepath.Dir(resolvedExecutable)
	release := filepath.Dir(bin)
	releases := filepath.Dir(release)
	if filepath.Base(bin) != "bin" || filepath.Base(releases) != "releases" {
		return nil
	}
	if _, err := os.Stat(filepath.Join(release, ".archive-sha256")); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	root := filepath.Dir(releases)
	if runtime.GOOS == "windows" {
		launcher, err := os.ReadFile(filepath.Join(root, "bin", "aact.cmd"))
		if err != nil {
			return fmt.Errorf("read installed AACT launcher before daemon start: %w", err)
		}
		wanted := strings.ToLower(filepath.Join("releases", filepath.Base(release), "bin", "aact.exe"))
		if !strings.Contains(strings.ToLower(strings.ReplaceAll(string(launcher), "\\", "/")), strings.ToLower(strings.ReplaceAll(wanted, "\\", "/"))) {
			return errors.New("this AACT executable was replaced during an update; start the daemon with the installed launcher")
		}
		return nil
	}
	launcher := filepath.Join(root, "bin", "aact")
	current, err := filepath.EvalSymlinks(launcher)
	if err != nil {
		return fmt.Errorf("resolve installed AACT launcher before daemon start: %w", err)
	}
	current, err = filepath.Abs(current)
	if err != nil {
		return err
	}
	if current != resolvedExecutable {
		return errors.New("this AACT executable was replaced during an update; start the daemon with the installed launcher")
	}
	return nil
}

func daemonEnvironment(environment []string) []string {
	return process.EnvironmentWithoutVaultPassword(environment)
}

func isLoopbackListenAddress(address string) bool {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return false
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

func canReuseLoopbackDaemon(info DaemonInfo, requestedAddress string) bool {
	requestedHost, _, err := net.SplitHostPort(requestedAddress)
	if err != nil {
		return false
	}
	requestedIP := net.ParseIP(strings.Trim(requestedHost, "[]"))
	currentIP := net.ParseIP(info.APIListenIP)
	return requestedIP != nil && requestedIP.IsLoopback() && currentIP != nil && !currentIP.IsUnspecified() && currentIP.Equal(requestedIP)
}

func ReadDaemonInfo(stateRoot string) (DaemonInfo, error) {
	return readDaemonInfoState(stateRoot)
}

func DaemonRunning(info DaemonInfo) bool { return daemon.Running(info) }

func IssueContainerToken(info DaemonInfo, controlToken []byte, namespace string) (string, error) {
	if err := validateInstanceNamespace(namespace); err != nil {
		return "", err
	}
	var result struct {
		Token string `json:"token"`
	}
	if err := controlRequest(info, string(controlToken), http.MethodPost, "/tokens", map[string]string{"namespace": namespace}, &result); err != nil {
		return "", err
	}
	return result.Token, nil
}

func IssueContainerEntryToken(info DaemonInfo, controlToken []byte, namespace string, entries [][]string, inputs ...map[string]string) (string, error) {
	if err := validateInstanceNamespace(namespace); err != nil {
		return "", err
	}
	var result struct {
		Token string `json:"token"`
	}
	request := struct {
		Namespace string            `json:"namespace"`
		Entries   [][]string        `json:"entries"`
		Inputs    map[string]string `json:"inputs,omitempty"`
	}{Namespace: namespace, Entries: entries}
	if len(inputs) > 0 {
		request.Inputs = inputs[0]
	}
	if err := controlRequest(info, string(controlToken), http.MethodPost, "/tokens/entries", request, &result); err != nil {
		return "", err
	}
	return result.Token, nil
}

func UpdateContainerEntryAccess(info DaemonInfo, controlToken []byte, container string, entries [][]string, inputs map[string]string) error {
	if container == "" || strings.Contains(container, "/") {
		return errors.New("invalid container ID")
	}
	request := struct {
		Entries [][]string        `json:"entries"`
		Inputs  map[string]string `json:"inputs"`
	}{entries, inputs}
	return controlRequest(info, string(controlToken), http.MethodPut, "/tokens/containers/"+container+"/entries", request, nil)
}

func RevokeContainerToken(info DaemonInfo, controlToken []byte, token string) error {
	return controlRequest(info, string(controlToken), http.MethodDelete, "/tokens/"+token, nil, nil)
}

func BindContainerToken(info DaemonInfo, controlToken []byte, containerID, token string) error {
	return BindContainerTokenWithLabel(info, controlToken, containerID, token, "")
}

// BindContainerTokenWithLabel binds trusted Docker presentation metadata without changing token scope.
func BindContainerTokenWithLabel(info DaemonInfo, controlToken []byte, containerID, token, label string) error {
	request := struct {
		ContainerID  string `json:"container_id"`
		DisplayLabel string `json:"display_label,omitempty"`
	}{ContainerID: containerID, DisplayLabel: label}
	return controlRequest(info, string(controlToken), http.MethodPut, "/tokens/"+token+"/container", request, nil)
}

func RevokeContainerTokens(info DaemonInfo, controlToken []byte, namespace, containerID string) error {
	return controlRequest(info, string(controlToken), http.MethodDelete, "/tokens/containers/"+containerID, map[string]string{"namespace": namespace}, nil)
}

func EnsureContainerAPIReachable(info DaemonInfo, controlToken []byte) (DaemonInfo, error) {
	address, err := vaultAPIListenAddress()
	if err != nil {
		return DaemonInfo{}, fmt.Errorf("determine automatic container listener: %w", err)
	}
	var updated DaemonInfo
	if err := controlRequest(info, string(controlToken), http.MethodPost, "/container-network", map[string]string{"api_listen_address": address}, &updated); err != nil {
		return DaemonInfo{}, err
	}
	if err := validateDaemonInfo(updated); err != nil {
		return DaemonInfo{}, fmt.Errorf("vault daemon returned invalid container route metadata: %w", err)
	}
	if !strings.Contains(updated.APIAddress, "host.docker.internal") {
		return DaemonInfo{}, errors.New("vault daemon did not prepare a host.docker.internal container route")
	}
	return updated, nil
}

func RevokeContainerTokensByID(info DaemonInfo, controlToken []byte, containerID string) error {
	return controlRequest(info, string(controlToken), http.MethodDelete, "/tokens/containers/"+containerID+"/all", nil, nil)
}

func StopDetached(info DaemonInfo, controlToken []byte) error {
	return daemon.Stop(info, controlToken)
}

// APIListenAddressForDaemon reconstructs the listener address from persisted
// metadata so an updated daemon can keep serving clients at the same endpoint.
func APIListenAddressForDaemon(info DaemonInfo) (string, error) {
	if info.APIListenIP == "" {
		return "", errors.New("daemon metadata does not record the Vault API listen IP")
	}
	api, err := url.Parse(info.APIAddress)
	if err != nil || api.Port() == "" {
		return "", errors.New("daemon metadata does not contain a valid Vault API port")
	}
	address := net.JoinHostPort(info.APIListenIP, api.Port())
	if err := validateAPIListenAddress(address); err != nil {
		return "", err
	}
	return address, nil
}

func ControlTokenForVault(path string, password []byte) ([]byte, error) {
	store, err := Open(path, password)
	if err != nil {
		return nil, err
	}
	value, found, err := store.Get(daemonSecretNamespace, daemonControlSecretName)
	if err != nil {
		return nil, err
	}
	if found {
		if len(value) != 32 {
			clear(value)
			return nil, errors.New("stored vault daemon control token is invalid")
		}
		encoded := []byte(base64.RawURLEncoding.EncodeToString(value))
		clear(value)
		return encoded, nil
	}
	value = make([]byte, 32)
	if _, err := rand.Read(value); err != nil {
		return nil, err
	}
	if err := store.Put(daemonSecretNamespace, daemonControlSecretName, value); err != nil {
		clear(value)
		return nil, err
	}
	encoded := []byte(base64.RawURLEncoding.EncodeToString(value))
	clear(value)
	return encoded, nil
}

func (s *Store) ConfigureDetachedDaemon(info DaemonInfo, controlToken []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.controlToken != nil {
		clear(s.controlToken)
	}
	copyInfo := info
	s.daemonInfo = &copyInfo
	s.controlToken = append([]byte(nil), controlToken...)
}

func (s *Store) EnsureContainerAPIReachable() error {
	s.mu.Lock()
	if s.daemonInfo == nil || len(s.controlToken) == 0 {
		s.mu.Unlock()
		return errors.New("vault daemon is not configured for container handoff")
	}
	info := *s.daemonInfo
	controlToken := append([]byte(nil), s.controlToken...)
	s.mu.Unlock()
	defer clear(controlToken)
	updated, err := EnsureContainerAPIReachable(info, controlToken)
	if err != nil {
		return fmt.Errorf("prepare automatic vault route for Docker containers: %w", err)
	}
	s.ConfigureDetachedDaemon(updated, controlToken)
	return nil
}

func (s *Store) IssueContainerHandoff(namespace string) (ContainerHandoff, func() error, error) {
	return s.issueContainerHandoff(namespace, nil, nil)
}

func (s *Store) IssueContainerHandoffForEntries(namespace string, entries [][]string, inputs map[string]string) (ContainerHandoff, func() error, error) {
	if entries == nil {
		entries = [][]string{}
	}
	return s.issueContainerHandoff(namespace, entries, inputs)
}

func (s *Store) issueContainerHandoff(namespace string, entries [][]string, inputs map[string]string) (ContainerHandoff, func() error, error) {
	if err := s.EnsureContainerAPIReachable(); err != nil {
		return ContainerHandoff{}, nil, err
	}
	s.mu.Lock()
	if s.daemonInfo == nil || len(s.controlToken) == 0 {
		s.mu.Unlock()
		return ContainerHandoff{}, nil, errors.New("vault daemon is not configured for container handoff")
	}
	info := *s.daemonInfo
	controlToken := append([]byte(nil), s.controlToken...)
	s.mu.Unlock()
	defer clear(controlToken)
	var token string
	var err error
	if entries != nil {
		token, err = IssueContainerEntryToken(info, controlToken, namespace, entries, inputs)
	} else {
		token, err = IssueContainerToken(info, controlToken, namespace)
	}
	if err != nil {
		return ContainerHandoff{}, nil, err
	}
	handoff, err := NewContainerHandoff(info, token)
	if err != nil {
		_ = RevokeContainerToken(info, controlToken, token)
		return ContainerHandoff{}, nil, err
	}
	revokeControl := append([]byte(nil), controlToken...)
	revoke := func() error {
		defer clear(revokeControl)
		return RevokeContainerToken(info, revokeControl, token)
	}
	return handoff, revoke, nil
}

func (s *Store) RevokeContainerHandoffs(namespace string) error {
	if err := validateInstanceNamespace(namespace); err != nil {
		return err
	}
	s.mu.Lock()
	if s.daemonInfo == nil || len(s.controlToken) == 0 {
		s.mu.Unlock()
		return errors.New("vault daemon is not configured for container handoff")
	}
	info := *s.daemonInfo
	controlToken := append([]byte(nil), s.controlToken...)
	s.mu.Unlock()
	defer clear(controlToken)
	return controlRequest(info, string(controlToken), http.MethodDelete, "/tokens/instances/"+namespace, nil, nil)
}

func (s *Store) BindContainerHandoff(containerID, token string) error {
	return s.BindContainerHandoffWithLabel(containerID, token, "")
}

func (s *Store) BindContainerHandoffWithLabel(containerID, token, label string) error {
	s.mu.Lock()
	if s.daemonInfo == nil || len(s.controlToken) == 0 {
		s.mu.Unlock()
		return errors.New("vault daemon is not configured for container handoff")
	}
	info := *s.daemonInfo
	controlToken := append([]byte(nil), s.controlToken...)
	s.mu.Unlock()
	defer clear(controlToken)
	return BindContainerTokenWithLabel(info, controlToken, containerID, token, label)
}

func (s *Store) UpdateContainerEntryAccess(container string, entries [][]string, inputs map[string]string) error {
	s.mu.Lock()
	if s.daemonInfo == nil || len(s.controlToken) == 0 {
		s.mu.Unlock()
		return errors.New("vault daemon is not configured for container handoff")
	}
	info := *s.daemonInfo
	controlToken := append([]byte(nil), s.controlToken...)
	s.mu.Unlock()
	defer clear(controlToken)
	return UpdateContainerEntryAccess(info, controlToken, container, entries, inputs)
}

func (s *Store) RevokeContainerHandoff(namespace, containerID string) error {
	if err := validateInstanceNamespace(namespace); err != nil {
		return err
	}
	s.mu.Lock()
	if s.daemonInfo == nil || len(s.controlToken) == 0 {
		s.mu.Unlock()
		return errors.New("vault daemon is not configured for container handoff")
	}
	info := *s.daemonInfo
	controlToken := append([]byte(nil), s.controlToken...)
	s.mu.Unlock()
	defer clear(controlToken)
	return RevokeContainerTokens(info, controlToken, namespace, containerID)
}

func (s *Store) RevokeContainerHandoffByContainer(containerID string) error {
	if containerID == "" || strings.Contains(containerID, "/") {
		return errors.New("invalid container ID")
	}
	s.mu.Lock()
	if s.daemonInfo == nil || len(s.controlToken) == 0 {
		s.mu.Unlock()
		return errors.New("vault daemon is not configured for container handoff")
	}
	info := *s.daemonInfo
	controlToken := append([]byte(nil), s.controlToken...)
	s.mu.Unlock()
	defer clear(controlToken)
	return RevokeContainerTokensByID(info, controlToken, containerID)
}

func RunDetached(parent context.Context, in io.Reader) error {
	var config daemonBootstrap
	decoder := json.NewDecoder(io.LimitReader(in, maxVaultBootstrapBytes))
	if err := decoder.Decode(&config); err != nil {
		return fmt.Errorf("read vault daemon bootstrap: %w", err)
	}
	return runVaultService(parent, config, true)
}

func RunService(parent context.Context, raw json.RawMessage) error {
	var config daemonBootstrap
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&config); err != nil {
		return fmt.Errorf("read vault service configuration: %w", err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("unexpected data after vault service configuration")
		}
		return fmt.Errorf("read vault service configuration trailer: %w", err)
	}
	return runVaultService(parent, config, false)
}

const maxVaultBootstrapBytes = 1 << 20

func runVaultService(parent context.Context, config daemonBootstrap, legacy bool) error {
	infoFilename := daemonInfoFilename
	if legacy {
		infoFilename = daemon.LegacyInfoFilename
	}
	infoPath := filepath.Join(config.StateRoot, infoFilename)
	password := config.Password
	config.Password = nil
	defer clear(password)
	controlToken := config.ControlToken
	config.ControlToken = nil
	defer clear(controlToken)
	if config.StateRoot == "" || len(controlToken) != 43 {
		return errors.New("vault daemon bootstrap is incomplete")
	}
	store, err := Open(filepath.Join(config.StateRoot, "credentials.kdbx"), password)
	if err != nil {
		return err
	}
	api := NewAPI(store, nil)
	if err := api.LoadTokens(); err != nil {
		return err
	}
	bindAddress := config.APIListenAddress
	if bindAddress == "" {
		bindAddress, err = vaultAPIListenAddress()
		if err != nil {
			return err
		}
	}
	apiListener, err := listenDaemonAPI(store, bindAddress)
	if err != nil {
		return err
	}
	certificate, publicCert, err := loadOrCreateDaemonCertificate(store)
	if err != nil {
		_ = apiListener.Close()
		return err
	}
	controlListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		_ = apiListener.Close()
		return err
	}
	bindIP, _, err := net.SplitHostPort(bindAddress)
	if err != nil {
		_ = apiListener.Close()
		_ = controlListener.Close()
		return err
	}
	bindIP = strings.Trim(bindIP, "[]")
	info := DaemonInfo{
		APIAddress:     "https://host.docker.internal:" + portOf(apiListener.Addr()),
		APIListenIP:    bindIP,
		APICertificate: publicCert,
		ControlAddress: "http://" + controlListener.Addr().String(),
		Services:       []string{"vault", "browser", "approvals"},
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	host := daemon.NewAuthenticatedHost(api.AuthenticateDaemonRequest)
	if err := host.Register("vault", "/", api); err != nil {
		_ = apiListener.Close()
		_ = controlListener.Close()
		_ = os.Remove(infoPath)
		return err
	}
	api.browserService = browsercontroller.NewDockerService(api.BrowserConfiguration)
	if err := host.Register("browser", "/v1/browser/", api.browserService); err != nil {
		_ = apiListener.Close()
		_ = controlListener.Close()
		_ = os.Remove(infoPath)
		return err
	}
	approvalStore := approvalconfig.DaemonStore(config.StateRoot)
	approvalKey, approvalErr := approvalStore.Key()
	if approvalErr == nil {
		approvalErr = approvalconfig.Attach(ctx, host, approvalStore, approvalKey)
	}
	if approvalErr != nil {
		fmt.Fprintln(os.Stderr, "approval service unavailable:", approvalErr)
	} else {
		if !legacy && approvalconfig.AutoStartLocal(config.StateRoot) {
			go func() {
				if err := approvalconfig.StartLocal(ctx, approvalStore, approvalKey); err != nil && ctx.Err() == nil {
					fmt.Fprintln(os.Stderr, "local approval helper unavailable:", err)
				}
			}()
		}
	}
	if err := writeDaemonInfo(infoPath, info); err != nil {
		_ = apiListener.Close()
		_ = controlListener.Close()
		return err
	}
	go runBrowserReaper(ctx, api)
	apiServer, err := daemon.StartServer(ctx, tls.NewListener(apiListener, &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12}), host)
	if err != nil {
		_ = apiListener.Close()
		_ = controlListener.Close()
		_ = os.Remove(infoPath)
		return err
	}
	serveErr := make(chan error, 16)
	network := &apiListenerManager{server: apiServer, certificate: certificate, info: info, infoPath: infoPath, listeners: map[string]net.Listener{bindIP: apiListener}, serveErr: serveErr}
	controlServer := &http.Server{Handler: controlHandler(api, string(controlToken), cancel, network), ReadHeaderTimeout: 5 * time.Second}
	go func() { serveErr <- controlServer.Serve(controlListener) }()
	select {
	case <-ctx.Done():
	case serveFailure := <-serveErr:
		if !errors.Is(serveFailure, http.ErrServerClosed) && !errors.Is(serveFailure, net.ErrClosed) {
			cancel()
			_ = os.Remove(filepath.Join(config.StateRoot, daemonInfoFilename))
			_ = os.Remove(filepath.Join(config.StateRoot, daemon.LegacyInfoFilename))
			return serveFailure
		}
	case serveFailure := <-apiServer.Errors():
		cancel()
		_ = os.Remove(filepath.Join(config.StateRoot, daemonInfoFilename))
		_ = os.Remove(filepath.Join(config.StateRoot, daemon.LegacyInfoFilename))
		return serveFailure
	}
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutdownCancel()
	_ = apiServer.Shutdown(shutdownCtx)
	_ = controlServer.Shutdown(shutdownCtx)
	_ = os.Remove(filepath.Join(config.StateRoot, daemonInfoFilename))
	_ = os.Remove(filepath.Join(config.StateRoot, daemon.LegacyInfoFilename))
	return nil
}

type apiListenerManager struct {
	mu          sync.Mutex
	server      *daemon.Server
	certificate tls.Certificate
	info        DaemonInfo
	infoPath    string
	listeners   map[string]net.Listener
	serveErr    chan<- error
	listen      func(string, string) (net.Listener, error)
}

func (m *apiListenerManager) ensureContainerReachable(address string) (DaemonInfo, error) {
	requestedHost, requestedPort, err := net.SplitHostPort(address)
	if err != nil {
		return DaemonInfo{}, err
	}
	if requestedPort != "0" {
		return DaemonInfo{}, errors.New("automatic vault listener must use an ephemeral port")
	}
	requestedIP := net.ParseIP(strings.Trim(requestedHost, "[]"))
	if requestedIP == nil || requestedIP.IsMulticast() {
		return DaemonInfo{}, errors.New("automatic vault listener address is invalid")
	}
	if runtime.GOOS == "linux" && requestedIP.IsLoopback() {
		desktop, available, err := dockerDesktopEngine()
		if err != nil {
			return DaemonInfo{}, err
		}
		if !desktop || !available {
			return DaemonInfo{}, errors.New("automatic vault handoff needs the local Docker Engine running so AACT can bind its default bridge gateway")
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	currentIP := net.ParseIP(m.info.APIListenIP)
	if currentIP == nil {
		return DaemonInfo{}, errors.New("existing vault API bind address is missing from daemon metadata; restart the vault daemon")
	}
	if currentIP.IsUnspecified() && !requestedIP.IsUnspecified() {
		return DaemonInfo{}, errors.New("vault API bind IP is broader than the requested container route; restart the vault daemon to apply the narrower bind")
	}
	if currentIP.Equal(requestedIP) {
		if !strings.Contains(m.info.APIAddress, "host.docker.internal") {
			m.info.APIAddress = "https://host.docker.internal:" + mustPort(m.info.APIAddress)
			if err := writeDaemonInfo(m.infoPath, m.info); err != nil {
				return DaemonInfo{}, err
			}
		}
		return m.info, nil
	}
	port := mustPort(m.info.APIAddress)
	listenAddress := net.JoinHostPort(requestedIP.String(), port)
	listen := m.listen
	if listen == nil {
		listen = net.Listen
	}
	listener, err := listen("tcp", listenAddress)
	if err != nil {
		return DaemonInfo{}, fmt.Errorf("bind vault API to Docker host gateway %s: %w", requestedIP, err)
	}
	updated := m.info
	updated.APIAddress = "https://host.docker.internal:" + port
	updated.APIListenIP = requestedIP.String()
	if err := writeDaemonInfo(m.infoPath, updated); err != nil {
		_ = listener.Close()
		return DaemonInfo{}, err
	}
	m.info = updated
	oldListeners := m.listeners
	m.listeners = map[string]net.Listener{requestedIP.String(): listener}
	serveAPILisener(m.server, listener, m.certificate, m.serveErr)
	for oldIP, oldListener := range oldListeners {
		if oldIP != requestedIP.String() {
			_ = oldListener.Close()
		}
	}
	return updated, nil
}

func mustPort(address string) string {
	parsed, err := url.Parse(address)
	if err != nil || !validPort(parsed.Port()) {
		return ""
	}
	return parsed.Port()
}

func serveAPILisener(server *daemon.Server, listener net.Listener, certificate tls.Certificate, errorsOut chan<- error) {
	tlsListener := tls.NewListener(listener, &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12})
	if err := server.AddListener(tlsListener); err != nil {
		select {
		case errorsOut <- err:
		default:
		}
	}
}

// vaultAPIListenAddress binds Docker Desktop clients through its host bridge to
// loopback. On Linux Engine it binds only the local default-bridge gateway.
// An explicit AACT_VAULT_API_BIND_IP always takes precedence.
func vaultAPIListenAddress() (string, error) {
	address := strings.TrimSpace(os.Getenv("AACT_VAULT_API_BIND_IP"))
	explicit := address != ""
	if address == "" {
		var gateway net.IP
		var dockerActive, dockerDesktop bool
		var err error
		if runtime.GOOS == "linux" {
			dockerDesktop, dockerActive, err = dockerDesktopEngine()
			if err != nil {
				return "", err
			}
			if dockerActive && !dockerDesktop {
				var available bool
				gateway, available, err = dockerBridgeGatewayIP()
				if err != nil {
					return "", err
				}
				dockerActive = available
			}
		} else {
			_, _, err := dockerDesktopEngine()
			if err != nil {
				return "", err
			}
		}
		address = defaultVaultAPIListenIP(runtime.GOOS, dockerDesktop, dockerActive, gateway).String()
	}
	ip := net.ParseIP(address)
	if ip == nil || ip.IsMulticast() || !explicit && ip.IsUnspecified() {
		return "", errors.New("AACT_VAULT_API_BIND_IP must be a unicast IP address")
	}
	return net.JoinHostPort(ip.String(), "0"), nil
}

func validateAPIListenAddress(address string) error {
	host, portText, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("invalid Vault API listen address: %w", err)
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	port, portErr := strconv.Atoi(portText)
	if ip == nil || ip.IsMulticast() || portErr != nil || port < 1 || port > 65535 {
		return errors.New("invalid Vault API listen address")
	}
	return nil
}

func defaultVaultAPIListenIP(goos string, dockerDesktop, dockerActive bool, gateway net.IP) net.IP {
	if goos == "linux" && dockerActive && !dockerDesktop && gateway != nil {
		return append(net.IP(nil), gateway...)
	}
	return net.ParseIP("127.0.0.1")
}

func dockerDesktopEngine() (desktop, available bool, err error) {
	if _, err := exec.LookPath("docker"); err != nil {
		return false, false, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	output, err := dockerCommand(ctx, "info", "--format", "{{.OperatingSystem}}").Output()
	if err != nil {
		return false, false, nil
	}
	ctx, cancel = context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	endpointOutput, err := dockerCommand(ctx, "context", "inspect", "--format", "{{.Endpoints.docker.Host}}").Output()
	if err != nil {
		return false, true, fmt.Errorf("inspect active Docker context before opening the vault route: %w", err)
	}
	endpoint := strings.TrimSpace(string(endpointOutput))
	if !localDockerEndpoint(endpoint) {
		return false, true, fmt.Errorf("active Docker endpoint %q is remote; automatic vault handoff requires a local Docker engine", endpoint)
	}
	return strings.Contains(strings.ToLower(string(output)), "docker desktop"), true, nil
}

func dockerCommand(ctx context.Context, args ...string) *exec.Cmd {
	command := exec.CommandContext(ctx, "docker", args...)
	command.Env = daemonEnvironment(os.Environ())
	return command
}

func localDockerEndpoint(endpoint string) bool {
	if strings.HasPrefix(endpoint, "unix://") || strings.HasPrefix(endpoint, "npipe://") {
		return true
	}
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Scheme != "tcp" {
		return false
	}
	host := parsed.Hostname()
	if strings.EqualFold(host, "localhost") {
		return true
	}
	address := net.ParseIP(host)
	if address == nil {
		return false
	}
	if address.IsLoopback() {
		return true
	}
	local, err := isLocalInterfaceIP(address)
	return err == nil && local
}

func dockerBridgeGatewayIP() (net.IP, bool, error) {
	if _, err := exec.LookPath("docker"); err != nil {
		return nil, false, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := dockerCommand(ctx, "info", "--format", "{{.ServerVersion}}").Run(); err != nil {
		return nil, false, nil
	}
	ctx, cancel = context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	output, err := dockerCommand(ctx, "network", "inspect", "bridge", "--format", "{{(index .IPAM.Config 0).Gateway}}").Output()
	if err != nil {
		return nil, true, fmt.Errorf("Docker Engine is running but its default bridge gateway could not be discovered: %w", err)
	}
	address := net.ParseIP(strings.TrimSpace(string(output)))
	if address == nil || address.IsLoopback() || address.IsMulticast() || address.IsUnspecified() {
		return nil, true, errors.New("Docker Engine returned an invalid default bridge gateway; automatic vault handoff cannot bind safely")
	}
	local, err := isLocalInterfaceIP(address)
	if err != nil {
		return nil, true, err
	}
	if !local {
		return nil, true, fmt.Errorf("Docker bridge gateway %s is not assigned to this host; remote Docker contexts cannot use local vault handoff automatically", address)
	}
	return address, true, nil
}

func isLocalInterfaceIP(address net.IP) (bool, error) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return false, err
	}
	for _, iface := range interfaces {
		addresses, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, candidate := range addresses {
			var ip net.IP
			switch value := candidate.(type) {
			case *net.IPNet:
				ip = value.IP
			case *net.IPAddr:
				ip = value.IP
			}
			if ip != nil && ip.Equal(address) {
				return true, nil
			}
		}
	}
	return false, nil
}

func controlHandler(api *API, token string, stop context.CancelFunc, network *apiListenerManager) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" && r.Method == http.MethodGet {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		header := r.Header.Get("Authorization")
		if !strings.HasPrefix(header, "Bearer ") || subtle.ConstantTimeCompare([]byte(token), []byte(strings.TrimPrefix(header, "Bearer "))) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch {
		case r.URL.Path == "/browser/configurations" && r.Method == http.MethodPost:
			var request browserRegistration
			if err := decodeControlJSONLimit(w, r, &request, 256*1024); err != nil {
				http.Error(w, "invalid request", http.StatusBadRequest)
				return
			}
			if err := api.RegisterBrowser(request.Instance, request.ContainerID, request.Config); err != nil {
				http.Error(w, "cannot register browser configuration", http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case strings.HasPrefix(r.URL.Path, "/browser/configurations/") && r.Method == http.MethodDelete:
			container := strings.TrimPrefix(r.URL.Path, "/browser/configurations/")
			if err := api.UnregisterBrowser(r.Context(), container); err != nil {
				http.Error(w, "cannot stop or unregister browser", http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case strings.HasPrefix(r.URL.Path, "/browser/configurations/") && strings.HasSuffix(r.URL.Path, "/stop") && r.Method == http.MethodPost:
			container := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/browser/configurations/"), "/stop")
			if err := api.stopBrowserRegistration(r.Context(), container, false); err != nil {
				http.Error(w, "cannot pause browser", http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case strings.HasPrefix(r.URL.Path, "/browser/configurations/") && strings.HasSuffix(r.URL.Path, "/start") && r.Method == http.MethodPost:
			container := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/browser/configurations/"), "/start")
			viewerURL, err := api.StartBrowser(r.Context(), container)
			if err != nil {
				http.Error(w, "cannot start browser", http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(struct {
				ViewerURL string `json:"viewer_url"`
			}{ViewerURL: viewerURL})
		case r.URL.Path == "/container-network" && r.Method == http.MethodPost:
			var request struct {
				APIListenAddress string `json:"api_listen_address"`
			}
			if err := decodeControlJSON(w, r, &request); err != nil {
				http.Error(w, "invalid request", http.StatusBadRequest)
				return
			}
			info, err := network.ensureContainerReachable(request.APIListenAddress)
			if err != nil {
				http.Error(w, "cannot prepare automatic container route: "+err.Error(), http.StatusServiceUnavailable)
				return
			}
			writeJSON(w, http.StatusOK, info)
		case r.URL.Path == "/tokens" && r.Method == http.MethodPost:
			var request struct {
				Namespace string `json:"namespace"`
			}
			decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&request); err != nil {
				http.Error(w, "invalid request", http.StatusBadRequest)
				return
			}
			issued, err := api.IssueToken(request.Namespace)
			if err != nil {
				http.Error(w, "cannot issue token", http.StatusBadRequest)
				return
			}
			writeJSON(w, http.StatusCreated, map[string]string{"token": issued})
		case r.URL.Path == "/tokens/entries" && r.Method == http.MethodPost:
			var request struct {
				Namespace string            `json:"namespace"`
				Entries   [][]string        `json:"entries"`
				Inputs    map[string]string `json:"inputs"`
			}
			if err := decodeControlJSON(w, r, &request); err != nil {
				http.Error(w, "invalid request", http.StatusBadRequest)
				return
			}
			issued, err := api.IssueEntryTokenForInputs(request.Namespace, request.Entries, request.Inputs)
			if err != nil {
				http.Error(w, "cannot issue scoped token", http.StatusBadRequest)
				return
			}
			writeJSON(w, http.StatusCreated, map[string]string{"token": issued})
		case strings.HasPrefix(r.URL.Path, "/tokens/instances/") && r.Method == http.MethodDelete:
			namespace := strings.TrimPrefix(r.URL.Path, "/tokens/instances/")
			if err := api.RevokeTokensForInstance(namespace); err != nil {
				http.Error(w, "cannot revoke instance tokens", http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case strings.HasPrefix(r.URL.Path, "/tokens/containers/") && r.Method == http.MethodDelete:
			if strings.HasSuffix(r.URL.Path, "/all") {
				containerID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/tokens/containers/"), "/all")
				if containerID == "" || strings.Contains(containerID, "/") {
					http.Error(w, "invalid container ID", http.StatusBadRequest)
					return
				}
				if err := api.RevokeTokensByContainerID(containerID); err != nil {
					http.Error(w, "cannot revoke container token", http.StatusBadRequest)
					return
				}
				w.WriteHeader(http.StatusNoContent)
				return
			}
			containerID := strings.TrimPrefix(r.URL.Path, "/tokens/containers/")
			var request struct {
				Namespace string `json:"namespace"`
			}
			if err := decodeControlJSON(w, r, &request); err != nil {
				http.Error(w, "invalid request", http.StatusBadRequest)
				return
			}
			if err := api.RevokeTokensForContainer(request.Namespace, containerID); err != nil {
				http.Error(w, "cannot revoke container tokens", http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case strings.HasPrefix(r.URL.Path, "/tokens/containers/") && strings.HasSuffix(r.URL.Path, "/entries") && r.Method == http.MethodPut:
			container := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/tokens/containers/"), "/entries")
			var request struct {
				Entries [][]string        `json:"entries"`
				Inputs  map[string]string `json:"inputs"`
			}
			if err := decodeControlJSON(w, r, &request); err != nil {
				http.Error(w, "invalid request", http.StatusBadRequest)
				return
			}
			if err := api.UpdateContainerEntryAccess(container, request.Entries, request.Inputs); err != nil {
				http.Error(w, "cannot update entry access", http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case strings.HasPrefix(r.URL.Path, "/tokens/") && strings.HasSuffix(r.URL.Path, "/container") && r.Method == http.MethodPut:
			parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/tokens/"), "/")
			if len(parts) != 2 || parts[1] != "container" {
				http.NotFound(w, r)
				return
			}
			var request struct {
				ContainerID  string `json:"container_id"`
				DisplayLabel string `json:"display_label,omitempty"`
			}
			if err := decodeControlJSON(w, r, &request); err != nil {
				http.Error(w, "invalid request", http.StatusBadRequest)
				return
			}
			if err := api.BindTokenContainerWithLabel(parts[0], request.ContainerID, request.DisplayLabel); err != nil {
				http.Error(w, "cannot bind token to container", http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case strings.HasPrefix(r.URL.Path, "/tokens/") && r.Method == http.MethodDelete:
			if err := api.RevokeToken(strings.TrimPrefix(r.URL.Path, "/tokens/")); err != nil {
				http.Error(w, "token not found", http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/shutdown" && r.Method == http.MethodPost:
			w.WriteHeader(http.StatusAccepted)
			go stop()
		default:
			http.NotFound(w, r)
		}
	})
}

func decodeControlJSON(w http.ResponseWriter, r *http.Request, destination any) error {
	return decodeControlJSONLimit(w, r, destination, 4096)
}

func decodeControlJSONLimit(w http.ResponseWriter, r *http.Request, destination any, limit int64) error {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(destination); err != nil {
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return errors.New("unexpected trailing control request data")
	}
	return nil
}

func daemonHealthy(info DaemonInfo) bool { return daemonHealthError(info) == nil }

func daemonHealthError(info DaemonInfo) error { return daemon.Health(info) }

func waitForDetachedDaemon(infoPath, logPath string, timeout time.Duration) (DaemonInfo, error) {
	return daemon.WaitReady(infoPath, logPath, timeout)
}

func readDetachedDaemonLogTail(path string) (string, error) {
	return daemon.ReadLogTail(path)
}

// NewContainerHTTPClient pins the daemon's public certificate for API calls
// made by an authenticated container client.
func NewContainerHTTPClient(info DaemonInfo) (*http.Client, error) {
	if err := validateDaemonInfo(info); err != nil {
		return nil, err
	}
	return daemon.NewPinnedHTTPClient(info.APIAddress, info.APICertificate)
}

func loadOrCreateDaemonCertificate(store *Store) (tls.Certificate, string, error) {
	values, err := store.List(daemonSecretNamespace)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	var certPEM, keyPEM []byte
	if pair, ok := values[daemonTLSKeyPairSecretName]; ok {
		var stored struct {
			Certificate []byte `json:"certificate"`
			PrivateKey  []byte `json:"private_key"`
		}
		if err := json.Unmarshal(pair, &stored); err != nil || len(stored.Certificate) == 0 || len(stored.PrivateKey) == 0 {
			return tls.Certificate{}, "", errors.New("stored vault TLS key pair is invalid")
		}
		certPEM, keyPEM = stored.Certificate, stored.PrivateKey
	} else if legacyCert, certOK := values[daemonTLSCertSecretName]; certOK {
		legacyKey, keyOK := values[daemonTLSKeySecretName]
		if !keyOK {
			// Older versions used two records. A partial pair can only have been
			// produced by an interrupted write; discard it and create a fresh pair.
			if err := store.Delete(daemonSecretNamespace, daemonTLSCertSecretName); err != nil {
				return tls.Certificate{}, "", err
			}
		} else {
			certPEM, keyPEM = legacyCert, legacyKey
		}
	} else if legacyKey, keyOK := values[daemonTLSKeySecretName]; keyOK {
		if err := store.Delete(daemonSecretNamespace, daemonTLSKeySecretName); err != nil {
			return tls.Certificate{}, "", err
		}
		_ = legacyKey
	}
	if len(certPEM) > 0 {
		certificate, err := tls.X509KeyPair(certPEM, keyPEM)
		if err != nil {
			return tls.Certificate{}, "", fmt.Errorf("load stored vault TLS key pair: %w", err)
		}
		leaf, err := x509.ParseCertificate(certificate.Certificate[0])
		if err != nil {
			return tls.Certificate{}, "", err
		}
		if now := time.Now(); now.Before(leaf.NotBefore) || now.After(leaf.NotAfter) || leaf.VerifyHostname("host.docker.internal") != nil {
			return tls.Certificate{}, "", errors.New("stored vault TLS certificate is expired or has the wrong host; rotate after stopping containers")
		}
		return certificate, string(certPEM), nil
	}
	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	serialLimit := new(big.Int).Lsh(big.NewInt(1), 128)
	serial, err := rand.Int(rand.Reader, serialLimit)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	now := time.Now()
	template := x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: "AACT Vault"}, DNSNames: []string{"host.docker.internal", "localhost"}, NotBefore: now.Add(-time.Minute), NotAfter: now.AddDate(10, 0, 0), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &privateKey.PublicKey, privateKey)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	encodedCert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	encodedKey, err := x509.MarshalPKCS8PrivateKey(privateKey)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	keyBytes := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: encodedKey})
	pair, err := json.Marshal(struct {
		Certificate []byte `json:"certificate"`
		PrivateKey  []byte `json:"private_key"`
	}{encodedCert, keyBytes})
	if err != nil {
		return tls.Certificate{}, "", err
	}
	if err := store.Put(daemonSecretNamespace, daemonTLSKeyPairSecretName, pair); err != nil {
		return tls.Certificate{}, "", err
	}
	certificate, err := tls.X509KeyPair(encodedCert, keyBytes)
	return certificate, string(encodedCert), err
}

func controlRequest(info DaemonInfo, controlToken, method, path string, body any, result any) error {
	if err := validateDaemonInfo(info); err != nil {
		return err
	}
	if len(controlToken) != 43 {
		return errors.New("vault control token is invalid")
	}
	err := daemon.ControlRequest(info, []byte(controlToken), method, path, body, result)
	var statusErr *daemon.ControlStatusError
	if errors.As(err, &statusErr) {
		return fmt.Errorf("%w: %s", &controlStatusError{statusCode: statusErr.StatusCode}, statusErr.Message)
	}
	return err
}

func readDaemonInfo(path string) (DaemonInfo, error) {
	info, err := daemon.ReadInfo(path)
	if err != nil {
		return DaemonInfo{}, err
	}
	if err := validateDaemonInfo(info); err != nil {
		return DaemonInfo{}, err
	}
	return info, nil
}

func readDaemonInfoState(stateRoot string) (DaemonInfo, error) {
	info, err := daemon.ReadStateInfo(stateRoot)
	if err != nil {
		return DaemonInfo{}, err
	}
	if err := validateDaemonInfo(info); err != nil {
		return DaemonInfo{}, err
	}
	return info, nil
}

var controlHTTPClient = &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{Proxy: nil}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
var daemonHealthHTTPClient = &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{Proxy: nil}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func validateDaemonInfo(info DaemonInfo) error {
	if err := daemon.ValidateInfo(info); err != nil {
		return fmt.Errorf("invalid AACT daemon metadata: %w", err)
	}
	api, err := url.Parse(info.APIAddress)
	if err != nil || api.Scheme != "https" || (api.Hostname() != "host.docker.internal" && api.Hostname() != "localhost") || api.User != nil || api.Path != "" || api.RawQuery != "" || api.Fragment != "" || !validPort(api.Port()) {
		return errors.New("invalid vault API address in daemon metadata")
	}
	control, err := url.Parse(info.ControlAddress)
	if err != nil || control.Scheme != "http" || control.User != nil || control.Path != "" || control.RawQuery != "" || control.Fragment != "" || !validPort(control.Port()) {
		return errors.New("invalid vault control address in daemon metadata")
	}
	ip := net.ParseIP(control.Hostname())
	if ip == nil || !ip.IsLoopback() {
		return errors.New("vault control address must use loopback")
	}
	if info.APICertificate == "" {
		return errors.New("vault daemon certificate is missing")
	}
	return nil
}

func validPort(value string) bool {
	port, err := strconv.Atoi(value)
	return err == nil && port > 0 && port <= 65535
}

func writeDaemonInfo(path string, info DaemonInfo) error {
	return daemon.WriteInfo(path, info)
}

func portOf(addr net.Addr) string {
	_, port, _ := net.SplitHostPort(addr.String())
	return port
}
