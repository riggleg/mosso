package codex

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ErrNotInstalled means the Codex CLI is not on the PATH of the machine
// Mosso runs on, so it cannot sign in.
var ErrNotInstalled = errors.New("the Codex CLI is not installed on the machine running Mosso: install it (`npm install -g @openai/codex` or `brew install --cask codex`) and try again")

// Login signs in to ChatGPT with the official `codex login` flow (in a
// browser, or with a device code if deviceAuth is set) and returns the
// login it saved. Codex runs with a temporary CODEX_HOME and file storage,
// so the login is Mosso's own: it does not touch, or share refresh tokens
// with, the Codex login on this machine. The temporary copy is removed
// before Login returns. Codex's output goes to out; cancelling ctx stops
// it.
func Login(ctx context.Context, deviceAuth bool, stdin io.Reader, out io.Writer) (Auth, error) {
	path, err := exec.LookPath("codex")
	if err != nil {
		return "", ErrNotInstalled
	}
	home, err := os.MkdirTemp("", "mosso-codex-login-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(home)
	// The override goes before the subcommand: it is one of codex's own
	// options. File storage makes the login readable to Mosso, never the
	// OS keyring.
	args := []string{"-c", `cli_auth_credentials_store="file"`, "login"}
	if deviceAuth {
		args = append(args, "--device-auth")
	}
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env = append(os.Environ(), "CODEX_HOME="+home)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, out, out
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("codex login: %w", err)
	}
	raw, err := os.ReadFile(filepath.Join(home, "auth.json"))
	if err != nil {
		return "", errors.New("codex login did not save a login")
	}
	return ParseAuth(string(raw))
}

// DeviceCode is what `codex login --device-auth` asks the user to do: open
// URL and enter Code before it expires.
type DeviceCode struct {
	URL     string `json:"url"`
	Code    string `json:"code"`
	Expires time.Duration
}

var (
	ansiEscape  = regexp.MustCompile(`\x1b\[[0-9;]*[A-Za-z]`)
	deviceURL   = regexp.MustCompile(`https://[^\s]+`)
	codeLine    = regexp.MustCompile(`(?i)one-time code`)
	expiresIn   = regexp.MustCompile(`(?i)expires in (\d+) minute`)
	deviceToken = regexp.MustCompile(`^[A-Za-z0-9]+(-[A-Za-z0-9]+)+$`)
)

// StripANSI removes the terminal colours Codex prints.
func StripANSI(s string) string { return ansiEscape.ReplaceAllString(s, "") }

// ParseDeviceCode finds the verification URL and the one-time code in the
// output of `codex login --device-auth` so far:
//
//  1. Open this link in your browser and sign in to your account
//     https://auth.openai.com/codex/device
//
//  2. Enter this one-time code (expires in 15 minutes)
//     ABCD-EFGHI
//
// ok is false until both have been printed.
func ParseDeviceCode(out string) (dc DeviceCode, ok bool) {
	lines := strings.Split(StripANSI(out), "\n")
	dc.Expires = 15 * time.Minute
	for i, line := range lines {
		if dc.URL == "" {
			dc.URL = deviceURL.FindString(line)
		}
		if !codeLine.MatchString(line) {
			continue
		}
		if m := expiresIn.FindStringSubmatch(line); m != nil {
			if n, err := strconv.Atoi(m[1]); err == nil && n > 0 {
				dc.Expires = time.Duration(n) * time.Minute
			}
		}
		// The code is on the next line that is not empty; that line must
		// be complete (followed by a newline).
		for _, next := range lines[i+1 : len(lines)-1] {
			if next = strings.TrimSpace(next); next != "" {
				if deviceToken.MatchString(next) {
					dc.Code = next
				}
				break
			}
		}
		break
	}
	return dc, dc.URL != "" && dc.Code != ""
}
