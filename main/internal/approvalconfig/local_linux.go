package approvalconfig

import (
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/versioninfo"
)

//go:embed bootstrap-windows.ps1
var windowsBootstrap string

var windowsReleaseVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(?:-[A-Za-z0-9.-]+)?$`)
var githubOwner = regexp.MustCompile(`^[A-Za-z0-9-]+$`)

func wslBootstrapCommand(ctx context.Context) (*exec.Cmd, []string, error) {
	file := os.Getenv("AACT_APPROVAL_WINDOWS_HELPER")
	if file == "" {
		// Match the existing WSL credential hook hardening: locate the native
		// binary on the Windows system volume, never through an inherited PATH.
		mount, err := exec.CommandContext(ctx, "/usr/bin/findmnt", "-n", "-T", "/mnt/c", "-o", "TARGET,SOURCE,FSTYPE").Output()
		fields := strings.Fields(string(mount))
		if err != nil || len(fields) == 0 || len(fields)%3 != 0 {
			return nil, nil, errors.New("trusted Windows system volume is unavailable")
		}
		for i := 0; i < len(fields); i += 3 {
			if fields[i] != "/mnt/c" || !strings.EqualFold(fields[i+1], `C:\`) || fields[i+2] != "9p" {
				return nil, nil, errors.New("trusted Windows system volume is unavailable")
			}
		}
		const shell = "/mnt/c/Windows/System32/WindowsPowerShell/v1.0/powershell.exe"
		if resolved, err := filepath.EvalSymlinks(shell); err != nil || resolved != shell {
			return nil, nil, errors.New("trusted Windows PowerShell executable is unavailable")
		}
		version := versioninfo.Version
		if !windowsReleaseVersion.MatchString(version) || !githubOwner.MatchString(versioninfo.ImageOwner) {
			return nil, nil, errors.New("use a release build or set AACT_APPROVAL_WINDOWS_HELPER to a native development build")
		}
		setupCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
		defer cancel()
		script := "$version='" + version + "'; $owner='" + versioninfo.ImageOwner + "';\n" + windowsBootstrap
		setup := exec.CommandContext(setupCtx, shell, "-NoLogo", "-NoProfile", "-NonInteractive", "-EncodedCommand", encodePowerShell(script))
		result, err := setup.Output()
		if err != nil || len(result) > 4096 {
			return nil, nil, errors.New("could not locate or install the Windows approval helper")
		}
		path := strings.TrimSpace(string(result))
		if path == "" || strings.ContainsAny(path, "\r\n") {
			return nil, nil, errors.New("Windows approval helper installation returned an invalid path")
		}
		mounted, err := exec.CommandContext(setupCtx, "/usr/bin/wslpath", "-u", path).Output()
		if err != nil {
			return nil, nil, errors.New("could not resolve Windows approval helper in WSL")
		}
		file = strings.TrimSpace(string(mounted))
	}
	if !filepath.IsAbs(file) || !strings.EqualFold(filepath.Ext(file), ".exe") {
		return nil, nil, errors.New("Windows approval helper must be an absolute WSL path to an executable")
	}
	if info, err := os.Stat(file); err != nil || !info.Mode().IsRegular() {
		return nil, nil, errors.New("Windows approval helper executable is unavailable")
	}
	addresses := []string{"http://127.0.0.1:" + LocalPort}
	if gateway := wslGateway(); gateway != "" {
		addresses = append(addresses, "http://"+net.JoinHostPort(gateway, LocalPort))
	}
	return exec.CommandContext(ctx, file, LocalBootstrapCommand), addresses, nil
}

func encodePowerShell(s string) string {
	characters := utf16.Encode([]rune(s))
	var data []byte
	for _, c := range characters {
		data = binary.LittleEndian.AppendUint16(data, c)
	}
	return base64.StdEncoding.EncodeToString(data)
}

func wslGateway() string {
	data, _ := os.ReadFile("/proc/net/route")
	for _, row := range strings.Split(string(data), "\n") {
		fields := strings.Fields(row)
		if len(fields) < 4 || fields[1] != "00000000" {
			continue
		}
		gateway, err := strconv.ParseUint(fields[2], 16, 32)
		flags, flagErr := strconv.ParseUint(fields[3], 16, 32)
		if err == nil && flagErr == nil && flags&3 == 3 && gateway != 0 {
			return fmt.Sprintf("%d.%d.%d.%d", byte(gateway), byte(gateway>>8), byte(gateway>>16), byte(gateway>>24))
		}
	}
	return ""
}
