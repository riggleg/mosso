package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/riggleg/mosso/internal/claude"
	"github.com/riggleg/mosso/internal/github"
)

const (
	testGitHubToken = "github_pat_11SERVERTEST_secretvalue"
	testBaseSHA     = "1111111111111111111111111111111111111111"
	testNewBaseSHA  = "2222222222222222222222222222222222222222"
	testCommitSHA   = "4444444444444444444444444444444444444444"
)

// fakeGitHubAPI is an in-memory GitHub for octo/widgets: the REST
// endpoints Mosso calls directly, plus fakes of the server-side Git
// operations (sync and publish), which internal/github tests with real Git.
type fakeGitHubAPI struct {
	mu       sync.Mutex
	private  bool
	token    string // accepted token; testGitHubToken if empty
	scopes   string // X-OAuth-Scopes, as for a classic token, if set
	requests []string
	pulls    []map[string]any

	base      string // base branch head on "GitHub"; the clone's if empty
	seen      string // base head the last sync reported
	syncErr   error
	syncs     int
	noChanges bool
	// prErr, if set, is returned by publish after it created the branch,
	// like Mirror.Publish when GitHub fails to open the pull request.
	prErr     error
	publishes []github.PublishOptions
	pubTokens []github.Token

	// remote are the branches on "GitHub" besides main, by name;
	// pushes and fetches are what the agent's tools asked for; pushErr
	// makes pushes fail; checkRuns are every commit's check runs.
	// rewritten are the branches a push would not fast-forward.
	remote    map[string]string
	rewritten map[string]bool
	pushes    []github.PushOptions
	fetches   [][]string
	pushErr   error
	checkRuns []map[string]any
	// statusForbidden makes commit statuses unreadable, like a token
	// without the Commit statuses permission.
	statusForbidden bool
}

// pull returns pull request number n. Call with f.mu held.
func (f *fakeGitHubAPI) pull(n string) map[string]any {
	for _, p := range f.pulls {
		if fmt.Sprint(p["number"]) == n {
			return p
		}
	}
	return nil
}

// apiPull renders a stored pull request like GitHub's REST API.
func (f *fakeGitHubAPI) apiPull(p map[string]any) map[string]any {
	head, _ := p["head"].(string)
	repo, _ := p["head_repo"].(string)
	if repo == "" {
		repo = "octo/widgets"
	}
	return map[string]any{
		"number": p["number"], "html_url": p["html_url"], "node_id": fmt.Sprintf("PR_%v", p["number"]),
		"title": p["title"], "body": p["body"], "state": p["state"], "draft": p["draft"] == true, "merged_at": nil,
		"head": map[string]any{"ref": head, "sha": f.remote[head], "repo": map[string]any{"full_name": repo}},
		"base": map[string]any{"ref": p["base"]},
	}
}

// addPull adds a pull request, as if opened on GitHub. Call with f.mu held.
func (f *fakeGitHubAPI) addPull(p map[string]any) map[string]any {
	n := len(f.pulls) + 1
	if n == 7 {
		n++ // 7 is the publish fake's
	}
	p["number"], p["state"] = n, "open"
	p["html_url"] = fmt.Sprintf("https://github.com/octo/widgets/pull/%d", n)
	f.pulls = append(f.pulls, p)
	return p
}

