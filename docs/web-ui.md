# Web interface

Mosso has a browser UI for the whole workflow: create a workspace from a
GitHub repository, chat with Claude Code running in its Vercel Sandbox, watch
Claude's tool activity as it happens, publish the result as a pull request,
keep working and update that pull request, and terminate the workspace.

The Go server serves the UI itself. It is plain HTML, CSS and JavaScript in
`internal/server/web`, embedded into the binary with `go:embed`: there is no
frontend build step, Node.js dependency or separate frontend server.

## Use it

1. Set up Vercel, Claude Code and GitHub as described in
   [vercel-sandbox.md](vercel-sandbox.md), [claude-code.md](claude-code.md)
   and [github.md](github.md).
2. Run `make run` and open <http://127.0.0.1:8080>. The sidebar footer shows
   whether Vercel, Claude and GitHub are configured. Click **Connect** next to
   *GitHub* (or **Connect GitHub** on the welcome screen), open the
   preconfigured GitHub token link, choose the repositories, generate the
   token and paste it into the password field. **Replace** swaps in a new
   token later. See [github.md](github.md#connect-github). To use Codex,
   click **Sign in** next to *Codex* (Settings → Codex) and enter the code
   it shows at the OpenAI link; see [codex.md](codex.md#setup).
3. Click **+ New** (or **+** on a section in the sidebar) and pick a
   section, whose repository, base branch, model, sandbox environment and
   agent instructions fill the dialog; see [sections.md](sections.md).
   Or choose *No section* and pick or type a repository (`owner/repo`) and, optionally,
   a base branch. The suggestions list the repositories and branches your
   GitHub token can access. Choose the Claude model; the default model (set
   with **Change** next to *Model* in the sidebar footer) is preselected, and
   the workspace keeps its model for good. See [models.md](models.md).
   Optionally type the **first message** (Cmd/Ctrl+Enter creates), and
   under *Sandbox environment* change the image or setup script for this
   workspace (the defaults are set with **Change** next to *Sandbox*; see
   [sandbox-environment.md](sandbox-environment.md)). Mosso provisions a
   sandbox, clones the base branch onto a new `mosso/*` branch, runs the
   setup script, if any, with its output streaming into the chat, and
   installs Claude Code, which takes about a minute plus the setup script. The dialog closes
   and the workspace opens as soon as its sandbox exists, showing *Setting
   up* with your first message in the chat; Claude starts on it the moment
   the workspace is ready, even if you close the page, open another
   workspace or restart Mosso meanwhile. If setup fails (including a
   failing setup script), the sandbox is destroyed, the dialog or a banner
   says why, and the message is kept in the dialog.
4. Describe a task and press Enter (Shift+Enter for a new line). Claude's
   messages, tool calls and tool results appear as Claude produces them. Click
   a tool to see its input (commands, file edits as diffs) and its result.
   While Claude works, the composer is disabled; **Stop** interrupts the turn.
5. Send follow-ups. They resume the same Claude Code session, so Claude
   remembers the conversation.
6. Click **Create PR**, check the title, and publish. The chat shows the pull
   request link and whether it was opened or updated, and the header links
   to it. If nothing changed, the chat says so and nothing is pushed.
   Or ask Claude to do it: it can push and open pull requests itself, into
   any base branch, with Mosso's GitHub tools. Each push and pull request it
   makes shows as a card with its link (or the error), and the header lists
   every pull request of the workspace. See [agent-github.md](agent-github.md).
7. Keep working and click **Update PR** to push the new work to the same pull
   request. Before each message Mosso fetches the base branch, so you can ask
   Claude to rebase onto `origin/<base>` when the pull request has conflicts;
   the rebased branch is pushed with `--force-with-lease`. See
   [github.md](github.md#rebasing-an-open-pull-request).
8. Click **Terminate** and confirm to delete the workspace's sandbox and its
   snapshots. The branch and pull request stay on GitHub, and the
   conversation stays readable under **History** in the sidebar.
9. Open a past workspace from **History** to read its conversation. Click
   **Archive** to move it to the collapsed **Archived** section, and
   **Unarchive** to bring it back. See [history.md](history.md).

Each workspace in the sidebar shows the **title** Claude gave it (with the
repository and branch below), or the repository and `base → branch` until
it has one; Claude names the workspace and its branch early in its first
turn, following any branch naming convention in the agent instructions
(see [agent-github.md](agent-github.md#naming-the-workspace)). The title
also leads the workspace's header.

The sidebar groups running workspaces by **section**, collapsible, with
*Unsectioned* for the rest; **+ New section** adds one and **⋯** on a
section edits, renames, duplicates or deletes it. The menu in a
workspace's header moves it to another section. See
[sections.md](sections.md).

You can switch between workspaces, reload the page, open a second tab, quit
Mosso or close the laptop at any time. Claude keeps working in the sandbox
under the Mosso worker, and the conversation is replayed when you come back,
including what happened while Mosso was away. See [worker.md](worker.md).

When a sandbox's session has ended (Vercel stops sessions after 45 minutes)
the header says **Sandbox stopped** and the sidebar dot turns grey. The
conversation is still there; sending a message, publishing, or clicking
**Resume sandbox** starts a new session from the saved snapshot in a few
seconds. If Claude was interrupted by the session ending, the chat says so;
ask it to continue.

Resuming rides out a passing Vercel hiccup by itself (`resumeSandbox` in
`internal/server/restore.go`): a failed connection, a request that times
out (after 30 seconds), a 429 or a 5xx is retried, up to 3 attempts in all,
2 then 4 seconds apart. A failed request may still have resumed the
sandbox, so before retrying Mosso looks the sandbox up (for at most 10
seconds) and, if it is running, uses that session instead of resuming
again. Even if Vercel hangs, all of this fits in the 3-minute limit on
resuming and starting the worker. Retrying only ever asks Vercel to resume the same sandbox: it never
creates a replacement or deletes a snapshot. Other errors (bad credentials,
an invalid request, a missing sandbox or snapshot) are reported at once.
Meanwhile the **Resume sandbox** button keeps saying *Resuming…*; the error
is shown only when the last attempt fails.

## Limitations

- **Sessions end after 45 minutes.** Claude is interrupted if it is still
  working then; what it saved stays, and a follow-up continues the
  conversation. Mosso does not extend or restart sessions by itself.
- **Snapshots are Vercel's.** Resuming depends on the automatic snapshot
  Vercel takes when a session stops; see the durability caveats in
  [worker.md](worker.md#what-survives-what). The history Mosso has shown
  you is always kept locally.
- Attachments are not fetched from a stopped sandbox (that would boot it for
  a thumbnail); resume it and reload the page.
- Each chat log is capped at about 32 MiB in memory and in the database, and the
  worker's event log at 64 MiB in the sandbox. Past that, new tool inputs
  and outputs are replaced with a placeholder (the chat says so); Claude's
  messages and progress are still shown.
- Claude's progress streams one message at a time (each text block, tool call
  and tool result), not token by token.
- Single user, local only: the server has no authentication and only listens
  on loopback. See [SECURITY.md](../SECURITY.md).
- One thing runs at a time per workspace: a Claude turn, a publish, or setup.
  Other workspaces are not affected.

## How it works

```
browser ──POST /workspaces/{name}/chat──▶ Mosso ──POST /messages (curl via Vercel cmd API)──▶ worker ── claude -p
        ◀─GET …/events (SSE)──────────── Mosso ◀─GET /events?after=N&follow=1 (streamed)──── worker ◀─ stream-json
                                          │ saves to SQLite (mosso.db)                │ fsyncs events.jsonl
```

- **The worker runs Claude.** Inside the sandbox, the Mosso worker starts
  `claude -p --output-format stream-json` as its child, parses each line as
  it arrives and appends it to an event log on the sandbox's filesystem.
  Mosso follows that log with one long-running `curl -N` command through the
  Vercel command API and turns each event into a chat entry immediately. If
  the connection drops, Mosso follows again from the last sequence number it
  applied, so nothing is duplicated. See [worker.md](worker.md).
- **Turns belong to the worker, not to a browser or to the Mosso process.**
  `POST …/chat` records your prompt and returns `202` at once; the message
  reaches the worker a moment later (after resuming a stopped sandbox and
  fetching from GitHub). The turn runs until Claude finishes, you stop it,
  or the sandbox session ends. Closing the page, quitting Mosso or closing
  the laptop does not interrupt it. Workspace setup also continues if the
  browser goes away while it is creating.
- **Chat log.** Every workspace keeps a log of entries: your prompts,
  Claude's events, turn results, errors, notices and pull requests. It is
  saved in Mosso's SQLite database as it grows, and rebuilt from there on
  start; it is kept after the workspace is terminated
  (see [history.md](history.md)). The server also keeps the Claude Code
  session ID, so follow-ups resume the conversation even after a turn was
  stopped or interrupted. The UI never handles session IDs.
- **Server-sent events.** `GET …/events` replays the log and then streams new
  entries. Each entry's event ID is its index, so a reconnecting `EventSource`
  sends `Last-Event-ID` and receives only what it missed. The stream also
  sends the workspace (status, error, pull request) whenever it changes, and
  a keep-alive comment every 15 seconds.
- **Reload after a rebuild.** The server hashes its executable, which
  embeds the UI, writes that build ID into the `index.html` it serves and
  sends it on every response as `X-Mosso-Build`. The page polls the
  workspace list every 5 seconds; when a response names a build other than
  the one the page was loaded from (you pulled and ran `make run` again), it
  reloads itself, keeping the open workspace and unsent composer text.
  Restarting the same build does not reload. The reload waits, with a
  banner, while a mutating API request is in flight (every `POST`, `PATCH`,
  `PUT` and `DELETE` through the UI's request helper is counted), a dialog
  is open or attachments are being composed. The logic is in
  `assets/build.js`, tested by `webtest/build.test.js`.
- **Busy workspaces.** Claude turns, publishes and setup share the existing
  per-sandbox lock, so a publish while Claude works is rejected with `409`.
  A message sent while Claude works is queued and sent when it finishes;
  see [queue.md](queue.md).

## API used by the UI

These come in addition to the endpoints in [github.md](github.md) and
[claude-code.md](claude-code.md), which the UI also uses (`POST /workspaces`,
`POST …/pull-request`, `DELETE /workspaces/{name}`, `GET /claude/auth`,
`GET /github/auth`, `POST /github/auth`) [models.md](models.md)
(`GET /settings`, `POST /settings`), [sections.md](sections.md#api)
(`/sections`, `POST /workspaces/{name}/section`) and
[integrations.md](integrations.md#api) (`/integrations`,
`/sections/{id}/integrations`, `/workspaces/{name}/integrations`) and
[google.md](google.md#api) (`/integrations/oauth/…`,
`/integrations/connections/{id}/resources`).

| Method & path                              | Description |
| ------------------------------------------ | ----------- |
| `POST /workspaces/{name}/chat`             | Body: `{"prompt": "...", "attachments": ["<id>"]}` (`attachments` optional; `prompt` may then be empty). Starts a Claude Code turn that continues the workspace's conversation and returns `202 {"status":"working"}`. While the workspace is busy (or earlier queued messages wait), queues the message instead: `202 {"status":"queued","id":"q_…"}`; see [queue.md](queue.md). `409` while the workspace is being set up, `503` if there is no Claude token. |
| `DELETE /workspaces/{name}/queue/{id}`, `POST /workspaces/{name}/queue/resume` | Cancel a queued message; resume a paused queue. See [queue.md](queue.md#api). |
| `POST /workspaces/{name}/approvals/{id}`   | Body: `{"approve": true\|false}`. Answers a push of Claude's that waits for your approval (the workspace's `approval`); returns the workspace. `404` if it is not waiting any more. See [agent-github.md](agent-github.md#pushes-that-need-your-approval). |
| `POST /workspaces/{name}/attachments`      | Multipart upload into the sandbox; see [attachments.md](attachments.md). `GET /workspaces/{name}/attachments/{id}` reads one back. |
| `POST /workspaces/{name}/chat/stop`        | Stops the running turn (`202`); `409` if Claude is not running. |
| `POST /workspaces/{name}/connect`          | Resumes a stopped sandbox, restarts the worker and catches up on events; returns the workspace. `410` if the sandbox is gone or the workspace was terminated. |
| `POST /workspaces/{name}/archive`, `POST /workspaces/{name}/unarchive` | Archives a terminated workspace, or brings it back; returns the workspace. `409` if the workspace still has a sandbox (terminate it first); `500` if the change could not be saved (it is then not made). |
| `GET /vercel/auth`                         | `{"configured": true}` if Vercel Sandbox credentials are set. Without them, the endpoints that only read saved workspaces (`GET /workspaces`, `GET /workspaces/{name}`, `GET …/events`) and the archive endpoints still work; everything that needs a sandbox answers `503`. See [history.md](history.md#without-vercel-credentials). |
| `GET /workspaces/{name}/events`            | Server-sent events, see below. |
| `GET /github/repos`                        | `{"repos": [{"full_name", "default_branch", "private"}]}`: up to 100 repositories the GitHub token can access, most recently pushed first. |
| `GET /github/repos/{owner}/{repo}/branches`| `{"branches": ["main", …]}`: up to 100 branches. |

`GET /workspaces` and `GET /workspaces/{name}` now include:

```json
{
  "status": "ready",
  "error": "",
  "sandbox_state": "running",
  "expires_at": "2026-11-13T15:04:05Z",
  "created_at": "2026-11-13T14:19:05Z"
}
```

`status` is `creating`, `connecting` (Mosso restarted and is checking the
sandbox), `ready`, `working` (Claude or a publish is running), `stopped`
(the sandbox session ended; the next message resumes it), `terminated`
(history: the sandbox was deleted) or `error` (the last turn or publish
failed, or the sandbox is gone; `error` says why).
`sandbox_state` is `running`, `stopped`, `gone` or `terminated`;
`expires_at`, the end of the current session, is omitted while the sandbox
is stopped. `archived_at` is set while the workspace is archived, and
`"unsaved": true` while Mosso's last attempt to save the workspace failed
(see [history.md](history.md#if-the-database-cannot-be-written)). Workspace
creation also installs Claude Code and starts the worker, so the first
message starts straight away.

The synchronous `POST /workspaces/{name}/claude/messages` still works as
before (it waits and returns the turn, and stops the turn if the client
disconnects). Its turns are also recorded in the chat log, so they show up
in the UI.

### Events

```
event: workspace
data: {"name":"mosso-…","status":"working",…}

id: 3
event: entry
data: {"id":3,"time":"…","type":"claude","event":{"type":"tool_use","tool_use_id":"toolu_…","name":"Bash","input":{"command":"go test ./..."}}}

event: closed
data: {}
```

Entry `type`s:

| type           | fields | meaning |
| -------------- | ------ | ------- |
| `user`         | `text` | a prompt |
| `claude`       | `event` | a Claude Code event: `text`, `tool_use` or `tool_result`, as in the `events` of a turn (see [claude-code.md](claude-code.md#api)) |
| `result`       | `result`: `text`, `is_error`, `subtype`, `num_turns`, `duration_ms`, `total_cost_usd` | the turn finished; `is_error` is true for failures Claude Code reports, such as an expired token or a usage limit |
| `error`        | `text` | the turn or publish failed in Mosso, the sandbox or GitHub |
| `notice`       | `text` | progress and status: resuming the sandbox, fetching from GitHub, publishing, *Stopped*, *Interrupted* (the sandbox session ended while Claude worked), nothing to publish |

Entries that came from the sandbox worker also carry `seq`, the worker's
sequence number.
| `pull_request` | `pull_request`: `number`, `url`, `branch`, `commit`, `created` | a publish succeeded |
| `github`       | `github`: `tool`, `text`, `error`, `branch`, `commit`, `pull_request` | Claude pushed, or opened or updated a pull request, with Mosso's GitHub tools, or failed to ([agent-github.md](agent-github.md)) |

`closed` means the workspace was destroyed and the stream ends. An unknown
workspace returns `404`.

## Security

- The server is unchanged in its exposure: loopback only, with the existing
  `Host`, `Origin` and JSON content-type checks. They also apply to the UI and
  the event stream, so other websites cannot read or drive it.
- No credential reaches the browser. The auth endpoints report only whether a
  token is configured and its source or GitHub login. Claude's output is
  redacted for the Claude token before it is parsed, logged or streamed, and
  prompts are not logged.
- Claude's output is untrusted: a repository can prompt-inject it. The UI
  inserts all of it as text (`textContent`). The Markdown renderer builds DOM
  nodes, never HTML strings, and only links `http(s)` URLs. A strict Content
  Security Policy (`script-src 'self'`, no inline scripts, no third-party
  origins, `frame-ancestors 'none'`) is a second line of defence.
