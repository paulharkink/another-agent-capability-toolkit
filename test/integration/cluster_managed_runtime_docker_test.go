//go:build docker_integration

package integration_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/approval"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/approvalconfig"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/config"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/mcp"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/state"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/vault"
)

func TestManagedClusterInspectorDockerApproval(t *testing.T) {
	if os.Getenv("AACT_TEST_DOCKER") != "1" || runtime.GOOS != "darwin" {
		t.Skip("requires AACT_TEST_DOCKER=1 and Docker Desktop on macOS")
	}
	work := t.TempDir()
	repo, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	packages := filepath.Join(work, "packages")
	pkg := filepath.Join(packages, "cluster-inspector")
	if err := os.CopyFS(pkg, os.DirFS(filepath.Join(repo, "packages", "cluster-inspector"))); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(work, "bin", "aact")
	helper := filepath.Join(pkg, "bin", "inspector-helper")
	if err := os.MkdirAll(filepath.Dir(helper), 0700); err != nil {
		t.Fatal(err)
	}
	handoff := filepath.Join(work, "aact-vault-handoff")
	migrator := filepath.Join(work, "aact-vault-migrate")
	build := func(program, path string, env ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "go", "build", "-o", path, "./main/cmd/"+program)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(), env...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("build %s: %v\n%s", program, err, out)
		}
	}
	build("aact", bin)
	build("inspector-helper", helper)
	build("aact-vault-migrate", migrator)
	build("aact-vault-handoff", handoff, "GOOS=linux", "GOARCH="+runtime.GOARCH, "CGO_ENABLED=0")
	stateRoot := filepath.Join(work, "state")
	const master = "isolated-cluster-fixture-vault-password"
	token := managedFixtureToken(time.Now().Add(4 * time.Minute))
	replacement := managedFixtureToken(time.Now().Add(time.Hour))
	t.Setenv("AACT_BUNDLED_ROOT", packages)
	t.Setenv("AACT_STATE_DIR", stateRoot)
	t.Setenv("AACT_VAULT_PASSWORD", master)
	t.Setenv("AACT_VAULT_API_BIND_IP", "")
	t.Setenv("AACT_APPROVAL_AUTOSTART", "0")
	t.Setenv("AACT_VAULT_HANDOFF_HELPER", handoff)
	cli := func(ctx context.Context, args ...string) ([]byte, []byte, error) {
		cmd := exec.CommandContext(ctx, bin, args...)
		cmd.Dir = work
		cmd.Env = slices.DeleteFunc(os.Environ(), func(entry string) bool {
			name, _, _ := strings.Cut(entry, "=")
			return name == "AACT_VAULT_PASSWORD_FILE" || name == "VAULT_TOKEN"
		})
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		return out, stderr.Bytes(), err
	}
	run := func(args ...string) []byte {
		t.Helper()
		out, stderr, err := cli(t.Context(), args...)
		if err != nil {
			t.Fatalf("AACT %s failed: %v\n%s\n%s", strings.Join(args[:2], " "), err, out, stderr)
		}
		return out
	}
	fixtureID := sha256.Sum256([]byte(work))
	instance := fmt.Sprintf("synthetic-%x", fixtureID[:6])
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_, _, _ = cli(ctx, "mcp", "stop", "cluster-inspector", "--instance", instance)
		_, _, _ = cli(ctx, "daemon", "stop")
		digest := sha256.Sum256([]byte(pkg))
		buildTag := fmt.Sprintf("aact/cluster-inspector-%x:local", digest[:6])
		_ = exec.CommandContext(ctx, "docker", "image", "rm", buildTag).Run()
	})
	var versionRequests atomic.Int32
	var rejectOriginal, replacementUsed atomic.Bool
	api, ca := managedClusterFixture(t, token, replacement, &rejectOriginal, &replacementUsed, &versionRequests)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()

	run("config", "set-image-source", "local")
	run("instance", "create", "cluster-inspector", instance)
	args := []string{"cluster-inspector", "--instance", instance, "--set", "api_server=" + api, "--set", "ca_data=" + ca, "--set", "registration_name=fixture-cluster-" + strconv.Itoa(port), "--set", "local_port=" + strconv.Itoa(port), "--json"}
	source, err := config.Discover(work, "", packages, stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	store, err := state.Open(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	key, err := store.LocalInstanceKey(source.ID, "cluster-inspector", instance)
	if err != nil {
		t.Fatal(err)
	}
	key.Target = instance
	authDir, err := store.EnsureAuthDir(key)
	if err != nil {
		t.Fatal(err)
	}
	legacyPath := filepath.Join(authDir, "kubeconfig")
	legacy := []byte(fmt.Sprintf(`{"apiVersion":"v1","kind":"Config","clusters":[{"name":"selected","cluster":{"server":%q,"certificate-authority-data":%q}}],"users":[{"name":"selected","user":{"token":%q}}],"contexts":[{"name":"selected","context":{"cluster":"selected","user":"selected"}}],"current-context":"selected"}`, api, ca, token))
	if err := os.WriteFile(legacyPath, legacy, 0600); err != nil {
		t.Fatal(err)
	}
	assertLegacyRetained := func() {
		t.Helper()
		actual, err := os.ReadFile(legacyPath)
		if err != nil || !bytes.Equal(actual, legacy) {
			t.Fatalf("standalone action did not preserve the old kubeconfig: %v", err)
		}
	}
	auth := run(append([]string{"mcp", "authenticate"}, append(args, "--set", "token="+token)...)...)
	if bytes.Contains(auth, []byte(token)) || bytes.Contains(auth, []byte("managed_credential")) {
		t.Fatal("authentication result exposes the private kubeconfig")
	}
	assertLegacyRetained()
	run(append([]string{"mcp", "prepare"}, args...)...)
	assertLegacyRetained()
	credentials, err := vault.Open(filepath.Join(stateRoot, "credentials.kdbx"), []byte(master))
	if err != nil {
		t.Fatal(err)
	}
	entry := vault.ClusterInspectorCredentialEntry(key.Target)
	fields, err := credentials.EntryFields(entry)
	record, found := fields[vault.ClusterInspectorCredentialField].(string)
	if err != nil || !found || !strings.Contains(record, token) || !strings.Contains(record, `"mode":"token"`) {
		t.Fatalf("token authentication did not persist the managed kubeconfig in the vault (found=%t, err=%v)", found, err)
	}

	// Seed the encrypted layout shipped in #106, then upgrade while stopped.
	run("daemon", "stop")
	if err := credentials.Put(key.ID(), vault.ClusterInspectorCredentialName, []byte(record)); err != nil {
		t.Fatal(err)
	}
	if err := credentials.SaveEntryFields(entry, nil, []string{vault.ClusterInspectorCredentialField}); err != nil {
		t.Fatal(err)
	}
	migrate := exec.CommandContext(t.Context(), migrator, "--state-root", stateRoot, "--vault", filepath.Join(stateRoot, "credentials.kdbx"))
	migrate.Stdin = strings.NewReader(master + "\n")
	if out, err := migrate.CombinedOutput(); err != nil {
		t.Fatalf("migrate managed credential: %v\n%s", err, out)
	}
	if _, found, err := credentials.Get(key.ID(), vault.ClusterInspectorCredentialName); err != nil || found {
		t.Fatalf("old kubeconfig record remained after migration (found=%t, err=%v)", found, err)
	}

	var started struct{ Instances []mcp.Instance }
	out := run(append([]string{"mcp", "start"}, args...)...)
	if err := json.Unmarshal(out, &started); err != nil || len(started.Instances) != 1 {
		t.Fatalf("start did not report one running instance: %s (%v)", out, err)
	}
	if _, err := os.Stat(legacyPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("successful managed start did not remove the legacy kubeconfig: %v", err)
	}
	running := started.Instances[0]
	deadline := time.Now().Add(10 * time.Second)
	healthClient := &http.Client{Timeout: 5 * time.Second}
	for !replacementUsed.Load() {
		response, err := healthClient.Get(strings.TrimSuffix(running.URL, "/mcp") + "/health")
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if time.Now().After(deadline) {
			t.Fatal("Inspector did not start using its renewed service-account token")
		}
		time.Sleep(100 * time.Millisecond)
	}
	fields, err = credentials.EntryFields(entry)
	current, _ := fields[vault.ClusterInspectorCredentialField].(string)
	if err != nil || !strings.Contains(current, replacement) {
		t.Fatalf("renewed service-account token was not saved to the target entry: %v", err)
	}
	rejectOriginal.Store(true)
	run("mcp", "stop", "cluster-inspector", "--instance", instance)
	out = run(append([]string{"mcp", "start"}, args...)...)
	if err := json.Unmarshal(out, &started); err != nil || len(started.Instances) != 1 {
		t.Fatalf("restart did not report one running instance: %s (%v)", out, err)
	}
	running = started.Instances[0]
	checkRuntime := `import json, os, ssl, urllib.error, urllib.request
p = "/run/aact/vault.json"
assert os.stat(p).st_mode & 0o777 == 0o400 and os.stat(p).st_uid == 0
assert "NoNewPrivs:\t1" in open("/proc/1/status").read().splitlines()
assert not os.path.exists("/state/kubeconfig")
h = json.load(open(p))
def fetch(path, expected):
    request = urllib.request.Request(h["api_address"] + path, headers={"Authorization": "Bearer " + h["token"]})
    try:
        with urllib.request.urlopen(request, context=ssl.create_default_context(cadata=h["certificate"]), timeout=5) as reply:
            assert reply.status == expected
    except urllib.error.HTTPError as error:
        assert error.code == expected, (path, error.code)
fetch("/v1/private-inputs/managed-kubeconfig", 200)
fetch("/v1/private-inputs/token", 403)
fetch("/v1/secrets", 403)
`
	check := exec.CommandContext(t.Context(), "docker", "exec", running.ID, "python", "-c", checkRuntime)
	if out, err := check.CombinedOutput(); err != nil {
		t.Fatalf("runtime handoff or isolation: %v\n%s", err, out)
	}

	rpc := clusterFixtureMCP(t, running.URL)
	rpc("initialize", map[string]any{"protocolVersion": "2025-03-26", "capabilities": map[string]any{}, "clientInfo": map[string]string{"name": "fixture", "version": "1"}})
	if tools := rpc("tools/list", map[string]any{}); !bytes.Contains(tools, []byte(`"run_command"`)) {
		t.Fatal("managed MCP did not list run_command")
	}
	call := func(tool string, arguments map[string]any) json.RawMessage {
		return rpc("tools/call", map[string]any{"name": tool, "arguments": arguments})
	}
	if read := call("version", nil); !bytes.Contains(read, []byte("fixture-kube-server")) {
		t.Fatalf("dedicated read did not return synthetic API version: %s", read)
	}
	invoke := func() json.RawMessage {
		return call("run_command", map[string]any{"cli": "kubectl", "subcommand": "get", "args": []string{"--raw", "/version"}})
	}
	assertUnlaunched := func(expected string) {
		t.Helper()
		before := versionRequests.Load()
		result := invoke()
		if !bytes.Contains(result, []byte(`"approval":"`+expected+`"`)) || bytes.Contains(result, []byte(`"exit_code"`)) || versionRequests.Load() != before {
			t.Fatalf("%s did not block the protected invocation: %s", expected, result)
		}
	}
	assertUnlaunched("unavailable")
	t.Log("managed Docker starts with private scoped handoff and a successful prompt-free Kubernetes read")

	daemon := approvalconfig.DaemonStore(stateRoot)
	daemonKey, err := daemon.Key()
	if err != nil {
		t.Fatal(err)
	}
	var approved atomic.Bool
	var prompts atomic.Int32
	helperServer, target := approvalTarget(t, "fixture helper", approvalKey(t), daemonKey, func(_ context.Context, description string) approval.Outcome {
		if !strings.Contains(description, fmt.Sprintf(`["kubectl","get","--raw","/version"] for %q`, instance)) {
			t.Errorf("helper did not receive expected operation: %q", description)
		}
		prompts.Add(1)
		if approved.Load() {
			return approval.Approved
		}
		return approval.Denied
	})
	if err := daemon.Save(approvalconfig.Pairing{Key: target.Key, Label: target.Label, URL: target.URL}); err != nil {
		t.Fatal(err)
	}
	assertUnlaunched("nack")
	approved.Store(true)
	before := versionRequests.Load()
	result := invoke()
	if !bytes.Contains(result, []byte(`"approval":"ack"`)) || !bytes.Contains(result, []byte(`"exit_code":0`)) || !bytes.Contains(result, []byte("fixture-kube-server")) || versionRequests.Load() != before+1 || prompts.Load() != 2 {
		t.Fatalf("signed ACK did not run exactly one protected read: %s, prompts=%d, request delta=%d", result, prompts.Load(), versionRequests.Load()-before)
	}
	helperServer.Close()
	assertUnlaunched("unavailable")
	if prompts.Load() != 2 {
		t.Fatal("unavailability reached a helper prompt")
	}
	t.Log("signed NACK and an offline helper produced zero Kubernetes requests, while a fresh signed ACK ran kubectl through the synthetic HTTPS API")

	if err := filepath.WalkDir(stateRoot, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return err
		}
		value, err := os.ReadFile(path)
		if bytes.Contains(value, []byte(token)) || bytes.Contains(value, []byte(replacement)) {
			t.Errorf("plaintext Kubernetes token persisted in %s", path)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func managedFixtureToken(expiry time.Time) string {
	claims := fmt.Sprintf(`{"sub":"system:serviceaccount:example:inspector","exp":%d}`, expiry.Unix())
	return "fixture." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".signature"
}

func managedClusterFixture(t *testing.T, token, replacement string, rejectOriginal, replacementUsed *atomic.Bool, reads *atomic.Int32) (string, string) {
	t.Helper()
	const host = "host.docker.internal"
	key := approvalKey(t)
	cert := &x509.Certificate{
		SerialNumber: big.NewInt(1), DNSNames: []string{host},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true, IsCA: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, key.Public().(ed25519.PublicKey), key)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		credential := r.Header.Get("Authorization")
		if credential != "Bearer "+replacement && (credential != "Bearer "+token || rejectOriginal.Load()) {
			http.Error(w, "missing expected fixture credential", http.StatusUnauthorized)
			return
		}
		if credential == "Bearer "+replacement {
			replacementUsed.Store(true)
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "POST /apis/authentication.k8s.io/v1/selfsubjectreviews":
			io.WriteString(w, `{"apiVersion":"authentication.k8s.io/v1","kind":"SelfSubjectReview","status":{"userInfo":{"username":"synthetic-cli","groups":["system:authenticated"]}}}`)
		case "POST /api/v1/namespaces/example/serviceaccounts/inspector/token":
			fmt.Fprintf(w, `{"status":{"token":%q}}`, replacement)
		case "GET /version":
			reads.Add(1)
			io.WriteString(w, `{"major":"1","minor":"34","gitVersion":"fixture-kube-server"}`)
		default:
			http.Error(w, "unexpected synthetic Kubernetes route", http.StatusNotFound)
		}
	}))
	server.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	server.StartTLS()
	t.Cleanup(server.Close)
	return "https://" + host + ":" + server.URL[strings.LastIndexByte(server.URL, ':')+1:], base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func clusterFixtureMCP(t *testing.T, endpoint string) func(string, map[string]any) json.RawMessage {
	t.Helper()
	client := &http.Client{Timeout: 45 * time.Second}
	id := 0
	return func(method string, params map[string]any) json.RawMessage {
		t.Helper()
		id++
		body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
		if err != nil {
			t.Fatal(err)
		}
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Accept", "application/json, text/event-stream")
		request.Header.Set("Content-Type", "application/json")
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		raw, err := io.ReadAll(io.LimitReader(response.Body, 4<<20))
		if err != nil || response.StatusCode != http.StatusOK {
			t.Fatalf("MCP %s HTTP %d: %s (%v)", method, response.StatusCode, raw, err)
		}
		for _, line := range append(bytes.Split(raw, []byte("\n")), raw) {
			line = bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data: ")))
			var reply struct {
				ID     int
				Result json.RawMessage
			}
			if json.Unmarshal(line, &reply) == nil && reply.ID == id && len(reply.Result) > 0 {
				return reply.Result
			}
		}
		t.Fatalf("missing JSON-RPC %s response: %s", method, raw)
		return nil
	}
}
