# OpenAI Codex in a workspace

A workspace can run the official [Codex CLI](https://developers.openai.com/codex)
instead of Claude Code, with your own ChatGPT subscription (Plus, Pro,
Business, Edu or Enterprise). You choose the agent and its model when you
create the workspace (see [models.md](models.md)). Everything else works the
same way for both agents: the chat and its streaming, queued messages,
attachments, reconnecting after a restart, persistent sandboxes, Mosso's
GitHub and Google tools (over MCP), **Create PR** and terminating.

The code lives in `internal/codex` (install, models, the `codex exec --json`
parser, the login) and `internal/worker/codex.go` (running Codex in the
sandbox). `internal/server/agents.go` holds what the server does differently
for each agent.

## Setup

1. Install the Codex CLI on your machine (`npm install -g @openai/codex` or
   `brew install --cask codex`).
2. Sign in for Mosso:

   ```bash
   go run ./cmd/mosso auth codex            # opens the browser
   go run ./cmd/mosso auth codex --device-auth   # on a machine without a browser
   ```

   This runs `codex login` with a temporary `CODEX_HOME`, so the login is
   **Mosso's own**: it does not reuse or disturb the Codex login on your
   machine (the two would otherwise invalidate each other's refresh
   tokens). Mosso reads the `auth.json` that `codex login` wrote, stores it
   in its secret store and deletes the temporary copy. The secret store is
   the macOS Keychain (service `mosso`, account `codex-auth`), or elsewhere
   encrypted files in the data directory's `secrets/` under the key in
   `MOSSO_SECRETS_KEY` (the same store as the integrations' credentials;
   see [integrations.md](integrations.md)).
3. The sidebar shows **Codex ● ChatGPT sign-in**. Create a workspace and pick
   *Codex* as its agent.

To sign in again (another account, or after the login stopped working), run
`mosso auth codex` again: it replaces the stored login. `GET /codex/auth`
reports whether there is one (`{"configured": true, "source": …,
"last_refresh": …}`), never the login itself.

## How it works

1. **Install.** When a Codex workspace is created, Mosso installs the Codex
   CLI for the sandbox user from the official standalone release on GitHub
   (`codex-<arch>-unknown-linux-musl`, the latest release) into
   `~/.local/bin/codex`. It is statically linked, so it works on any sandbox
   image without Node.js. Claude Code is not installed in a Codex workspace.
2. **Run.** Each message is one non-interactive run in the checkout, started
   by the [worker](worker.md) as its child, with the prompt on stdin:

   ```
   codex exec --json --skip-git-repo-check --sandbox danger-full-access \
     -c approval_policy="never" -c cli_auth_credentials_store="file" \
     --model <id> -c developer_instructions="<Mosso's workspace prompt>" \
     -c mcp_servers.mosso.command="…/mosso-worker" -c mcp_servers.mosso.args=["mcp", …] \
     [resume <thread_id>] -
   ```

   Every setting is a command-line override, so no configuration file is
   written; a `~/.codex/config.toml` you put in the sandbox (for example from
   the setup script) still applies otherwise. Mosso's workspace prompt (how
   Git and Mosso's GitHub tools work, and the workspace's agent
   instructions) goes in `developer_instructions`, as it goes in
   `--append-system-prompt` for Claude Code. `OPENAI_API_KEY` and
   `CODEX_API_KEY` are removed from Codex's environment, so it never bills
   an API key instead of the subscription.
3. **Streaming.** Codex prints one JSON event per line. The worker turns
   them into the same events Claude Code's output gives, records them in its
   event log and Mosso streams them to the web UI:

   | Codex item | Shown as |
   | --- | --- |
   | `agent_message` | Codex's text; the last one is the turn's result |
   | `command_execution` | a `Bash` tool call with its output (failed if the exit code is not 0) |
   | `file_change` | a `FileChange` tool call listing the changed files |
   | `mcp_tool_call` | `mcp__<server>__<tool>`, as Claude Code names MCP tools, with the result or error |
   | `web_search` | a `WebSearch` tool call |
   | `todo_list` | a `TodoWrite` plan, each time it changes |
   | `reasoning` | not shown |

   `turn.completed` ends the turn; `turn.failed` ends it with Codex's error
   (for example a usage limit) shown in the chat. Tool results are cut at
   16 KiB, as for Claude.