// pullsAPI serves the pull request, branch and checks endpoints. Call with
// f.mu held.
func (f *fakeGitHubAPI) pullsAPI(w http.ResponseWriter, r *http.Request, reply func(int, any)) bool {
	const repo = "/repos/octo/widgets"
	p := r.URL.Path
	switch {
	case r.Method == http.MethodGet && p == repo+"/pulls":
		q := r.URL.Query()
		out := []map[string]any{}
		for _, pr := range f.pulls {
			if "octo:"+pr["head"].(string) != q.Get("head") || (q.Get("state") != "all" && pr["state"] != q.Get("state")) {
				continue
			}
			out = append(out, f.apiPull(pr))
		}
		reply(200, out)
	case r.Method == http.MethodPost && p == repo+"/pulls":
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		reply(201, f.apiPull(f.addPull(in)))
	case strings.HasPrefix(p, repo+"/pulls/"):
		pr := f.pull(strings.TrimPrefix(p, repo+"/pulls/"))
		if pr == nil {
			reply(404, map[string]string{"message": "Not Found"})
			return true
		}
		if r.Method == http.MethodPatch {
			var in map[string]any
			_ = json.NewDecoder(r.Body).Decode(&in)
			for _, k := range []string{"title", "body"} {
				if v, ok := in[k]; ok {
					pr[k] = v
				}
			}
		}
		out := f.apiPull(pr)
		out["mergeable"], out["mergeable_state"] = true, "clean"
		reply(200, out)
	case r.Method == http.MethodPost && p == "/graphql":
		var in struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		id, _ := in.Variables["id"].(string)
		if pr := f.pull(strings.TrimPrefix(id, "PR_")); pr != nil {
			pr["draft"] = strings.Contains(in.Query, "convertPullRequestToDraft")
		}
		reply(200, map[string]any{"data": map[string]any{}})
	case strings.HasPrefix(p, repo+"/git/matching-refs/heads/"):
		prefix := strings.TrimPrefix(p, repo+"/git/matching-refs/heads/")
		out := []map[string]string{}
		for b := range f.remote {
			if strings.HasPrefix(b, prefix) {
				out = append(out, map[string]string{"ref": "refs/heads/" + b})
			}
		}
		reply(200, out)
	case strings.HasPrefix(p, repo+"/git/ref/heads/"):
		sha := f.remote[strings.TrimPrefix(p, repo+"/git/ref/heads/")]
		if sha == "" {
			reply(404, map[string]string{"message": "Not Found"})
			return true
		}
		reply(200, map[string]any{"object": map[string]any{"sha": sha}})
	case strings.HasSuffix(p, "/check-runs"):
		reply(200, map[string]any{"check_runs": f.checkRuns})
	case strings.HasPrefix(p, repo+"/commits/") && strings.HasSuffix(p, "/status") && f.statusForbidden:
		reply(403, map[string]string{"message": "Resource not accessible by personal access token"})
	case strings.HasPrefix(p, repo+"/commits/") && strings.HasSuffix(p, "/status"):
		reply(200, map[string]any{"state": "success", "statuses": []any{}})
	default:
		return false
	}
	return true
}

// push fakes Mirror.Push: it pushes the source's commit (testCommitSHA for
// HEAD, a commit named after a local branch otherwise). Like it, it wants
// the user's approval to replace a branch's history or to push to a branch
// that is not the workspace's own.
func (f *fakeGitHubAPI) push(m *github.Mirror, _ context.Context, tok github.Token, opts github.PushOptions) (*github.Pushed, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pushes = append(f.pushes, opts)
	switch {
	case tok.Reveal() != testGitHubToken:
		return nil, errors.New("push without the token")
	case f.pushErr != nil:
		return nil, f.pushErr
	}
	named := github.OwnBranch(m.Options().Branch, opts.Branch)
	if !named && (!github.ValidBranch(opts.Branch) || strings.HasPrefix(opts.Branch, github.BranchPrefix)) {
		return nil, errors.New("push: not one of this workspace's own branches")
	}
	sha := testCommitSHA
	if opts.Source != "" && opts.Source != "HEAD" {
		sha = fmt.Sprintf("%040x", len(opts.Source))
	}
	if f.remote == nil {
		f.remote = map[string]string{}
	}
	prev := f.remote[opts.Branch]
	// Like Mirror.Push: a name is the workspace's own only while the
	// branch is new or the workspace created it.
	own := named && (prev == "" || slices.Contains(opts.Owned, opts.Branch))
	req := github.PushRequest{Branch: opts.Branch, Commit: sha, Previous: prev, Own: own, Unclaimed: named && !own, Forced: prev != "" && prev != sha && f.rewritten[opts.Branch]}
	if req.Forced {
		req.Discards, req.Adds = 2, 2
	}
	switch {
	case req.Forced && !opts.Force:
		return nil, fmt.Errorf("push: %w", github.ErrNotFastForward)
	case (req.Forced || !own) && prev != sha && opts.Approved == nil:
		return nil, &github.ErrApprovalRequired{Request: req}
	case opts.Approved != nil && *opts.Approved != req:
		return nil, errors.New("push: changed after the user was asked")
	}
	f.remote[opts.Branch] = sha
	return &github.Pushed{Branch: opts.Branch, Commit: sha, Previous: prev, Updated: prev != sha, Forced: req.Forced, Created: prev == "" && sha != ""}, nil
}

