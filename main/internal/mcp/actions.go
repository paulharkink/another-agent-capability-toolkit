package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/catalog"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/config"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/process"
	"io"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

type ActionRequest struct {
	ProtocolVersion   int             `json:"protocol_version"`
	Action            string          `json:"action"`
	Target            config.Target   `json:"target,omitzero"`
	Instance          config.Instance `json:"instance"`
	Inputs            map[string]any  `json:"inputs"`
	PackageDir        string          `json:"package_dir"`
	StateDir          string          `json:"state_dir"`
	Interactive       bool            `json:"interactive"`
	ImageSource       string          `json:"image_source,omitempty"`
	ReleaseImage      string          `json:"release_image,omitempty"`
	ManagedCredential json.RawMessage `json:"managed_credential,omitempty"`
}
type ActionResult struct {
	LoginURL          string                      `json:"login_url,omitempty"`
	AuthRequired      bool                        `json:"auth_required"`
	Diagnostic        string                      `json:"diagnostic,omitempty"`
	Choices           map[string][]catalog.Choice `json:"choices,omitempty"`
	Runtime           *RunSpec                    `json:"runtime,omitempty"`
	ManagedCredential json.RawMessage             `json:"managed_credential,omitempty"`
}
type ContainerActionExecutor interface {
	Exec(context.Context, []string, []byte, func([]byte)) ([]byte, error)
}

type ActionRunner struct {
	Executor          process.Executor
	ContainerExecutor ContainerActionExecutor
	GOOS              string
	OnStderr          func([]byte)
}

type actionFailure struct {
	message string
	cause   error
}

func (e actionFailure) Error() string { return e.message }
func (e actionFailure) Unwrap() error { return e.cause }

// ResolveActionCommand returns the command that will execute on this platform,
// including the Windows override and its inherited target. Callers that gate
// actions on their execution target must use the same resolution as RunAction.
func ResolveActionCommand(definition catalog.MCP, action, goos string) (catalog.Command, bool) {
	cmd, ok := definition.Actions[action]
	if !ok {
		return catalog.Command{}, false
	}
	if goos == "" {
		goos = runtime.GOOS
	}
	if goos == "windows" && cmd.Windows != nil {
		target := cmd.Target
		cmd = *cmd.Windows
		if cmd.Target == "" {
			cmd.Target = target
		}
	}
	return cmd, true
}

func RunAction(ctx context.Context, p catalog.Package, q ActionRequest) (ActionResult, error) {
	return (&ActionRunner{Executor: process.OSExecutor{}}).Run(ctx, p, q)
}
func (r *ActionRunner) Run(ctx context.Context, p catalog.Package, q ActionRequest) (ActionResult, error) {
	if p.MCP == nil {
		return ActionResult{}, errors.New("package has no MCP")
	}
	// Capability-pack action helpers still consume the legacy target-shaped
	// profile context. Profile-driven callers have the same values in Profile,
	// so expose them through Target for helpers that read the v1 envelope.
	if q.Target.Path == "" && q.Instance.Path != "" {
		q.Target = config.Target{
			Environment: q.Instance.Ref.PackID,
			Name:        q.Instance.Ref.Name,
			Path:        q.Instance.Path,
			Raw:         q.Instance.Raw,
			InputPolicy: q.Instance.InputPolicy,
		}
	}
	goos := r.GOOS
	if goos == "" {
		goos = runtime.GOOS
	}
	cmd, ok := ResolveActionCommand(*p.MCP, q.Action, goos)
	if !ok {
		return ActionResult{}, fmt.Errorf("package %s has no %s action", p.ID, q.Action)
	}
	argv := append([]string{}, cmd.Argv...)
	if len(argv) == 0 {
		return ActionResult{}, errors.New("empty action command")
	}
	workingDir := p.Dir
	if cmd.Target != "container" && strings.ContainsAny(argv[0], "/\\") && !filepath.IsAbs(argv[0]) {
		executable := filepath.Join(p.Dir, argv[0])
		argv[0] = executable
	}
	q.ProtocolVersion = 1
	q.PackageDir = p.Dir
	if cmd.Target == "container" {
		q.StateDir = "/state"
	}
	b, e := json.Marshal(q)
	if e != nil {
		return ActionResult{}, e
	}
	seconds := cmd.TimeoutSeconds
	if seconds == 0 {
		seconds = 300
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(seconds)*time.Second)
	defer cancel()
	executor := r.Executor
	if executor == nil {
		executor = process.OSExecutor{}
	}
	secrets := []string{}
	for _, d := range p.Inputs {
		if d.Type == "secret" {
			if s, ok := q.Inputs[d.Name].(string); ok && s != "" {
				secrets = append(secrets, s)
			}
		}
	}
	scrub := func(s string) string {
		for _, secret := range secrets {
			s = strings.ReplaceAll(s, secret, "[redacted]")
		}
		return s
	}
	var diagnostics []byte
	redactor := process.NewRedactor(secrets, func(b []byte) {
		diagnostics = appendDiagnosticTail(diagnostics, b, 8192)
		if r.OnStderr != nil {
			r.OnStderr(b)
		}
	})
	var out []byte
	if cmd.Target == "container" {
		if r.ContainerExecutor == nil {
			e = errors.New("container action runtime is unavailable")
		} else {
			out, e = r.ContainerExecutor.Exec(ctx, argv, b, redactor.Write)
		}
	} else {
		out, e = executor.Run(ctx, argv, workingDir, b, nil, redactor.Write)
	}
	redactor.Flush()
	if e != nil {
		message := fmt.Sprintf("%s %s failed: %s: %s", p.ID, q.Action, scrub(e.Error()), strings.TrimSpace(string(diagnostics)))
		return ActionResult{}, actionFailure{message: message, cause: e}
	}
	var result ActionResult
	if len(out) > process.MaxStdout {
		return result, process.ErrOutputLimit
	}
	trimmed := bytes.TrimSpace(out)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return result, errors.New("action must return a JSON object")
	}
	d := json.NewDecoder(bytes.NewReader(out))
	d.UseNumber()
	d.DisallowUnknownFields()
	if e = d.Decode(&result); e != nil {
		return result, fmt.Errorf("%s returned invalid action JSON: %w", p.ID, e)
	}
	if e = d.Decode(new(any)); e != io.EOF {
		return result, errors.New("action must output exactly one JSON object")
	}
	declared := map[string]bool{}
	for _, v := range p.Inputs {
		declared[v.Name] = true
	}
	for name := range result.Choices {
		if !declared[name] {
			return ActionResult{}, fmt.Errorf("prepare returned choices for undeclared input %s", name)
		}
	}
	result.Diagnostic = scrub(result.Diagnostic)
	result.LoginURL = scrub(result.LoginURL)
	return result, nil
}

func appendDiagnosticTail(previous, chunk []byte, limit int) []byte {
	if limit <= 0 {
		return nil
	}
	if len(chunk) >= limit {
		return append(previous[:0], chunk[len(chunk)-limit:]...)
	}
	if overflow := len(previous) + len(chunk) - limit; overflow > 0 {
		previous = previous[overflow:]
	}
	return append(previous, chunk...)
}
