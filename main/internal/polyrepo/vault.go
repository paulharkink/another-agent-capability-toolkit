package polyrepo

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/vault"
)

// ReadVaultPassword uses AACT's container handoff and an entry-scoped token.
func ReadVaultPassword(ctx context.Context, handoffFile, fieldPath string) (string, error) {
	parts := strings.Split(fieldPath, "/")
	if len(parts) < 2 {
		return "", errors.New("invalid Vault field reference")
	}
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return "", errors.New("invalid Vault field reference")
		}
	}
	field := parts[len(parts)-1]
	for i := range parts[:len(parts)-1] {
		parts[i] = url.PathEscape(parts[i])
	}
	return readVaultValue(ctx, handoffFile, "/v1/entries/"+strings.Join(parts[:len(parts)-1], "/"), field)
}

// ReadVaultInput obtains a configured instance input through the Vault handoff.
func ReadVaultInput(ctx context.Context, handoffFile, name string) (string, error) {
	if name == "" || strings.ContainsAny(name, "/\\\x00") {
		return "", errors.New("invalid Vault input name")
	}
	if handoffFile == "" {
		return "", errors.New("Vault handoff is unavailable")
	}
	return readVaultValue(ctx, handoffFile, "/v1/private-inputs/"+url.PathEscape(name), "value")
}

func readVaultValue(ctx context.Context, handoffFile, path, field string) (string, error) {
	data, err := os.ReadFile(handoffFile)
	if err != nil {
		return "", errors.New("Vault handoff is unavailable")
	}
	var handoff vault.ContainerHandoff
	if json.Unmarshal(data, &handoff) != nil || handoff.Token == "" {
		return "", errors.New("Vault handoff is invalid")
	}
	address, err := url.Parse(handoff.APIAddress)
	if err != nil || address.Scheme != "https" || address.Host == "" || address.User != nil || address.RawQuery != "" || address.Fragment != "" {
		return "", errors.New("Vault handoff address is invalid")
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(handoff.Certificate)) {
		return "", errors.New("Vault handoff certificate is invalid")
	}
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	endpoint := strings.TrimRight(handoff.APIAddress, "/") + path
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", errors.New("Vault request is invalid")
	}
	req.Header.Set("Authorization", "Bearer "+handoff.Token)
	response, err := client.Do(req)
	if err != nil {
		return "", errors.New("Vault request failed")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", errors.New("Vault entry is unavailable or access was denied")
	}
	var fields map[string]string
	if json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&fields) != nil {
		return "", errors.New("Vault entry response is invalid")
	}
	value, ok := fields[field]
	if !ok {
		return "", errors.New("Vault field is unavailable")
	}
	return value, nil
}
