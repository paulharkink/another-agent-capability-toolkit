package integration

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/agents"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/app"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/catalog"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/config"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/mcp"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/state"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/vault"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/viewmodel"
)

func TestDockerSharedRuntimeReceivesTargetsAndVaultAccess(t *testing.T) {
	if os.Getenv("AACT_TEST_DOCKER") != "1" {
		t.Skip("set AACT_TEST_DOCKER=1 to run disposable Docker fixture")
	}
	if runtime.GOOS == "windows" {
		t.Skip("fixture requires a Unix host")
	}
	archOutput, err := exec.Command("docker", "info", "--format", "{{.Architecture}}").Output()
	if err != nil {
		t.Fatal(err)
	}
	arch := map[string]string{"aarch64": "arm64", "x86_64": "amd64"}[strings.TrimSpace(string(archOutput))]
	if arch == "" {
		t.Skip("unsupported Docker architecture")
	}
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "host.docker.internal"}, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, BasicConstraintsValid: true, IsCA: true, DNSNames: []string{"host.docker.internal"}}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &privateKey.PublicKey, privateKey)
	if err != nil {
		t.Fatal(err)
	}
	certificate := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: privateKey}
	listener, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	vaultStore, err := vault.Open(filepath.Join(t.TempDir(), "credentials.kdbx"), []byte("fixture-vault-password"))
	if err != nil {
		t.Fatal(err)
	}
	api := vault.NewAPI(vaultStore, nil)
	server := &http.Server{Handler: api, TLSConfig: &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12}}
	go func() { _ = server.ServeTLS(listener, "", "") }()
	t.Cleanup(func() { _ = server.Close() })
	info := vault.DaemonInfo{APIAddress: fmt.Sprintf("https://host.docker.internal:%d", listener.Addr().(*net.TCPAddr).Port), APICertificate: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))}
	issuer := &dockerFixtureVaultIssuer{api: api, info: info}
	root, err := findRepoRoot()
	if err != nil {
		t.Fatal(err)
	}
	buildDir := t.TempDir()
	fixtureSource := `package main
import ("crypto/tls"; "crypto/x509"; "encoding/json"; "net/http"; "os"; "strings")
type target struct { Name string ` + "`json:\"name\"`" + `; Inputs map[string]any ` + "`json:\"inputs\"`" + `; Paths map[string]string ` + "`json:\"vault_input_paths\"`" + ` }
func main(){
 http.HandleFunc("/mcp",func(w http.ResponseWriter,r *http.Request){ w.Header().Set("Content-Type","application/json"); _,_=w.Write([]byte(` + "`{\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"protocolVersion\":\"2024-11-05\"}}`" + `)) })
 http.HandleFunc("/inspect",func(w http.ResponseWriter,r *http.Request){
  b,e:=os.ReadFile("/run/aact-config/targets.json"); if e!=nil { http.Error(w,"config",500);return }; var c struct{Targets []target ` + "`json:\"targets\"`" + `}; if json.Unmarshal(b,&c)!=nil {http.Error(w,"decode",500);return}
  h,e:=os.ReadFile("/run/aact/vault.json"); if e!=nil {http.Error(w,"handoff",500);return}; var v struct{Address string ` + "`json:\"api_address\"`" + `; Certificate string ` + "`json:\"certificate\"`" + `; Token string ` + "`json:\"token\"`" + `}; if json.Unmarshal(h,&v)!=nil {http.Error(w,"handoff",500);return}
  roots:=x509.NewCertPool(); if !roots.AppendCertsFromPEM([]byte(v.Certificate)) {http.Error(w,"certificate",500);return}; client:=&http.Client{Transport:&http.Transport{TLSClientConfig:&tls.Config{RootCAs:roots}}}
  result:=map[string]any{}; for _,t:=range c.Targets { path:=t.Paths["password"]; i:=strings.LastIndex(path,"/"); if i<0 {http.Error(w,"path",500);return}; req,_:=http.NewRequest("GET",v.Address+"/v1/entries/"+path[:i],nil); req.Header.Set("Authorization","Bearer "+v.Token); resp,e:=client.Do(req); if e!=nil {http.Error(w,"vault",500);return}; var fields map[string]any; _=json.NewDecoder(resp.Body).Decode(&fields); _=resp.Body.Close(); expected:=map[string]string{"wsl":"synthetic-wsl","windows":"synthetic-windows"}[t.Name]; _,portPresent:=t.Inputs["host_port"]; result[t.Name]=map[string]any{"address":t.Inputs["address"],"port_present":portPresent,"credential_ok":resp.StatusCode==200 && fields[path[i+1:]]==expected} }
  req,_:=http.NewRequest("GET",v.Address+"/v1/entries/shared/hosts/wsl",nil); req.Header.Set("Authorization","Bearer "+v.Token); old,e:=client.Do(req); if e!=nil {http.Error(w,"vault",500);return}; result["wsl_shared_status"]=old.StatusCode; _=old.Body.Close()
  req,_=http.NewRequest("GET",v.Address+"/v1/private-inputs/instance_token",nil); req.Header.Set("Authorization","Bearer "+v.Token); token,e:=client.Do(req); if e!=nil {http.Error(w,"vault",500);return}; var instanceSecret struct{Value string ` + "`json:\"value\"`" + `}; _=json.NewDecoder(token.Body).Decode(&instanceSecret); _=token.Body.Close(); result["instance_credential_ok"]=token.StatusCode==200 && instanceSecret.Value=="synthetic-instance"
  result["instance_mapping_ok"]=os.Getenv("AACT_VAULT_SECRET_INPUT_INSTANCE_TOKEN")=="instance_token" && os.Getenv("AACT_VAULT_SECRET_INPUT_PASSWORD")==""
  f,e:=os.OpenFile("/run/aact-config/targets.json",os.O_WRONLY,0); if e==nil {_=f.Close()}; result["read_only"]=e!=nil; w.Header().Set("Content-Type","application/json"); _=json.NewEncoder(w).Encode(result)
 }); _=http.ListenAndServe(":8080",nil)
}`
	source := filepath.Join(buildDir, "main.go")
	if err := os.WriteFile(source, []byte(fixtureSource), 0600); err != nil {
		t.Fatal(err)
	}
	build := func(output, input string) {
		t.Helper()
		command := exec.Command("go", "build", "-o", output, input)
		command.Dir = root
		command.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+arch, "CGO_ENABLED=0")
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("build fixture: %v: %s", err, output)
		}
	}
	build(filepath.Join(buildDir, "fixture"), source)
	helper := filepath.Join(buildDir, "vault-helper")
	build(helper, "./main/cmd/aact-vault-handoff")
	if err := os.WriteFile(filepath.Join(buildDir, "Dockerfile"), []byte("FROM scratch\nCOPY fixture /fixture\nENTRYPOINT [\"/fixture\"]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	image := fmt.Sprintf("aact-shared-fixture:%d", time.Now().UnixNano())
	if output, err := exec.Command("docker", "build", "-t", image, buildDir).CombinedOutput(); err != nil {
		t.Fatalf("build fixture image: %v: %s", err, output)
	}
	t.Cleanup(func() { _ = exec.Command("docker", "image", "rm", "--force", image).Run() })
	portListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := portListener.Addr().(*net.TCPAddr).Port
	_ = portListener.Close()
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store.SetSecretBackend(vaultStore)
	runtimeManager := mcp.NewDockerRuntime(store)
	runtimeManager.VaultTokenIssuer = issuer
	runtimeManager.VaultHandoffHelperPath = helper
	p := catalog.Package{ID: "polyrepo-fixture", Name: "Polyrepo Fixture", Dir: root, Instances: &catalog.Instances{Mapping: "shared"}, Inputs: []catalog.Input{{Name: "address", Type: "string", Scope: "target"}, {Name: "password", Type: "secret", Scope: "target", Shared: true, VaultPath: "hosts/${target}/password"}, {Name: "instance_token", Type: "secret", Scope: "instance"}, {Name: "host_port", Type: "integer", Scope: "instance", Default: port}}, MCP: &catalog.MCP{Name: "service", Image: image, Runtime: "docker", Transport: "streamable-http", HostPortInput: "host_port", ContainerPort: 8080, EndpointPath: "/mcp", VaultSecretEnvInputs: map[string]string{"PASSWORD": "password", "INSTANCE_TOKEN": "instance_token"}}}
	home := t.TempDir()
	probe := agents.DiscoveryProbe{Home: home, GOOS: "linux", Getenv: func(string) string { return "" }, LookPath: func(name string) (string, error) {
		if name == "opencode" {
			return "fixture", nil
		}
		return "", fmt.Errorf("not installed")
	}}
	svc := app.New(config.Pack{ID: "fixture", Root: root, ProfileRoot: filepath.Join(root, "environments"), Catalog: []catalog.Package{p}}.LegacySource(), store, app.Options{Runtime: runtimeManager, DiscoveryProbe: &probe, AgentScopes: map[string]agents.Scope{"opencode": {ID: "opencode", Home: home, ExplicitHome: true}}})
	if err := svc.CreateSharedInstance(context.Background(), p.ID); err != nil {
		t.Fatal(err)
	}
	for _, item := range []struct{ name, address, password string }{{"wsl", "http://wsl:1111", "synthetic-wsl"}, {"windows", "http://windows:2222", "synthetic-windows"}} {
		ref := config.InstanceRef{PackID: "fixture", CapabilityID: p.ID, Name: item.name}
		if err := svc.CreateInstance(context.Background(), ref); err != nil {
			t.Fatal(err)
		}
		if err := svc.UISaveInputs(context.Background(), viewmodel.SetupInstallRequest{SetupRequest: viewmodel.SetupRequest{Ref: ref}, Inputs: map[string]any{"address": item.address, "password": item.password, "instance_token": "synthetic-instance"}, SharedApprovals: map[string]viewmodel.SharedInputApproval{"password": {Path: "shared/hosts/" + item.name + "/password", Allowed: true}}}); err != nil {
			t.Fatal(err)
		}
	}
	ref := config.InstanceRef{PackID: "fixture", CapabilityID: p.ID, Name: "wsl"}
	result, err := svc.RunInstanceMCP(context.Background(), "start", app.InstanceRequest{Ref: ref}, "service")
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Instances) != 1 {
		t.Fatal("shared runtime not returned")
	}
	instance := result.Instances[0]
	t.Cleanup(func() { _ = runtimeManager.Stop(context.Background(), instance.Key) })
	response, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/inspect", port))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var observed struct {
		WSL, Windows struct {
			Address      string `json:"address"`
			CredentialOK bool   `json:"credential_ok"`
			PortPresent  bool   `json:"port_present"`
		}
		ReadOnly             bool `json:"read_only"`
		WSLSharedStatus      int  `json:"wsl_shared_status"`
		InstanceCredentialOK bool `json:"instance_credential_ok"`
		InstanceMappingOK    bool `json:"instance_mapping_ok"`
	}
	if err := json.NewDecoder(response.Body).Decode(&observed); err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != 200 || !observed.ReadOnly || !observed.InstanceCredentialOK || !observed.InstanceMappingOK || !observed.WSL.CredentialOK || !observed.Windows.CredentialOK || observed.WSL.PortPresent || observed.Windows.PortPresent || observed.WSL.Address != "http://wsl:1111" || observed.Windows.Address != "http://windows:2222" {
		t.Fatalf("shared target configuration or Vault access was incorrect: %+v", observed)
	}
	ref.Name = "windows"
	again, err := svc.RunInstanceMCP(context.Background(), "start", app.InstanceRequest{Ref: ref}, "service")
	if err != nil {
		t.Fatal(err)
	}
	if len(again.Instances) != 1 || again.Instances[0].ID != instance.ID {
		t.Fatal("starting another target replaced or duplicated the shared runtime")
	}
	if err := vaultStore.SaveEntryFields([]string{"polyrepo-fixture", "hosts", "wsl"}, map[string]any{"password": "synthetic-wsl"}, nil); err != nil {
		t.Fatal(err)
	}
	ref.Name = "wsl"
	if err := svc.UISaveInputs(context.Background(), viewmodel.SetupInstallRequest{SetupRequest: viewmodel.SetupRequest{Ref: ref}, SharedApprovals: map[string]viewmodel.SharedInputApproval{"password": {Path: "shared/hosts/wsl/password", Allowed: false}}}); err != nil {
		t.Fatal(err)
	}
	response, err = http.Get(fmt.Sprintf("http://127.0.0.1:%d/inspect", port))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.NewDecoder(response.Body).Decode(&observed); err != nil {
		response.Body.Close()
		t.Fatal(err)
	}
	response.Body.Close()
	if !observed.InstanceCredentialOK || !observed.WSL.CredentialOK || !observed.Windows.CredentialOK || observed.WSLSharedStatus != http.StatusForbidden {
		t.Fatalf("live denial did not switch to the private field and remove shared access: %+v", observed)
	}
	instances, err := runtimeManager.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	matching := 0
	for _, current := range instances {
		if current.Key == instance.Key {
			matching++
			if current.ID != instance.ID || current.Status != "running" {
				t.Fatal("updating access replaced or stopped the shared runtime")
			}
		}
	}
	if matching != 1 {
		t.Fatalf("expected one shared runtime, found %d", matching)
	}
	if err := svc.UISaveInputs(context.Background(), viewmodel.SetupInstallRequest{SetupRequest: viewmodel.SetupRequest{Ref: ref}, SharedApprovals: map[string]viewmodel.SharedInputApproval{"password": {Path: "shared/hosts/wsl/password", Allowed: true}}}); err != nil {
		t.Fatal(err)
	}
	_, err = svc.UIInstall(context.Background(), viewmodel.SetupInstallRequest{SetupRequest: viewmodel.SetupRequest{Ref: ref}, DestinationIDs: []string{"opencode"}, SharedApprovals: map[string]viewmodel.SharedInputApproval{"password": {Path: "shared/hosts/wsl/password", Allowed: false}}})
	if err != nil {
		t.Fatal(err)
	}
	response, err = http.Get(fmt.Sprintf("http://127.0.0.1:%d/inspect", port))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.NewDecoder(response.Body).Decode(&observed); err != nil {
		response.Body.Close()
		t.Fatal(err)
	}
	response.Body.Close()
	if !observed.WSL.CredentialOK || observed.WSLSharedStatus != http.StatusForbidden {
		t.Fatalf("install did not apply live access denial: %+v", observed)
	}
}
