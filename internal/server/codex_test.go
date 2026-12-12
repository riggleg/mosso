package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/riggleg/mosso/internal/codex"
	"github.com/riggleg/mosso/internal/integration"
	"github.com/riggleg/mosso/internal/worker"
)

func testCodexAuth(access, last string) string {
	return `{"OPENAI_API_KEY":null,"tokens":{"id_token":"id-` + access + `","access_token":"` + access + `","refresh_token":"refresh-` + access + `","account_id":"acc"},"last_refresh":"` + last + `"}`
}

var (
	codexLogin     = testCodexAuth("access-token-one", "2026-12-01T00:00:00Z")
	codexRefreshed = testCodexAuth("access-token-two", "2026-12-09T00:00:00Z")
	codexOlder     = testCodexAuth("access-token-old", "2026-11-01T00:00:00Z")
)

// newCodexServer is a server whose secret store holds a Codex login (if
// login is set), over a fake Vercel and GitHub.
func newCodexServer(t *testing.T, login string) (*Server, *fakeVercel, integration.SecretStore, func(...func(*Server)) *Server) {
	t.Helper()
	fake, api := newFakeVercel(t)
	dataDir := t.TempDir()
	secrets := integration.NewMemoryStore()
	if login != "" {
		if err := secrets.Set(context.Background(), codex.SecretName, integration.Credential(login)); err != nil {
			t.Fatal(err)
		}
	}
	open := func(setup ...func(*Server)) *Server {
		srv := newServerOver(t, fake, api, dataDir, append([]func(*Server){func(s *Server) {
			s.secrets = secrets
			withToken(s, testClaudeToken, nil)
			withGitHub(t, s, &fakeGitHubAPI{})
		}}, setup...)...)
		return srv
	}
	fake.stdoutFor = fakeRepoSandbox()
	return open(), fake, secrets, open
}

func storedCodexAuth(t *testing.T, secrets integration.SecretStore) string {
	t.Helper()
	cred, err := secrets.Get(context.Background(), codex.SecretName)
	if err != nil {
		t.Fatal(err)
	}
	return cred.Reveal()
}

