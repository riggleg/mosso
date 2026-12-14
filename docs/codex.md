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

1. Install the Codex CLI on the machine that runs Mosso (`npm install -g
   @openai/codex` or `brew install --cask codex`).
2. Sign in for Mosso, in the web UI or in a terminal:

   - **Settings → Codex → Sign in with ChatGPT** (or **Sign in** next to
     Codex in the sidebar). Mosso runs `codex login --device-auth` on its
     machine and shows the verification URL and one-time code Codex prints.
     Open the URL, sign in with your ChatGPT account and enter the code
     (it expires after 15 minutes); the page updates by itself once Codex
     has saved the login. **Cancel** stops the sign-in. If Codex fails
     (for example, device code sign-in is not enabled for your ChatGPT
     workspace), its message is shown; use the terminal then.
   - In a terminal:

     ```bash
     go run ./cmd/mosso auth codex            # opens the browser
     go run ./cmd/mosso auth codex --device-auth   # on a machine without a browser
     ```

   Both run `codex login` with a temporary `CODEX_HOME`, so the login is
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

To sign in again (another account, or after the login stopped working), use
**Sign in again** in Settings or run `mosso auth codex` again: the new login
replaces the stored one. **Disconnect** in Settings deletes the stored
login; Codex workspaces cannot run until you sign in again. A turn that is
already running finishes with the login its sandbox has, and a login that
sandbox refreshed is then dropped instead of stored. Disconnecting does not
sign the login out at OpenAI: to revoke it, sign out of its sessions in your
ChatGPT account's security settings.

The API behind Settings:

| Request | Does |
| --- | --- |
| `GET /codex/auth` | whether there is a login (`{"configured": true, "source": …, "last_refresh": …}`), never the login itself; and the sign-in started in Settings, if any: `"login": {"state": "starting" \| "waiting" \| "failed", "url", "code", "expires_at", "error"}` |
| `POST /codex/auth/login` | starts a device code sign-in, or returns the one in progress; answers with its `login` once Codex printed the code |
| `DELETE /codex/auth/login` | cancels the sign-in in progress (stops `codex login`), or clears a failed one |
| `DELETE /codex/auth` | deletes the stored login |

One sign-in runs at a time, for at most 16 minutes; it stops with Mosso.
The device code is shown only on Mosso's loopback-only web UI. As Codex
itself warns, only enter a code you started: a device code someone else
gives you would sign *their* Codex in to your account.

## How it works

1. **Install.** When a Codex workspace is created, Mosso installs a
   **pinned** Codex CLI release (`Version` in `internal/codex/codex.go`,
   currently 0.177.3) for the sandbox user from the official standalone
   release on GitHub: `codex-<arch>-unknown-linux-musl` and
   `codex-code-mode-host-<arch>-unknown-linux-musl`, which Codex looks for
   next to itself, into `~/.local/bin`. Each archive is checked against the
   SHA-256 digest pinned in the code before anything is extracted; a
   mismatch stops the install. A sandbox with another version installed gets
   the pinned one. The binaries are statically linked, so they work on any
   sandbox image without Node.js (the image needs `sha256sum`, part of
   coreutils). Claude Code is not installed in a Codex workspace.

   To upgrade, change `Version` and the digests together: GitHub shows each
   asset's SHA-256 on the release page (and as `digest` in the releases
   API); check that a downloaded archive matches before committing it.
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
working. The worker checks `auth.json` before handling each line of Codex's
output and at the end of the turn, so it notices a refresh at once: it
redacts the new tokens too, and keeps the new login (in memory, and in
`/vercel/sandbox/.mosso/codex-auth.json`, mode `0600`, so a session stop or a
worker restart does not lose it).

After every Codex turn, and before sending the next one, Mosso reads the
refreshed login from the worker (`GET /codex/auth`) and stores it in place of
the old one, unless the stored one is at least as new (a later
`last_refresh`). Only then does it tell the worker it may forget it
(`DELETE /codex/auth?sha256=<hash of that login>`); the worker forgets it only
if it still holds exactly that login. If storing fails, the sandbox keeps the
login, uses it for its next turns (it is newer than the one Mosso sends), and
Mosso tries to store it again after the next turn. This follows OpenAI's
guidance for running Codex with a ChatGPT login in automation: seed
`auth.json`, let Codex refresh it, persist the updated file.

