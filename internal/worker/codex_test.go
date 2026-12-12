package worker

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/riggleg/mosso/internal/codex"
)

const (
	testThread  = "0199a213-81c0-7800-8aa1-bbab2a035a53"
	codexAccess = "access-token-for-the-worker-test"
	codexAuth   = `{"OPENAI_API_KEY":null,"tokens":{"id_token":"id-token-worker-test","access_token":"` + codexAccess + `","refresh_token":"refresh-token-worker-test","account_id":"acc"},"last_refresh":"2026-12-01T00:00:00Z"}`
	// refreshedAuth is what the fake writes when the prompt says "refresh".
	refreshedAccess = "access-token-after-the-refresh"
	refreshedAuth   = `{"auth_mode":"chatgpt","OPENAI_API_KEY":null,"tokens":{"id_token":"id-token-2","access_token":"` + refreshedAccess + `","refresh_token":"refresh-token-2","account_id":"acc"},"last_refresh":"2026-12-10T00:00:00Z"}`
)

// fakeCodex is a stand-in for the codex binary. It records its arguments
// and what it found (the auth.json's mode and access token, whether an API
// key reached it) and prints `codex exec --json` events. With "refresh" in
// the prompt it first rewrites auth.json, as Codex does when it refreshes
// its tokens; either way its reply leaks the access token it then has.
// "authfail" fails to sign in before doing anything, "lateauth" after
// running a command, as Codex does when its refresh token was used.
const fakeCodex = `#!/bin/bash
prompt=$(cat)
printf '%s\n' "$*" >> "$MOSSO_TEST_DIR/args"
auth="$CODEX_HOME/auth.json"
stat -c %a "$auth" > "$MOSSO_TEST_DIR/mode"
sed -E 's/.*"access_token":"([^"]+)".*/\1/' "$auth" > "$MOSSO_TEST_DIR/started-with"
echo "api_key=${OPENAI_API_KEY-unset}" > "$MOSSO_TEST_DIR/env"
tid="` + testThread + `"
args=("$@")
for i in "${!args[@]}"; do
  if [ "${args[$i]}" = resume ]; then tid=${args[$((i+1))]}; fi
done
fail='{"type":"turn.failed","error":{"message":"Your access token could not be refreshed. Please log out and sign in again."}}'
echo "{\"type\":\"thread.started\",\"thread_id\":\"$tid\"}"
echo '{"type":"turn.started"}'
case "$prompt" in *authfail*) echo "$fail"; exit 1;; esac
case "$prompt" in *refresh*) printf '%s' '` + refreshedAuth + `' > "$auth"; sleep 0.05;; esac
echo '{"type":"item.started","item":{"id":"item_1","type":"command_execution","command":"ls","aggregated_output":"","exit_code":null,"status":"in_progress"}}'
echo '{"type":"item.completed","item":{"id":"item_1","type":"command_execution","command":"ls","aggregated_output":"README.md","exit_code":0,"status":"completed"}}'
case "$prompt" in *lateauth*) echo "$fail"; exit 1;; esac
tok=$(sed -E 's/.*"access_token":"([^"]+)".*/\1/' "$auth")
echo "{\"type\":\"item.completed\",\"item\":{\"id\":\"item_2\",\"type\":\"agent_message\",\"text\":\"you said $prompt with $tok in $PWD\"}}"
case "$prompt" in *crash*) echo "codex: boom" >&2; exit 2;; esac
echo '{"type":"turn.completed","usage":{"input_tokens":1,"output_tokens":1}}'
`

func newCodexWorker(t *testing.T) (*Server, string, string, string) {
	t.Helper()
	w, ts, state, _ := newTestWorker(t)
	t.Setenv("MOSSO_TEST_STATE", state)
	dir := t.TempDir()
	path := filepath.Join(dir, "codex")
	if err := os.WriteFile(path, []byte(fakeCodex), 0o755); err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(dir, "home")
	t.Setenv("CODEX_HOME", home)
	t.Setenv("MOSSO_TEST_DIR", dir)
	t.Setenv("OPENAI_API_KEY", "sk-proj-must-not-reach-codex")
	w.SetCodexPath(path)
	w.SetCodexAuthFile(filepath.Join(dir, "state", "codex-auth.json"))
	return w, ts.URL, dir, home
}

