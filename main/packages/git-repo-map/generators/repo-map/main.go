// repo-map is a native, read-only generator. It never contacts a Git server.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
)

type request struct {
	ProtocolVersion int `json:"protocol_version"`
	Inputs          struct {
		ScanRoots []string `json:"scan_roots"`
		Hosts     []string `json:"hosts"`
	} `json:"inputs"`
}

type result struct {
	Repositories any `json:"repositories"`
}

type repositoryGroup struct {
	Host  string   `json:"host"`
	Name  string   `json:"name"`
	Paths []string `json:"paths"`
}

func run(stdin io.Reader, stdout, stderr io.Writer, args []string) int {
	fail := func(message string) int { fmt.Fprintln(stderr, "repo-map:", message); return 1 }
	grouped := len(args) == 1 && args[0] == "--grouped"
	const maxRequest = 16 << 20
	input, err := io.ReadAll(io.LimitReader(stdin, maxRequest+1))
	if err != nil {
		return fail("cannot read generator request")
	}
	if len(input) > maxRequest {
		return fail("generator request exceeds 16 MiB")
	}
	var req request
	decoder := json.NewDecoder(strings.NewReader(string(input)))
	// Extra context supplied by the manager is intentionally accepted.
	if err := decoder.Decode(&req); err != nil {
		return fail("invalid generator JSON or input types")
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return fail("expected exactly one JSON request")
	}
	if req.ProtocolVersion != 1 {
		return fail("unsupported protocol_version; expected 1")
	}
	if len(req.Inputs.ScanRoots) == 0 {
		return fail("scan_roots must contain at least one directory")
	}
	for _, root := range req.Inputs.ScanRoots {
		if strings.TrimSpace(root) == "" {
			return fail("scan_roots contains an empty directory")
		}
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	fmt.Fprintf(stderr, "Scanning %d root(s) for local Git checkouts...\n", len(req.Inputs.ScanRoots))
	rows, err := Scan(ctx, req.Inputs.ScanRoots, req.Inputs.Hosts)
	if err != nil {
		return fail(err.Error())
	}
	var repositories any = rows
	if grouped {
		groups := make([]repositoryGroup, 0)
		for _, row := range rows {
			if len(groups) == 0 || groups[len(groups)-1].Host != row.Host || groups[len(groups)-1].Name != row.Name {
				groups = append(groups, repositoryGroup{Host: row.Host, Name: row.Name})
			}
			last := len(groups) - 1
			groups[last].Paths = append(groups[last].Paths, row.Path)
		}
		repositories = groups
	}
	output, err := json.Marshal(result{repositories})
	if err != nil {
		return fail("cannot encode repository map")
	}
	if len(output) > 16<<20 {
		return fail("repository map exceeds 16 MiB")
	}
	fmt.Fprintf(stderr, "Found %d repository checkout row(s).\n", len(rows))
	output = append(output, '\n')
	if _, err := stdout.Write(output); err != nil {
		return fail("cannot write repository map")
	}
	return 0
}

func main() { os.Exit(run(os.Stdin, os.Stdout, os.Stderr, os.Args[1:])) }
