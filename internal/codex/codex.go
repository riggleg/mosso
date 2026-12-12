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

// Version is the Codex CLI release Mosso installs. Upgrading is an
// explicit change: bump it with the SHA-256 digests of the new release's
// archives (GitHub shows them on the release page, and the release API as
// each asset's "digest").
const Version = "0.177.3"

// checksums are the SHA-256 digests of the release archives Mosso installs,
// by architecture: the codex binary and codex-code-mode-host, which Codex
// looks for next to itself.
var checksums = map[string]struct{ codex, host string }{
	"x86_64":  {codex: "bd983f2a0525cef736287e86eccc741b51867252eea891ecc2967ad6c83e191a", host: "f3a06d6cbb093796a7bb05e4fd5bf49830f4f4f7c1ad1370bf3d6a19132512ce"},
	"aarch64": {codex: "88db59695c8cf9637ae9ac9978e037d969d11c1d862f7e26847af44803746080", host: "2e90adae0a2d48c4527bb0d66a6cd7cf7d9597ec6c84141777370033cd014dbe"},
}

// installScript installs the Codex CLI for the sandbox user, unless that
// exact version is already there, from the official standalone release
// on GitHub (statically linked, so it runs on any image without Node.js),
// then prints the version. Each archive is checked against its pinned
// SHA-256 before anything is extracted from it.
var installScript = fmt.Sprintf(`set -euo pipefail
version=%[1]s
dir="$HOME/.local/bin"
bin="$dir/codex"
if [ "$("$bin" --version 2>/dev/null || true)" != "codex-cli $version" ]; then
  case "$(uname -m)" in
    x86_64|amd64) arch=x86_64 codex_sha=%[2]s host_sha=%[3]s ;;
    aarch64|arm64) arch=aarch64 codex_sha=%[4]s host_sha=%[5]s ;;
    *) echo "unsupported architecture: $(uname -m)" >&2; exit 1 ;;
  esac
  tmp="$(mktemp -d)"
  trap 'rm -rf "$tmp"' EXIT
  fetch() {
    local name=$1 sha=$2 file="$tmp/$1.tar.gz"
    curl -fsSL -o "$file" "https://github.com/openai/codex/releases/download/rust-v$version/$name-$arch-unknown-linux-musl.tar.gz"
    if ! echo "$sha  $file" | sha256sum -c --status -; then
      echo "the downloaded $name $version archive does not have the expected SHA-256; not installing it" >&2
      exit 1
    fi
    tar -xzf "$file" -C "$tmp"
  }
  fetch codex "$codex_sha"
  fetch codex-code-mode-host "$host_sha"
  mkdir -p "$dir"
  install -m 0755 "$tmp/codex-code-mode-host-$arch-unknown-linux-musl" "$dir/codex-code-mode-host"
  install -m 0755 "$tmp/codex-$arch-unknown-linux-musl" "$bin"
fi
"$bin" --version`, Version,
	checksums["x86_64"].codex, checksums["x86_64"].host,
	checksums["aarch64"].codex, checksums["aarch64"].host)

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
