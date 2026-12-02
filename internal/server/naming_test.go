package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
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

// TestRenameThenPushAndOpenPullRequestInOneTurn: after a rename in a turn
// whose prompt still names the old branch, pushes and pull requests with
// default arguments go to the new name, and so does Create PR.
func TestRenameThenPushAndOpenPullRequestInOneTurn(t *testing.T) {
	srv, fake, api, ws := toolServer(t)
	answers := runTurn(t, srv, fake, ws.Name,
		call(worker.ToolNameWorkspace, `{"branch":"fix/one-turn"}`),
		call(worker.ToolPush, `{}`),
		call(worker.ToolCreatePR, `{"title":"Fix in one turn"}`),
		call(worker.ToolListPRs, `{}`),
	)
	if r := answers[0].result(t); !strings.Contains(r["note"].(string), "replaces "+ws.Branch+" everywhere") {
		t.Fatalf("rename note: %v", r)
	}
	if _, ok := answers[0].result(t)["title"]; ok {
		t.Fatal("a rename without a title set one")
	}
	if r := answers[1].result(t); r["branch"] != "fix/one-turn" {
		t.Fatalf("push: %v", r)
	}
	if r := answers[2].result(t); r["head"] != "fix/one-turn" {
		t.Fatalf("pull request: %v", r)
	}
	if r := answers[3].result(t); len(r["pull_requests"].([]any)) != 1 {
		t.Fatalf("list: %v", r)
	}
	if p := lastSystemPrompt(fake); !strings.Contains(p, "the new name replaces "+ws.Branch+" everywhere in these instructions") {
		t.Fatalf("system prompt:\n%s", p)
	}
	rec := do(t, srv.Handler(), http.MethodPost, "/workspaces/"+ws.Name+"/pull-request", `{"title":"Fix"}`)
	if rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
		t.Fatalf("publish status = %d: %s", rec.Code, rec.Body)
	}
	api.mu.Lock()
	pub := api.publishes[len(api.publishes)-1]
	api.mu.Unlock()
	if !slices.Contains(pub.Owned, "fix/one-turn") {
		t.Fatalf("publish owned = %v", pub.Owned)
	}
	// Renamed without a title: the next prompt asks for a title only.
	runTurn(t, srv, fake, ws.Name)
	p := lastSystemPrompt(fake)
	if !strings.Contains(p, "call name_workspace with only title") || !strings.Contains(p, "fix/one-turn cannot be renamed any more") {
		t.Fatalf("system prompt:\n%s", p)
	}
}

