package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"time"

	"github.com/riggleg/mosso/internal/claude"
	"github.com/riggleg/mosso/internal/codex"
	"github.com/riggleg/mosso/internal/integration"
	"github.com/riggleg/mosso/internal/worker"
)

// A workspace runs one agent CLI for its whole life, chosen with its
// model: Claude Code (internal/claude) or the Codex CLI (internal/codex).
// Everything the server does differently for them is here: which models
// each offers, the credential a turn takes, and how the CLI is installed.
// The sandbox worker runs either one and reports both the same way (see
// worker.Runner), so the chat, the queue, reconnection and Mosso's tools
// do not depend on the agent.
const (
	agentClaude = worker.AgentClaude
	agentCodex  = worker.AgentCodex
)

// agentInfo describes an agent in GET /settings.
type agentInfo struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// DefaultModel is the agent's built-in default model.
	DefaultModel string `json:"default_model"`
}

// agents are the agents a workspace can run, Claude Code first (the
// default, and what workspaces from before agents could be chosen run).
var agents = []agentInfo{
	{ID: agentClaude, Name: "Claude Code", DefaultModel: claude.DefaultModel},
	{ID: agentCodex, Name: "Codex", DefaultModel: codex.DefaultModel},
}

// modelInfo is a model in GET /settings, with the agent that runs it.
// Model IDs are unique across agents, so the model picks the agent.
type modelInfo struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Agent string `json:"agent"`
}

// allModels lists every agent's models.
func allModels() []modelInfo {
	var out []modelInfo
	for _, m := range claude.Models {
		out = append(out, modelInfo{ID: m.ID, Name: m.Name, Agent: agentClaude})
	}
	for _, m := range codex.Models {
		out = append(out, modelInfo{ID: m.ID, Name: m.Name, Agent: agentCodex})
	}
	return out
}

// knownModel reports whether id is a model some agent offers.
func knownModel(id string) bool {
	_, ok := modelAgent(id)
	return ok
}

// modelAgent returns the agent that runs a model that is offered.
func modelAgent(id string) (string, bool) {
	switch {
	case claude.KnownModel(id):
		return agentClaude, true
	case codex.KnownModel(id):
		return agentCodex, true
	}
	return "", false
}

// defaultModelFor is the model a new workspace runs when none was chosen:
// current if it is the agent's (a section's model), otherwise the default
// model if that is the agent's, otherwise the agent's built-in default.
// Without an agent, current, or the default model.
func defaultModelFor(agent, current, defaultModel string) string {
	if agent == "" {
		if current != "" {
			return current
		}
		return defaultModel
	}
	for _, m := range []string{current, defaultModel} {
		if a, ok := modelAgent(m); ok && a == agent {
			return m
		}
	}
	for _, a := range agents {
		if a.ID == agent {
			return a.DefaultModel
		}
	}
	return defaultModel
}

// validAgent reports whether id names an agent.
func validAgent(id string) bool { return id == agentClaude || id == agentCodex }

// agentOf is the agent a workspace with the given Agent runs: Claude Code
// unless it says otherwise, since workspaces from before agents could be
// chosen did.
func agentOf(agent string) string {
	if agent == "" {
		return agentClaude
	}
	return agent
}

// agentName is an agent's name for messages.
func agentName(id string) string {
	for _, a := range agents {
		if a.ID == id {
			return a.Name
		}
	}
	return "Claude Code"
}

// credential is what an agent's turn is authenticated with: the Claude
// Code OAuth token, or the content of Codex's auth.json. It formats as
// "[REDACTED]".
type credential string

func (credential) String() string               { return "[REDACTED]" }
func (credential) GoString() string             { return "[REDACTED]" }
func (credential) MarshalJSON() ([]byte, error) { return []byte(`"[REDACTED]"`), nil }
func (c credential) Reveal() string             { return string(c) }

// agentCredential loads the credential an agent's turn needs, and where it
// came from. It is read on every turn, so a new login takes effect without
// a restart.
func (s *Server) agentCredential(ctx context.Context, agent string) (credential, string, error) {
	if agent == agentCodex {
		auth, source, err := s.loadCodexAuth(ctx)
		return credential(auth), source, err
	}
	tok, source, err := s.claudeToken(ctx)
	return credential(tok), source, err
}

// loadCredential returns an agent's credential or writes an error: 503 if
// there is none.
func (s *Server) loadCredential(w http.ResponseWriter, r *http.Request, agent string) (credential, bool) {
	cred, _, err := s.agentCredential(r.Context(), agent)
	if err != nil {
		if errors.Is(err, claude.ErrNoToken) || errors.Is(err, codex.ErrNoAuth) {
			writeError(w, http.StatusServiceUnavailable, err.Error())
		} else {
			log.Printf("load the %s credential: %v", agentName(agent), err)
			writeError(w, http.StatusInternalServerError, err.Error())
		}
		return "", false
	}
	return cred, true
}

// installKey is the key of s.installed for an agent in a sandbox.
func installKey(name, agent string) string { return name + "/" + agent }

