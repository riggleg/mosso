package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/riggleg/mosso/internal/worker"
)

// getTestWorkspace reads the workspace as the web UI does.
func getTestWorkspace(t *testing.T, srv *Server, name string) testWorkspace {
	t.Helper()
	rec := do(t, srv.Handler(), http.MethodGet, "/workspaces/"+name, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("get status = %d: %s", rec.Code, rec.Body)
	}
	var ws testWorkspace
	_ = json.Unmarshal(rec.Body.Bytes(), &ws)
	return ws
}

// lastSystemPrompt is the system prompt of the last turn Claude ran.
func lastSystemPrompt(fake *fakeVercel) string {
	fake.claude.mu.Lock()
	defer fake.claude.mu.Unlock()
	return fake.claude.tasks[len(fake.claude.tasks)-1].SystemPrompt
}

func TestAgentNamesWorkspaceAndRenamesBranch(t *testing.T) {
	srv, fake, api, ws := toolServer(t)
	old := ws.Branch
	answers := runTurn(t, srv, fake, ws.Name,
		call(worker.ToolNameWorkspace, `{"title":"  Fix the\nREADME  ","branch":"fix/readme"}`),
		call(worker.ToolPush, `{}`),
		call(worker.ToolPush, `{"branch":"fix/readme-uat","source":"port"}`),
	)
	r := answers[0].result(t)
	if r["branch"] != "fix/readme" || r["title"] != "Fix the README" || r["previous_branch"] != old {
		t.Fatalf("name_workspace: %v", r)
	}
	// The pushes go to the new name, and its -<suffix> branches are the
	// workspace's own: no approval asked.
	if r := answers[1].result(t); r["branch"] != "fix/readme" {
		t.Fatalf("push: %v", r)
	}
	if r := answers[2].result(t); r["branch"] != "fix/readme-uat" {
		t.Fatalf("second push: %v", r)
	}
	if got := getTestWorkspace(t, srv, ws.Name); got.Branch != "fix/readme" || got.Title != "Fix the README" {
		t.Fatalf("workspace = %+v", got)
	}
	// The local branch was renamed in the sandbox.
	var renamed bool
	fake.mu.Lock()
	for _, c := range fake.cmds {
		b, _ := json.Marshal(c["args"])
		renamed = renamed || strings.Contains(string(b), "git branch -m") && strings.Contains(string(b), `"`+old+`","fix/readme"`)
	}
	fake.mu.Unlock()
	if !renamed {
		t.Fatal("the branch was not renamed in the sandbox")
	}
	if e := githubEntries(srv, ws.Name); len(e) == 0 || !strings.Contains(e[0].Text, "Renamed the working branch "+old+" → fix/readme") || !strings.Contains(e[0].Text, "Fix the README") {
		t.Fatalf("chat entries = %+v", e)
	}

	// The next turn's prompt has the new name and title; once pushed,
	// the branch keeps its name, but the title can still change.
	answers = runTurn(t, srv, fake, ws.Name,
		call(worker.ToolNameWorkspace, `{"branch":"fix/readme-2"}`),
		call(worker.ToolNameWorkspace, `{"title":"Fix the README and docs"}`),
	)
	if p := lastSystemPrompt(fake); !strings.Contains(p, "on the working branch fix/readme.") || !strings.Contains(p, `titled "Fix the README"`) {
		t.Fatalf("system prompt:\n%s", p)
	}
	if f := answers[0].failure(); !strings.Contains(f, "already on GitHub") {
		t.Fatalf("rename after push: %q", f)
	}
	if r := answers[1].result(t); r["branch"] != "fix/readme" || r["title"] != "Fix the README and docs" {
		t.Fatalf("retitle: %v", r)
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	if api.remote[old] != "" {
		t.Fatalf("the random branch was pushed: %v", api.remote)
	}
}

func TestNameWorkspaceRefusesNamesThatAreTaken(t *testing.T) {
	srv, fake, api, ws := toolServer(t)
	api.mu.Lock()
	api.remote["release-1.0"] = strings.Repeat("6", 40)
	api.mu.Unlock()
	other := createTestWorkspace(t, srv)
	// The first prompt asks Claude to name the workspace.
	runTurn(t, srv, fake, ws.Name)
	if p := lastSystemPrompt(fake); !strings.Contains(p, "Name this workspace in your first turn") || !strings.Contains(p, "workspace instructions") {
		t.Fatalf("system prompt:\n%s", p)
	}
	answers := runTurn(t, srv, fake, ws.Name,
		call(worker.ToolNameWorkspace, `{}`),
		call(worker.ToolNameWorkspace, `{"title":"   "}`),
		call(worker.ToolNameWorkspace, `{"branch":"main"}`),
		call(worker.ToolNameWorkspace, `{"branch":"uat"}`),
		call(worker.ToolNameWorkspace, `{"branch":"release"}`),
		call(worker.ToolNameWorkspace, args(t, map[string]any{"branch": other.Branch})),
		call(worker.ToolNameWorkspace, args(t, map[string]any{"branch": other.Branch + "-x"})),
		call(worker.ToolNameWorkspace, `{"branch":"bad..name"}`),
		call(worker.ToolNameWorkspace, `{"title":"x","branch":"-x"}`),
	)
	want := []string{
		"give title, branch or both",
		"title is empty",
		"is the base branch",
		"already exists",
		"release-1.0 already exists",
		"another Mosso workspace",
		"another Mosso workspace",
		"not a branch name",
		"not a branch name",
	}
	for i, w := range want {
		if f := answers[i].failure(); !strings.Contains(f, w) {
			t.Errorf("call %d: error %q, want %q", i, f, w)
		}
	}
	if got := getTestWorkspace(t, srv, ws.Name); got.Branch != ws.Branch || got.Title != "" {
		t.Fatalf("workspace changed: %+v", got)
	}
	// The other workspace cannot take a name this one's branches would
	// cover either.
	runTurn(t, srv, fake, ws.Name, call(worker.ToolNameWorkspace, `{"branch":"feature/a"}`))
	answers = runTurn(t, srv, fake, other.Name,
		call(worker.ToolNameWorkspace, `{"branch":"feature/a-2"}`),
		call(worker.ToolNameWorkspace, `{"branch":"feature/b"}`),
	)
	if f := answers[0].failure(); !strings.Contains(f, "another Mosso workspace") {
		t.Fatalf("overlapping rename: %q", f)
	}
	if r := answers[1].result(t); r["branch"] != "feature/b" {
		t.Fatalf("rename: %v", r)
	}
}
