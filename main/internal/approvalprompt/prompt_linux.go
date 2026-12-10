package approvalprompt

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

const polkitAction = "org.aact.approval.verify"

func prompt(ctx context.Context, message string) (Outcome, error) {
	if os.Geteuid() == 0 {
		return Unavailable, errors.New("desktop verification requires a non-root session")
	}
	subject, err := polkitSubject()
	if err != nil {
		return Unavailable, err
	}
	policy := polkitCommand(ctx, "/usr/bin/pkaction", "--action-id", polkitAction, "--verbose")
	output, err := policy.Output()
	if err != nil || !matchesPolkitPolicy(output) {
		return Unavailable, errors.New("desktop verification requires the AACT polkit action with an active auth_self policy")
	}

	args := []string{"--action-id", polkitAction, "--process", subject,
		"--detail", "polkit.message", "$(aact.operation)", "--detail", "aact.operation", message}
	// The same authorization check without interaction must require a
	// challenge. Reject policies granting automatic or retained approval.
	output, err = polkitCommand(ctx, "/usr/bin/pkcheck", args...).Output()
	if !exitedWith(err, 2) || retainedAuthorization(output) {
		return Unavailable, errors.New("polkit did not require a fresh desktop authentication challenge")
	}

	// Terminating pkcheck disconnects its bus name. polkit cancels pending
	// authentication conversations initiated by a disconnected bus client.
	output, err = polkitCommand(ctx, "/usr/bin/pkcheck", append(args, "--allow-user-interaction")...).Output()
	switch {
	case err == nil && !retainedAuthorization(output):
		return Approved, nil
	case exitedWith(err, 3):
		return Denied, nil
	case exitedWith(err, 1):
		return Failed, errors.New("polkit desktop verification failed")
	default:
		return Unavailable, errors.New("polkit desktop authentication agent is unavailable")
	}
}

func matchesPolkitPolicy(output []byte) bool {
	fields := map[string]string{}
	for line := range strings.SplitSeq(string(output), "\n") {
		if key, value, ok := strings.Cut(strings.TrimSpace(line), ":"); ok {
			fields[key] = strings.TrimSpace(value)
		}
	}
	return fields["implicit any"] == "no" &&
		fields["implicit inactive"] == "no" &&
		fields["implicit active"] == "auth_self"
}

func polkitCommand(ctx context.Context, path string, args ...string) *exec.Cmd {
	command := exec.CommandContext(ctx, path, args...)
	for _, variable := range os.Environ() {
		if !strings.HasPrefix(variable, "DBUS_SYSTEM_BUS_ADDRESS=") {
			command.Env = append(command.Env, variable)
		}
	}
	command.Env = append(command.Env, "LC_ALL=C")
	return command
}

func polkitSubject() (string, error) {
	stat, err := os.ReadFile("/proc/self/stat")
	if err != nil {
		return "", err
	}
	// Read field 22 (starttime) after the parenthesized comm field, which
	// can itself contain spaces and closing parentheses.
	fields := bytes.Fields(stat[bytes.LastIndexByte(stat, ')')+1:])
	if len(fields) <= 19 {
		return "", errors.New("could not identify the desktop verification process")
	}
	start, err := strconv.ParseUint(string(fields[19]), 10, 64)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%d,%d,%d", os.Getpid(), start, os.Geteuid()), nil
}

func exitedWith(err error, status int) bool {
	var exit *exec.ExitError
	return errors.As(err, &exit) && exit.ExitCode() == status
}

func retainedAuthorization(output []byte) bool {
	// pkcheck octal-escapes punctuation in the reported detail keys.
	return bytes.Contains(output, []byte(`polkit\56retains_authorization_after_challenge=`)) ||
		bytes.Contains(output, []byte(`polkit\56temporary_authorization_id=`))
}