// forgetInstallsLocked forgets what was installed in a sandbox, whose
// session ended or which is gone. Call with s.mu held.
func (s *Server) forgetInstallsLocked(name string) {
	for _, a := range agents {
		delete(s.installed, installKey(name, a.ID))
	}
}

// ensureAgent installs the agent's CLI in the sandbox unless Mosso already
// has in this session.
func (s *Server) ensureAgent(ctx context.Context, name, sandboxSession, agent string) error {
	key := installKey(name, agent)
	s.mu.Lock()
	installed := s.installed[key]
	s.mu.Unlock()
	if installed {
		return nil
	}
	install := claude.Install
	if agent == agentCodex {
		install = codex.Install
	}
	version, err := install(ctx, s.vercel, sandboxSession)
	if err != nil {
		log.Printf("install %s in sandbox %s: %v", agentName(agent), name, err)
		return err
	}
	s.mu.Lock()
	if _, live := s.sandboxes[name]; live {
		s.installed[key] = true
	}
	s.mu.Unlock()
	log.Printf("installed %s %s in sandbox %s", agentName(agent), version, name)
	return nil
}

// The Codex login is a ChatGPT sign-in made for Mosso by `mosso auth
// codex` or by Sign in in Settings (codex_login.go): the auth.json Codex
// wrote, kept in the host's secret store (the macOS Keychain, or encrypted
// files; see integration.SecretStore).
// Each turn hands it to the sandbox; when Codex refreshes its tokens
// (about weekly), the worker keeps the new login until Mosso has stored it
// in place of the old one, whose refresh token no longer works, and said
// so. See docs/codex.md.

// loadCodexAuth returns the stored Codex login.
func (s *Server) loadCodexAuth(ctx context.Context) (codex.Auth, string, error) {
	s.mu.Lock()
	secrets := s.secrets
	s.mu.Unlock()
	if secrets == nil {
		return "", "", fmt.Errorf("%w (Mosso keeps it next to its database, which is not open)", codex.ErrNoAuth)
	}
	if err := secrets.Ready(); err != nil {
		return "", "", fmt.Errorf("%w: credentials cannot be read here: %v", codex.ErrNoAuth, err)
	}
	cred, err := secrets.Get(ctx, codex.SecretName)
	if errors.Is(err, integration.ErrNoSecret) {
		return "", "", codex.ErrNoAuth
	}
	if err != nil {
		return "", "", fmt.Errorf("read the Codex login: %w", err)
	}
	auth, err := codex.ParseAuth(cred.Reveal())
	if err != nil {
		return "", "", fmt.Errorf("the stored Codex login: %w", err)
	}
	return auth, secrets.Describe(), nil
}

// saveRefreshedCodexAuthLocked stores a login Codex refreshed, unless the
// stored one is at least as new: another sandbox refreshed it later, or
// the user signed in again since. Call with s.codexAuthMu held.
func (s *Server) saveRefreshedCodexAuthLocked(ctx context.Context, auth codex.Auth) error {
	cur, _, err := s.loadCodexAuth(ctx)
	if err == codex.ErrNoAuth { //nolint:errorlint // only the unwrapped error means nothing is stored
		// Signed out (Disconnect in Settings): the refreshed login is
		// dropped, and the worker forgets it.
		return nil
	}
	if err != nil {
		return err
	}
	if !auth.NewerThan(cur) {
		return nil
	}
	s.mu.Lock()
	secrets := s.secrets
	s.mu.Unlock()
	return secrets.Set(ctx, codex.SecretName, integration.Credential(auth.Reveal()))
}

// collectCodexAuth takes a login Codex refreshed from the worker in the
// sandbox session, if it has one, and stores it. It is called after every
// Codex turn, in the background.
func (s *Server) collectCodexAuth(ctx context.Context, wsName, sandboxSession string) {
	s.codexAuthMu.Lock()
	defer s.codexAuthMu.Unlock()
	s.collectCodexAuthLocked(ctx, wsName, sandboxSession)
}

// freshCodexAuth collects a refreshed login from the workspace's worker,
// then returns the newest stored login, for the next turn. Collecting and
// loading happen under s.codexAuthMu, so a refreshed login another
// collection just took is stored before this one loads.
func (s *Server) freshCodexAuth(ctx context.Context, wsName, sandboxSession string) (codex.Auth, error) {
	s.codexAuthMu.Lock()
	defer s.codexAuthMu.Unlock()
	s.collectCodexAuthLocked(ctx, wsName, sandboxSession)
	auth, _, err := s.loadCodexAuth(ctx)
	return auth, err
}

