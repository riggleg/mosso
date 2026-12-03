package server

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/riggleg/mosso/internal/claude"
)

// sseEvent is one server-sent event.
type sseEvent struct {
	ID, Event, Data string
}

// eventStream reads a workspace's event stream from a real HTTP server.
type eventStream struct {
	t      *testing.T
	events chan sseEvent
	body   io.Closer
}

func openEvents(t *testing.T, base, name, lastID string) *eventStream {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, base+"/workspaces/"+name+"/events", nil)
	if lastID != "" {
		req.Header.Set("Last-Event-ID", lastID)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("events: status %d, content type %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	s := &eventStream{t: t, events: make(chan sseEvent, 1000), body: resp.Body}
	t.Cleanup(func() { resp.Body.Close() })
	go func() {
		defer close(s.events)
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(nil, 1<<20)
		var ev sseEvent
		for sc.Scan() {
			line := sc.Text()
			switch {
			case line == "":
				if ev.Event != "" {
					s.events <- ev
				}
				ev = sseEvent{}
			case strings.HasPrefix(line, "id: "):
				ev.ID = line[4:]
			case strings.HasPrefix(line, "event: "):
				ev.Event = line[7:]
			case strings.HasPrefix(line, "data: "):
				ev.Data = line[6:]
			}
		}
	}()
	return s
}

// next returns the next event, failing the test if none arrives in time.
func (s *eventStream) next() sseEvent {
	s.t.Helper()
	select {
	case ev, ok := <-s.events:
		if !ok {
			s.t.Fatal("event stream ended")
		}
		return ev
	case <-time.After(10 * time.Second):
		s.t.Fatal("timed out waiting for an event")
	}
	return sseEvent{}
}

// entry returns the next chat entry, skipping workspace status events.
func (s *eventStream) entry() chatEntry {
	s.t.Helper()
	for {
		ev := s.next()
		if ev.Event != "entry" {
			continue
		}
		var e chatEntry
		if err := json.Unmarshal([]byte(ev.Data), &e); err != nil {
			s.t.Fatal(err)
		}
		return e
	}
}

// until returns entries up to and including the first of type typ.
func (s *eventStream) until(typ string) []chatEntry {
	s.t.Helper()
	var out []chatEntry
	for {
		e := s.entry()
		out = append(out, e)
		if e.Type == typ {
			return out
		}
	}
}

func entryTypes(entries []chatEntry) string {
	var parts []string
	for _, e := range entries {
		if e.Event != nil {
			parts = append(parts, e.Type+":"+e.Event.Type)
		} else {
			parts = append(parts, e.Type)
		}
	}
	return strings.Join(parts, " ")
}

// newChatServer returns a server with a ready workspace for octo/widgets,
// served over real HTTP so event streams work.
func newChatServer(t *testing.T) (*Server, *fakeVercel, *httptest.Server, testWorkspace) {
	t.Helper()
	srv, fake := newTestServer(t)
	withToken(srv, testClaudeToken, nil)
	withGitHub(t, srv, &fakeGitHubAPI{})
	fake.stdoutFor = fakeRepoSandbox()
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	t.Cleanup(srv.CloseStreams)
	rec := do(t, srv.Handler(), http.MethodPost, "/workspaces", `{"repo":"octo/widgets"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d: %s", rec.Code, rec.Body)
	}
	var ws testWorkspace
	_ = json.Unmarshal(rec.Body.Bytes(), &ws)
	return srv, fake, ts, ws
}

func postJSON(t *testing.T, url, body string) *http.Response {
	t.Helper()
	resp, err := http.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func TestWorkspaceChatStreamsAndContinues(t *testing.T) {
	_, fake, ts, ws := newChatServer(t)
	events := openEvents(t, ts.URL, ws.Name, "")
	if ev := events.next(); ev.Event != "workspace" || !strings.Contains(ev.Data, `"status":"ready"`) {
		t.Fatalf("first event = %+v, want the ready workspace", ev)
	}

	resp := postJSON(t, ts.URL+"/workspaces/"+ws.Name+"/chat", `{"prompt":"improve the readme"}`)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("chat status = %d", resp.StatusCode)
	}
	// The workspace was set up with Claude Code installed, so the turn
	// streams straight away.
	first := events.until("result")
	if got := entryTypes(first); got != "user claude:tool_use claude:tool_result result" {
		t.Fatalf("entries = %s", got)
	}
	if first[0].Text != "improve the readme" || first[1].Event.Name != "Bash" || first[3].Result.Text != "you said improve the readme" {
		t.Fatalf("unexpected entries: %+v", first)
	}

	// A follow-up resumes the same Claude Code session.
	postJSON(t, ts.URL+"/workspaces/"+ws.Name+"/chat", `{"prompt":"and the tests"}`)
	second := events.until("result")
	if second[0].ID != first[len(first)-1].ID+1 {
		t.Fatalf("entry IDs are not consecutive: %d after %d", second[0].ID, first[len(first)-1].ID)
	}
	if last := fake.claude.last(); last.SessionID != testSessionID || last.Text != "and the tests" {
		t.Fatalf("follow-up did not resume the session: %+v", last)
	}
	if first := fake.claude.tasks[0]; first.SessionID != "" || first.Dir != ws.Dir || first.Token != testClaudeToken {
		t.Fatalf("first task = %+v", first)
	}

	// Reconnecting with Last-Event-ID replays only what was missed; a new
	// browser tab replays everything.
	again := openEvents(t, ts.URL, ws.Name, strconv.Itoa(first[len(first)-1].ID))
	if e := again.entry(); e.ID != second[0].ID || e.Text != "and the tests" {
		t.Fatalf("resumed stream starts at %+v", e)
	}
	fresh := openEvents(t, ts.URL, ws.Name, "")
	if e := fresh.entry(); e.ID != 0 {
		t.Fatalf("new stream starts at entry %d", e.ID)
	}
}

func TestWorkspaceChatRejectsConcurrentAndStops(t *testing.T) {
	srv, fake, ts, ws := newChatServer(t)
	started, release := fake.claude.blockRuns()
	events := openEvents(t, ts.URL, ws.Name, "")

	if resp := postJSON(t, ts.URL+"/workspaces/"+ws.Name+"/chat", `{"prompt":"long task"}`); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("chat status = %d", resp.StatusCode)
	}
	<-started
	// (A message sent to /chat now is queued; see queue_test.go.)
	for _, path := range []string{"/claude/messages", "/pull-request"} {
		if resp := postJSON(t, ts.URL+"/workspaces/"+ws.Name+path, `{"prompt":"again"}`); resp.StatusCode != http.StatusConflict {
			t.Fatalf("%s while busy: status = %d, want 409", path, resp.StatusCode)
		}
	}
	var snap testWorkspaceStatus
	_ = json.Unmarshal(do(t, srv.Handler(), http.MethodGet, "/workspaces/"+ws.Name, "").Body.Bytes(), &snap)
	if snap.Status != "working" {
		t.Fatalf("status = %q, want working", snap.Status)
	}

	if resp := postJSON(t, ts.URL+"/workspaces/"+ws.Name+"/chat/stop", `{}`); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("stop status = %d", resp.StatusCode)
	}
	// The stop reaches the worker, which interrupts Claude.
	entries := events.until("notice")
	close(release)
	if last := entries[len(entries)-1]; !strings.HasPrefix(last.Text, "Stopped") {
		t.Fatalf("entries = %+v, want a Stopped notice", entries)
	}
	waitFor(t, func() bool {
		var snap testWorkspaceStatus
		_ = json.Unmarshal(do(t, srv.Handler(), http.MethodGet, "/workspaces/"+ws.Name, "").Body.Bytes(), &snap)
		return snap.Status == "ready"
	})
	if resp := postJSON(t, ts.URL+"/workspaces/"+ws.Name+"/chat/stop", `{}`); resp.StatusCode != http.StatusConflict {
		t.Fatalf("stop when idle: status = %d, want 409", resp.StatusCode)
	}
}

type testWorkspaceStatus struct {
	Status string `json:"status"`
	Error  string `json:"error"`
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestWorkspaceChatErrorsAreRecorded(t *testing.T) {
	srv, fake, ts, ws := newChatServer(t)
	events := openEvents(t, ts.URL, ws.Name, "")

	// Claude Code runs but reports an error, e.g. an expired token.
	fake.claude.mu.Lock()
	fake.claude.fail = true
	fake.claude.mu.Unlock()
	postJSON(t, ts.URL+"/workspaces/"+ws.Name+"/chat", `{"prompt":"hi"}`)
	if r := events.until("result"); !r[len(r)-1].Result.IsError {
		t.Fatalf("result = %+v, want is_error", r[len(r)-1].Result)
	}
	var snap testWorkspaceStatus
	_ = json.Unmarshal(do(t, srv.Handler(), http.MethodGet, "/workspaces/"+ws.Name, "").Body.Bytes(), &snap)
	if snap.Status != "error" || !strings.Contains(snap.Error, "Invalid API key") {
		t.Fatalf("workspace = %+v, want the error", snap)
	}

	// The sandbox fails (for example, it was stopped).
	fake.mu.Lock()
	fake.failCmd = true
	fake.mu.Unlock()
	postJSON(t, ts.URL+"/workspaces/"+ws.Name+"/chat", `{"prompt":"hi"}`)
	if e := events.until("error"); !strings.Contains(e[len(e)-1].Text, "cmd failed") {
		t.Fatalf("error entry = %+v", e[len(e)-1])
	}

	// Without a token nothing runs and the request says why.
	withToken(srv, "", claude.ErrNoToken)
	resp := postJSON(t, ts.URL+"/workspaces/"+ws.Name+"/chat", `{"prompt":"hi"}`)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status without a token = %d", resp.StatusCode)
	}
}

// TestWorkspaceEventsReportTermination: an open stream sees the workspace
// become history and stays usable.
func TestWorkspaceEventsReportTermination(t *testing.T) {
	_, fake, ts, ws := newChatServer(t)
	events := openEvents(t, ts.URL, ws.Name, "")
	events.next() // workspace
	req, _ := http.NewRequest(http.MethodDelete, ts.URL+"/workspaces/"+ws.Name, nil)
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete: %v %v", resp, err)
	}
	for {
		ev := events.next()
		if ev.Event == "closed" {
			t.Fatal("the stream of a terminated workspace was closed")
		}
		if ev.Event == "workspace" && strings.Contains(ev.Data, `"status":"terminated"`) {
			break
		}
	}
	if len(fake.deleted) != 1 {
		t.Fatalf("deleted = %v", fake.deleted)
	}
	resp, _ := http.Get(ts.URL + "/workspaces/" + ws.Name + "/events")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("events after terminate: status = %d", resp.StatusCode)
	}
	resp.Body.Close()
}

// TestWorkspaceEventsCloseWhenSetupIsDestroyed: a workspace destroyed while
// it is being set up leaves no history, so its stream ends.
func TestWorkspaceEventsCloseWhenSetupIsDestroyed(t *testing.T) {
	srv, _, ts, ws := newChatServer(t)
	srv.mu.Lock()
	srv.workspaces[ws.Name].creating = true
	srv.mu.Unlock()
	events := openEvents(t, ts.URL, ws.Name, "")
	events.next() // workspace
	req, _ := http.NewRequest(http.MethodDelete, ts.URL+"/workspaces/"+ws.Name, nil)
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete: %v %v", resp, err)
	}
	for {
		if ev := events.next(); ev.Event == "closed" {
			break
		}
	}
	resp, _ := http.Get(ts.URL + "/workspaces/" + ws.Name + "/events")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("events after delete: status = %d", resp.StatusCode)
	}
	resp.Body.Close()
}

func TestWorkspacePullRequestIsRecorded(t *testing.T) {
	srv, _, ts, ws := newChatServer(t)
	events := openEvents(t, ts.URL, ws.Name, "")
	if resp := postJSON(t, ts.URL+"/workspaces/"+ws.Name+"/pull-request", `{"title":"Improve README"}`); resp.StatusCode != http.StatusCreated {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	entries := events.until("pull_request")
	pr := entries[len(entries)-1].PullRequest
	if !pr.Created || pr.Number != 7 || entries[0].Type != "notice" {
		t.Fatalf("entries = %s, pull request = %+v", entryTypes(entries), pr)
	}
	postJSON(t, ts.URL+"/workspaces/"+ws.Name+"/pull-request", `{"title":"More"}`)
	entries = events.until("pull_request")
	if entries[len(entries)-1].PullRequest.Created {
		t.Fatal("second publish should update the pull request")
	}
	got := do(t, srv.Handler(), http.MethodGet, "/workspaces/"+ws.Name, "").Body.String()
	if !strings.Contains(got, `"status":"ready"`) || !strings.Contains(got, `"pull_request":{"number":7`) {
		t.Fatalf("workspace does not show the pull request: %s", got)
	}
}

func TestWorkspaceShowsCreatingWhileCloning(t *testing.T) {
	srv, fake := newTestServer(t)
	withGitHub(t, srv, &fakeGitHubAPI{})
	inner := fakeRepoSandbox()
	cloning := make(chan struct{})
	release := make(chan struct{})
	fake.stdoutFor = func(cmd map[string]any) string {
		if args, _ := json.Marshal(cmd["args"]); strings.Contains(string(args), "clone --quiet") {
			close(cloning)
			<-release
		}
		return inner(cmd)
	}
	h := srv.Handler()
	done := make(chan int)
	go func() { done <- do(t, h, http.MethodPost, "/workspaces", `{"repo":"octo/widgets"}`).Code }()
	<-cloning
	rec := do(t, h, http.MethodGet, "/workspaces", "")
	if !strings.Contains(rec.Body.String(), `"status":"creating"`) {
		t.Fatalf("list during clone: %s", rec.Body)
	}
	close(release)
	if code := <-done; code != http.StatusCreated {
		t.Fatalf("create status = %d", code)
	}
	if rec := do(t, h, http.MethodGet, "/workspaces", ""); !strings.Contains(rec.Body.String(), `"status":"ready"`) {
		t.Fatalf("list after create: %s", rec.Body)
	}
}

func TestWorkspaceExpiredStatus(t *testing.T) {
	srv, _, _, ws := newChatServer(t)
	// Creating the workspace connects to it in the background, which would
	// resume a sandbox it finds expired: let that finish first.
	waitFor(t, func() bool {
		srv.mu.Lock()
		defer srv.mu.Unlock()
		return srv.workspaces[ws.Name].follower != nil
	})
	srv.mu.Lock()
	srv.workspaces[ws.Name].ExpiresAt = time.Now().Add(-time.Second)
	srv.mu.Unlock()
	// A session past its timeout is a stopped sandbox: no error, and the
	// next message resumes it.
	var snap testWorkspaceStatus
	body := do(t, srv.Handler(), http.MethodGet, "/workspaces/"+ws.Name, "").Body.String()
	_ = json.Unmarshal([]byte(body), &snap)
	if snap.Status != "stopped" || snap.Error != "" || strings.Contains(body, `"expires_at"`) {
		t.Fatalf("workspace = %s, want stopped", body)
	}
}

func TestWebUI(t *testing.T) {
	h := NewHandler()
	for path, want := range map[string]string{
		"/":                   "<title>Mosso</title>",
		"/assets/app.js":      "EventSource",
		"/assets/markdown.js": "renderMarkdown",
		"/assets/style.css":   "#sidebar",
	} {
		rec := do(t, h, http.MethodGet, path, "")
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), want) {
			t.Fatalf("%s: status %d", path, rec.Code)
		}
		if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'self'") || !strings.Contains(csp, "frame-ancestors 'none'") {
			t.Fatalf("%s: CSP = %q", path, csp)
		}
	}
	if rec := do(t, h, http.MethodGet, "/assets/missing.js", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("missing asset: status %d", rec.Code)
	}
}

func TestGitHubRepoAndBranchLists(t *testing.T) {
	srv, _ := newTestServer(t)
	withGitHub(t, srv, &fakeGitHubAPI{})
	h := srv.Handler()
	rec := do(t, h, http.MethodGet, "/github/repos", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"full_name":"octo/widgets"`) {
		t.Fatalf("repos: %d %s", rec.Code, rec.Body)
	}
	rec = do(t, h, http.MethodGet, "/github/repos/octo/widgets/branches", "")
	if rec.Code != http.StatusOK || rec.Body.String() != `{"branches":["main","dev"]}`+"\n" {
		t.Fatalf("branches: %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, h, http.MethodGet, "/github/repos/octo/widgets.git/branches", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad repo: status %d", rec.Code)
	}
}

func TestWorkspaceMessageStopsWhenClientDisconnects(t *testing.T) {
	srv, fake, ts, ws := newChatServer(t)
	started, release := fake.claude.blockRuns()
	events := openEvents(t, ts.URL, ws.Name, "")

	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/workspaces/"+ws.Name+"/claude/messages", strings.NewReader(`{"prompt":"hi"}`)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	done := make(chan struct{})
	go func() {
		srv.Handler().ServeHTTP(httptest.NewRecorder(), req)
		close(done)
	}()
	<-started
	cancel()
	<-done
	e := events.until("notice")
	close(release)
	if !strings.HasPrefix(e[len(e)-1].Text, "Stopped") {
		t.Fatalf("entries = %s, want the turn stopped", entryTypes(e))
	}
}

func TestChatLogIsBounded(t *testing.T) {
	c := newChat()
	big := strings.Repeat("x", 1<<20)
	for i := 0; i < maxChatBytes/len(big)+5; i++ {
		c.add(chatEntry{Type: "claude", Event: &claude.Event{Type: "tool_result", ToolUseID: "t", Content: big}})
	}
	if c.size > maxChatBytes || !c.full {
		t.Fatalf("size = %d (full=%t), want at most %d", c.size, c.full, maxChatBytes)
	}
	last := c.entries[len(c.entries)-1]
	if last.Event.Content != omitted || last.Event.ToolUseID != "t" {
		t.Fatalf("last entry = %+v, want its content omitted", last.Event)
	}
	notices := 0
	for _, e := range c.entries {
		if e.Type == "notice" {
			notices++
		}
	}
	if notices != 1 {
		t.Fatalf("got %d notices, want one", notices)
	}
}

// A chat's activity is its latest entry that is not Claude's own event, so
// the sidebar's order does not change with every step of a turn.
func TestChatActivityIgnoresClaudeEvents(t *testing.T) {
	c := newChat()
	t0 := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	c.add(chatEntry{Type: "user", Text: "hi", Time: t0})
	c.add(chatEntry{Type: "claude", Event: &claude.Event{Text: "working"}, Time: t0.Add(time.Minute)})
	if !c.activeAt.Equal(t0) {
		t.Fatalf("activeAt = %v after a Claude event, want %v", c.activeAt, t0)
	}
	done := t0.Add(2 * time.Minute)
	c.add(chatEntry{Type: "result", Time: done})
	if !c.activeAt.Equal(done) {
		t.Fatalf("activeAt = %v after the turn ended, want %v", c.activeAt, done)
	}

	// Loading a chat from the database works it out again.
	loaded := newChat()
	loaded.load(c.entries)
	if !loaded.activeAt.Equal(done) {
		t.Fatalf("activeAt = %v after load, want %v", loaded.activeAt, done)
	}
}