// fetch fakes Mirror.Fetch over the fake's branches.
func (f *fakeGitHubAPI) fetch(m *github.Mirror, _ context.Context, tok github.Token, branches ...string) (map[string]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fetches = append(f.fetches, branches)
	if tok.Reveal() != testGitHubToken {
		return nil, errors.New("fetch without the token")
	}
	out := map[string]string{}
	for _, b := range branches {
		out[b] = f.remote[b]
		if b == "main" {
			out[b] = m.Options().BaseSHA
		}
	}
	return out, nil
}

func (f *fakeGitHubAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, r.Method+" "+r.URL.Path)
	reply := func(status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	token := f.token
	if token == "" {
		token = testGitHubToken
	}
	if r.Header.Get("Authorization") != "Bearer "+token {
		reply(401, map[string]string{"message": "Bad credentials"})
		return
	}
	w.Header().Set("GitHub-Authentication-Token-Expiration", "2026-12-01 00:00:00 UTC")
	if f.scopes != "" {
		w.Header().Set("X-OAuth-Scopes", f.scopes)
	}
	if f.pullsAPI(w, r, reply) {
		return
	}
	const repo = "/repos/octo/widgets"
	switch p := r.URL.Path; {
	case p == "/user":
		reply(200, map[string]any{"login": "octo", "id": 42, "name": "Octo Cat"})
	case p == "/user/repos":
		reply(200, []map[string]any{{"full_name": "octo/widgets", "default_branch": "main", "private": f.private}})
	case p == repo+"/branches":
		reply(200, []map[string]string{{"name": "main"}, {"name": "dev"}})
	case p == repo:
		reply(200, map[string]any{"full_name": "octo/widgets", "default_branch": "main", "private": f.private})
	default:
		reply(404, map[string]string{"message": "Not Found"})
	}
}

// sync fakes Mirror.Sync: origin/main follows f.base.
func (f *fakeGitHubAPI) sync(m *github.Mirror, _ context.Context, tok github.Token) (github.Synced, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.syncs++
	if f.syncErr != nil {
		return github.Synced{}, f.syncErr
	}
	if tok.Reveal() == "" {
		return github.Synced{}, errors.New("sync without a token")
	}
	if f.seen == "" {
		f.seen = m.Options().BaseSHA
	}
	if f.base == "" {
		f.base = f.seen
	}
	out := github.Synced{Before: github.Heads{Base: f.seen}, After: github.Heads{Base: f.base}}
	f.seen = f.base
	return out, nil
}

// publish fakes Mirror.Publish: it opens pull request #7 once.
func (f *fakeGitHubAPI) publish(m *github.Mirror, _ context.Context, gh *github.Client, opts github.PublishOptions) (*github.Published, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.publishes = append(f.publishes, opts)
	f.pubTokens = append(f.pubTokens, gh.Token())
	if f.noChanges {
		return nil, github.ErrNoChanges
	}
	branch := m.Options().Branch
	if f.remote == nil {
		f.remote = map[string]string{}
	}
	// Like Mirror.Publish: never to a working branch someone else made.
	if f.remote[branch] != "" && !slices.Contains(opts.Owned, branch) {
		return nil, github.ErrBranchNotOwned
	}
	created := f.remote[branch] == ""
	f.remote[branch] = testCommitSHA
	out := &github.Published{Branch: branch, Commit: testCommitSHA, BranchCreated: created}
	if f.prErr != nil {
		return out, f.prErr
	}
	for _, p := range f.pulls {
		if p["head"] == branch && p["base"] == "main" && p["state"] == "open" {
			out.PullRequest = github.PullRequest{Number: p["number"].(int), URL: p["html_url"].(string)}
			return out, nil
		}
	}
	f.pulls = append(f.pulls, map[string]any{"head": branch, "base": "main", "title": opts.Title, "draft": opts.Draft,
		"number": 7, "state": "open", "html_url": "https://github.com/octo/widgets/pull/7"})
	out.PullRequest = github.PullRequest{Number: 7, URL: "https://github.com/octo/widgets/pull/7"}
	out.Created = true
	return out, nil
}

// fakeRepoSandbox scripts the sandbox side of a workspace: the clone
// prints the base commit; anything else is a Claude Code run.
func fakeRepoSandbox() func(cmd map[string]any) string {
	return func(cmd map[string]any) string {
		args, _ := json.Marshal(cmd["args"])
		switch {
		case strings.Contains(string(args), "clone --quiet"):
			return testBaseSHA + "\n"
		case strings.Contains(string(args), "git branch -m"):
			return "renamed\n"
		}
		return fakeClaude(cmd)
	}
}

