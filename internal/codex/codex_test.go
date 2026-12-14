package codex

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/riggleg/mosso/internal/claude"
)

const thread = "0199a213-81c0-7800-8aa1-bbab2a035a53"

// sample is `codex exec --json` output covering every item type Mosso
// shows, plus lines it must skip.
const sample = `Reading prompt from stdin...
{"type":"thread.started","thread_id":"` + thread + `"}
{"type":"turn.started"}
{"type":"item.completed","item":{"id":"item_0","type":"reasoning","text":"**Planning**"}}
{"type":"item.started","item":{"id":"item_1","type":"todo_list","items":[{"text":"look","completed":false},{"text":"fix","completed":false}]}}
{"type":"item.started","item":{"id":"item_2","type":"command_execution","command":"bash -lc ls","aggregated_output":"","exit_code":null,"status":"in_progress"}}
{"type":"item.completed","item":{"id":"item_2","type":"command_execution","command":"bash -lc ls","aggregated_output":"README.md\n","exit_code":0,"status":"completed"}}
{"type":"item.updated","item":{"id":"item_1","type":"todo_list","items":[{"text":"look","completed":true},{"text":"fix","completed":false}]}}
{"type":"item.updated","item":{"id":"item_1","type":"todo_list","items":[{"text":"look","completed":true},{"text":"fix","completed":false}]}}
{"type":"item.completed","item":{"id":"item_3","type":"command_execution","command":"false","aggregated_output":"","exit_code":1,"status":"failed"}}
{"type":"item.completed","item":{"id":"item_4","type":"file_change","changes":[{"path":"/w/README.md","kind":"update"}],"status":"completed"}}
{"type":"item.started","item":{"id":"item_5","type":"mcp_tool_call","server":"mosso","tool":"github_push","arguments":{"branch":"x"},"status":"in_progress"}}
{"type":"item.completed","item":{"id":"item_5","type":"mcp_tool_call","server":"mosso","tool":"github_push","arguments":{"branch":"x"},"result":{"content":[{"type":"text","text":"pushed"}]},"status":"completed"}}
{"type":"item.completed","item":{"id":"item_6","type":"mcp_tool_call","server":"mosso","tool":"github_checks","arguments":null,"error":{"message":"no PR"},"status":"failed"}}
{"type":"item.completed","item":{"id":"item_7","type":"web_search","query":"codex docs"}}
{"type":"error","message":"Reconnecting... 1/5"}
{"type":"item.completed","item":{"id":"item_8","type":"agent_message","text":"Done: fixed it."}}
{"type":"turn.completed","usage":{"input_tokens":10,"cached_input_tokens":0,"output_tokens":5}}
`

func TestParseStream(t *testing.T) {
	var session string
	var streamed []claude.Event
	p := NewStreamParser(func(id string) { session = id }, func(e claude.Event) { streamed = append(streamed, e) })
	for _, l := range strings.Split(sample, "\n") {
		p.Line(l)
	}
	turn, err := p.Finish()
	if err != nil {
		t.Fatal(err)
	}
	if session != thread || turn.SessionID != thread {
		t.Fatalf("session = %q, turn %q", session, turn.SessionID)
	}
	if turn.Result != "Done: fixed it." || turn.IsError || turn.Subtype != "success" {
		t.Fatalf("turn = %+v", turn)
	}
	var got []string
	for _, e := range turn.Events {
		got = append(got, e.Type+":"+e.Name+e.ToolUseID)
	}
	want := []string{
		"tool_use:TodoWriteitem_1#1", "tool_result:item_1#1",
		"tool_use:Bashitem_2", "tool_result:item_2",
		"tool_use:TodoWriteitem_1#2", "tool_result:item_1#2", // the repeated update is not shown again
		"tool_use:Bashitem_3", "tool_result:item_3",
		"tool_use:FileChangeitem_4", "tool_result:item_4",
		"tool_use:mcp__mosso__github_pushitem_5", "tool_result:item_5",
		"tool_use:mcp__mosso__github_checksitem_6", "tool_result:item_6",
		"tool_use:WebSearchitem_7", "tool_result:item_7",
		"text:",
	}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("events =\n%s\nwant\n%s", strings.Join(got, " "), strings.Join(want, " "))
	}
	if len(streamed) != len(turn.Events) {
		t.Fatalf("streamed %d events, kept %d", len(streamed), len(turn.Events))
	}
	ev := func(i int) claude.Event { return turn.Events[i] }
	if string(ev(2).Input) != `{"command":"bash -lc ls"}` || ev(3).Content != "README.md\n" || ev(3).IsError {
		t.Fatalf("command = %+v %+v", ev(2), ev(3))
	}
	if ev(7).Content != "exit code 1" || !ev(7).IsError {
		t.Fatalf("failed command = %+v", ev(7))
	}
	var todos struct {
		Todos []struct{ Content, Status string }
	}
	_ = json.Unmarshal(ev(4).Input, &todos)
	if len(todos.Todos) != 2 || todos.Todos[0].Status != "completed" || todos.Todos[1].Content != "fix" {
		t.Fatalf("plan = %s", ev(4).Input)
	}
	if !strings.Contains(string(ev(8).Input), "/w/README.md") || ev(9).Content != "update /w/README.md" {
		t.Fatalf("file change = %+v %+v", ev(8), ev(9))
	}
	if string(ev(10).Input) != `{"branch":"x"}` || ev(11).Content != "pushed" || ev(11).IsError {
		t.Fatalf("mcp = %+v %+v", ev(10), ev(11))
	}
	if string(ev(12).Input) != `{}` || ev(13).Content != "no PR" || !ev(13).IsError {
		t.Fatalf("mcp error = %+v %+v", ev(12), ev(13))
	}
}

