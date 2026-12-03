package server

import (
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/riggleg/mosso/internal/vercel"
)

// age makes the workspace's sandbox session d older, for Vercel and for
// Mosso alike, as if d had passed.
func (h *persistentHarness) age(d time.Duration) {
	h.t.Helper()
	h.fake.mu.Lock()
	sb := h.fake.sandboxes[h.ws.Name]
	sb.started = sb.started.Add(-d)
	h.fake.mu.Unlock()
	h.srv.mu.Lock()
	ws := h.srv.workspaces[h.ws.Name]
	ws.Sandbox.StartedAt = ws.Sandbox.StartedAt.Add(-d)
	ws.ExpiresAt = ws.ExpiresAt.Add(-d)
	h.srv.mu.Unlock()
}

// sessionTimeout is the timeout Vercel has for the sandbox's session, and
// how often Mosso asked to extend it.
func (h *persistentHarness) sessionTimeout() (timeout time.Duration, calls int) {
	h.fake.mu.Lock()
	defer h.fake.mu.Unlock()
	return time.Duration(h.fake.sandboxes[h.ws.Name].timeout) * time.Millisecond, h.fake.extendCalls
}

// left is how long Mosso believes the sandbox session still runs.
func (h *persistentHarness) left() time.Duration {
	h.srv.mu.Lock()
	defer h.srv.mu.Unlock()
	return time.Until(h.srv.workspaces[h.ws.Name].ExpiresAt)
}

func near(got, want time.Duration) bool {
	return got > want-5*time.Second && got < want+5*time.Second
}

// TestMessageExtendsTheSandboxTimeout: a workspace's sandbox starts with
// the idle timeout; a message pushes the end of the session to that long
// from now; and once the workspace is idle again nothing extends it, so it
// expires normally.
func TestMessageExtendsTheSandboxTimeout(t *testing.T) {
	h := newPersistentHarness(t)
	if got, _ := h.sessionTimeout(); got != defaultIdleTimeout {
		t.Fatalf("a new workspace's sandbox timeout = %s, want %s", got, defaultIdleTimeout)
	}
	// A message right away: the session has all its time left.
	h.send("first")
	h.waitRan("first")
	if _, calls := h.sessionTimeout(); calls != 0 {
		t.Fatalf("a fresh session was extended %d times", calls)
	}

	h.age(10 * time.Minute)
	h.send("second")
	h.waitRan("first", "second")
	got, calls := h.sessionTimeout()
	if calls != 1 || !near(got, defaultIdleTimeout+10*time.Minute) || !near(h.left(), defaultIdleTimeout) {
		t.Fatalf("after a message 10 minutes in: timeout %s after %d extensions, %s left; want %s from now", got, calls, h.left(), defaultIdleTimeout)
	}
	// The new end of the session is saved and shown.
	if rec := h.record(); !near(time.Until(rec.ExpiresAt), defaultIdleTimeout) {
		t.Fatalf("saved expiry is in %s", time.Until(rec.ExpiresAt))
	}

	// Idle from here on: time passes and nothing keeps the sandbox alive.
	h.age(20 * time.Minute)
	h.srv.keepAliveAll()
	if _, again := h.sessionTimeout(); again != calls {
		t.Fatal("an idle sandbox was kept alive")
	}
	if !near(h.left(), 10*time.Minute) {
		t.Fatalf("an idle sandbox has %s left, want 10m", h.left())
	}
}

