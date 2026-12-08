package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/riggleg/mosso/internal/github"
	"github.com/riggleg/mosso/internal/worker"
)

// Agent-controlled GitHub operations (docs/agent-github.md). Claude calls
// Mosso's tools through the worker's MCP server; each call is a tool_call
// event in the worker's log. The follower that applies the workspace's
// events, or its reconnect, finds the call; Mosso claims it from that same
// sandbox's worker, runs it here, for that workspace only, with the
// GitHub token, and answers. Which workspace a call acts for is decided by
// which sandbox it came from, never by its arguments: the arguments only
// name branches and pull requests, and are checked against the workspace.

const (
	// toolTimeout bounds running one tool call on the server.
	toolTimeout = publishTimeout
	// maxPRBodyBytes bounds a pull request description the agent sets, and
	// the part of one returned to it.
	maxPRBodyBytes = 64 << 10
	maxPRBodyShown = 16 << 10
	// maxAnswerBytes keeps an answer within what one command environment
	// variable carries to the worker.
	maxAnswerBytes = 100 << 10
	// approvalTimeout is how long a push waits for the user to approve it
	// (see awaitApproval). With a push before and after, it stays within
	// the 20 minutes the worker holds a claimed call (callBudget).
	approvalTimeout = 8 * time.Minute
	callBudget      = 2*toolTimeout + approvalTimeout + time.Minute
)

func init() {
	if callBudget >= worker.DefaultCallTimeout {
		panic("server: a tool call may outlast the worker's call timeout")
	}
}

var callIDPattern = regexp.MustCompile(`^call_[0-9a-f]{16}$`)

// pullRequestRecord is a pull request of the workspace, as Mosso last saw
// it: opened by the user with Create PR, or by the agent.
type pullRequestRecord struct {
	Number int    `json:"number"`
	URL    string `json:"url"`
	Head   string `json:"head"`
	Base   string `json:"base"`
	Title  string `json:"title,omitempty"`
	Draft  bool   `json:"draft,omitempty"`
	// By is "agent" or "user".
	By string `json:"by,omitempty"`
}

// githubAction is a GitHub operation the agent had Mosso run, shown in the
// chat as a "github" entry: what changed on GitHub, or why it failed.
type githubAction struct {
	Tool        string             `json:"tool"`
	Text        string             `json:"text"`
	Error       string             `json:"error,omitempty"`
	Branch      string             `json:"branch,omitempty"`
	Commit      string             `json:"commit,omitempty"`
	PullRequest *pullRequestRecord `json:"pull_request,omitempty"`
	// Retry is set on a push that failed only because the user did not
	// answer its approval request in time: what to ask Claude to push
	// again (the chat's "Request again").
	Retry *pushRetry `json:"retry,omitempty"`
}

// pushRetry is the push of an approval request that expired.
type pushRetry struct {
	Branch string `json:"branch"`
	Source string `json:"source"`
	Force  bool   `json:"force,omitempty"`
}

// approvalExpired is the error of a push whose approval request the user
// did not answer in time.
type approvalExpired struct {
	retry   pushRetry
	timeout time.Duration
}

func (e *approvalExpired) Error() string {
	return fmt.Sprintf("the user did not answer Mosso's request to approve the push to %s within %s, so nothing was pushed. Your commits are safe in the sandbox: finish your turn and say in your reply that the push waits for their approval; they can ask you to push again", e.retry.Branch, e.timeout)
}

// pushApproval is a push the agent asked for that waits for the user's
// decision: it replaces a branch's history, or updates a branch that is not
// the workspace's own. It is part of the workspace's snapshot while it
// waits, so the chat shows it with Approve and Deny, and is not saved: a
// Mosso that restarts has dropped the call it belonged to.
type pushApproval struct {
	ID string `json:"id"`
	github.PushRequest
	// Source is what the agent pushes from: HEAD or a local branch.
	Source string `json:"source"`
	// Base says the branch is the workspace's base branch.
	Base      bool      `json:"base,omitempty"`
	ExpiresAt time.Time `json:"expires_at"`
	// decide receives the user's answer, once.
	decide chan bool
}