// collectCodexAuthLocked is collectCodexAuth. The worker forgets the
// refreshed login only once Mosso stored it (or holds one at least as
// new) and acknowledged it; if storing fails, it stays in the worker and
// is collected again later. Call with s.codexAuthMu held.
func (s *Server) collectCodexAuthLocked(ctx context.Context, wsName, sandboxSession string) {
	res, err := s.workerCall(ctx, sandboxSession, http.MethodGet, "/codex/auth", nil)
	if err != nil || res.Status != http.StatusOK {
		if err != nil && !errors.Is(err, errWorkerDown) {
			log.Printf("workspace %s: check for a refreshed Codex login: %v", wsName, err)
		}
		return
	}
	var body struct {
		Auth string `json:"auth"`
	}
	if json.Unmarshal(res.Body, &body) != nil {
		return
	}
	auth, err := codex.ParseAuth(body.Auth)
	if err == nil {
		err = s.saveRefreshedCodexAuthLocked(ctx, auth)
	}
	if err != nil {
		log.Printf("workspace %s: Codex refreshed its login, but it could not be saved: %v; the sandbox keeps it and Mosso tries again after the next turn", wsName, err)
		return
	}
	res, err = s.workerCall(ctx, sandboxSession, http.MethodDelete, "/codex/auth?sha256="+auth.Hash(), nil)
	if err == nil && res.Status != http.StatusNoContent {
		err = fmt.Errorf("status %d: %s", res.Status, res.errorMessage())
	}
	if err != nil {
		log.Printf("workspace %s: tell the worker the refreshed Codex login is saved: %v", wsName, err)
	}
}

// collectAllCodexAuthLocked collects refreshed logins from every Codex
// workspace whose sandbox runs. Call with s.codexAuthMu held.
func (s *Server) collectAllCodexAuthLocked(ctx context.Context) {
	type target struct{ name, session string }
	var targets []target
	s.mu.Lock()
	for _, ws := range s.workspaces {
		if agentOf(ws.Agent) == agentCodex && ws.sandboxState == sandboxRunning && !ws.creating {
			targets = append(targets, target{ws.Name, ws.Sandbox.SessionID})
		}
	}
	s.mu.Unlock()
	for _, t := range targets {
		s.collectCodexAuthLocked(ctx, t.name, t.session)
	}
}

// codexAuthHelp is said in the chat when Codex's login failed and Mosso
// found no newer one to try.
const codexAuthHelp = "Codex could not use its ChatGPT login. Another workspace has probably refreshed it and is still working: Mosso picks up the new login when that workspace's turn ends, and uses the newest login for your next message. If this keeps happening, sign in again (Codex in Settings, or `mosso auth codex`)."

// recoverCodexTurn runs a message again whose turn failed because Codex's
// login did not work before Codex did anything (worker.ReasonCodexAuth),
// if a newer login than the one it was sent with can be found: another
// workspace's sandbox may have refreshed the login, which invalidates the
// old refresh token. It collects refreshed logins from every running Codex
// workspace first. The message is sent again once, as the same chat
// entry; nothing else waits for it.
func (s *Server) recoverCodexTurn(ws *workspace, sent codex.Auth, sessionID string, idx int, prompt string, atts []attachment) {
	ctx, cancel := context.WithTimeout(s.ctx, 2*time.Minute)
	defer cancel()
	s.codexAuthMu.Lock()
	s.collectAllCodexAuthLocked(ctx)
	latest, _, err := s.loadCodexAuth(ctx)
	s.codexAuthMu.Unlock()
	if err != nil || !latest.NewerThan(sent) {
		s.addEntry(ws.chat, chatEntry{Type: "notice", Text: codexAuthHelp})
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx.Err() != nil || ws.sandboxState != sandboxRunning || s.busy[ws.Name] || ws.chat.running != nil || idx < 0 || idx >= len(ws.chat.entries) {
		// Something else runs (or the user moved on): their next message
		// gets the new login.
		ws.chat.add(chatEntry{Type: "notice", Text: "Mosso found a newer Codex login; your next message uses it."})
		return
	}
	s.busy[ws.Name] = true
	s.changedLocked(ws.Name)
	if ws.QueuePaused == queueFailed {
		ws.QueuePaused = "" // the failure is being dealt with
	}
	ws.chat.add(chatEntry{Type: "notice", Text: "Another workspace had refreshed Codex's ChatGPT login. Sending your message again with the new login; Codex had not started on it."})
	// The failed attempt may have started a thread; the retry continues
	// from where the failed turn was sent instead.
	run := s.beginTurnLocked(ws, credential(latest), prompt, atts, &sessionID, idx, nil)
	run.retry = true // read by submitTurn under s.mu
}

// codexAuthStatus reports whether a Codex login is available and where it
// is kept, and the sign-in in progress, if any (GET /codex/auth). It never
// returns the login.
func (s *Server) codexAuthStatus(w http.ResponseWriter, r *http.Request) {
	auth, source, err := s.loadCodexAuth(r.Context())
	out := map[string]any{"configured": err == nil}
	if err != nil {
		out["error"] = err.Error()
	} else {
		out["source"] = source
		if t := auth.LastRefresh(); !t.IsZero() {
			out["last_refresh"] = t
		}
	}
	// A sign-in started in Settings, with its URL and code.
	s.mu.Lock()
	if l := s.codexSignIn; l != nil {
		out["login"] = l.view()
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, out)
}
