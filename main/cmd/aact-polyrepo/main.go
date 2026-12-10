// Command aact-polyrepo serves the local Polyrepo MCP gateway.
package main

import (
	"flag"
	"log"
	"net/http"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/polyrepo"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/vault"
)

func main() {
	listen := flag.String("listen", ":8080", "MCP listen address")
	targets := flag.String("targets", "/run/aact-config/targets.json", "AACT target configuration")
	handoff := flag.String("vault-handoff", vault.ContainerHandoffPath, "AACT Vault handoff")
	cachePath := flag.String("repository-cache", "/state/repository-maps.json", "Repository map cache")
	flag.Parse()
	cache := polyrepo.NewRepositoryCache(*cachePath)
	gateway := polyrepo.NewGateway(*targets, *handoff, cache, nil)
	mux := http.NewServeMux()
	mux.Handle("/mcp", polyrepo.MCPHandler(gateway))
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	if err := http.ListenAndServe(*listen, mux); err != nil {
		log.Fatal(err)
	}
}
