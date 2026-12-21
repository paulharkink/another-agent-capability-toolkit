package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/app"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/config"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/mcp"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/process"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/state"
)

type upgradeRuntimeRequest struct {
	StateRoot string         `json:"state_root"`
	Password  []byte         `json:"password"`
	Instances []mcp.Instance `json:"instances"`
}

func runningMCPsBeforeUpgrade(ctx context.Context) ([]mcp.Instance, string, error) {
	store, err := state.OpenReadOnly("")
	if err != nil {
		return nil, "", err
	}
	owner, err := store.InstallationID()
	if errors.Is(err, os.ErrNotExist) {
		return nil, store.Root(), nil
	} else if err != nil {
		return nil, "", err
	}
	migrated, err := store.IdentitiesMigrated()
	if err != nil {
		return nil, store.Root(), err
	}
	if !migrated {
		running, err := captureBeforeIdentityMigration(ctx, store, owner)
		return running, store.Root(), err
	}
	list, err := mcp.NewDockerRuntime(store).List(ctx)
	if err != nil {
		// Docker is optional for installations that have never recorded an
		// MCP runtime. Do not block a CLI-only installation's upgrade merely
		// because Docker is unavailable.
		rows, ledgerErr := store.Installations()
		if ledgerErr != nil {
			return nil, store.Root(), ledgerErr
		}
		hasRuntime := false
		for _, row := range rows {
			if row.Component == "runtime" && row.AgentID == "docker" {
				hasRuntime = true
				break
			}
		}
		if !hasRuntime {
			return nil, store.Root(), nil
		}
		return nil, store.Root(), fmt.Errorf("inspect AACT MCP containers before upgrade: %w", err)
	}
	var running []mcp.Instance
	for _, i := range list {
		if i.Ownership == "local" && i.Status == "running" {
			running = append(running, i)
		}
	}
	return running, store.Root(), nil
}

func restartMCPsUsingInstalledRelease(ctx context.Context, exe, root string, password []byte, instances []mcp.Instance, out io.Writer) error {
	if len(instances) == 0 {
		return nil
	}
	probe := exec.CommandContext(ctx, exe, "__upgrade-running-mcps", "--probe")
	probe.Env = process.EnvironmentWithoutVaultPassword(os.Environ())
	answer, probeErr := probe.Output()
	if probeErr != nil || strings.TrimSpace(string(answer)) != "aact-upgrade-running-mcps-v1" {
		return errors.New("AACT is installed, but this release does not support automatically updating running MCPs; start each affected instance manually")
	}
	request := upgradeRuntimeRequest{StateRoot: root, Password: password, Instances: instances}
	payload, err := json.Marshal(request)
	if err != nil {
		return err
	}
	defer clear(payload)
	command := exec.CommandContext(ctx, exe, "__upgrade-running-mcps")
	command.Stdin = bytes.NewReader(payload)
	command.Stdout = out
	command.Stderr = out
	command.Env = process.EnvironmentWithoutVaultPassword(os.Environ())
	if err := command.Run(); err != nil {
		return fmt.Errorf("AACT is installed, but one or more running MCPs could not be updated: %w", err)
	}
	return nil
}

func runUpgradeRunningMCPs(ctx context.Context, in io.Reader, out io.Writer) error {
	var request struct {
		StateRoot string            `json:"state_root"`
		Password  []byte            `json:"password"`
		Instances []json.RawMessage `json:"instances"`
	}
	if err := json.NewDecoder(io.LimitReader(in, 4<<20)).Decode(&request); err != nil {
		return fmt.Errorf("read MCP upgrade request: %w", err)
	}
	defer clear(request.Password)
	if request.StateRoot == "" || len(request.Password) == 0 {
		return errors.New("MCP upgrade requires an unlocked vault and state directory")
	}
	store, err := state.Open(request.StateRoot)
	if err != nil {
		return err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	bundle := bundledRoot()
	source, err := config.Discover(cwd, "", bundle, store.Root())
	if err != nil {
		// Other remembered Packs may still be available even when the default
		// Pack has disappeared. Resolve each captured instance independently.
		source = config.Source{}
	}
	if err = migrateInstanceIdentities(ctx, store, source, bundle, out); err != nil {
		return err
	}
	captured, err := decodeUpgradeCapture(store, request.Instances)
	if err != nil {
		return err
	}
	if err = initializeSharedVaultWithPassword(store, store.Root(), request.Password, false); err != nil {
		return fmt.Errorf("unlock vault for MCP upgrade: %w", err)
	}
	service := app.New(source, store, appOptions(out, bundle, false))
	return service.RestartRunningAfterUpgrade(ctx, captured, func(i mcp.Instance, err error) {
		var attention *app.RuntimeUpgradeAttention
		if errors.As(err, &attention) {
			fmt.Fprintf(out, "Updated MCP %s, but %v\n", i.Name, attention)
		} else if err != nil {
			fmt.Fprintf(out, "Could not update MCP %s: %v\n", i.Name, err)
		} else {
			fmt.Fprintf(out, "Updated MCP %s.\n", i.Name)
		}
	})
}