// TestSandboxIsKeptAliveWhileInUse: while Claude works, and while messages
// are queued, the keep-alive extends the session; a paused queue, which
// waits for the user, does not count as use.
func TestSandboxIsKeptAliveWhileInUse(t *testing.T) {
	h := newPersistentHarness(t)
	fc := h.fake.claude
	started, release := fc.blockRuns()
	h.send("long task")
	<-started
	h.waitSubmitted()

	h.age(6 * time.Minute)
	h.srv.keepAliveAll()
	if got, calls := h.sessionTimeout(); calls != 1 || !near(h.left(), defaultIdleTimeout) {
		t.Fatalf("while Claude works: timeout %s after %d extensions, %s left", got, calls, h.left())
	}
	// Ticks in between cost nothing: the session has nearly all its time.
	h.age(time.Minute)
	h.srv.keepAliveAll()
	if _, calls := h.sessionTimeout(); calls != 1 {
		t.Fatalf("extended %d times, want once every few minutes", calls)
	}
	// A message queued behind the task keeps the sandbox alive as well.
	h.age(6 * time.Minute)
	if st, _ := h.send("queued"); st != "queued" {
		t.Fatalf("send while Claude works = %s", st)
	}
	waitFor(t, func() bool { return near(h.left(), defaultIdleTimeout) })
	if _, calls := h.sessionTimeout(); calls != 2 {
		t.Fatalf("after queuing a message: %d extensions, want 2", calls)
	}
	close(release)
	h.waitRan("long task", "queued")

	// Queued messages count as use on their own; paused ones do not.
	ws := h.srv.workspaces[h.ws.Name]
	h.age(10 * time.Minute)
	h.srv.mu.Lock()
	ws.Queue, ws.QueuePaused = []queuedMessage{{ID: "q_paused", Text: "paused"}}, queueStopped
	h.srv.mu.Unlock()
	h.srv.keepAliveAll()
	if _, calls := h.sessionTimeout(); calls != 2 {
		t.Fatal("a paused queue kept the sandbox alive")
	}
	h.srv.mu.Lock()
	ws.QueuePaused = ""
	active := h.srv.activeLocked(ws)
	ws.Queue = nil
	h.srv.mu.Unlock()
	if !active {
		t.Fatal("a workspace with queued messages is not kept alive")
	}
}

// TestSessionIsNotExtendedPastTheMaximum: extensions stop at the longest
// session the provider allows, counted from the session's start.
func TestSessionIsNotExtendedPastTheMaximum(t *testing.T) {
	h := newPersistentHarness(t)
	started, release := h.fake.claude.blockRuns()
	defer close(release)
	h.send("long task")
	<-started
	h.waitSubmitted()

	// 20 minutes in, idleTimeout from now would be minute 50: capped at 45.
	h.age(20 * time.Minute)
	h.srv.keepAliveAll()
	if got, _ := h.sessionTimeout(); got != vercel.MaxTimeout {
		t.Fatalf("session timeout = %s, want the %s maximum", got, vercel.MaxTimeout)
	}
	// At the maximum there is nothing left to ask for.
	h.age(20 * time.Minute)
	h.srv.keepAliveAll()
	if got, calls := h.sessionTimeout(); got != vercel.MaxTimeout || calls != 1 {
		t.Fatalf("session timeout = %s after %d requests, want %s after 1", got, calls, vercel.MaxTimeout)
	}
	if !near(h.left(), 5*time.Minute) {
		t.Fatalf("%s left, want 5m", h.left())
	}
}

// TestLongerMaximumSession: a plan that allows longer sessions is used up
// to what Mosso was told, and a limit Vercel enforces below that is
// respected: the refusal is not asked again for the session.
func TestLongerMaximumSession(t *testing.T) {
	h := newPersistentHarness(t)
	if err := h.srv.SetMaxSession(10 * time.Minute); err == nil {
		t.Fatal("a maximum below the Hobby plan's was accepted")
	}
	if err := h.srv.SetMaxSession(6 * time.Hour); err == nil {
		t.Fatal("a maximum above any plan's was accepted")
	}
	if err := h.srv.SetMaxSession(2 * time.Hour); err != nil {
		t.Fatal(err)
	}
	started, release := h.fake.claude.blockRuns()
	defer close(release)
	h.send("long task")
	<-started
	h.waitSubmitted()
	h.age(20 * time.Minute)
	h.srv.keepAliveAll()
	if got, _ := h.sessionTimeout(); !near(got, 50*time.Minute) {
		t.Fatalf("session timeout = %s, want 50m (past the Hobby maximum)", got)
	}

	// Vercel refuses to go past an hour. Mosso leaves the session as it is.
	h.fake.mu.Lock()
	h.fake.maxTimeout = time.Hour.Milliseconds()
	h.fake.mu.Unlock()
	h.age(20 * time.Minute)
	h.srv.keepAliveAll()
	h.age(time.Minute)
	h.srv.keepAliveAll()
	if got, calls := h.sessionTimeout(); !near(got, 50*time.Minute) || calls != 2 {
		t.Fatalf("after a refusal: timeout %s, %d requests; want 50m and no request after the refused one", got, calls)
	}
	if st := h.status(); st.Status != "working" {
		t.Fatalf("status = %+v: a refused extension must not disturb the turn", st)
	}
}