// awaitApproval shows the user a push that needs their approval and waits
// for the answer. It returns nil once they approve; otherwise an error for
// the agent saying nothing was pushed.
func (s *Server) awaitApproval(ctx context.Context, e toolEnv, req github.PushRequest, source string, force bool) error {
	var b [8]byte
	_, _ = rand.Read(b[:])
	a := &pushApproval{
		ID: "ap_" + hex.EncodeToString(b[:]), PushRequest: req, Source: source, Base: req.Branch == e.base,
		ExpiresAt: time.Now().Add(s.approvalTimeout).UTC(), decide: make(chan bool, 1),
	}
	s.mu.Lock()
	e.ws.Approval = a
	e.ws.chat.notify()
	s.mu.Unlock()
	log.Printf("workspace %s: waiting for the user to approve a push to %s", e.ws.Name, req.Branch)

	timer := time.NewTimer(s.approvalTimeout)
	defer timer.Stop()
	approved, answered := false, false
	select {
	case approved = <-a.decide:
		answered = true
	case <-timer.C:
	case <-ctx.Done():
	}
	s.mu.Lock()
	if !answered {
		// An answer that arrived just as the wait ended still counts.
		select {
		case approved = <-a.decide:
			answered = true
		default:
		}
	}
	if e.ws.Approval == a {
		e.ws.Approval = nil
		e.ws.chat.notify()
	}
	s.mu.Unlock()
	switch {
	case approved:
		return nil
	case answered:
		return fmt.Errorf("the user did not approve the push to %s in Mosso, so nothing was pushed. Do not push it again or another way (to another branch, say) unless the user asks; say in your reply that the push was not approved", req.Branch)
	case ctx.Err() != nil:
		return fmt.Errorf("Mosso stopped before the user answered its request to approve the push to %s, so nothing was pushed", req.Branch)
	}
	return &approvalExpired{retry: pushRetry{Branch: req.Branch, Source: source, Force: force}, timeout: s.approvalTimeout}
}

// resolveApprovalLocked answers the workspace's waiting approval, if it is
// the one called id ("" for whichever waits), and reports whether it did.
// Call with s.mu held.
func (s *Server) resolveApprovalLocked(ws *workspace, id string, approve bool) bool {
	a := ws.Approval
	if a == nil || (id != "" && a.ID != id) {
		return false
	}
	ws.Approval = nil
	a.decide <- approve // buffered, and sent once: the approval is gone now
	ws.chat.notify()
	return true
}

