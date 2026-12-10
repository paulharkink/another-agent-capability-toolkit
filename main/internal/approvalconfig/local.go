package approvalconfig

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/approval"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/approvalprompt"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/daemon"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/state"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/versioninfo"
)

const LocalBootstrapCommand = "__approval-local-bootstrap"
const LocalHelperCommand = "__approval-local-helper"

// AutoStartLocal keeps isolated AACT state roots from creating or changing an
// actual user's desktop helper. Those roots can pair with 'aact approval local'.
func AutoStartLocal(stateRoot string) bool {
	if value := os.Getenv("AACT_APPROVAL_AUTOSTART"); value != "" {
		return value == "1"
	}
	if versioninfo.Version != "dev" {
		return true
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return false
	}
	return stateRoot == state.DefaultRoot(runtime.GOOS, home, func(key string) string {
		if key == "AACT_STATE_DIR" {
			return ""
		}
		return os.Getenv(key)
	})
}

func LocalListen() string {
	if runtime.GOOS == "windows" {
		// WSL's virtual NIC needs a host-reachable bind. The helper accepts
		// only signed requests from locally paired daemons in this mode.
		return "0.0.0.0:" + LocalPort
	}
	return "127.0.0.1:" + LocalPort
}

func Label() string {
	label, _ := os.Hostname()
	if !SafeLabel(label) {
		return "AACT"
	}
	return label
}

// BootstrapLocal verifies a new daemon once. This command travels through an
// OS process pipe to the installed native executable, never an HTTP listener.
func BootstrapLocal(ctx context.Context, in io.Reader, out io.Writer) error {
	var peer Pairing
	decoder := json.NewDecoder(io.LimitReader(in, pairLimit))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&peer); err != nil || decoder.Decode(new(any)) != io.EOF || !validParticipant(peer) {
		return errors.New("invalid local approval pairing")
	}
	store, err := DefaultHelperStore()
	if err != nil {
		return err
	}
	key, err := store.Key()
	if err != nil {
		return err
	}
	defer clear(key)
	peers, err := store.List()
	if err != nil {
		return err
	}
	paired := false
	for _, existing := range peers {
		if bytes.Equal(existing.Key, peer.Key) {
			paired = true
			break
		}
	}
	if !paired {
		outcome, err := approvalprompt.Prompt(ctx, "Pair AACT approval helper with "+peer.Label)
		if outcome != approvalprompt.Approved || err != nil {
			return errors.New("local approval helper pairing was not approved")
		}
		if err := store.Save(peer); err != nil {
			return err
		}
	}
	if err := ensureLocalListener(ctx); err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(Pairing{Key: key.Public().(ed25519.PublicKey), Label: Label()})
}

func ensureLocalListener(ctx context.Context) error {
	address := "127.0.0.1:" + LocalPort
	if canDial(ctx, address) {
		return nil
	}
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(executable, LocalHelperCommand)
	daemon.ConfigureDetachedProcess(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	// Reap a failed competing bind while the daemon is alive.
	go func() { _ = cmd.Wait() }()
	for i := 0; i < 30; i++ {
		if canDial(ctx, address) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return errors.New("native approval helper did not start")
}

func canDial(ctx context.Context, address string) bool {
	dialer := net.Dialer{Timeout: 250 * time.Millisecond}
	conn, err := dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// StartLocal uses the native (and on WSL, installed Windows) executable to
// identify the helper, then verifies a signed HTTP reply before saving trust.
func StartLocal(ctx context.Context, store Store, key ed25519.PrivateKey) error {
	command, addresses, err := localBootstrapCommand(ctx)
	if err != nil {
		return err
	}
	peer := Pairing{Key: key.Public().(ed25519.PublicKey), Label: Label()}
	encoded, err := json.Marshal(peer)
	if err != nil {
		return err
	}
	command.Stdin = bytes.NewReader(encoded)
	data, err := command.Output()
	if err != nil {
		return fmt.Errorf("local approval helper bootstrap: %w", err)
	}
	var helper Pairing
	if len(data) > pairLimit || json.Unmarshal(data, &helper) != nil || !validParticipant(helper) {
		return errors.New("invalid local helper identity")
	}
	pairs, err := store.List()
	if err != nil {
		return err
	}
	for _, existing := range pairs {
		if existing.Local && !bytes.Equal(existing.Key, helper.Key) {
			return errors.New("local approval helper identity changed; remove the old pairing first")
		}
	}
	for _, address := range addresses {
		probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		err := approval.Probe(probeCtx, key, approval.Target{URL: address, Label: helper.Label, Key: helper.Key})
		cancel()
		if err == nil {
			helper.URL = address
			helper.Local = true
			return store.Save(helper)
		}
	}
	return errors.New("local approval helper could not prove its identity over HTTP")
}

func localBootstrapCommand(ctx context.Context) (*exec.Cmd, []string, error) {
	if runtime.GOOS == "linux" && isWSL() {
		return wslBootstrapCommand(ctx)
	}
	executable, err := os.Executable()
	if err != nil {
		return nil, nil, err
	}
	return exec.CommandContext(ctx, executable, LocalBootstrapCommand), []string{"http://127.0.0.1:" + LocalPort}, nil
}

func isWSL() bool {
	data, _ := os.ReadFile("/proc/sys/kernel/osrelease")
	return strings.Contains(strings.ToLower(string(data)), "microsoft")
}