// TestConcurrentMessagesResumeTheSandboxOnce: messages and a Resume click
// arriving together for a stopped sandbox resume it once, never create
// another, and every message runs exactly once.
func TestConcurrentMessagesResumeTheSandboxOnce(t *testing.T) {
	h := newPersistentHarness(t)
	h.send("first")
	h.waitRan("first")
	h.fake.timeout(h.ws.Name)
	h.waitStatus("stopped")
	h.fake.mu.Lock()
	h.fake.resumes = 0
	h.fake.mu.Unlock()

	prompts := []string{"a", "b", "c", "d", "e", "f"}
	var wg sync.WaitGroup
	for _, p := range prompts {
		wg.Add(2)
		go func() {
			defer wg.Done()
			if resp := h.chat(p); resp.StatusCode != http.StatusAccepted {
				t.Errorf("send %q: status %d", p, resp.StatusCode)
			}
		}()
		go func() {
			defer wg.Done()
			if code, body := h.connect(); code != http.StatusOK {
				t.Errorf("connect: %d %s", code, body)
			}
		}()
	}
	wg.Wait()
	waitFor(t, func() bool {
		q := h.queue()
		return h.fake.claude.count() >= 1+len(prompts) && q.Status == "ready" && len(q.Queue) == 0
	})
	ran := h.fake.claude.ran()[1:]
	slices.Sort(ran)
	if !slices.Equal(ran, prompts) {
		t.Fatalf("Claude ran %q, want each of %q once", ran, prompts)
	}
	h.fake.mu.Lock()
	resumes, created, deleted := h.fake.resumes, len(h.fake.created), len(h.fake.deleted)
	h.fake.mu.Unlock()
	if resumes != 1 || created != 1 || deleted != 0 {
		t.Fatalf("resumed %d times, %d sandboxes created, %d deleted; want 1, 1, 0", resumes, created, deleted)
	}
	if fw := h.fake.worker(h.ws.Name); fw.starts != 2 {
		t.Fatalf("worker starts = %d, want one per session", fw.starts)
	}
	// The chat has each message once, after the one before the stop, and
	// one notice of the resume.
	var users []string
	notices := 0
	for _, e := range h.history() {
		switch {
		case e.Type == "user":
			users = append(users, e.Text)
		case e.Type == "notice" && strings.HasPrefix(e.Text, "Resuming"):
			notices++
		}
	}
	rest := slices.Clone(users[1:])
	slices.Sort(rest)
	if users[0] != "first" || !slices.Equal(rest, prompts) || notices != 1 {
		t.Fatalf("chat has messages %q and %d resume notices", users, notices)
	}
}