func TestCodexTurn(t *testing.T) {
	w, url, dir, home := newCodexWorker(t)
	work := t.TempDir()
	msg := Message{Agent: AgentCodex, Text: "hi", Prompt: "hi", Dir: work, Token: codexAuth, Model: "gpt-6.2-sol", SystemPrompt: "be brief"}
	if resp := post(t, url+"/messages", msg); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	waitFor(t, func() bool { return getStatus(t, url).State == "idle" })
	w.Wait()
	events := getEvents(t, url, 0)
	if got := types(events); got != "user session claude:tool_use claude:tool_result claude:text result" {
		t.Fatalf("events = %s", got)
	}
	if events[1].SessionID != testThread || events[2].Event.Name != "Bash" || events[3].Event.Content != "README.md" {
		t.Fatalf("events = %+v", events[1:4])
	}
	text := events[4].Event.Text
	if strings.Contains(text, codexAccess) || !strings.Contains(text, "[REDACTED]") || !strings.Contains(text, work) {
		t.Fatalf("text = %q: token not redacted, or wrong directory", text)
	}
	last := events[len(events)-1]
	if last.Result == nil || last.Result.IsError || !strings.HasPrefix(last.Result.Text, "you said hi") || last.Result.Model != "gpt-6.2-sol" || last.SessionID != testThread {
		t.Fatalf("result = %+v", last)
	}
	// Codex had its login, readable by the user only, and no API key;
	// the login is gone once the turn ended.
	if mode, _ := os.ReadFile(filepath.Join(dir, "mode")); strings.TrimSpace(string(mode)) != "600" {
		t.Fatalf("auth.json mode = %s", mode)
	}
	if env, _ := os.ReadFile(filepath.Join(dir, "env")); strings.TrimSpace(string(env)) != "api_key=unset" {
		t.Fatalf("codex saw %s", env)
	}
	if _, err := os.Stat(filepath.Join(home, "auth.json")); !os.IsNotExist(err) {
		t.Fatalf("auth.json left behind: %v", err)
	}
	// Nothing was refreshed.
	if code, _ := pendingAuth(t, url); code != http.StatusNoContent {
		t.Fatalf("GET /codex/auth = %d", code)
	}
	raw, _ := os.ReadFile(filepath.Join(os.Getenv("MOSSO_TEST_STATE"), "events.jsonl"))
	if strings.Contains(string(raw), codexAccess) || strings.Contains(string(raw), "refresh-token-worker-test") {
		t.Fatal("the login leaked into the event log")
	}

	// A follow-up resumes the thread, and Codex refreshes its login, then
	// prints the new access token: it is redacted too, and the worker
	// keeps the new login until the server says it stored it.
	msg = Message{Agent: AgentCodex, Text: "refresh", Prompt: "please refresh", Dir: work, Token: codexAuth, SessionID: testThread}
	runCodexMessage(t, w, url, msg)
	args, _ := os.ReadFile(filepath.Join(dir, "args"))
	lines := strings.Split(strings.TrimSpace(string(args)), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], "--model gpt-6.2-sol") || !strings.Contains(lines[0], `developer_instructions="be brief"`) ||
		strings.Contains(lines[0], "resume") || !strings.HasSuffix(lines[1], "resume "+testThread+" -") {
		t.Fatalf("args =\n%s", args)
	}
	raw, _ = os.ReadFile(filepath.Join(os.Getenv("MOSSO_TEST_STATE"), "events.jsonl"))
	if strings.Contains(string(raw), refreshedAccess) || !strings.Contains(string(raw), "with [REDACTED] in") {
		t.Fatal("the refreshed access token was not redacted")
	}
	if _, err := os.Stat(filepath.Join(dir, "state", "codex-auth.json")); err != nil {
		t.Fatalf("the refreshed login is not kept on disk: %v", err)
	}

	// The server stored an older login and sends it: the worker uses the
	// newer one it still holds.
	runCodexMessage(t, w, url, Message{Agent: AgentCodex, Text: "again", Prompt: "again", Dir: work, Token: codexAuth})
	if got, _ := os.ReadFile(filepath.Join(dir, "started-with")); strings.TrimSpace(string(got)) != refreshedAccess {
		t.Fatalf("Codex started with %q, not the refreshed login", got)
	}

	// A restarted worker still has it, from its file; reading it does not
	// remove it, nor does an acknowledgement of another login.
	w.codexAuth = ""
	for range 2 {
		if code, auth := pendingAuth(t, url); code != http.StatusOK || auth != refreshedAuth {
			t.Fatalf("GET /codex/auth = %d %q", code, auth)
		}
	}
	ack(t, url, codex.Auth(codexAuth).Hash())
	if code, _ := pendingAuth(t, url); code != http.StatusOK {
		t.Fatal("acknowledging another login removed the refreshed one")
	}
	// Once the server says it stored this one, it is gone.
	ack(t, url, codex.Auth(refreshedAuth).Hash())
	if code, _ := pendingAuth(t, url); code != http.StatusNoContent {
		t.Fatalf("after the acknowledgement: %d", code)
	}
	if _, err := os.Stat(filepath.Join(dir, "state", "codex-auth.json")); !os.IsNotExist(err) {
		t.Fatal("the refreshed login was not removed once acknowledged")
	}
}

