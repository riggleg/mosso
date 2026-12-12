package worker

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	testThread  = "0199a213-81c0-7800-8aa1-bbab2a035a53"
	codexAccess = "access-token-for-the-worker-test"
	codexAuth   = `{"OPENAI_API_KEY":null,"tokens":{"id_token":"id-token-worker-test","access_token":"` + codexAccess + `","refresh_token":"refresh-token-worker-test","account_id":"acc"},"last_refresh":"2026-12-01T00:00:00Z"}`
	// refreshedAuth is what the fake writes when the prompt says "refresh".
	refreshedAuth = `{"OPENAI_API_KEY":null,"tokens":{"id_token":"id-token-2","access_token":"access-token-2","refresh_token":"refresh-token-2","account_id":"acc"},"last_refresh":"2026-12-10T00:00:00Z"}`
)

// fakeCodex is a stand-in for the codex binary. It records its arguments
// and what it found (the auth.json's mode, whether an API key reached it),
// prints `codex exec --json` events that leak the access token, and, when
// the prompt says "refresh", rewrites auth.json as Codex does when it
// refreshes its tokens.
const fakeCodex = `#!/bin/bash
prompt=$(cat)
printf '%s\n' "$*" >> "$MOSSO_TEST_DIR/args"
auth="$CODEX_HOME/auth.json"
stat -c %a "$auth" > "$MOSSO_TEST_DIR/mode"
echo "api_key=${OPENAI_API_KEY-unset}" > "$MOSSO_TEST_DIR/env"
tid="` + testThread + `"
args=("$@")
for i in "${!args[@]}"; do
  if [ "${args[$i]}" = resume ]; then tid=${args[$((i+1))]}; fi
done
echo "{\"type\":\"thread.started\",\"thread_id\":\"$tid\"}"
echo '{"type":"turn.started"}'
echo '{"type":"item.started","item":{"id":"item_1","type":"command_execution","command":"ls","aggregated_output":"","exit_code":null,"status":"in_progress"}}'
echo '{"type":"item.completed","item":{"id":"item_1","type":"command_execution","command":"ls","aggregated_output":"README.md","exit_code":0,"status":"completed"}}'
tok=$(sed -E 's/.*"access_token":"([^"]+)".*/\1/' "$auth")
echo "{\"type\":\"item.completed\",\"item\":{\"id\":\"item_2\",\"type\":\"agent_message\",\"text\":\"you said $prompt with $tok in $PWD\"}}"
case "$prompt" in *refresh*) printf '%s' '` + refreshedAuth + `' > "$auth";; esac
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
	if resp := post(t, url+"/codex/auth", nil); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("take = %d", resp.StatusCode)
	}
	raw, _ := os.ReadFile(filepath.Join(os.Getenv("MOSSO_TEST_STATE"), "events.jsonl"))
	if strings.Contains(string(raw), codexAccess) || strings.Contains(string(raw), "refresh-token-worker-test") {
		t.Fatal("the login leaked into the event log")
	}

	// A follow-up resumes the thread, and Codex refreshes its login: the
	// worker keeps the new one until the server takes it, once.
	msg = Message{Agent: AgentCodex, Text: "refresh", Prompt: "please refresh", Dir: work, Token: codexAuth, SessionID: testThread}
	if resp := post(t, url+"/messages", msg); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("follow-up status = %d", resp.StatusCode)
	}
	waitFor(t, func() bool { return getStatus(t, url).State == "idle" })
	w.Wait()
	args, _ := os.ReadFile(filepath.Join(dir, "args"))
	lines := strings.Split(strings.TrimSpace(string(args)), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], "--model gpt-6.2-sol") || !strings.Contains(lines[0], `developer_instructions="be brief"`) ||
		strings.Contains(lines[0], "resume") || !strings.HasSuffix(lines[1], "resume "+testThread+" -") {
		t.Fatalf("args =\n%s", args)
	}
	if _, err := os.Stat(filepath.Join(dir, "state", "codex-auth.json")); err != nil {
		t.Fatalf("the refreshed login is not kept on disk: %v", err)
	}
	// A restarted worker still has it, from its file.
	w.codexAuth = ""
	resp := post(t, url+"/codex/auth", nil)
	var body struct{ Auth string }
	_ = json.NewDecoder(resp.Body).Decode(&body)
	if resp.StatusCode != http.StatusOK || body.Auth != refreshedAuth {
		t.Fatalf("take = %d %q", resp.StatusCode, body.Auth)
	}
	if resp := post(t, url+"/codex/auth", nil); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("second take = %d", resp.StatusCode)
	}
	if _, err := os.Stat(filepath.Join(dir, "state", "codex-auth.json")); !os.IsNotExist(err) {
		t.Fatal("the refreshed login was not removed once taken")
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