func TestParseStreamFailures(t *testing.T) {
	turn, err := ParseStream(`{"type":"thread.started","thread_id":"` + thread + `"}
{"type":"turn.failed","error":{"message":"You've hit your usage limit."}}`)
	if err != nil {
		t.Fatal(err)
	}
	if !turn.IsError || turn.Result != "You've hit your usage limit." || turn.SessionID != thread {
		t.Fatalf("turn = %+v", turn)
	}
	// No turn end: the last error explains.
	if _, err := ParseStream(`{"type":"error","message":"401 Unauthorized"}`); err == nil || !strings.Contains(err.Error(), "401 Unauthorized") {
		t.Fatalf("err = %v", err)
	}
	if _, err := ParseStream("not json\n"); err == nil {
		t.Fatal("no result: want an error")
	}
}

func TestArgs(t *testing.T) {
	got := Args(RunOptions{Model: "gpt-6.2-sol", Instructions: "say \"hi\"\n<now>", MCP: []string{"/w/mosso-worker", "mcp", "-worker", "http://127.0.0.1:7777"}, ToolTimeout: 9 * time.Minute})
	s := strings.Join(got, " ")
	for _, want := range []string{
		"exec --json --skip-git-repo-check --sandbox danger-full-access",
		`-c approval_policy="never"`,
		`-c cli_auth_credentials_store="file"`,
		"--model gpt-6.2-sol",
		`-c developer_instructions="say \"hi\"\n<now>"`,
		`-c mcp_servers.mosso.command="/w/mosso-worker"`,
		`-c mcp_servers.mosso.args=["mcp","-worker","http://127.0.0.1:7777"]`,
		"-c mcp_servers.mosso.tool_timeout_sec=540",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("args lack %q:\n%s", want, s)
		}
	}
	if got[len(got)-1] != "-" || strings.Contains(s, "resume") {
		t.Fatalf("args = %s", s)
	}
	got = Args(RunOptions{SessionID: thread})
	if n := len(got); got[n-3] != "resume" || got[n-2] != thread || got[n-1] != "-" {
		t.Fatalf("resume args = %q", got)
	}
}

func authJSON(access, refresh, last string) string {
	return `{"auth_mode":"chatgpt","OPENAI_API_KEY":null,"tokens":{"id_token":"id-token-for-tests","access_token":"` + access + `","refresh_token":"` + refresh + `","account_id":"acc"},"last_refresh":"` + last + `"}`
}