// TestMessageIsKeptWhenTheSandboxCannotBeResumed: a message for a stopped
// sandbox shows the restoration while it lasts; if that fails the message
// is not lost: it stays in the queue, saved, through a restart of Mosso,
// and is sent when the user tries again. The conversation and the
// sandbox's files are as they were.
func TestMessageIsKeptWhenTheSandboxCannotBeResumed(t *testing.T) {
	fastResumeRetries(t)
	h := newPersistentHarness(t)
	h.send("first")
	h.waitRan("first")
	old := h.fake.session(h.ws.Name)
	const dirty = "/vercel/sandbox/widgets/uncommitted.txt"
	h.fake.mu.Lock()
	if h.fake.files == nil {
		h.fake.files = map[string]map[string][]byte{}
	}
	if h.fake.files[old] == nil {
		h.fake.files[old] = map[string][]byte{}
	}
	h.fake.files[old][dirty] = []byte("work in progress")
	h.fake.mu.Unlock()
	before := len(h.history())
	h.fake.timeout(h.ws.Name)
	h.waitStatus("stopped")
	h.fake.mu.Lock()
	h.fake.resumeFaults = []string{"hang", "503", "503"}
	h.fake.mu.Unlock()

	if st, _ := h.send("second"); st != "queued" {
		t.Fatalf("send to a stopped sandbox = %s, want queued while it resumes", st)
	}
	h.waitStatus("resuming")
	waitFor(t, func() bool { return h.queue().QueuePaused == queueFailed })
	q := h.queue()
	if q.Status != "stopped" || len(q.Queue) != 1 || q.Queue[0].Text != "second" {
		t.Fatalf("after the failed resume: %+v", q)
	}
	entries := h.history()
	if last := entries[len(entries)-1]; last.Type != "error" || !strings.Contains(last.Text, "Could not resume the sandbox") {
		t.Fatalf("last entry = %+v", last)
	}
	if got := userTexts(entries); !slices.Equal(got, []string{"first"}) || len(entries) < before {
		t.Fatalf("conversation after the failed resume: %q", got)
	}
	if h.fake.claude.count() != 1 {
		t.Fatalf("Claude ran %q", h.fake.claude.ran())
	}

	// Saved: a restart still has the message, and does not send it by itself.
	h.stop()
	h.start()
	h.waitStatus("stopped")
	if q := h.queue(); len(q.Queue) != 1 || q.Queue[0].Text != "second" || q.QueuePaused != queueFailed {
		t.Fatalf("after a restart: %+v", q)
	}

	// Trying again resumes the sandbox and sends it, once.
	if resp := postJSON(t, h.ts.URL+"/workspaces/"+h.ws.Name+"/queue/resume", `{}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("resume the queue = %d", resp.StatusCode)
	}
	h.waitRan("first", "second")
	if got := userTexts(h.history()); !slices.Equal(got, []string{"first", "second"}) {
		t.Fatalf("conversation = %q", got)
	}
	if last := h.fake.claude.last(); last.SessionID != testSessionID {
		t.Fatalf("the message did not continue the Claude session: %+v", last)
	}
	h.fake.mu.Lock()
	session := h.fake.sandboxes[h.ws.Name].session
	file, created := string(h.fake.files[session][dirty]), len(h.fake.created)
	h.fake.mu.Unlock()
	if session == old || file != "work in progress" || created != 1 {
		t.Fatalf("session %s (was %s), uncommitted file %q, %d sandboxes created", session, old, file, created)
	}
}

// TestSessionEndedUnnoticedIsResumedForTheMessage: the session ended but
// Mosso has not noticed (it believes the sandbox runs). The message finds
// out, resumes the sandbox and runs, without an error or an interruption.
func TestSessionEndedUnnoticedIsResumedForTheMessage(t *testing.T) {
	h := newPersistentHarness(t)
	h.send("first")
	h.waitRan("first")
	// Stop following, so that nothing notices the session end.
	ws := h.srv.workspaces[h.ws.Name]
	h.srv.mu.Lock()
	if ws.follower != nil {
		ws.follower()
	}
	h.srv.mu.Unlock()
	waitFor(t, func() bool {
		h.srv.mu.Lock()
		defer h.srv.mu.Unlock()
		return ws.follower == nil
	})
	h.fake.timeout(h.ws.Name)
	if st := h.status(); st.Status != "ready" {
		t.Fatalf("status = %+v, want Mosso unaware of the stop", st)
	}

	if st, _ := h.send("second"); st != "working" {
		t.Fatalf("send = %s", st)
	}
	h.waitRan("first", "second")
	entries := h.history()
	for _, e := range entries {
		if e.Type == "error" || (e.Type == "notice" && strings.HasPrefix(e.Text, "Interrupted")) {
			t.Fatalf("unexpected entry: %+v", e)
		}
	}
	if got := userTexts(entries); !slices.Equal(got, []string{"first", "second"}) {
		t.Fatalf("conversation = %q", got)
	}
	if s := h.fake.session(h.ws.Name); !strings.HasSuffix(s, "_2") {
		t.Fatalf("session = %s, want the resumed one", s)
	}
}