// TestBranchesOthersCreateAfterARenameNeedApproval: the rename's check
// that a name is free does not make a later branch of someone else's the
// workspace's own.
func TestBranchesOthersCreateAfterARenameNeedApproval(t *testing.T) {
	srv, fake, api, ws := toolServer(t)
	runTurn(t, srv, fake, ws.Name, call(worker.ToolNameWorkspace, `{"title":"Fix A","branch":"fix/a"}`))
	api.mu.Lock()
	api.remote["fix/a"] = strings.Repeat("7", 40)
	api.remote["fix/a-uat"] = strings.Repeat("8", 40)
	api.addPull(map[string]any{"head": "fix/a-uat", "base": "uat", "title": "theirs"})
	api.mu.Unlock()

	answers := runTurn(t, srv, fake, ws.Name,
		call(worker.ToolPush, `{}`),
		call(worker.ToolPush, `{"branch":"fix/a-uat"}`),
		call(worker.ToolCreatePR, `{"title":"x","head":"fix/a-uat","base":"uat"}`),
		call(worker.ToolUpdatePR, `{"number":1,"title":"mine now"}`),
		call(worker.ToolPush, `{"branch":"fix/a-2"}`),
		call(worker.ToolPush, `{"branch":"fix/a-2"}`),
	)
	for i := range 2 {
		if f := answers[i].failure(); !strings.Contains(f, "was not approved in time") && !strings.Contains(f, "did not answer") {
			t.Fatalf("push %d: %q, want it to wait for approval", i, f)
		}
	}
	if f := answers[2].failure(); !strings.Contains(f, "did not create it") {
		t.Fatalf("create_pr: %q", f)
	}
	if f := answers[3].failure(); !strings.Contains(f, "not one of this workspace's pull requests") {
		t.Fatalf("update_pr: %q", f)
	}
	if r := answers[4].result(t); r["branch"] != "fix/a-2" {
		t.Fatalf("new branch: %v", r)
	}
	if r := answers[5].result(t); r["updated"] != false {
		t.Fatalf("again: %v", r)
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	if api.remote["fix/a"] != strings.Repeat("7", 40) || api.remote["fix/a-uat"] != strings.Repeat("8", 40) {
		t.Fatalf("their branches were pushed: %v", api.remote)
	}
	if api.pulls[0]["title"] != "theirs" {
		t.Fatal("their pull request was changed")
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if owned := srv.workspaces[ws.Name].owned; !slices.Equal(owned, []string{"fix/a-2"}) {
		t.Fatalf("owned = %v", owned)
	}
}

// TestCreatePRRefusesAWorkingBranchSomeoneElseCreated: Create PR does not
// push to, or open a pull request from, a working branch the workspace
// did not create; the workspace can still be renamed away from it.
func TestCreatePRRefusesAWorkingBranchSomeoneElseCreated(t *testing.T) {
	srv, fake, api, ws := toolServer(t)
	runTurn(t, srv, fake, ws.Name, call(worker.ToolNameWorkspace, `{"branch":"fix/squatted"}`))
	api.mu.Lock()
	api.remote["fix/squatted"] = strings.Repeat("7", 40)
	api.mu.Unlock()
	rec := do(t, srv.Handler(), http.MethodPost, "/workspaces/"+ws.Name+"/pull-request", `{"title":"Fix"}`)
	if rec.Code == http.StatusOK || rec.Code == http.StatusCreated || !strings.Contains(rec.Body.String(), "did not create it") {
		t.Fatalf("publish status = %d: %s", rec.Code, rec.Body)
	}
	answers := runTurn(t, srv, fake, ws.Name, call(worker.ToolNameWorkspace, `{"branch":"fix/free"}`))
	if r := answers[0].result(t); r["branch"] != "fix/free" {
		t.Fatalf("rename away: %v", r)
	}
}

// TestFailedRenameChangesNothing: when the sandbox refuses the rename
// (local branches under both names), neither the branch nor the title
// changes, in memory or in the chat.
func TestFailedRenameChangesNothing(t *testing.T) {
	// 3: local branches under both names; 4: under neither.
	for code, want := range map[int]string{3: "never overwrites a local branch", 4: "has no local branch named"} {
		t.Run(fmt.Sprint(code), func(t *testing.T) { testFailedRename(t, code, want) })
	}
}

func testFailedRename(t *testing.T, code int, want string) {
	srv, fake, _, ws := toolServer(t)
	fake.exitFor = func(cmd map[string]any) int {
		b, _ := json.Marshal(cmd["args"])
		if strings.Contains(string(b), "git branch -m") {
			return code
		}
		return 0
	}
	answers := runTurn(t, srv, fake, ws.Name, call(worker.ToolNameWorkspace, `{"title":"Fix","branch":"fix/taken"}`))
	if f := answers[0].failure(); !strings.Contains(f, "renamed nothing") || !strings.Contains(f, want) {
		t.Fatalf("rename: %q", f)
	}
	if got := getTestWorkspace(t, srv, ws.Name); got.Branch != ws.Branch || got.Title != "" {
		t.Fatalf("workspace changed: %+v", got)
	}
	srv.mu.Lock()
	opts := srv.workspaces[ws.Name].git.Options()
	srv.mu.Unlock()
	if opts.Branch != ws.Branch {
		t.Fatalf("mirror branch = %s", opts.Branch)
	}
}

// TestConcurrentRenamesCannotTakeTheSameName runs tool calls of two
// workspaces at once (run with -race): only one gets the name, and a
// push alongside the rename leaves the workspace consistent.
func TestConcurrentRenamesCannotTakeTheSameName(t *testing.T) {
	srv, _, _, a := toolServer(t)
	b := createTestWorkspace(t, srv)
	srv.mu.Lock()
	wsA, wsB := srv.workspaces[a.Name], srv.workspaces[b.Name]
	srv.mu.Unlock()
	rename := func(ws *workspace) error {
		_, err := srv.runTool(context.Background(), ws, worker.ToolCall{ID: "call_0", Name: worker.ToolNameWorkspace, Arguments: json.RawMessage(`{"branch":"fix/same"}`)})
		return err
	}
	var wg sync.WaitGroup
	errs := make([]error, 2)
	wg.Add(3)
	go func() { defer wg.Done(); errs[0] = rename(wsA) }()
	go func() { defer wg.Done(); errs[1] = rename(wsB) }()
	go func() {
		defer wg.Done()
		_, _ = srv.runTool(context.Background(), wsA, worker.ToolCall{ID: "call_1", Name: worker.ToolFetch, Arguments: json.RawMessage(`{"branch":"uat"}`)})
	}()
	wg.Wait()
	if (errs[0] == nil) == (errs[1] == nil) {
		t.Fatalf("errors = %v", errs)
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	for _, ws := range []*workspace{wsA, wsB} {
		if ws.Branch != ws.git.Options().Branch {
			t.Fatalf("%s: workspace branch %s, mirror %s", ws.Name, ws.Branch, ws.git.Options().Branch)
		}
	}
	if (wsA.Branch == "fix/same") == (wsB.Branch == "fix/same") {
		t.Fatalf("branches %s and %s", wsA.Branch, wsB.Branch)
	}
}

// TestOwnedBranchesSurviveARestart: the branches a workspace created are
// saved, and a workspace saved before Mosso kept them gets the ones it
// pushed or used under its own names.
func TestOwnedBranchesSurviveARestart(t *testing.T) {
	st, err := openStore(filepath.Join(t.TempDir(), "mosso.db"))
	if err != nil {
		t.Fatal(err)
	}
	srv, _ := newTestServer(t)
	srv.mu.Lock()
	srv.store = st
	srv.mu.Unlock()
	rec := testRecord("mosso-0123456789ab")
	rec.Branch, rec.Owned, rec.OwnedTracked = "fix/a", []string{"fix/a", "fix/a-uat"}, true
	legacy := testRecord("mosso-ffffffffffff")
	legacy.Branch, legacy.Pushed = "mosso/0a1b2c3d4e5f", testCommitSHA
	legacy.Branches = []string{"uat", "mosso/0a1b2c3d4e5f-uat"}
	legacy.PullRequests = []pullRequestRecord{{Number: 4, Head: "mosso/0a1b2c3d4e5f-hotfix", Base: "hotfix"}}
	unpushed := testRecord("mosso-eeeeeeeeeeee")
	unpushed.Branch, unpushed.Pushed, unpushed.PullRequest = "mosso/0a1b2c3d4e5e", "", nil
	for _, r := range []workspaceRecord{rec, legacy, unpushed} {
		if err := st.save(r); err != nil {
			t.Fatal(err)
		}
	}
	loaded, err := st.load()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{
		rec.Name:      {"fix/a", "fix/a-uat"},
		legacy.Name:   {"mosso/0a1b2c3d4e5f", "mosso/0a1b2c3d4e5f-uat", "mosso/0a1b2c3d4e5f-hotfix"},
		unpushed.Name: nil,
	}
	for _, r := range loaded {
		ws, err := srv.loadWorkspace(r)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(ws.owned, want[r.Name]) {
			t.Errorf("%s: owned = %v, want %v", r.Name, ws.owned, want[r.Name])
		}
		// Saved again, the list is the one kept from now on.
		srv.mu.Lock()
		err = srv.saveLocked(ws)
		srv.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
	}
	loaded, _ = st.load()
	for _, r := range loaded {
		if !r.OwnedTracked || !slices.Equal(r.Owned, want[r.Name]) {
			t.Errorf("%s saved: owned %v (tracked %t)", r.Name, r.Owned, r.OwnedTracked)
		}
	}
}

func TestNamingPromptStates(t *testing.T) {
	random := "mosso/0123456789ab"
	for _, c := range []struct {
		name string
		ws   workspace
		want []string
	}{
		{"new", workspace{Branch: random}, []string{"short title of the work (for Mosso's sidebar) and a meaningful name", "in place of " + random}},
		{"titled, random", workspace{Branch: random, Title: "T"}, []string{"a meaningful name for the working branch (the title is set)"}},
		{"renamed, untitled, unpushed", workspace{Branch: "fix/a"}, []string{"with only title", "fix/a already has a chosen name"}},
		{"random, pushed, untitled", workspace{Branch: random, pushed: testCommitSHA}, []string{"with only title", "cannot be renamed any more (" + random + " is already on GitHub"}},
		{"titled, renamed, unpushed", workspace{Branch: "fix/a", Title: "T"}, []string{`titled "T"`, "fix/a can still be renamed"}},
		{"titled, pull request", workspace{Branch: "fix/a", Title: "T", PullRequests: []pullRequestRecord{{Number: 1}}}, []string{"cannot be renamed any more (this workspace already has pull requests)"}},
		{"titled, suffix pushed", workspace{Branch: "fix/a", Title: "T", owned: []string{"fix/a-uat"}}, []string{"fix/a-uat is already on GitHub"}},
	} {
		p := namingPrompt(&c.ws)
		for _, w := range append(c.want, "the new name replaces "+c.ws.Branch+" everywhere") {
			if !strings.Contains(p, w) {
				t.Errorf("%s: prompt lacks %q:\n%s", c.name, w, p)
			}
		}
	}
}

// TestCreatePRRetryAfterThePullRequestFailed: Create PR creates the working
// branch, then GitHub fails to open the pull request. The branch is the
// workspace's from then on, saved as such, so Create PR again opens the
// pull request: no approval, no rename, and the branch can no longer be
// renamed.
func TestCreatePRRetryAfterThePullRequestFailed(t *testing.T) {
	srv, fake, api, ws := toolServer(t)
	st, err := openStore(filepath.Join(t.TempDir(), "mosso.db"))
	if err != nil {
		t.Fatal(err)
	}
	srv.mu.Lock()
	srv.store = st
	srv.mu.Unlock()
	api.mu.Lock()
	api.prErr = errors.New("github api: status 502: Server Error")
	api.mu.Unlock()

	rec := do(t, srv.Handler(), http.MethodPost, "/workspaces/"+ws.Name+"/pull-request", `{"title":"Fix"}`)
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "502") {
		t.Fatalf("publish status = %d: %s", rec.Code, rec.Body)
	}
	srv.mu.Lock()
	owned, pushed := slices.Clone(srv.workspaces[ws.Name].owned), srv.workspaces[ws.Name].pushed
	srv.mu.Unlock()
	if !slices.Equal(owned, []string{ws.Branch}) || pushed != testCommitSHA {
		t.Fatalf("owned = %v, pushed = %q", owned, pushed)
	}
	records, err := st.load()
	if err != nil || len(records) != 1 || !slices.Equal(records[0].Owned, []string{ws.Branch}) {
		t.Fatalf("saved = %+v, %v", records, err)
	}

	api.mu.Lock()
	api.prErr = nil
	api.mu.Unlock()
	rec = do(t, srv.Handler(), http.MethodPost, "/workspaces/"+ws.Name+"/pull-request", `{"title":"Fix"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("publish again status = %d: %s", rec.Code, rec.Body)
	}
	api.mu.Lock()
	retry := api.publishes[len(api.publishes)-1]
	api.mu.Unlock()
	if !slices.Contains(retry.Owned, ws.Branch) {
		t.Fatalf("retry owned = %v", retry.Owned)
	}
	answers := runTurn(t, srv, fake, ws.Name, call(worker.ToolNameWorkspace, `{"branch":"fix/late"}`))
	if f := answers[0].failure(); !strings.Contains(f, "keeps its name") {
		t.Fatalf("rename after publish: %q", f)
	}
}
