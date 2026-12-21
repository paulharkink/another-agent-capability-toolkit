package main

import (
	"encoding/json"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/daemon"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/vault"
)

func main() {
	delay, _ := time.ParseDuration(os.Getenv("FIXTURE_AUTH_DELAY"))
	var firstProbe sync.Once
	var readyAt time.Time
	http.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		firstProbe.Do(func() { readyAt = time.Now().Add(delay) })
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]bool{"authenticated": !time.Now().Before(readyAt) && authenticated()})
	})
	http.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			ID any `json:"id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0", "id": request.ID,
			"result": map[string]any{
				"protocolVersion": "2024-11-05", "capabilities": map[string]any{},
				"serverInfo": map[string]string{"name": "fixture", "version": "1"},
			},
		})
	})
	_ = http.ListenAndServe(":8765", nil)
}

func authenticated() bool {
	if os.Getenv("FIXTURE_REJECT_AUTH") == "1" {
		return false
	}
	file, err := os.Open(vault.ContainerHandoffPath)
	if err != nil {
		return false
	}
	defer file.Close()
	handoff, err := vault.ReadContainerHandoff(file)
	if err != nil {
		return false
	}
	client, err := daemon.NewPinnedHTTPClient(handoff.APIAddress, handoff.Certificate)
	if err != nil {
		return false
	}
	client.Timeout = 5 * time.Second
	req, err := http.NewRequest(http.MethodGet, handoff.APIAddress+"/v1/private-inputs/credential", nil)
	if err != nil {
		return false
	}
	req.Header.Set("Authorization", "Bearer "+handoff.Token)
	response, err := client.Do(req)
	if err != nil {
		return false
	}
	defer response.Body.Close()
	var result struct {
		Value string `json:"value"`
	}
	return response.StatusCode == http.StatusOK &&
		json.NewDecoder(response.Body).Decode(&result) == nil &&
		result.Value == "synthetic-"+os.Getenv("EXPECTED_REGISTRATION")
}