// decideApproval is the user's answer to a push waiting for approval
// (POST /workspaces/{name}/approvals/{id} with {"approve": true|false}).
func (s *Server) decideApproval(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Approve *bool `json:"approve"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || req.Approve == nil {
		writeError(w, http.StatusBadRequest, `the body must be {"approve": true} or {"approve": false}`)
		return
	}
	s.mu.Lock()
	ws, ok := s.workspaces[r.PathValue("name")]
	if !ok {
		s.mu.Unlock()
		writeError(w, http.StatusNotFound, "unknown workspace")
		return
	}
	if !s.resolveApprovalLocked(ws, r.PathValue("id"), *req.Approve) {
		s.mu.Unlock()
		writeError(w, http.StatusNotFound, "no such push is waiting for approval: it was answered already, or Claude stopped waiting")
		return
	}
	log.Printf("workspace %s: the user answered a push approval: approve=%t", ws.Name, *req.Approve)
	snapshot := s.snapshotLocked(ws)
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, snapshot)
}

// recordPullRequestLocked adds or updates one of the workspace's pull
// requests. The one from the working branch into the base branch is also
// the workspace's PullRequest, which Create PR / Update PR publishes to.
// Call with s.mu held.
func recordPullRequestLocked(ws *workspace, pr pullRequestRecord) {
	i := slices.IndexFunc(ws.PullRequests, func(p pullRequestRecord) bool { return p.Number == pr.Number })
	if i < 0 {
		ws.PullRequests = append(ws.PullRequests, pr)
	} else {
		if pr.By == "" {
			pr.By = ws.PullRequests[i].By
		}
		ws.PullRequests[i] = pr
	}
	if pr.Head == ws.Branch && pr.Base == ws.Base {
		ws.PullRequest = &github.PullRequest{Number: pr.Number, URL: pr.URL}
	}
}

// claimLocked records that the workspace created branch on GitHub, so it is
// one of its own from now on (see workspace.owned). Call with s.mu held.
func claimLocked(ws *workspace, branch string) {
	if !slices.Contains(ws.owned, branch) {
		ws.owned = append(ws.owned, branch)
	}
}

// trackBranchLocked remembers a branch the workspace's mirror keeps in
// sync besides the base and working branch. Call with s.mu held.
func trackBranchLocked(ws *workspace, branch string) {
	if branch != ws.Base && branch != ws.Branch && !slices.Contains(ws.branches, branch) {
		ws.branches = append(ws.branches, branch)
	}
}

// handleToolCall runs a tool call from the workspace's sandbox, once: it
// claims the call from the worker (which refuses if it is not waiting, for
// example because it was already run or withdrawn), runs it and answers.
func (s *Server) handleToolCall(ws *workspace, id string) {
	if !callIDPattern.MatchString(id) {
		return
	}
	s.mu.Lock()
	if ws.toolCalls == nil {
		ws.toolCalls = map[string]bool{}
	}
	if ws.toolCalls[id] || ws.sandboxState != sandboxRunning || s.closed {
		s.mu.Unlock()
		return
	}
	ws.toolCalls[id] = true
	if ws.toolSem == nil {
		ws.toolSem = make(chan struct{}, 1)
	}
	session, sem := ws.Sandbox.SessionID, ws.toolSem
	// Shutdown waits for calls in progress, so what they changed on
	// GitHub is saved.
	s.tools.Add(1)
	s.mu.Unlock()
	defer s.tools.Done()
	defer func() {
		s.mu.Lock()
		delete(ws.toolCalls, id)
		s.mu.Unlock()
	}()

	ctx, cancel := context.WithTimeout(s.ctx, callBudget)
	defer cancel()
	// The answer goes back even while Mosso shuts down, so Claude is not
	// left waiting.
	answer := func(ans worker.CallAnswer) {
		actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		for attempt := 0; ; attempt++ {
			res, err := s.workerCall(actx, session, http.MethodPost, "/tools/calls/"+id+"/result", ans)
			if err == nil && (res.Status == http.StatusNoContent || res.Status == http.StatusConflict) {
				return
			}
			if attempt == 2 || actx.Err() != nil {
				log.Printf("workspace %s: answer tool call %s: %v (HTTP %d)", ws.Name, id, err, res.Status)
				return
			}
			select {
			case <-actx.Done():
			case <-time.After(time.Duration(attempt+1) * time.Second):
			}
		}
	}
	res, err := s.workerCall(ctx, session, http.MethodPost, "/tools/calls/"+id+"/start", nil)
	if err != nil {
		// The worker may have marked the call claimed without Mosso
		// hearing back; then only an answer frees Claude. If it did not,
		// the answer is refused and the call stays waiting.
		log.Printf("workspace %s: claim tool call %s: %v", ws.Name, id, err)
		answer(worker.CallAnswer{Error: "Mosso could not pick up this call (" + err.Error() + "), so nothing was done; try again"})
		return
	}
	if res.Status != http.StatusOK {
		return // not waiting: run, withdrawn or answered already
	}
	var call worker.ToolCall
	if err := json.Unmarshal(res.Body, &call); err != nil || call.ID != id {
		log.Printf("workspace %s: tool call %s: unexpected answer from the worker", ws.Name, id)
		answer(worker.CallAnswer{Error: "Mosso could not read this call from the sandbox, so nothing was done"})
		return
	}
	// One call at a time per workspace, so what they record (such as the
	// pushed commit) lands in the order they ran.
	select {
	case sem <- struct{}{}:
	case <-ctx.Done():
		answer(worker.CallAnswer{Error: "Mosso stopped before running this call, so nothing was done"})
		return
	}
	result, err := s.runTool(ctx, ws, call)
	<-sem
	ans := worker.CallAnswer{}
	if err == nil {
		ans.Result, err = json.Marshal(result)
		if err == nil && len(ans.Result) > maxAnswerBytes {
			err = errors.New("the result is too large to return; narrow the request")
		}
	}
	if err != nil {
		ans.Result, ans.Error = nil, err.Error()
		log.Printf("workspace %s: %s: %v", ws.Name, call.Name, err)
	} else {
		log.Printf("workspace %s: %s done", ws.Name, call.Name)
	}
	answer(ans)
}

// toolEnv is what a tool call needs from its workspace.
type toolEnv struct {
	ws     *workspace
	repo   string
	base   string
	branch string
	// owned is the workspace's owned branches when the call started.
	// They only grow during a call, except that a rename (which needs
	// none under the old name) changes which of them count, so a stale
	// copy can only ask for approval a push did not need.
	owned   []string
	git     *github.Mirror
	gh      *github.Client
	secrets []string
}

// timedOut adds, to the error of an operation that ctx cut short, that its
// outcome may be unknown.
func timedOut(ctx context.Context, err error) error {
	if err != nil && ctx.Err() != nil {
		err = fmt.Errorf("%w (Mosso stopped waiting after %s; the outcome may be unknown: check with %s before trying again)", err, toolTimeout, worker.ToolListPRs)
	}
	return err
}

// runTool runs one tool call for the workspace and returns its result.
// Errors are for the agent: they say what to do about them. Each operation
// gets toolTimeout; whole is the call's whole budget, which a push that
// waits for the user's approval needs.
func (s *Server) runTool(whole context.Context, ws *workspace, call worker.ToolCall) (any, error) {
	ctx, cancel := context.WithTimeout(whole, toolTimeout)
	defer cancel()
	tool, ok := worker.FindTool(call.Name)
	if !ok {
		return nil, fmt.Errorf("unknown tool %q", call.Name)
	}
	// An integration's tool: its provider runs it, for the workspace the
	// call was claimed from (never one the arguments name), and gets the
	// account's credential only through Authorize. It needs no GitHub.
	if p := s.toolProviders[call.Name]; p != nil {
		result, err := p.CallTool(ctx, ws.Name, call.Name, call.Arguments)
		if err != nil && ctx.Err() != nil {
			err = fmt.Errorf("%w (Mosso stopped waiting after %s; if this was a change, read the file back before trying again)", err, toolTimeout)
		}
		return result, err
	}
	s.mu.Lock()
	env := toolEnv{ws: ws, repo: ws.Repo, base: ws.Base, branch: ws.Branch, owned: slices.Clone(ws.owned), git: ws.git}
	if env.git != nil {
		// The mirror's working branch is the one pushes go to.
		env.branch = env.git.Options().Branch
	}
	s.mu.Unlock()
	if env.git == nil {
		return nil, errors.New("this workspace has no GitHub checkout set up in Mosso")
	}
	gh, _, err := s.githubClient(ctx)
	if errors.Is(err, github.ErrNoToken) {
		return nil, errors.New("GitHub is not connected in Mosso, so nothing was done: ask the user to connect GitHub in the Mosso web UI")
	}
	if err != nil {
		return nil, fmt.Errorf("Mosso could not load its GitHub token: %w", err)
	}
	env.gh = gh
	if tok, _, err := s.claudeToken(ctx); err == nil {
		env.secrets = append(env.secrets, tok.Reveal())
	}

	var result any
	var action *githubAction
	switch call.Name {
	case worker.ToolPush:
		var a worker.PushArgs
		if err = decodeArgs(call, &a); err == nil {
			// It bounds its own steps.
			result, action, err = s.toolPush(whole, env, a)
		}
	case worker.ToolCreatePR:
		var a worker.CreatePRArgs
		if err = decodeArgs(call, &a); err == nil {
			result, action, err = s.toolCreatePR(ctx, env, a)
		}
	case worker.ToolListPRs:
		var a worker.ListPRsArgs
		if err = decodeArgs(call, &a); err == nil {
			result, err = s.toolListPRs(ctx, env, a)
		}
	case worker.ToolGetPR:
		var a worker.GetPRArgs
		if err = decodeArgs(call, &a); err == nil {
			result, err = s.toolGetPR(ctx, env, a)
		}
	case worker.ToolUpdatePR:
		var a worker.UpdatePRArgs
		if err = decodeArgs(call, &a); err == nil {
			result, action, err = s.toolUpdatePR(ctx, env, a)
		}
	case worker.ToolChecks:
		var a worker.ChecksArgs
		if err = decodeArgs(call, &a); err == nil {
			result, err = s.toolChecks(ctx, env, a)
		}
	case worker.ToolFetch:
		var a worker.FetchArgs
		if err = decodeArgs(call, &a); err == nil {
			result, err = s.toolFetch(ctx, env, a)
		}
	case worker.ToolNameWorkspace:
		var a worker.NameWorkspaceArgs
		if err = decodeArgs(call, &a); err == nil {
			result, action, err = s.toolNameWorkspace(ctx, env, a)
		}
	}
	if call.Name != worker.ToolPush {
		err = timedOut(ctx, err)
	}
	// Changes to GitHub, and failures to make them, show in the chat.
	if tool.Writes {
		if err != nil {
			action = &githubAction{Tool: call.Name, Text: toolLabel(call.Name) + " failed", Error: err.Error()}
			var expired *approvalExpired
			if errors.As(err, &expired) {
				// Not a failure to explain to the user in the agent's
				// words: they can have Claude ask again.
				action.Text = "The push to " + expired.retry.Branch + " was not approved in time"
				action.Error = "Nothing was pushed. Claude's commits are still in the sandbox."
				action.Branch, action.Retry = expired.retry.Branch, &expired.retry
			}
		}
		if action != nil {
			action.Tool = call.Name
			s.addEntry(ws.chat, chatEntry{Type: "github", GitHub: action})
		}
	}
	return result, err
}

// toolLabel is how the chat names a tool.
func toolLabel(name string) string {
	switch name {
	case worker.ToolPush:
		return "Push"
	case worker.ToolCreatePR:
		return "Creating a pull request"
	case worker.ToolUpdatePR:
		return "Updating a pull request"
	case worker.ToolNameWorkspace:
		return "Naming the workspace"
	}
	return name
}

// decodeArgs decodes a call's arguments strictly, so a misspelled field is
// an error rather than ignored.
func decodeArgs(call worker.ToolCall, v any) error {
	dec := json.NewDecoder(strings.NewReader(string(call.Arguments)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("invalid arguments for %s: %v", call.Name, err)
	}
	return nil
}

// owns reports whether branch is one of the workspace's own on GitHub:
// named as one of its branches, and created by it.
func (e toolEnv) owns(branch string) bool {
	return github.OwnBranch(e.branch, branch) && slices.Contains(e.owned, branch)
}

// ownPR reports whether a pull request is one of the workspace's: from one
// of its own branches, in its repository. A branch named as the
// workspace's that someone else created does not count.
func (e toolEnv) ownPR(pr *github.PullRequestInfo) error {
	if strings.EqualFold(pr.HeadRepo, e.repo) && e.owns(pr.Head) {
		return nil
	}
	return fmt.Errorf("pull request #%d is not one of this workspace's pull requests (its head is %s): Mosso only lets you read and change pull requests from branches this workspace created (%s and %s-<suffix>, pushed with %s)", pr.Number, pr.Head, e.branch, e.branch, worker.ToolPush)
}

func (e toolEnv) branchURL(branch string) string {
	return "https://github.com/" + e.repo + "/tree/" + branch
}

func (s *Server) toolPush(ctx context.Context, e toolEnv, a worker.PushArgs) (any, *githubAction, error) {
	if a.Branch == "" {
		a.Branch = e.branch
	}
	if a.Source == "" {
		a.Source = "HEAD"
	}
	opts := github.PushOptions{Branch: a.Branch, Source: a.Source, Force: a.Force, Secrets: e.secrets, Owned: e.owned}
	push := func() (*github.Pushed, error) {
		pctx, cancel := context.WithTimeout(ctx, toolTimeout)
		defer cancel()
		p, err := s.gitPush(e.git, pctx, e.gh.Token(), opts)
		return p, timedOut(pctx, err)
	}
	p, err := push()
	// Replacing history, or updating a branch that is not the workspace's
	// own, is the user's decision: nothing was pushed yet.
	var need *github.ErrApprovalRequired
	if errors.As(err, &need) {
		if err := s.awaitApproval(ctx, e, need.Request, a.Source, a.Force); err != nil {
			return nil, nil, err
		}
		opts.Approved = &need.Request
		if p, err = push(); errors.As(err, &need) {
			err = fmt.Errorf("%s or the commit to push changed after the user approved the push, so nothing was pushed: push again, and the user is asked again", a.Branch)
		}
	}
	if err != nil {
		return nil, nil, err
	}
	s.mu.Lock()
	trackBranchLocked(e.ws, p.Branch)
	if p.Created {
		claimLocked(e.ws, p.Branch)
	}
	if p.Branch == e.branch && p.Updated {
		e.ws.pushed = p.Commit
	}
	var prs []pullRequestRecord
	for _, pr := range e.ws.PullRequests {
		if pr.Head == p.Branch {
			prs = append(prs, pr)
		}
	}
	s.persistLocked(e.ws)
	s.mu.Unlock()
	out := map[string]any{
		"branch": p.Branch, "commit": p.Commit, "updated": p.Updated, "url": e.branchURL(p.Branch),
	}
	if p.Previous != "" {
		out["previous"] = p.Previous
	}
	if p.Forced {
		out["forced"] = true
	}
	if opts.Approved != nil {
		out["approved_by_user"] = true
	}
	if p.Dirty {
		out["note"] = "The sandbox has uncommitted changes; they were not pushed. Commit them and push again if they belong in this branch."
	}
	if len(prs) > 0 {
		out["pull_requests"] = prs
	}
	text := fmt.Sprintf("Pushed %s to %s", short(p.Commit), p.Branch)
	switch {
	case p.Forced:
		text = fmt.Sprintf("Force-pushed %s to %s, replacing %s (you approved)", short(p.Commit), p.Branch, short(p.Previous))
	case opts.Approved != nil && p.Updated:
		text += " (you approved)"
	}
	if !p.Updated {
		text = fmt.Sprintf("%s is already at %s on GitHub; nothing to push", p.Branch, short(p.Commit))
	}
	return out, &githubAction{Text: text, Branch: p.Branch, Commit: p.Commit}, nil
}

func (s *Server) toolCreatePR(ctx context.Context, e toolEnv, a worker.CreatePRArgs) (any, *githubAction, error) {
	a.Title = strings.TrimSpace(a.Title)
	if a.Head == "" {
		a.Head = e.branch
	}
	if a.Base == "" {
		a.Base = e.base
	}
	switch {
	case a.Title == "":
		return nil, nil, errors.New("title is required")
	case len(a.Title) > 256:
		return nil, nil, errors.New("title must be at most 256 bytes")
	case len(a.Body) > maxPRBodyBytes:
		return nil, nil, fmt.Errorf("body must be at most %d bytes", maxPRBodyBytes)
	case !github.OwnBranch(e.branch, a.Head):
		return nil, nil, fmt.Errorf("head must be one of this workspace's branches: %s, or %s-<suffix> pushed with %s; not %q", e.branch, e.branch, worker.ToolPush, a.Head)
	case !github.ValidBranch(a.Base):
		return nil, nil, fmt.Errorf("base %q is not a branch name Mosso accepts", a.Base)
	case strings.HasPrefix(a.Base, github.BranchPrefix):
		return nil, nil, fmt.Errorf("base must be one of the repository's own branches (such as %s), not a Mosso working branch", e.base)
	}
	// Fetching both checks they exist on GitHub, and gives the sandbox
	// origin/<base> from now on.
	heads, err := s.gitFetch(e.git, ctx, e.gh.Token(), a.Base, a.Head)
	if err != nil {
		return nil, nil, err
	}
	switch {
	case heads[a.Base] == "":
		return nil, nil, fmt.Errorf("the base branch %s does not exist in %s", a.Base, e.repo)
	case heads[a.Head] == "":
		return nil, nil, fmt.Errorf("%s is not on GitHub yet: push it first with %s", a.Head, worker.ToolPush)
	case !e.owns(a.Head):
		return nil, nil, fmt.Errorf("%s exists on GitHub, but this workspace did not create it (someone else did), so it is not one of this workspace's branches: push your work to a new %s-<suffix> branch and open the pull request from that, or ask the user", a.Head, e.branch)
	}
	pr, created, err := e.gh.OpenPullRequest(ctx, e.repo, github.NewPullRequest{Title: a.Title, Body: a.Body, Head: a.Head, Base: a.Base, Draft: a.Draft})
	if err != nil {
		return nil, nil, err
	}
	rec := pullRequestRecord{Number: pr.Number, URL: pr.URL, Head: a.Head, Base: a.Base, Title: a.Title, Draft: a.Draft, By: "agent"}
	s.mu.Lock()
	trackBranchLocked(e.ws, a.Base)
	trackBranchLocked(e.ws, a.Head)
	if !created {
		// An existing pull request: keep what Mosso knew of it.
		if i := slices.IndexFunc(e.ws.PullRequests, func(p pullRequestRecord) bool { return p.Number == pr.Number }); i >= 0 {
			rec = e.ws.PullRequests[i]
		} else {
			// Opened outside Mosso: its title and draft status are not
			// known here.
			rec.Title, rec.Draft, rec.By = "", false, ""
		}
	}
	recordPullRequestLocked(e.ws, rec)
	e.ws.chat.err = ""
	s.persistLocked(e.ws)
	s.mu.Unlock()
	text := fmt.Sprintf("Opened pull request #%d: %s → %s", pr.Number, a.Head, a.Base)
	if !created {
		text = fmt.Sprintf("Pull request #%d (%s → %s) was already open", pr.Number, a.Head, a.Base)
	}
	out := map[string]any{"number": pr.Number, "url": pr.URL, "head": a.Head, "base": a.Base, "created": created}
	return out, &githubAction{Text: text, Branch: a.Head, PullRequest: &rec}, nil
}

// prSummary is a pull request as the tools return it.
func prSummary(pr *github.PullRequestInfo, withBody bool) map[string]any {
	state := pr.State
	if pr.Merged {
		state = "merged"
	}
	out := map[string]any{
		"number": pr.Number, "url": pr.URL, "title": pr.Title, "state": state, "draft": pr.Draft,
		"head": pr.Head, "base": pr.Base, "head_sha": pr.HeadSHA,
	}
	if withBody {
		body := pr.Body
		if len(body) > maxPRBodyShown {
			cut := maxPRBodyShown
			for cut > 0 && !utf8.RuneStart(body[cut]) {
				cut--
			}
			body = body[:cut] + "\n[… truncated by Mosso]"
		}
		out["body"] = body
		if pr.Mergeable != nil {
			out["mergeable"] = *pr.Mergeable
		}
		if pr.MergeableState != "" {
			out["mergeable_state"] = pr.MergeableState
		}
	}
	return out
}

func (s *Server) toolListPRs(ctx context.Context, e toolEnv, a worker.ListPRsArgs) (any, error) {
	if a.State == "" {
		a.State = "all"
	}
	if a.State != "open" && a.State != "closed" && a.State != "all" {
		return nil, errors.New(`state must be "open", "closed" or "all"`)
	}
	var heads []string
	for _, b := range e.owned {
		if e.owns(b) {
			heads = append(heads, b)
		}
	}
	list := []map[string]any{}
	for _, head := range heads {
		prs, err := e.gh.PullRequests(ctx, e.repo, head, a.State)
		if err != nil {
			return nil, err
		}
		for i := range prs {
			if e.ownPR(&prs[i]) == nil {
				list = append(list, prSummary(&prs[i], false))
			}
		}
	}
	return map[string]any{"pull_requests": list, "branches": heads}, nil
}

func (s *Server) toolGetPR(ctx context.Context, e toolEnv, a worker.GetPRArgs) (any, error) {
	if a.Number <= 0 {
		return nil, errors.New("number must be a pull request number")
	}
	pr, err := e.gh.GetPullRequest(ctx, e.repo, a.Number)
	if err != nil {
		return nil, err
	}
	if err := e.ownPR(pr); err != nil {
		return nil, err
	}
	return prSummary(pr, true), nil
}

func (s *Server) toolUpdatePR(ctx context.Context, e toolEnv, a worker.UpdatePRArgs) (any, *githubAction, error) {
	switch {
	case a.Number <= 0:
		return nil, nil, errors.New("number must be a pull request number")
	case a.Title == nil && a.Body == nil && a.Draft == nil:
		return nil, nil, errors.New("give at least one of title, body or draft to change")
	case a.Title != nil && (strings.TrimSpace(*a.Title) == "" || len(*a.Title) > 256):
		return nil, nil, errors.New("title must be 1 to 256 bytes")
	case a.Body != nil && len(*a.Body) > maxPRBodyBytes:
		return nil, nil, fmt.Errorf("body must be at most %d bytes", maxPRBodyBytes)
	}
	pr, err := e.gh.GetPullRequest(ctx, e.repo, a.Number)
	if err != nil {
		return nil, nil, err
	}
	if err := e.ownPR(pr); err != nil {
		return nil, nil, err
	}
	if pr.State != "open" {
		return nil, nil, fmt.Errorf("pull request #%d is %s; Mosso only changes open pull requests", pr.Number, map[bool]string{true: "merged", false: "closed"}[pr.Merged])
	}
	if a.Title != nil {
		t := strings.TrimSpace(*a.Title)
		a.Title = &t
	}
	pr, err = e.gh.UpdatePullRequest(ctx, e.repo, pr, github.PullRequestUpdate{Title: a.Title, Body: a.Body, Draft: a.Draft})
	if err != nil {
		return nil, nil, err
	}
	rec := pullRequestRecord{Number: pr.Number, URL: pr.URL, Head: pr.Head, Base: pr.Base, Title: pr.Title, Draft: pr.Draft, By: "agent"}
	s.mu.Lock()
	recordPullRequestLocked(e.ws, rec)
	s.persistLocked(e.ws)
	s.mu.Unlock()
	var changed []string
	if a.Title != nil {
		changed = append(changed, "title")
	}
	if a.Body != nil {
		changed = append(changed, "description")
	}
	if a.Draft != nil {
		changed = append(changed, map[bool]string{true: "marked as draft", false: "marked ready for review"}[*a.Draft])
	}
	text := fmt.Sprintf("Updated pull request #%d: %s", pr.Number, strings.Join(changed, ", "))
	return prSummary(pr, false), &githubAction{Text: text, PullRequest: &rec}, nil
}

func (s *Server) toolChecks(ctx context.Context, e toolEnv, a worker.ChecksArgs) (any, error) {
	var sha string
	switch {
	case (a.PR > 0) == (a.Branch != ""):
		return nil, errors.New("give either pr or branch")
	case a.PR > 0:
		pr, err := e.gh.GetPullRequest(ctx, e.repo, a.PR)
		if err != nil {
			return nil, err
		}
		if err := e.ownPR(pr); err != nil {
			return nil, err
		}
		sha = pr.HeadSHA
	default:
		if !github.ValidBranch(a.Branch) {
			return nil, fmt.Errorf("%q is not a branch name Mosso accepts", a.Branch)
		}
		if strings.HasPrefix(a.Branch, github.BranchPrefix) && !github.OwnBranch(e.branch, a.Branch) {
			return nil, fmt.Errorf("%s belongs to another Mosso workspace", a.Branch)
		}
		var err error
		if sha, err = e.gh.BranchHead(ctx, e.repo, a.Branch); err != nil {
			return nil, err
		}
	}
	checks, err := e.gh.CommitChecks(ctx, e.repo, sha)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"commit": checks.Commit, "state": checks.State, "complete": checks.Complete, "checks": checks.Checks}
	if a.PR > 0 {
		out["pr"] = a.PR
	} else {
		out["branch"] = a.Branch
	}
	if len(checks.Missing) > 0 {
		out["missing"], out["note"] = checks.Missing, checks.Note
	}
	return out, nil
}

func (s *Server) toolFetch(ctx context.Context, e toolEnv, a worker.FetchArgs) (any, error) {
	if !github.ValidBranch(a.Branch) {
		return nil, fmt.Errorf("%q is not a branch name Mosso accepts", a.Branch)
	}
	if strings.HasPrefix(a.Branch, github.BranchPrefix) && !github.OwnBranch(e.branch, a.Branch) {
		return nil, fmt.Errorf("%s belongs to another Mosso workspace", a.Branch)
	}
	heads, err := s.gitFetch(e.git, ctx, e.gh.Token(), a.Branch)
	if err != nil {
		return nil, err
	}
	if heads[a.Branch] == "" {
		return nil, fmt.Errorf("the branch %s does not exist in %s", a.Branch, e.repo)
	}
	s.mu.Lock()
	trackBranchLocked(e.ws, a.Branch)
	s.persistLocked(e.ws)
	s.mu.Unlock()
	return map[string]any{
		"branch": a.Branch, "commit": heads[a.Branch], "ref": "origin/" + a.Branch,
		"note": "Mosso keeps origin/" + a.Branch + " current before each of your turns.",
	}, nil
}

// maxTitleRunes bounds a workspace's title.
const maxTitleRunes = 80

// renameBlockedLocked says why the workspace's working branch can no longer
// be renamed, or returns "" while it can: until Mosso pushed it or another
// branch named after it (the workspace created them on GitHub), and while
// the workspace has no pull request. Call with s.mu held.
func renameBlockedLocked(ws *workspace) string {
	switch {
	case len(ws.PullRequests) > 0:
		return "this workspace already has pull requests"
	case ws.pushed != "":
		return ws.Branch + " is already on GitHub, pushed by Mosso"
	}
	for _, b := range ws.owned {
		if github.OwnBranch(ws.Branch, b) {
			return b + " is already on GitHub, pushed by Mosso"
		}
	}
	return ""
}

// toolNameWorkspace sets the workspace's title and renames its working
// branch. The branch is renamed only while the workspace has pushed nothing
// named after it (see renameBlockedLocked), and only to a name that no other
// workspace uses, counting <name>-<suffix> branches (checkBranchName). A
// name is not ownership: a branch someone else creates under the new name,
// before or after the rename, is not one of the workspace's own, and pushing
// to it needs the user's approval (see github.PushOptions.Owned).
func (s *Server) toolNameWorkspace(ctx context.Context, e toolEnv, a worker.NameWorkspaceArgs) (any, *githubAction, error) {
	var title string
	if a.Title != nil {
		title = strings.Join(strings.Fields(*a.Title), " ")
		switch {
		case title == "":
			return nil, nil, errors.New("title is empty")
		case utf8.RuneCountInString(title) > maxTitleRunes:
			return nil, nil, fmt.Errorf("title is longer than %d characters", maxTitleRunes)
		}
	}
	if a.Title == nil && a.Branch == "" {
		return nil, nil, errors.New("give title, branch or both")
	}
	keep := func(why string) error {
		return fmt.Errorf("%s, so the working branch %s keeps its name and nothing changed: Mosso does not rename a branch it pushed. Keep working on %s; if the user asked for the rename, tell them they can rename the branch on GitHub. To set only the title, call %s again without branch", why, e.branch, e.branch, worker.ToolNameWorkspace)
	}
	branch := e.branch
	if a.Branch != "" && a.Branch != e.branch {
		// One rename at a time across the server, so two workspaces
		// cannot both pass checkBranchName for the same name.
		s.renameMu.Lock()
		defer s.renameMu.Unlock()
		s.mu.Lock()
		blocked := renameBlockedLocked(e.ws)
		s.mu.Unlock()
		if blocked != "" {
			return nil, nil, keep(blocked)
		}
		if err := s.checkBranchName(ctx, e, a.Branch); err != nil {
			return nil, nil, err
		}
		// The mirror and the sandbox's checkout first: if that fails,
		// nothing changed anywhere.
		if err := s.gitRename(e.git, ctx, a.Branch); err != nil {
			if errors.Is(err, github.ErrBranchPublished) {
				return nil, nil, keep(e.branch + " is already on GitHub, pushed by Mosso")
			}
			return nil, nil, err
		}
		branch = a.Branch
	}

	s.mu.Lock()
	e.ws.Branch = branch
	if a.Title != nil {
		e.ws.Title = title
	}
	title = e.ws.Title
	s.persistLocked(e.ws)
	s.mu.Unlock()
	if branch != e.branch {
		log.Printf("workspace %s: renamed the working branch %s to %s", e.ws.Name, e.branch, branch)
	}

	out := map[string]any{"branch": branch}
	if title != "" {
		out["title"] = title
	}
	var parts []string
	if a.Title != nil {
		parts = append(parts, fmt.Sprintf("Titled the workspace %q", title))
	}
	if branch != e.branch {
		out["previous_branch"] = e.branch
		out["note"] = fmt.Sprintf("The working branch is now %[1]s, and this replaces %[2]s everywhere in your instructions for the rest of this conversation: github_push and github_create_pr default to %[1]s (leave branch and head out), Create PR in Mosso pushes to it, and this workspace's other branches are %[1]s-<suffix>, not %[2]s-<suffix>. If the checkout's local branch was %[2]s, Mosso renamed it to %[1]s.", branch, e.branch)
		parts = append(parts, "Renamed the working branch "+e.branch+" → "+branch)
	}
	if len(parts) == 0 {
		parts = append(parts, "The working branch is already "+branch)
	}
	return out, &githubAction{Text: strings.Join(parts, "; "), Branch: branch}, nil
}

// checkBranchName checks that the workspace's working branch may be renamed
// to branch: a valid name that is not the base branch, not overlapping
// another workspace's branches in either direction, and, as a courtesy, not
// already on GitHub with no <branch>-<suffix> branches there. The GitHub
// check only avoids an unusable name; it is not what keeps others'
// branches safe, since they can be created at any time (see
// toolNameWorkspace). Call with s.renameMu held.
func (s *Server) checkBranchName(ctx context.Context, e toolEnv, branch string) error {
	switch {
	case !github.ValidBranch(branch) || branch == "HEAD":
		return fmt.Errorf("%q is not a branch name Mosso accepts (letters, digits, '.', '_', '-' and '/', at most 200)", branch)
	case branch == e.base:
		return fmt.Errorf("%s is the base branch", branch)
	}
	s.mu.Lock()
	var taken string
	for _, w := range s.workspaces {
		if w == e.ws || !strings.EqualFold(w.Repo, e.repo) {
			continue
		}
		for _, b := range append([]string{w.Branch}, w.branches...) {
			if b == branch || github.OwnBranch(branch, b) || github.OwnBranch(b, branch) {
				taken = b
			}
		}
	}
	s.mu.Unlock()
	if taken != "" {
		return fmt.Errorf("%s is too close to %s, a branch of another Mosso workspace (one may not be the other followed by -<suffix>): choose another name", branch, taken)
	}
	existing, err := e.gh.BranchesWithPrefix(ctx, e.repo, branch)
	if err != nil {
		return fmt.Errorf("Mosso could not check that %s is free on GitHub, so nothing changed: %w", branch, err)
	}
	for _, b := range existing {
		if b == branch || github.OwnBranch(branch, b) {
			return fmt.Errorf("the branch %s already exists in %s, so the working branch cannot take the name %s: choose another name", b, e.repo, branch)
		}
	}
	return nil
}
