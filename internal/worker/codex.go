package worker

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/riggleg/mosso/internal/claude"
	"github.com/riggleg/mosso/internal/codex"
)

// DefaultCodexPath is where Mosso installs the Codex CLI for the sandbox
// user (see codex.Install).
func DefaultCodexPath() string {
	home, _ := os.UserHomeDir()
	return home + "/.local/bin/codex"
}

// codexHome is the directory Codex keeps its configuration, sessions and
// auth.json in: $CODEX_HOME, or ~/.codex. It is on the sandbox's
// persistent filesystem, so threads can be resumed after a session stop.
func codexHome() string {
	if v := os.Getenv("CODEX_HOME"); v != "" {
		return v
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".codex")
}

// runCodex runs one Codex turn locally, as a child of the worker, like
// runClaude. The prompt goes in on stdin. The ChatGPT login (msg.Token,
// the content of auth.json) is written to Codex's auth.json, readable by
// the sandbox user only, for the task, because Codex reads it from there;
// once Codex exits the file is removed, and if Codex refreshed the tokens
// meanwhile the new login is kept in memory for the server to take
// (POST /codex/auth), since the old refresh token no longer works. The
// tokens are redacted from every output line before it is recorded.
func (s *Server) runCodex(ctx context.Context, msg Message, emit func(Event)) (*claude.Turn, error) {
	auth, err := codex.ParseAuth(msg.Token)
	if err != nil {
		return nil, err
	}
	home := codexHome()
	authPath := filepath.Join(home, "auth.json")
	if err := writeCodexAuth(home, authPath, auth); err != nil {
		return nil, err
	}
	defer s.collectCodexAuth(authPath, auth)

	args := codex.Args(codex.RunOptions{
		SessionID:    msg.SessionID,
		Model:        msg.Model,
		Instructions: msg.SystemPrompt,
		MCP:          s.mcp,
		ToolTimeout:  s.callTimeout + time.Minute,
	})
	cmd := exec.CommandContext(ctx, s.codexPath, args...)
	cmd.Dir = msg.Dir
	cmd.Stdin = strings.NewReader(msg.Prompt)
	cmd.Env = codexEnv(os.Environ())
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
	cmd.WaitDelay = 15 * time.Second
	var stderr limitedBuffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	start := time.Now()
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start codex: %w", err)
	}
	p := codex.NewStreamParser(
		func(id string) { emit(Event{Type: EventSession, SessionID: id}) },
		func(e claude.Event) { emit(Event{Type: EventClaude, Event: &e}) },
	)
	lines := claude.NewLineSplitter(func(line string) { p.Line(auth.Redact(line)) })
	buf := make([]byte, 64<<10)
	for {
		n, err := stdout.Read(buf)
		if n > 0 {
			lines.Write(string(buf[:n]))
		}
		if err != nil {
			break
		}
	}
	lines.Flush()
	waitErr := cmd.Wait()
	turn, perr := p.Finish()
	if perr != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		code := -1
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			code = exitErr.ExitCode()
		}
		return nil, fmt.Errorf("codex exited with code %d: %s: %s", code, auth.Redact(perr.Error()), tail(auth.Redact(stderr.String())))
	}
	turn.Model = msg.Model
	turn.DurationMS = time.Since(start).Milliseconds()
	return turn, nil
}

// codexEnv is the worker's environment for Codex, without OpenAI API keys:
// with one, Codex would bill the API instead of the ChatGPT subscription.
func codexEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		if name == "OPENAI_API_KEY" || name == "CODEX_API_KEY" {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func writeCodexAuth(home, path string, auth codex.Auth) error {
	if err := os.MkdirAll(home, 0o700); err != nil {
		return fmt.Errorf("prepare codex: %w", err)
	}
	// Written to a new file then renamed, so it is never readable by
	// others, not even briefly.
	tmp := path + ".mosso-tmp"
	_ = os.Remove(tmp)
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("prepare codex login: %w", err)
	}
	_, werr := f.WriteString(auth.Reveal())
	cerr := f.Close()
	if werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Rename(tmp, path)
	}
	if werr != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("prepare codex login: %w", werr)
	}
	return nil
}

// collectCodexAuth removes auth.json after a turn and keeps the login
// Codex left in it if it differs from the one it was given: Codex
// refreshed the tokens, and the old refresh token no longer works. It is
// kept in memory and, if SetCodexAuthFile was called, in that file
// (readable by the sandbox user only) until the server takes it, so it is
// not lost if the sandbox session ends first.
func (s *Server) collectCodexAuth(path string, sent codex.Auth) {
	b, err := os.ReadFile(path)
	_ = os.Remove(path)
	if err != nil {
		return
	}
	got, err := codex.ParseAuth(string(b))
	if err != nil || strings.TrimSpace(got.Reveal()) == strings.TrimSpace(sent.Reveal()) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.codexAuth = got
	if s.codexAuthFile != "" {
		if err := writeCodexAuth(filepath.Dir(s.codexAuthFile), s.codexAuthFile, got); err != nil {
			log.Printf("worker: keep the refreshed Codex login: %v", err)
		}
	}
}

// SetCodexAuthFile makes the worker keep a refreshed Codex login in path
// until the server takes it.
func (s *Server) SetCodexAuthFile(path string) { s.codexAuthFile = path }

// takeCodexAuth answers POST /codex/auth with the login Codex refreshed
// during a task, {"auth": "<auth.json>"}, and forgets it; 204 if there is
// none. The server saves it in place of the one it sent.
func (s *Server) takeCodexAuth(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	auth := s.codexAuth
	s.codexAuth = ""
	if s.codexAuthFile != "" {
		if auth == "" {
			if b, err := os.ReadFile(s.codexAuthFile); err == nil {
				auth, _ = codex.ParseAuth(string(b))
			}
		}
		_ = os.Remove(s.codexAuthFile)
	}
	s.mu.Unlock()
	if auth == "" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"auth": auth.Reveal()})
}