func runCodexMessage(t *testing.T, w *Server, url string, msg Message) []Event {
	t.Helper()
	before := getStatus(t, url).Seq
	if resp := post(t, url+"/messages", msg); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	waitFor(t, func() bool { st := getStatus(t, url); return st.State == "idle" && st.Seq > before+1 })
	w.Wait()
	return getEvents(t, url, before)
}

func pendingAuth(t *testing.T, url string) (int, string) {
	t.Helper()
	resp, err := http.Get(url + "/codex/auth")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body struct{ Auth string }
	_ = json.NewDecoder(resp.Body).Decode(&body)
	return resp.StatusCode, body.Auth
}

func ack(t *testing.T, url, hash string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodDelete, url+"/codex/auth?sha256="+hash, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE /codex/auth = %d", resp.StatusCode)
	}
}

// TestCodexLoginFailure: a login that fails before Codex did anything ends
// the task with ReasonCodexAuth, so the server may send it again; once
// Codex did something, it is a plain error, never run again.
func TestCodexLoginFailure(t *testing.T) {
	w, url, _, _ := newCodexWorker(t)
	work := t.TempDir()
	events := runCodexMessage(t, w, url, Message{Agent: AgentCodex, Text: "x", Prompt: "authfail", Dir: work, Token: codexAuth, Retry: true})
	if events[0].Type != EventUser || !events[0].Retry {
		t.Fatalf("user event = %+v", events[0])
	}
	last := events[len(events)-1]
	if last.Type != EventError || last.Reason != ReasonCodexAuth || !strings.Contains(last.Text, "could not be refreshed") {
		t.Fatalf("last event = %+v", last)
	}
	events = runCodexMessage(t, w, url, Message{Agent: AgentCodex, Text: "x", Prompt: "lateauth", Dir: work, Token: codexAuth})
	last = events[len(events)-1]
	if last.Type != EventResult || last.Result == nil || !last.Result.IsError || last.Reason != "" || events[0].Retry {
		t.Fatalf("after activity: %+v", last)
	}
}

func TestCodexFailures(t *testing.T) {
	w, url, _, _ := newCodexWorker(t)
	work := t.TempDir()
	// A crash before the turn ends is an error with Codex's stderr.
	post(t, url+"/messages", Message{Agent: AgentCodex, Text: "crash", Prompt: "crash", Dir: work, Token: codexAuth})
	waitFor(t, func() bool { return getStatus(t, url).State == "idle" })
	w.Wait()
	events := getEvents(t, url, 0)
	last := events[len(events)-1]
	if last.Type != EventError || !strings.Contains(last.Text, "codex: boom") || !strings.Contains(last.Text, "code 2") {
		t.Fatalf("last event = %+v", last)
	}
	// A credential that is not a ChatGPT login never reaches Codex.
	n := len(events)
	post(t, url+"/messages", Message{Agent: AgentCodex, Text: "x", Prompt: "x", Dir: work, Token: `{"OPENAI_API_KEY":"sk-proj-1"}`})
	waitFor(t, func() bool { return getStatus(t, url).State == "idle" && len(getEvents(t, url, 0)) > n+1 })
	w.Wait()
	events = getEvents(t, url, 0)
	if last := events[len(events)-1]; last.Type != EventError || !strings.Contains(last.Text, "API key") {
		t.Fatalf("last event = %+v", last)
	}
	// Unknown agents are refused.
	if resp := post(t, url+"/messages", Message{Agent: "pi", Text: "x", Prompt: "x", Dir: work, Token: "t"}); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("unknown agent: status %d", resp.StatusCode)
	}
}