func withGitHub(t *testing.T, srv *Server, api *fakeGitHubAPI) {
	t.Helper()
	ts := httptest.NewServer(api)
	t.Cleanup(ts.Close)
	srv.newGitHubClient = func(tok github.Token) *github.Client {
		c := github.NewClient(tok)
		c.BaseURL = ts.URL
		return c
	}
	srv.githubClient = func(context.Context) (*github.Client, string, error) {
		return srv.newGitHubClient(testGitHubToken), github.SourceKeychain, nil
	}
	srv.gitSync = api.sync
	srv.gitPublish = api.publish
	srv.gitPush = api.push
	srv.gitFetch = api.fetch
}

type testWorkspace struct {
	Name        string `json:"name"`
	Repo        string `json:"repo"`
	Base        string `json:"base"`
	BaseSHA     string `json:"base_sha"`
	Branch      string `json:"branch"`
	Title       string `json:"title"`
	Dir         string `json:"dir"`
	Agent       string `json:"agent"`
	Model       string `json:"model"`
	Status      string `json:"status"`
	PullRequest *struct {
		Number int    `json:"number"`
		URL    string `json:"url"`
	} `json:"pull_request"`
}

func TestWorkspaceToPullRequest(t *testing.T) {
	srv, fake := newTestServer(t)
	withToken(srv, testClaudeToken, nil)
	api := &fakeGitHubAPI{}
	withGitHub(t, srv, api)
	fake.stdoutFor = fakeRepoSandbox()
	h := srv.Handler()

	rec := do(t, h, http.MethodPost, "/workspaces", `{"repo":"octo/widgets"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d: %s", rec.Code, rec.Body)
	}
	var ws testWorkspace
	_ = json.Unmarshal(rec.Body.Bytes(), &ws)
	if ws.Repo != "octo/widgets" || ws.Base != "main" || ws.BaseSHA != testBaseSHA ||
		!strings.HasPrefix(ws.Branch, "mosso/") || ws.Dir != "/vercel/sandbox/widgets" || !strings.HasPrefix(ws.Name, "mosso-") {
		t.Fatalf("unexpected workspace: %s", rec.Body)
	}
	clone, _ := json.Marshal(fake.commands()[0])
	if !strings.Contains(string(clone), "https://github.com/octo/widgets.git") ||
		!strings.Contains(string(clone), "42+octo@users.noreply.github.com") {
		t.Fatalf("unexpected clone command: %s", clone)
	}

	rec = do(t, h, http.MethodPost, "/workspaces/"+ws.Name+"/claude/messages", `{"prompt":"improve the readme"}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "you said improve the readme") {
		t.Fatalf("message status = %d: %s", rec.Code, rec.Body)
	}
	task := fake.claude.last()
	if task.Dir != ws.Dir {
		t.Fatalf("claude ran in %q, want %s", task.Dir, ws.Dir)
	}
	// Claude is told how Git works here, and origin/* was refreshed first.
	if !strings.Contains(task.SystemPrompt, "origin/main") || !strings.Contains(task.SystemPrompt, ws.Branch) {
		t.Fatalf("claude task lacks the workspace prompt: %+v", task)
	}
	// The Claude token reaches the worker through the command environment,
	// never through command arguments.
	for _, c := range fake.commands() {
		if args, _ := json.Marshal(c["args"]); strings.Contains(string(args), testClaudeToken) {
			t.Fatalf("Claude token in command arguments: %s", args)
		}
	}
	if api.syncs != 2 { // once while creating, once before the turn
		t.Fatalf("syncs = %d, want 2", api.syncs)
	}

	rec = do(t, h, http.MethodPost, "/workspaces/"+ws.Name+"/pull-request", `{"title":"Improve README","draft":true}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("pull request status = %d: %s", rec.Code, rec.Body)
	}
	var pub github.Published
	_ = json.Unmarshal(rec.Body.Bytes(), &pub)
	if pub.URL != "https://github.com/octo/widgets/pull/7" || pub.Number != 7 || !pub.Created ||
		pub.Branch != ws.Branch || pub.Commit != testCommitSHA {
		t.Fatalf("unexpected result: %s", rec.Body)
	}
	if pr := api.pulls[0]; pr["head"] != ws.Branch || pr["base"] != "main" || pr["draft"] != true || pr["title"] != "Improve README" {
		t.Fatalf("unexpected pull request: %v", pr)
	}

	// Publishes refuse to push the Claude token, and use the GitHub token.
	if p := api.publishes[0]; p.Title != "Improve README" || !p.Draft || len(p.Secrets) != 1 || p.Secrets[0] != testClaudeToken {
		t.Fatalf("unexpected publish options: %+v", p)
	}
	if api.pubTokens[0].Reveal() != testGitHubToken {
		t.Fatal("publish did not use the GitHub token")
	}

	// Again: the same pull request is updated.
	rec = do(t, h, http.MethodPost, "/workspaces/"+ws.Name+"/pull-request", `{}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"created":false`) {
		t.Fatalf("second pull request status = %d: %s", rec.Code, rec.Body)
	}
	if p := api.publishes[1]; !strings.HasPrefix(p.Title, "Changes from Mosso workspace ") {
		t.Fatalf("default title = %q", p.Title)
	}

	rec = do(t, h, http.MethodGet, "/workspaces/"+ws.Name, "")
	_ = json.Unmarshal(rec.Body.Bytes(), &ws)
	if ws.PullRequest == nil || ws.PullRequest.Number != 7 {
		t.Fatalf("workspace does not record the pull request: %s", rec.Body)
	}
	if rec := do(t, h, http.MethodGet, "/workspaces", ""); !strings.Contains(rec.Body.String(), ws.Name) {
		t.Fatalf("list missing workspace: %s", rec.Body)
	}

	// The GitHub token never reaches the sandbox for a public repository.
	for _, c := range fake.commands() {
		if b, _ := json.Marshal(c); strings.Contains(string(b), testGitHubToken) {
			t.Fatalf("GitHub token sent into the sandbox: %s", b)
		}
	}
	if strings.Contains(rec.Body.String(), testGitHubToken) {
		t.Fatal("response leaks the GitHub token")
	}

	if rec := do(t, h, http.MethodDelete, "/workspaces/"+ws.Name, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("delete status = %d", rec.Code)
	}
	if len(fake.deleted) != 1 || fake.deleted[0] != ws.Name {
		t.Fatalf("deleted = %v", fake.deleted)
	}
	// The workspace stays, as history; its sandbox is no longer tracked.
	if rec := do(t, h, http.MethodGet, "/workspaces", ""); !strings.Contains(rec.Body.String(), `"status":"terminated"`) {
		t.Fatalf("terminated workspace not kept as history: %s", rec.Body)
	}
	if rec := do(t, h, http.MethodGet, "/sandboxes", ""); !strings.Contains(rec.Body.String(), `"sandboxes":[]`) {
		t.Fatalf("sandbox still tracked: %s", rec.Body)
	}
}

func TestWorkspacePrivateRepoSendsTokenOnlyToClone(t *testing.T) {
	srv, fake := newTestServer(t)
	withToken(srv, testClaudeToken, nil)
	withGitHub(t, srv, &fakeGitHubAPI{private: true})
	fake.stdoutFor = fakeRepoSandbox()
	h := srv.Handler()

	rec := do(t, h, http.MethodPost, "/workspaces", `{"repo":"octo/widgets","base":"main"}`)
	if rec.Code != http.StatusCreated || strings.Contains(rec.Body.String(), testGitHubToken) {
		t.Fatalf("create status = %d: %s", rec.Code, rec.Body)
	}
	var ws testWorkspace
	_ = json.Unmarshal(rec.Body.Bytes(), &ws)
	do(t, h, http.MethodPost, "/workspaces/"+ws.Name+"/claude/messages", `{"prompt":"hi"}`)
	do(t, h, http.MethodPost, "/workspaces/"+ws.Name+"/pull-request", `{"title":"t"}`)

	for i, c := range fake.commands() {
		env, _ := c["env"].(map[string]any)
		args, _ := json.Marshal(c["args"])
		if strings.Contains(string(args), testGitHubToken) {
			t.Fatalf("command %d has the token in its arguments", i)
		}
		hasToken := false
		for _, v := range env {
			hasToken = hasToken || v == testGitHubToken
		}
		if isClone := strings.Contains(string(args), "clone --quiet"); hasToken != isClone {
			t.Fatalf("command %d (clone=%t) has token=%t; only the clone may", i, isClone, hasToken)
		}
	}
}

func TestWorkspacePullRequestWithoutChanges(t *testing.T) {
	srv, fake := newTestServer(t)
	api := &fakeGitHubAPI{}
	withGitHub(t, srv, api)
	api.noChanges = true
	fake.stdoutFor = fakeRepoSandbox()
	h := srv.Handler()
	var ws testWorkspace
	_ = json.Unmarshal(do(t, h, http.MethodPost, "/workspaces", `{"repo":"octo/widgets"}`).Body.Bytes(), &ws)

	rec := do(t, h, http.MethodPost, "/workspaces/"+ws.Name+"/pull-request", `{"title":"Nothing"}`)
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "no changes") {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	if len(api.pulls) != 0 {
		t.Fatal("nothing should be opened")
	}
}

func TestWorkspaceCloneFailureDestroysSandbox(t *testing.T) {
	srv, fake := newTestServer(t)
	withGitHub(t, srv, &fakeGitHubAPI{})
	fake.stdoutFor = fakeRepoSandbox()
	fake.exitFor = func(map[string]any) int { return 128 }
	h := srv.Handler()

	rec := do(t, h, http.MethodPost, "/workspaces", `{"repo":"octo/widgets"}`)
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "exit code 128") {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	if len(fake.created) != 1 || len(fake.deleted) != 1 || fake.deleted[0] != fake.created[0] {
		t.Fatalf("created=%v deleted=%v, want the sandbox destroyed", fake.created, fake.deleted)
	}
	if rec := do(t, h, http.MethodGet, "/sandboxes", ""); !strings.Contains(rec.Body.String(), `"sandboxes":[]`) {
		t.Fatalf("sandbox still tracked: %s", rec.Body)
	}
}

func TestWorkspaceValidation(t *testing.T) {
	srv, fake := newTestServer(t)
	withGitHub(t, srv, &fakeGitHubAPI{})
	h := srv.Handler()
	for name, tc := range map[string]struct {
		method, path, body string
		want               int
	}{
		"bad json":        {"POST", "/workspaces", `{`, http.StatusBadRequest},
		"no repo":         {"POST", "/workspaces", `{}`, http.StatusBadRequest},
		"bad repo":        {"POST", "/workspaces", `{"repo":"https://github.com/octo/widgets"}`, http.StatusBadRequest},
		"bad base":        {"POST", "/workspaces", `{"repo":"octo/widgets","base":"--upload-pack=x"}`, http.StatusBadRequest},
		"bad timeout":     {"POST", "/workspaces", `{"repo":"octo/widgets","timeout_seconds":99999}`, http.StatusBadRequest},
		"unknown repo":    {"POST", "/workspaces", `{"repo":"octo/missing"}`, http.StatusNotFound},
		"unknown message": {"POST", "/workspaces/nope/claude/messages", `{"prompt":"hi"}`, http.StatusNotFound},
		"unknown pr":      {"POST", "/workspaces/nope/pull-request", `{}`, http.StatusNotFound},
		"unknown get":     {"GET", "/workspaces/nope", ``, http.StatusNotFound},
		"unknown sandbox": {"DELETE", "/workspaces/nope", ``, http.StatusNotFound},
	} {
		if rec := do(t, h, tc.method, tc.path, tc.body); rec.Code != tc.want {
			t.Errorf("%s: status = %d, want %d: %s", name, rec.Code, tc.want, rec.Body)
		}
	}
	if len(fake.created) != 0 {
		t.Fatalf("invalid requests created %d sandboxes", len(fake.created))
	}
}

func TestWorkspaceWithoutGitHubToken(t *testing.T) {
	srv, fake := newTestServer(t)
	srv.githubClient = func(context.Context) (*github.Client, string, error) { return nil, "", github.ErrNoToken }
	rec := do(t, srv.Handler(), http.MethodPost, "/workspaces", `{"repo":"octo/widgets"}`)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "mosso auth github") {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	if len(fake.created) != 0 {
		t.Fatal("no sandbox should be created without a GitHub token")
	}
}

func TestGitHubAuthStatus(t *testing.T) {
	srv, _ := newTestServer(t)
	withGitHub(t, srv, &fakeGitHubAPI{})
	rec := do(t, srv.Handler(), http.MethodGet, "/github/auth", "")
	body, _ := io.ReadAll(rec.Body)
	if rec.Code != http.StatusOK || strings.Contains(string(body), testGitHubToken) ||
		!strings.Contains(string(body), `"configured":true`) || !strings.Contains(string(body), `"login":"octo"`) {
		t.Fatalf("status = %d: %s", rec.Code, body)
	}

	srv.githubClient = func(context.Context) (*github.Client, string, error) { return nil, "", github.ErrNoToken }
	rec = do(t, srv.Handler(), http.MethodGet, "/github/auth", "")
	if !strings.Contains(rec.Body.String(), `"configured":false`) {
		t.Fatalf("unexpected body: %s", rec.Body)
	}
}

// TestCreateWorkspaceWithFirstMessage: a prompt given with the workspace
// is in the chat from the start and Claude runs it, with the workspace's
// model, as soon as the workspace is ready; the chat shows it once.
func TestCreateWorkspaceWithFirstMessage(t *testing.T) {
	srv, fake := newTestServer(t)
	withToken(srv, testClaudeToken, nil)
	withGitHub(t, srv, &fakeGitHubAPI{})
	fake.stdoutFor = fakeRepoSandbox()
	h := srv.Handler()

	ws := createWorkspaceModel(t, h, `{"repo":"octo/widgets","model":"claude-sonnet-5-5","prompt":"fix the flaky test"}`)
	waitFor(t, func() bool { return getWorkspace(t, h, ws.Name).Status == "ready" && fake.claude.count() == 1 })
	if task := fake.claude.last(); task.Text != "fix the flaky test" || task.Model != "claude-sonnet-5-5" || task.Dir != ws.Dir || task.SessionID != "" {
		t.Fatalf("first turn = %+v", task)
	}
	srv.mu.Lock()
	entries := append([]chatEntry(nil), srv.workspaces[ws.Name].chat.entries...)
	srv.mu.Unlock()
	if got := entryTypes(entries); !strings.HasPrefix(got, "user ") || strings.Count(got, "user") != 1 || !strings.HasSuffix(got, " result") {
		t.Fatalf("chat = %s", got)
	}
	if entries[0].Text != "fix the flaky test" || entries[0].Seq == 0 {
		t.Fatalf("first entry = %+v", entries[0])
	}
	// The conversation continues from the first message's session.
	if rec := do(t, h, http.MethodPost, "/workspaces/"+ws.Name+"/chat", `{"prompt":"and then?"}`); rec.Code != http.StatusAccepted {
		t.Fatalf("follow-up status = %d: %s", rec.Code, rec.Body)
	}
	waitFor(t, func() bool { return fake.claude.count() == 2 })
	if task := fake.claude.last(); task.SessionID != testSessionID || task.Model != "claude-sonnet-5-5" {
		t.Fatalf("follow-up = %+v", task)
	}
}

func TestCreateWorkspaceFirstMessageValidation(t *testing.T) {
	srv, fake := newTestServer(t)
	withToken(srv, "", claude.ErrNoToken)
	withGitHub(t, srv, &fakeGitHubAPI{})
	fake.stdoutFor = fakeRepoSandbox()
	h := srv.Handler()
	// Without a Claude token, a first message fails before a sandbox is made.
	if rec := do(t, h, http.MethodPost, "/workspaces", `{"repo":"octo/widgets","prompt":"hi"}`); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("no token: status = %d: %s", rec.Code, rec.Body)
	}
	long, _ := json.Marshal(map[string]string{"repo": "octo/widgets", "prompt": strings.Repeat("x", claude.MaxPromptBytes)})
	if rec := do(t, h, http.MethodPost, "/workspaces", string(long)); rec.Code != http.StatusBadRequest {
		t.Fatalf("long prompt: status = %d: %s", rec.Code, rec.Body)
	}
	fake.mu.Lock()
	created := len(fake.created)
	fake.mu.Unlock()
	if created != 0 {
		t.Fatalf("created %d sandboxes for rejected requests", created)
	}
	// Without a prompt, no Claude token is needed to create a workspace.
	if ws := createWorkspaceModel(t, h, `{"repo":"octo/widgets","prompt":"  "}`); fake.claude.count() != 0 || ws.Name == "" {
		t.Fatalf("a blank prompt ran Claude")
	}
}

// commands returns the commands run so far. The workspace's follower runs
// commands in the background, so read them under the lock.
func (f *fakeVercel) commands() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.cmds...)
}