// TestCodexWorkspace: a workspace created for Codex installs the Codex CLI,
// runs every turn with Codex, its model and the stored ChatGPT login, keeps
// running Codex after a restart, and stores the login Codex refreshed.
func TestCodexWorkspace(t *testing.T) {
	srv, fake, secrets, open := newCodexServer(t, codexLogin)
	h := srv.Handler()

	// The settings offer both agents and their models.
	s := getSettings(t, h)
	byAgent := map[string]int{}
	for _, m := range s.Models {
		byAgent[m.Agent]++
	}
	if len(s.Agents) != 2 || byAgent[agentCodex] != len(codex.Models) || byAgent[agentClaude] == 0 {
		t.Fatalf("settings = %+v", s)
	}
	if rec := do(t, h, http.MethodGet, "/codex/auth", ""); !strings.Contains(rec.Body.String(), `"configured":true`) || strings.Contains(rec.Body.String(), "access-token") {
		t.Fatalf("GET /codex/auth = %s", rec.Body)
	}

	// An agent without a model gets the agent's default model.
	ws := createWorkspaceModel(t, h, `{"repo":"octo/widgets","agent":"codex"}`)
	if ws.Agent != agentCodex || ws.Model != codex.DefaultModel {
		t.Fatalf("workspace agent %q, model %q", ws.Agent, ws.Model)
	}
	cmds := fake.commands()
	if commandIndex(cmds, func(a []string) bool { return len(a) > 1 && codex.IsInstallScript(a[1]) }) < 0 {
		t.Fatal("the Codex CLI was not installed")
	}
	if commandIndex(cmds, isClaudeInstall) >= 0 {
		t.Fatal("Claude Code was installed in a Codex workspace")
	}

	rec := do(t, h, http.MethodPost, "/workspaces/"+ws.Name+"/claude/messages", `{"prompt":"first"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("message: %d %s", rec.Code, rec.Body)
	}
	task := fake.claude.last()
	if task.Agent != worker.AgentCodex || task.Model != codex.DefaultModel || task.Token != codexLogin || !strings.Contains(task.SystemPrompt, "github_push") {
		t.Fatalf("task = agent %q model %q token ok %t", task.Agent, task.Model, task.Token == codexLogin)
	}

	// Codex refreshes its login during a turn: the worker keeps the new
	// one, and Mosso takes it before the next turn, stores it and sends it.
	fw := fake.worker(ws.Name)
	authFile := filepath.Join(t.TempDir(), "codex-auth.json")
	fw.mu.Lock()
	fw.w.SetCodexAuthFile(authFile)
	fw.mu.Unlock()
	if err := os.WriteFile(authFile, []byte(codexRefreshed), 0o600); err != nil {
		t.Fatal(err)
	}
	if rec := do(t, h, http.MethodPost, "/workspaces/"+ws.Name+"/claude/messages", `{"prompt":"second","session_id":"`+testSessionID+`"}`); rec.Code != http.StatusOK {
		t.Fatalf("follow-up: %d %s", rec.Code, rec.Body)
	}
	if task := fake.claude.last(); task.Token != codexRefreshed || task.SessionID != testSessionID {
		t.Fatalf("the follow-up was sent with the old login (%t) or did not resume (%q)", task.Token == codexLogin, task.SessionID)
	}
	if got := storedCodexAuth(t, secrets); got != codexRefreshed {
		t.Fatal("the refreshed login was not stored")
	}
	if _, err := os.Stat(authFile); !os.IsNotExist(err) {
		t.Fatal("the worker kept the refreshed login after Mosso stored it")
	}
	// A login older than the stored one never replaces it.
	if err := os.WriteFile(authFile, []byte(codexOlder), 0o600); err != nil {
		t.Fatal(err)
	}
	srv.collectCodexAuth(context.Background(), ws.Name, fake.session(ws.Name))
	if got := storedCodexAuth(t, secrets); got != codexRefreshed {
		t.Fatal("an older login replaced the stored one")
	}
	if _, err := os.Stat(authFile); !os.IsNotExist(err) {
		t.Fatal("the worker kept a login older than the stored one")
	}

	// After a restart the workspace still runs Codex.
	srv.cancel()
	srv2 := open()
	waitFor(t, func() bool { return getWorkspace(t, srv2.Handler(), ws.Name).Status == "ready" })
	if got := getWorkspace(t, srv2.Handler(), ws.Name); got.Agent != agentCodex || got.Model != codex.DefaultModel {
		t.Fatalf("after a restart: agent %q, model %q", got.Agent, got.Model)
	}
	if rec := do(t, srv2.Handler(), http.MethodPost, "/workspaces/"+ws.Name+"/claude/messages", `{"prompt":"third"}`); rec.Code != http.StatusOK {
		t.Fatalf("after a restart: %d %s", rec.Code, rec.Body)
	}
	if task := fake.claude.last(); task.Agent != worker.AgentCodex || task.Token != codexRefreshed {
		t.Fatalf("after a restart: agent %q", task.Agent)
	}
}

// TestAgentSelection: the model decides the agent; an agent and a model
// must agree; Claude Code stays the default; Codex needs a login.
func TestAgentSelection(t *testing.T) {
	srv, fake, _, _ := newCodexServer(t, "")
	h := srv.Handler()

	ws := createWorkspaceModel(t, h, `{"repo":"octo/widgets"}`)
	if ws.Agent != agentClaude {
		t.Fatalf("default agent = %q", ws.Agent)
	}
	do(t, h, http.MethodPost, "/workspaces/"+ws.Name+"/claude/messages", `{"prompt":"hi"}`)
	if task := fake.claude.last(); task.Agent != worker.AgentClaude || task.Token != testClaudeToken {
		t.Fatalf("Claude task = agent %q", task.Agent)
	}
	// Each check terminates its workspace: few sandboxes may run at once.
	check := func(body string, ok func(testWorkspace) bool) {
		t.Helper()
		ws := createWorkspaceModel(t, h, body)
		if !ok(ws) {
			t.Fatalf("%s: agent %q, model %q", body, ws.Agent, ws.Model)
		}
		if rec := do(t, h, http.MethodDelete, "/workspaces/"+ws.Name, ""); rec.Code >= 300 {
			t.Fatalf("terminate: %d %s", rec.Code, rec.Body)
		}
	}
	check(`{"repo":"octo/widgets","model":"gpt-6-luna"}`, func(ws testWorkspace) bool { return ws.Agent == agentCodex })
	check(`{"repo":"octo/widgets","agent":"claude"}`, func(ws testWorkspace) bool { return ws.Agent == agentClaude && ws.Model == "claude-opus-5-5" })
	for body, want := range map[string]int{
		`{"repo":"octo/widgets","agent":"claude","model":"gpt-6-luna"}`: http.StatusBadRequest,
		`{"repo":"octo/widgets","agent":"pi"}`:                          http.StatusBadRequest,
		// No Codex login: refused before a sandbox is made.
		`{"repo":"octo/widgets","agent":"codex","prompt":"hi"}`: http.StatusServiceUnavailable,
	} {
		if rec := do(t, h, http.MethodPost, "/workspaces", body); rec.Code != want {
			t.Errorf("%s: status %d, want %d: %s", body, rec.Code, want, rec.Body)
		}
	}
	// A Codex model as the default makes Codex the default agent; asking
	// for Claude then gets Claude's built-in default model.
	if rec := do(t, h, http.MethodPost, "/settings", `{"default_model":"gpt-6.3-astra"}`); rec.Code != http.StatusOK {
		t.Fatalf("set default: %d %s", rec.Code, rec.Body)
	}
	check(`{"repo":"octo/widgets"}`, func(ws testWorkspace) bool { return ws.Agent == agentCodex && ws.Model == "gpt-6.3-astra" })
	check(`{"repo":"octo/widgets","agent":"claude"}`, func(ws testWorkspace) bool { return ws.Agent == agentClaude && ws.Model == "claude-opus-5-5" })
	// Without a login, Codex workspaces say how to sign in.
	cws := createWorkspaceModel(t, h, `{"repo":"octo/widgets","agent":"codex"}`)
	rec := do(t, h, http.MethodPost, "/workspaces/"+cws.Name+"/chat", `{"prompt":"hi"}`)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "mosso auth codex") {
		t.Fatalf("chat without a login: %d %s", rec.Code, rec.Body)
	}
	var st map[string]any
	_ = json.Unmarshal(do(t, h, http.MethodGet, "/codex/auth", "").Body.Bytes(), &st)
	if st["configured"] != false {
		t.Fatalf("GET /codex/auth = %v", st)
	}
}

// failingStore is a secret store whose writes fail while fail is set.
type failingStore struct {
	integration.SecretStore
	fail bool
}

func (f *failingStore) Set(ctx context.Context, name string, cred integration.Credential) error {
	if f.fail {
		return errors.New("keychain locked")
	}
	return f.SecretStore.Set(ctx, name, cred)
}

// TestCodexRefreshKeptUntilStored: a refreshed login the host could not
// store stays in the sandbox, is used there, and is stored later.
func TestCodexRefreshKeptUntilStored(t *testing.T) {
	srv, fake, secrets, _ := newCodexServer(t, codexLogin)
	store := &failingStore{SecretStore: secrets, fail: true}
	srv.mu.Lock()
	srv.secrets = store
	srv.mu.Unlock()
	h := srv.Handler()
	ws := createWorkspaceModel(t, h, `{"repo":"octo/widgets","agent":"codex"}`)
	fw := fake.worker(ws.Name)
	authFile := filepath.Join(t.TempDir(), "codex-auth.json")
	fw.mu.Lock()
	fw.w.SetCodexAuthFile(authFile)
	fw.mu.Unlock()
	if err := os.WriteFile(authFile, []byte(codexRefreshed), 0o600); err != nil {
		t.Fatal(err)
	}
	srv.collectCodexAuth(context.Background(), ws.Name, fake.session(ws.Name))
	if _, err := os.Stat(authFile); err != nil {
		t.Fatal("the worker dropped a refreshed login Mosso could not store")
	}
	if got := storedCodexAuth(t, secrets); got != codexLogin {
		t.Fatal("the stored login changed")
	}
	store.fail = false
	srv.collectCodexAuth(context.Background(), ws.Name, fake.session(ws.Name))
	if got := storedCodexAuth(t, secrets); got != codexRefreshed {
		t.Fatal("the refreshed login was not stored once storing worked")
	}
	if _, err := os.Stat(authFile); !os.IsNotExist(err) {
		t.Fatal("the worker kept the login after Mosso stored it")
	}
}

// TestCodexLoginRecovery: another workspace's sandbox refreshed the shared
// login while this one started a turn with the old one, which Codex
// rejects before doing anything. Mosso finds the newer login in the other
// sandbox, stores it and sends the message again with it, once, showing
// it once; without a newer login, it explains instead.
func TestCodexLoginRecovery(t *testing.T) {
	srv, fake, secrets, _ := newCodexServer(t, codexLogin)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	t.Cleanup(srv.CloseStreams)
	h := srv.Handler()
	other := createWorkspaceModel(t, h, `{"repo":"octo/widgets","agent":"codex"}`)
	ws := createWorkspaceModel(t, h, `{"repo":"octo/widgets","agent":"codex"}`)
	fake.claude.mu.Lock()
	fake.claude.badLogin = codexLogin
	fake.claude.mu.Unlock()

	// Without a newer login anywhere: an explanation, no retry.
	events := openEvents(t, ts.URL, ws.Name, "")
	if rec := do(t, h, http.MethodPost, "/workspaces/"+ws.Name+"/chat", `{"prompt":"first try"}`); rec.Code != http.StatusAccepted {
		t.Fatalf("chat: %d %s", rec.Code, rec.Body)
	}
	got := events.until("notice")
	if s := fake.claude.last(); s.SessionID != "" {
		t.Fatalf("first try sent with session %q", s.SessionID)
	}
	if entryTypes(got) != "user error notice" || !strings.Contains(got[2].Text, "mosso auth codex") {
		t.Fatalf("entries = %s %+v", entryTypes(got), got)
	}
	n := fake.claude.count()

	// The other workspace's sandbox holds a refreshed login.
	fw := fake.worker(other.Name)
	authFile := filepath.Join(t.TempDir(), "codex-auth.json")
	fw.mu.Lock()
	fw.w.SetCodexAuthFile(authFile)
	fw.mu.Unlock()
	if err := os.WriteFile(authFile, []byte(codexRefreshed), 0o600); err != nil {
		t.Fatal(err)
	}
	if rec := do(t, h, http.MethodPost, "/workspaces/"+ws.Name+"/chat", `{"prompt":"second try"}`); rec.Code != http.StatusAccepted {
		t.Fatalf("chat: %d %s", rec.Code, rec.Body)
	}
	got = events.until("result")
	if entryTypes(got) != "user error notice claude:tool_use claude:tool_result result" || got[0].Text != "second try" {
		t.Fatalf("entries = %s", entryTypes(got))
	}
	if fake.claude.count() != n+2 {
		t.Fatalf("%d runs, want the failed one and one retry", fake.claude.count()-n)
	}
	retry := fake.claude.last()
	if !retry.Retry || retry.Token != codexRefreshed || retry.Text != "second try" || retry.SessionID != "" {
		t.Fatalf("retry = retry %t, new login %t, text %q, session %q", retry.Retry, retry.Token == codexRefreshed, retry.Text, retry.SessionID)
	}
	if storedCodexAuth(t, secrets) != codexRefreshed {
		t.Fatal("the newer login was not stored")
	}
	var ws2 testWorkspace
	_ = json.Unmarshal(do(t, h, http.MethodGet, "/workspaces/"+ws.Name, "").Body.Bytes(), &ws2)
	if ws2.Status != "ready" {
		t.Fatalf("status after the retry = %q", ws2.Status)
	}
}
