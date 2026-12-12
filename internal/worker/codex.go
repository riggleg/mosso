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
	"sync"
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
// the content of auth.json, or the refreshed login the worker still holds
// if that is newer) is written to Codex's auth.json, readable by the
// sandbox user only, because Codex reads it from there; the file is
// removed once Codex exits. When Codex refreshes its tokens, which
// invalidates the old refresh token, the worker notices at once and keeps
// the new login until the server confirms it stored it (see
// keepCodexAuth). Every token, the refreshed ones included, is redacted
// from each output line before it is recorded.
//
// If Codex's login fails before it did anything, the error has
// ReasonCodexAuth, so the server can run the message again with a newer
// login if another sandbox refreshed it.
func (s *Server) runCodex(ctx context.Context, msg Message, emit func(Event)) (*claude.Turn, error) {
	auth, err := codex.ParseAuth(msg.Token)
	if err != nil {
		return nil, err
	}
	if pending := s.pendingCodexAuth(); pending.NewerThan(auth) {
		// The server has not confirmed storing it yet, so it sent an
		// older one, whose refresh token no longer works.
		auth = pending
	}
	home := codexHome()
	authPath := filepath.Join(home, "auth.json")
	if err := writeCodexAuth(home, authPath, auth); err != nil {
		return nil, err
	}
	defer os.Remove(authPath)
	login := newCodexLogin(authPath, auth)
	// check keeps a login Codex refreshed; it runs before each output
	// line is redacted, so new tokens are known before they could show.
	check := func() {
		if got := login.check(); got != "" {
			s.keepCodexAuth(got)
		}
	}
	defer check()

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
	lines := claude.NewLineSplitter(func(line string) {
		check()
		p.Line(login.redact(line))
	})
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
	check()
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
		err := fmt.Errorf("codex exited with code %d: %s: %s", code, login.redact(perr.Error()), tail(login.redact(stderr.String())))
		if !p.Active() && codex.IsAuthFailure(perr.Error()) {
			return nil, &ReasonError{Reason: ReasonCodexAuth, Err: err}
		}
		return nil, err
	}
	if turn.IsError && !p.Active() && codex.IsAuthFailure(turn.Result) {
		return nil, &ReasonError{Reason: ReasonCodexAuth, Err: fmt.Errorf("codex: %s", turn.Result)}
	}
	turn.Model = msg.Model
	turn.DurationMS = time.Since(start).Milliseconds()
	return turn, nil
}

// ReasonError is an error that ends a task with a reason the server acts
// on (Event.Reason).
type ReasonError struct {
	Reason string
	Err    error
}

func (e *ReasonError) Error() string { return e.Err.Error() }
func (e *ReasonError) Unwrap() error { return e.Err }

// codexLogin follows auth.json while Codex runs, to notice when Codex
// refreshes its tokens.
type codexLogin struct {
	path string
	sent codex.Auth // what Codex started with
	mu   sync.Mutex
	cur  codex.Auth // the latest login seen in the file
	told codex.Auth // the last login check returned
	mod  time.Time
	size int64
}

func newCodexLogin(path string, sent codex.Auth) *codexLogin {
	l := &codexLogin{path: path, sent: sent, cur: sent}
	if fi, err := os.Stat(path); err == nil {
		l.mod, l.size = fi.ModTime(), fi.Size()
	}
	return l
}

// check reads auth.json if it changed and returns the login in it, once,
// if Codex refreshed it (a valid login other than the one it started
// with); otherwise "".
func (l *codexLogin) check() codex.Auth {
	l.mu.Lock()
	defer l.mu.Unlock()
	fi, err := os.Stat(l.path)
	if err == nil && (!fi.ModTime().Equal(l.mod) || fi.Size() != l.size) {
		l.mod, l.size = fi.ModTime(), fi.Size()
		if b, err := os.ReadFile(l.path); err == nil {
			if got, err := codex.ParseAuth(string(b)); err == nil {
				l.cur = got
			}
		}
	}
	if l.cur == l.told || strings.TrimSpace(l.cur.Reveal()) == strings.TrimSpace(l.sent.Reveal()) {
		return ""
	}
	l.told = l.cur
	return l.cur
}

// redact removes the tokens of the login Codex started with and of the
// latest one it wrote.
func (l *codexLogin) redact(s string) string {
	l.mu.Lock()
	cur := l.cur
	l.mu.Unlock()
	return cur.Redact(l.sent.Redact(s))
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

// keepCodexAuth keeps a login Codex refreshed, unless the worker already
// holds a newer one, in memory and, if SetCodexAuthFile was called, in that
// file (readable by the sandbox user only), so a session stop or a worker
// restart does not lose it. It stays until the server confirms it stored
// it (DELETE /codex/auth): the old refresh token no longer works, so this
// may be the only working login.
func (s *Server) keepCodexAuth(got codex.Auth) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur := s.pendingCodexAuthLocked(); cur != "" && !got.NewerThan(cur) {
		return
	}
	s.codexAuth = got
	if s.codexAuthFile != "" {
		if err := writeCodexAuth(filepath.Dir(s.codexAuthFile), s.codexAuthFile, got); err != nil {
			log.Printf("worker: keep the refreshed Codex login: %v", err)
		}
	}
}

// pendingCodexAuth returns the refreshed login the server has not
// confirmed storing yet, or "".
func (s *Server) pendingCodexAuth() codex.Auth {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pendingCodexAuthLocked()
}

func (s *Server) pendingCodexAuthLocked() codex.Auth {
	if s.codexAuth == "" && s.codexAuthFile != "" {
		// A worker started again finds it in its file.
		if b, err := os.ReadFile(s.codexAuthFile); err == nil {
			s.codexAuth, _ = codex.ParseAuth(string(b))
		}
	}
	return s.codexAuth
}

// SetCodexAuthFile makes the worker keep a refreshed Codex login in path
// until the server has stored it.
func (s *Server) SetCodexAuthFile(path string) { s.codexAuthFile = path }

// getCodexAuth answers GET /codex/auth with the refreshed login the
// server has not confirmed storing, {"auth": "<auth.json>"}, or 204.
func (s *Server) getCodexAuth(w http.ResponseWriter, _ *http.Request) {
	auth := s.pendingCodexAuth()
	if auth == "" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"auth": auth.Reveal()})
}

// ackCodexAuth answers DELETE /codex/auth?sha256=<hash>: the server stored
// the login with that hash (codex.Auth.Hash), or one at least as new, so
// the worker forgets it. A login that differs (Codex refreshed it again
// meanwhile) is kept.
func (s *Server) ackCodexAuth(w http.ResponseWriter, r *http.Request) {
	hash := r.URL.Query().Get("sha256")
	if hash == "" {
		writeError(w, http.StatusBadRequest, "sha256 is required")
		return
	}
	s.mu.Lock()
	if cur := s.pendingCodexAuthLocked(); cur != "" && cur.Hash() == hash {
		s.codexAuth = ""
		if s.codexAuthFile != "" {
			_ = os.Remove(s.codexAuthFile)
		}
	}
	s.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}