4. **Sessions.** The `thread_id` Codex reports is the workspace's session:
   every follow-up runs `codex exec resume <thread_id>`. Codex keeps the
   thread under `~/.codex/sessions` in the sandbox, which persists with the
   workspace like Claude Code's transcripts, so conversations continue
   across session stops and Mosso restarts.
5. **Models.** The workspace's model is passed with `--model` on every
   turn, including resumed ones.

## The ChatGPT login

Codex reads its login from `~/.codex/auth.json`, so for each turn the worker
writes the login it received with the message to that file (mode `0600`,
created atomically) and removes it as soon as Codex exits. The login travels
like the Claude token: in the request body to the worker, through the Vercel
command API's environment, never in command arguments; and the access,
refresh and ID tokens are redacted from Codex's output before it is recorded.

**Refresh.** Codex refreshes its tokens about every 8 days (and after a 401)
and writes them back to `auth.json`; the old refresh token then stops
working. So after every Codex turn, and before sending the next one, Mosso
asks the worker for a refreshed login (`POST /codex/auth`). If Codex left a
different `auth.json`, the worker kept it (in memory, and in
`/vercel/sandbox/.mosso/codex-auth.json`, mode `0600`, so a session stop does
not lose it) and hands it over once; Mosso stores it in place of the old one
unless the stored one is at least as new (compared by `last_refresh`). This
follows OpenAI's guidance for running Codex with a ChatGPT login in
automation: seed `auth.json`, let Codex refresh it, persist the updated file.

**Limitation: concurrent refreshes.** OpenAI recommends one `auth.json` per
machine or serialized stream of runs. Mosso shares one login across
workspaces and keeps it current as above, which works as long as two
sandboxes do not refresh it at the same moment. If two Codex turns start at
once just when the login is due for its weekly refresh, one of them can
fail with an authentication error. Run `mosso auth codex` again if that
happens.

## Security model and limitations

The same model as for Claude Code applies (see
[claude-code.md](claude-code.md#security-model-and-limitations)):

- **The sandbox can use your subscription while Codex runs.** `auth.json` is
  on the sandbox's disk for the length of a turn, readable by the sandbox
  user, which is also the user Codex's commands run as. A prompt injection
  could read and exfiltrate it. Only point Codex at code you trust. If you
  suspect exposure, sign out of the affected sessions in your ChatGPT
  account's security settings and run `mosso auth codex` again.
- A refreshed login waits in the worker's state directory until Mosso takes
  it, normally within seconds of the turn's end.
- The refreshed login comes back to Mosso through the worker API, that is,
  in the output of a short command run through Vercel's command API (as the
  rest of the worker's answers do).
- **Approvals and Codex's own sandbox are off** (`--sandbox
  danger-full-access`, `approval_policy="never"`): nobody can approve a
  command in a headless run, and the Vercel Sandbox microVM is the
  isolation boundary, as with Claude Code's `bypassPermissions`.
- **Subscription use.** Every sandbox draws on your ChatGPT plan's Codex
  limits, shared with your other Codex use. When a limit is hit, the turn
  fails with Codex's message. Which models you can use depends on your
  plan. A ChatGPT login is meant for your own use: do not share a Mosso
  instance or the login with other people.
- Mosso never uses an OpenAI API key; `mosso auth codex` refuses an
  `auth.json` that holds one instead of a ChatGPT sign-in.

## Tests

`go test ./...` covers: parsing `codex exec --json` output (every item type,
failed turns, runs that end without a turn), the command line, the login's
parsing, comparison and redaction (`internal/codex`); the worker running a
fake `codex` binary: the login file's mode and removal, the API key kept
away, redaction, resuming the thread, a refreshed login kept and handed over
once, also after a worker restart (`internal/worker`); and the server over a
fake sandbox: creating Codex workspaces (the Codex CLI installed, not Claude
Code), the agent and model choice and validation, every turn sent with the
agent, model and login, the refreshed login stored and used for the next
turn but never replaced by an older one, a restart keeping the workspace's
agent, and the errors without a login (`internal/server`).

**Not verified by the author:** a live run against the real Codex CLI and a
ChatGPT account, in a real Vercel Sandbox. The command line follows the
Codex documentation (`codex exec --json`, `resume`, `--sandbox`, `-c`
overrides for `developer_instructions` and `mcp_servers`); check it with
`codex exec --help` if a Codex release changes them.