func TestAuth(t *testing.T) {
	a, err := ParseAuth(authJSON("access-111111111", "refresh-11111111", "2026-12-01T00:00:00Z"))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := ParseAuth(authJSON("access-222222222", "refresh-22222222", "2026-12-09T00:00:00Z"))
	noTime, _ := ParseAuth(`{"tokens":{"access_token":"access-3","refresh_token":"refresh-3"}}`)
	if !b.NewerThan(a) || a.NewerThan(b) || a.NewerThan(a) || noTime.NewerThan(a) || !a.NewerThan(noTime) {
		t.Fatal("NewerThan")
	}
	if a.Hash() == b.Hash() || len(a.Hash()) != 64 || strings.Contains(a.Hash(), "access") {
		t.Fatal("Hash")
	}
	if got := a.Redact("tok access-111111111 and refresh-11111111 id-token-for-tests"); strings.Contains(got, "1111") || strings.Contains(got, "id-token") {
		t.Fatalf("redacted = %q", got)
	}
	if s := (struct{ A Auth }{a}); strings.Contains(func() string { b, _ := json.Marshal(s); return string(b) }(), "access") {
		t.Fatal("Auth marshals its content")
	}
	for _, bad := range []string{"", "{", `{"OPENAI_API_KEY":"sk-proj-x"}`, `{"auth_mode":"apikey","OPENAI_API_KEY":"x"}`, `{"tokens":{"access_token":"a"}}`} {
		if _, err := ParseAuth(bad); err == nil {
			t.Errorf("ParseAuth(%q): want an error", bad)
		} else if bad != "" && strings.Contains(err.Error(), bad) {
			t.Errorf("error echoes the content: %v", err)
		}
	}
}

func TestModels(t *testing.T) {
	if !KnownModel(DefaultModel) {
		t.Fatal("the default model is not offered")
	}
	for _, m := range Models {
		if claude.KnownModel(m.ID) || !claude.ValidModelID(m.ID) {
			t.Errorf("model %s collides with a Claude model or is not a valid ID", m.ID)
		}
	}
}

func TestIsAuthFailure(t *testing.T) {
	for _, msg := range []string{
		"Your access token could not be refreshed. Please log out and sign in again.",
		"Your refresh token has already been used to generate a new access token. Please try signing in again.",
		"unexpected status 401 Unauthorized",
		"Not logged in. Run `codex login` or set CODEX_API_KEY.",
	} {
		if !IsAuthFailure(msg) {
			t.Errorf("not an auth failure: %q", msg)
		}
	}
	for _, msg := range []string{"You've hit your usage limit.", "stream disconnected before completion", "exit code 1"} {
		if IsAuthFailure(msg) {
			t.Errorf("an auth failure: %q", msg)
		}
	}
}

// TestActive: a turn counts as started once Codex does something, not for
// notices or reasoning (Codex reports a missing helper as an error item
// before the turn starts).
func TestActive(t *testing.T) {
	p := NewStreamParser(nil, nil)
	p.Line(`{"type":"thread.started","thread_id":"` + thread + `"}`)
	p.Line(`{"type":"item.completed","item":{"id":"item_0","type":"error","message":"Code Mode is unavailable"}}`)
	p.Line(`{"type":"item.completed","item":{"id":"item_1","type":"reasoning","text":"hm"}}`)
	if p.Active() {
		t.Fatal("active after a notice and reasoning")
	}
	p.Line(`{"type":"item.started","item":{"id":"item_2","type":"command_execution","command":"ls","status":"in_progress"}}`)
	if !p.Active() {
		t.Fatal("not active after a command")
	}
}

// TestInstallVerifiesChecksum runs the install script with a curl that
// returns a tampered archive: nothing is installed.
func TestInstallVerifiesChecksum(t *testing.T) {
	if _, err := exec.LookPath("sha256sum"); err != nil {
		t.Skip("no sha256sum")
	}
	home, bin := t.TempDir(), t.TempDir()
	// curl -fsSL -o FILE URL: write junk to FILE.
	fake := "#!/bin/sh\nwhile [ $# -gt 0 ]; do if [ \"$1\" = -o ]; then echo tampered > \"$2\"; fi; shift; done\n"
	if err := os.WriteFile(filepath.Join(bin, "curl"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", "-c", installScript)
	cmd.Env = append(os.Environ(), "HOME="+home, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "does not have the expected SHA-256") {
		t.Fatalf("install = %v: %s", err, out)
	}
	if _, err := os.Stat(filepath.Join(home, ".local/bin/codex")); !os.IsNotExist(err) {
		t.Fatal("a tampered codex was installed")
	}
	if !strings.Contains(installScript, "rust-v$version") || !strings.Contains(installScript, "version="+Version) {
		t.Fatal("the script does not download the pinned version")
	}
	for arch, sums := range checksums {
		if len(sums.codex) != 64 || len(sums.host) != 64 || !strings.Contains(installScript, sums.codex) || !strings.Contains(installScript, sums.host) {
			t.Errorf("%s checksums missing from the script", arch)
		}
	}
}
