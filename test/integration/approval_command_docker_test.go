//go:build docker_integration

package integration_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/approval"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/daemon"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/vault"
)

func TestApprovalCommandRunsWithoutSharedLibraries(t *testing.T) {
	repository, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	architecture, err := exec.CommandContext(t.Context(), "docker", "info", "--format", "{{.Architecture}}").Output()
	if err != nil {
		t.Fatalf("Docker daemon unavailable: %v", err)
	}
	nativeArch := map[string]string{"aarch64": "arm64", "arm64": "arm64", "x86_64": "amd64", "amd64": "amd64"}[strings.TrimSpace(string(architecture))]
	if nativeArch == "" {
		t.Skipf("unsupported Docker architecture %q", architecture)
	}
	for _, arch := range []string{"amd64", "arm64"} {
		t.Run(arch, func(t *testing.T) {
			// Run the executable on the Docker engine's native architecture.
			// Archive tests check the static binaries for both architectures.
			if arch != nativeArch {
				t.Skipf("Docker engine is %s", nativeArch)
			}
			work := t.TempDir()
			binary := filepath.Join(work, "approval")
			build := exec.CommandContext(t.Context(), "go", "build", "-trimpath", "-o", binary, "./main/cmd/approval")
			build.Dir = repository
			build.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+arch, "CGO_ENABLED=0")
			if out, err := build.CombinedOutput(); err != nil {
				t.Fatalf("build approval: %v\n%s", err, out)
			}
			out, err := exec.CommandContext(t.Context(), "file", binary).CombinedOutput()
			if err != nil || !strings.Contains(string(out), "statically linked") {
				t.Fatalf("binary is not static: %v\n%s", err, out)
			}

			dockerfile := []byte("FROM scratch\nCOPY approval /usr/bin/approval\n")
			if err := os.WriteFile(filepath.Join(work, "Dockerfile"), dockerfile, 0600); err != nil {
				t.Fatal(err)
			}
			platform := "linux/" + arch
			output, err := exec.CommandContext(t.Context(), "docker", "build", "--platform", platform, "--quiet", work).CombinedOutput()
			if err != nil {
				t.Fatalf("build scratch image: %v\n%s", err, output)
			}
			scratch := strings.TrimSpace(string(output))
			t.Cleanup(func() { _ = exec.CommandContext(context.Background(), "docker", "image", "rm", scratch).Run() })

			handoff := filepath.Join(work, "handoff.json")
			var outcome atomic.Value
			var prompts atomic.Int32
			var lost atomic.Bool
			approvalCommandDaemon(t, handoff, &outcome, &prompts, &lost)

			for name, image := range map[string]string{"scratch": scratch, "glibc": "python:3.12-bookworm", "musl": "alpine:3.24"} {
				t.Run(name, func(t *testing.T) {
					var count int32
					for _, scenario := range []struct {
						outcome approval.Outcome
						exit    int
					}{{approval.Approved, 0}, {approval.Denied, 2}} {
						outcome.Store(scenario.outcome)
						lost.Store(false)
						before := prompts.Load()
						ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
						defer cancel()
						args := []string{"run", "--rm", "--platform", platform, "--entrypoint", "/usr/bin/approval",
							"--mount", "type=bind,source=" + handoff + ",target=/run/aact/vault.json,readonly",
							"--mount", "type=bind,source=" + binary + ",target=/usr/bin/approval,readonly"}
						if runtime.GOOS == "linux" {
							args = append(args, "--add-host", "host.docker.internal:host-gateway")
						}
						args = append(args, image, "Read deployments")
						output, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
						var code int
						if exit, ok := err.(*exec.ExitError); ok {
							code = exit.ExitCode()
						} else if err != nil {
							t.Fatal(err)
						}
						if code != scenario.exit {
							t.Fatalf("want exit %d, got %d: %s", scenario.exit, code, output)
						}
						count = prompts.Load() - before
						if count != 1 || !lost.Load() {
							t.Fatalf("command did not resume the lost submit response: prompts=%d lost=%t", count, lost.Load())
						}
					}
				})
			}
		})
	}
}

func approvalCommandDaemon(t *testing.T, handoffPath string, outcome *atomic.Value, prompts *atomic.Int32, lost *atomic.Bool) {
	t.Helper()
	daemonKey := approvalKey(t)
	_, target := approvalTarget(t, "Mac", approvalKey(t), daemonKey, func(context.Context, string) approval.Outcome {
		prompts.Add(1)
		return outcome.Load().(approval.Outcome)
	})
	token := base64.RawURLEncoding.EncodeToString(make([]byte, 32))
	host := daemon.NewAuthenticatedHost(func(auth string) (daemon.ClientIdentity, bool) {
		return daemon.ClientIdentity{Instance: "example MCP", ContainerID: "synthetic"}, auth == "Bearer "+token
	})
	approvalService, err := approval.NewService(t.Context(), daemonKey, func() ([]approval.Target, error) { return []approval.Target{target}, nil }, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := approvalService.Register(host); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && !lost.Swap(true) {
			recorded := httptest.NewRecorder()
			host.ServeHTTP(recorded, r)
			if recorded.Code != http.StatusOK {
				t.Errorf("first submit returned HTTP %d", recorded.Code)
			}
			conn, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			conn.Close()
			return
		}
		host.ServeHTTP(w, r)
	}))
	if runtime.GOOS == "linux" {
		server.Listener.Close()
		server.Listener, err = net.Listen("tcp4", "0.0.0.0:0")
		if err != nil {
			t.Fatal(err)
		}
	}

	key := approvalKey(t)
	now := time.Now()
	cert := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{"host.docker.internal"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, KeyUsage: x509.KeyUsageDigitalSignature}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, key.Public().(ed25519.PublicKey), key)
	if err != nil {
		t.Fatal(err)
	}
	server.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	server.StartTLS()
	t.Cleanup(server.Close)

	_, port, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	bootstrap := vault.ContainerHandoff{APIAddress: "https://host.docker.internal:" + port, Token: token,
		Certificate: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))}
	data, err := json.Marshal(bootstrap)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(handoffPath, data, 0600); err != nil {
		t.Fatal(err)
	}
}