**Concurrent refreshes.** OpenAI recommends one `auth.json` per machine or
serialized stream of runs. Mosso shares one login across workspaces and does
not serialize turns. If one workspace's Codex refreshes the login while
another's starts with the old one, the second fails to sign in ("Your access
token could not be refreshed"). Then:

- If Codex had not done anything yet (no message, command, file change or
  tool call), the worker marks the error (`reason: "codex_auth"`). Mosso
  collects refreshed logins from every running Codex workspace (the one that
  refreshed has it already, even mid-turn), and if the stored login is now
  newer than the one the failed turn used, it sends the message again with
  it, **once**. The chat shows the message once, the error, and a notice
  that it was sent again. The thread the failed attempt started is empty and
  is not resumed.
- If Codex had already done something, the turn is never run again: it ends
  with Codex's error, as any failure does.
- If no newer login exists, the chat says so; the next message uses the
  newest stored login. If it keeps failing, sign in again (Settings, or
  `mosso auth codex`).

## Security model and limitations

The same model as for Claude Code applies (see
[claude-code.md](claude-code.md#security-model-and-limitations)):

- **The sandbox can use your subscription while Codex runs.** `auth.json` is
  on the sandbox's disk for the length of a turn, readable by the sandbox
  user, which is also the user Codex's commands run as. A prompt injection
  could read and exfiltrate it. Only point Codex at code you trust. If you
  suspect exposure, sign out of the affected sessions in your ChatGPT
  account's security settings and sign in again (Settings, or `mosso auth
  codex`).
- A refreshed login waits in the worker's state directory until Mosso has
  stored it, normally within seconds of the turn's end.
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
- Mosso never uses an OpenAI API key; signing in refuses an
  `auth.json` that holds one instead of a ChatGPT sign-in.

## Tests

`go test ./...` covers: parsing `codex exec --json` output (every item type,
failed turns, runs that end without a turn, whether Codex did anything), the
command line, the login's parsing, comparison, hash and redaction, the
recognition of login failures, the install script refusing an archive
whose checksum does not match, and finding the URL and code in `codex login
--device-auth` output, also when it arrives in pieces (`internal/codex`);
`mosso auth codex` running `codex login` with a temporary `CODEX_HOME`
(`cmd/mosso`); the worker running a fake
`codex` binary: the login file's mode and removal, the API key kept away,
redaction of the tokens Codex starts with and of the ones it refreshes,
resuming the thread, a refreshed login kept until acknowledged (also after a
worker restart, and not by an acknowledgement of another login) and used
instead of an older one, and login failures marked only before Codex did
anything (`internal/worker`); and the server over a fake sandbox: creating
Codex workspaces (the Codex CLI installed, not Claude Code), the agent and
model choice and validation, every turn sent with the agent, model and login,
the refreshed login stored, acknowledged and used for the next turn but never
replaced by an older one, a login that cannot be stored kept in the sandbox
and stored later, the recovery from a login another sandbox refreshed (sent
again once, shown once, from the right session) and the explanation when
there is none, a restart keeping the workspace's agent, and the errors
without a login; and signing in from Settings with a fake `codex login
--device-auth`: the URL and code shown, one sign-in at a time, the login
stored when the code is entered, signing in again, cancelling (nothing
stored), Codex's error shown, no Codex CLI installed, disconnecting, and a
login a sandbox refreshed after disconnecting not stored again
(`internal/server`).

**Checked against the real Codex 0.177.3 binary** (without a ChatGPT
account): the install script downloads, verifies and installs it; every `-c`
key Mosso passes is accepted with `--strict-config`; `resume`, `--json`,
`--sandbox` and `--model` are in `codex exec --help`; and a login whose
refresh fails ends with `turn.failed` "Your access token could not be
refreshed. Please log out and sign in again.", before any item.

The device code output Mosso parses was checked against the real Codex
0.177.3 `codex login --device-auth` (stopped before signing in), and the
Settings sign-in was driven in a headless browser over a fake sandbox and
a fake `codex`.

**Not verified:** a sign-in with a real ChatGPT account (from Settings or
the terminal), and a full run with a real ChatGPT account in a real Vercel
Sandbox.
