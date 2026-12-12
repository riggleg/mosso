// Package codex runs the official OpenAI Codex CLI headlessly in a Mosso
// workspace's sandbox, authenticated with the user's ChatGPT subscription.
//
// Each message is one `codex exec --json` run; follow-ups resume the
// thread with `codex exec resume <thread_id>`. Codex keeps its sessions
// under ~/.codex in the sandbox, which persists with the workspace. Its
// JSON Lines output is turned into the same events and turn that Claude
// Code's stream-json gives (claude.Event, claude.Turn), so the worker, the
// server and the web UI treat both agents alike. See docs/codex.md.
package codex

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/riggleg/mosso/internal/vercel"
)

// installScript installs the Codex CLI for the sandbox user, unless it is
// already there, from the official standalone release binary on GitHub
// (statically linked, so it runs on any image without Node.js), then prints
// the version.
const installScript = `set -euo pipefail
bin="$HOME/.local/bin/codex"
if [ ! -x "$bin" ]; then
  case "$(uname -m)" in
    x86_64|amd64) arch=x86_64 ;;
    aarch64|arm64) arch=aarch64 ;;
    *) echo "unsupported architecture: $(uname -m)" >&2; exit 1 ;;
  esac
  tmp="$(mktemp -d)"
  trap 'rm -rf "$tmp"' EXIT
  curl -fsSL "https://github.com/openai/codex/releases/latest/download/codex-$arch-unknown-linux-musl.tar.gz" | tar -xz -C "$tmp"
  f="$(find "$tmp" -type f -name 'codex*' | head -n 1)"
  [ -n "$f" ] || { echo "the Codex release archive has no codex binary" >&2; exit 1; }
  mkdir -p "$HOME/.local/bin"
  install -m 0755 "$f" "$bin"
fi
"$bin" --version`

// Install makes sure the Codex CLI is installed in the sandbox session and
// returns its version string. It is safe to call more than once.
func Install(ctx context.Context, vc *vercel.Client, sandboxSession string) (string, error) {
	res, err := vc.Exec(ctx, sandboxSession, installScript)
	if err != nil {
		return "", fmt.Errorf("install codex: %w", err)
	}
	if res.ExitCode != 0 {
		return "", fmt.Errorf("install codex: exit code %d: %s", res.ExitCode, Tail(res.Stderr))
	}
	return strings.TrimSpace(res.Stdout), nil
}

// IsInstallScript reports whether script is the install script, for tests
// that fake the sandbox.
func IsInstallScript(script string) bool { return script == installScript }

// Tail returns the end of command output for error messages.
func Tail(s string) string {
	s = strings.TrimSpace(s)
	const n = 2048
	if len(s) <= n {
		return s
	}
	i := len(s) - n
	for i < len(s) && !utf8.RuneStart(s[i]) {
		i++
	}
	return "…" + s[i:]
}
