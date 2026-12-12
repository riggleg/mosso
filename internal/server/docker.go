package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/riggleg/mosso/internal/vercel"
)

// A workspace created with Docker enabled has Docker Engine in its sandbox:
// Mosso installs it when the workspace is created and starts the daemon in
// every sandbox session (a session's processes end with it), before the
// worker and so before Claude. See docs/sandbox-environment.md.

// dockerTimeout bounds installing and starting Docker.
const dockerTimeout = 5 * time.Minute

// dockerScript installs Docker Engine unless it is there, starts the
// daemon unless one answers, and waits until `docker info` works for the
// sandbox's user without sudo. It is safe to run again at any time. It
// prints what it does and, at the end, the Docker version; stderr is
// merged into stdout.
//
// The daemon's socket belongs to the user's own group (dockerd -G), so
// that processes already running, and ones started later through Vercel's
// API, can use Docker at once: membership of a "docker" group would only
// reach new logins. The sandbox's filesystem persists across sessions
// while its processes do not, so pid files left by the last session's
// daemon are removed before one is started.
const dockerScript = `set -euo pipefail
exec 2>&1
sudo=
if [ "$(id -u)" != 0 ]; then sudo=sudo; fi
log=/var/log/dockerd.log
if ! command -v dockerd >/dev/null 2>&1; then
  echo "Installing Docker Engine…"
  if command -v dnf >/dev/null 2>&1; then
    $sudo dnf install -y -q docker
  elif command -v apt-get >/dev/null 2>&1; then
    $sudo apt-get update -q
    $sudo env DEBIAN_FRONTEND=noninteractive apt-get install -y -q docker.io
  else
    echo "Mosso can install Docker with dnf or apt-get, and this image has neither. Use an image with Docker Engine installed, or one based on Amazon Linux, Debian or Ubuntu."
    exit 1
  fi
fi
if ! $sudo docker info >/dev/null 2>&1 && ! pgrep -x dockerd >/dev/null 2>&1; then
  echo "Starting the Docker daemon…"
  $sudo rm -f /var/run/docker.pid /var/run/docker/containerd/containerd.pid
  $sudo sh -c 'setsid nohup dockerd -G "$1" >>"$2" 2>&1 </dev/null &' sh "$(id -gn)" "$log"
fi
for _ in $(seq 1 120); do
  if docker info >/dev/null 2>&1; then docker --version; exit 0; fi
  # A daemon that Mosso did not start: let this user use its socket.
  if [ -S /var/run/docker.sock ] && $sudo docker info >/dev/null 2>&1; then
    $sudo chgrp "$(id -gn)" /var/run/docker.sock
    $sudo chmod g+rw /var/run/docker.sock
  fi
  sleep 0.5
done
echo "The Docker daemon did not become ready within a minute. Its log ($log) ends with:"
$sudo tail -n 20 "$log" || true
exit 1`

// errDockerFailed is a Docker setup that ran and failed.
var errDockerFailed = errors.New("Docker could not be set up in the sandbox")

// ensureDocker makes Docker usable in the workspace's sandbox session, if
// the workspace has Docker enabled: installed, the daemon running, and
// ready for the sandbox's user. It runs once per session, and again after
// a failure; the error includes the end of the script's output.
func (s *Server) ensureDocker(ctx context.Context, ws *workspace, session string) error {
	s.mu.Lock()
	done := !ws.Docker || ws.dockerSession == session
	s.mu.Unlock()
	if done {
		return nil
	}
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, dockerTimeout)
	defer cancel()
	res, err := s.vercel.Run(ctx, session, vercel.Command{Name: "bash", Args: []string{"-c", dockerScript, "docker"}})
	switch {
	case errors.Is(err, context.DeadlineExceeded) && ctx.Err() != nil:
		return fmt.Errorf("%w: it was not ready within %s", errDockerFailed, dockerTimeout)
	case err != nil:
		return fmt.Errorf("could not set up Docker in the sandbox: %w", err)
	case res.ExitCode != 0:
		err = fmt.Errorf("%w (exit code %d)", errDockerFailed, res.ExitCode)
		if tail := tailText(res.Stdout, setupTailBytes); tail != "" {
			err = fmt.Errorf("%w. The output ends with:\n%s", err, tail)
		}
		return err
	}
	s.mu.Lock()
	ws.dockerSession = session
	s.mu.Unlock()
	lines := strings.Split(strings.TrimSpace(res.Stdout), "\n")
	log.Printf("workspace %s: Docker is ready in %s (%s)", ws.Name, time.Since(start).Round(time.Millisecond), lines[len(lines)-1])
	return nil
}

// tailText returns the last lines of s, at most about n bytes of it.
func tailText(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	s = s[len(s)-n:]
	if i := strings.IndexByte(s, '\n'); i >= 0 && i < len(s)-1 {
		s = s[i+1:]
	}
	return "…\n" + strings.ToValidUTF8(s, "")
}
