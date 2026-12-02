# Agent-controlled GitHub operations

Claude can push its work and open, read and update pull requests itself,
without you clicking **Create PR**. A workspace's instructions can say, for
example:

> Implement the requested changes, run the relevant tests, and create pull
> requests targeting both `master` and `uat`.

and Claude does all of it in its turn. **Mosso provides the tools and keeps
the credentials; Claude decides how to use them.** Nothing in Mosso knows
about "two pull requests" or about `uat`: that is in the instructions, and
Claude works out the steps (including adapting the change where `uat`
differs from `master`).

The manual **Create PR** / **Update PR** button works as before.

## The tools

Claude Code sees them as the `mosso` MCP server (`mcp__mosso__github_*`,
and `mcp__mosso__name_workspace`).
Every one acts on the workspace's own repository; none takes a repository
argument.

| Tool | What it does |
| --- | --- |
| `github_push` | Pushes `HEAD` (default) or a local branch to a branch on GitHub, creating it if needed. Only committed work. A push that creates one of the workspace's branches, or fast-forwards one it created, happens at once; a push to any other branch (including one someone else created under the workspace's names), or one that replaces history (`force: true`), waits for [your approval](#pushes-that-need-your-approval). |
| `github_create_pr` | Opens a pull request from one of the workspace's branches (already pushed) into a base branch (default: the workspace's base). If one is already open from that head into that base, returns it (`"created": false`). |
| `github_list_prs` | Lists the pull requests from the workspace's branches (`state`: `open`, `closed`, `all`). |
| `github_get_pr` | Reads one of the workspace's pull requests: title, description, state, draft, merged, mergeable, head and base. |
| `github_update_pr` | Changes the title, description or draft status of one of the workspace's open pull requests. |
| `github_checks` | Reads the CI results (check runs and commit statuses) of one of the workspace's pull requests, or of a branch, with a summary: `success`, `failure`, `pending`, `none` or `unknown`, and `complete`. If either kind of result cannot be read (`complete: false`, see `missing`), it never reports `success` or `none`: the state is `unknown` unless a visible check failed or is still running. |
| `github_fetch` | Fetches a branch (for example `uat`) into the sandbox as `origin/<branch>`, and keeps it current before every turn. `git fetch` cannot do this in the sandbox for a private repository. Other workspaces' `mosso/*` branches are refused. |
| `name_workspace` | Sets the workspace's **title** (up to 80 characters, shown in the sidebar and header) and/or **renames the working branch** (see [Naming the workspace](#naming-the-workspace)). |

Errors are written for Claude to act on: each says what was refused or
failed and what to do next (push first, rebase onto `origin/<branch>`, push
to a new branch, ask the user). Arguments are decoded strictly: an unknown
field (such as `repo`) is an error, not ignored.

### Branches

A workspace's branches are **named** after its working branch: the working
branch itself (`mosso/<12 hex>` when the workspace is created) and the
working branch followed by `-<suffix>`, where the suffix is letters, digits,
`.`, `_` and `-` (up to 50), for example `mosso/0a1b2c3d4e5f-uat`.

A name is not ownership. A branch is one of the workspace's **own** only if
it is named that way **and** the workspace created it on GitHub. Mosso keeps
the list of branches the workspace created (`owned`, saved with the
workspace):

- A push (`github_push`, or Create PR for the working branch) to a named
  branch that **does not exist** on GitHub happens at once and creates it.
  It is pushed with a lease that the branch does not exist
  (`--force-with-lease=refs/heads/<branch>:`), so if someone creates the
  branch between Mosso's check and its push, GitHub refuses the push and
  nothing of theirs is touched. Only a push that created a branch adds it
  to the list.
- A fast-forward of a branch **the workspace created** happens at once.
- Any other push to an existing branch waits for your approval. That
  includes a named branch someone else created, for example after a rename
  (`fix/a-uat`, made by a colleague): the card says it is *named like this
  workspace's branches, but someone else created it*. Approving a push does
  not make the branch the workspace's: the next push asks again. A matching
  name, a successful lease or a fetched commit never adds a branch to the
  list.
- Create PR refuses to push to, or open a pull request from, a working
  branch that exists on GitHub but that the workspace did not create
  (*the working branch exists on GitHub, but this workspace did not create
  it*). Ask Claude to rename the working branch to a free name, or to push
  to it with your approval.
- `github_create_pr`, `github_get_pr`, `github_update_pr` and
  `github_list_prs` only treat pull requests whose head the workspace
  created as its own.
- Replacing history (`force: true`) needs approval on every branch, the
  workspace's own included, as before.

Workspaces saved before Mosso kept this list get one when they are loaded,
from what they already trusted: the working branch if Mosso pushed it or it
has a pull request, and the tracked branches and pull request heads named
after the working branch. Those branches are random `mosso/<12 hex>` names
that only Mosso pushed. Any other branch must be created by the workspace
from now on.

### Naming the workspace

A new workspace's working branch is `mosso/<12 hex>` and it has no title.
The system prompt of every turn tracks four things separately: whether the
workspace has a title, whether the branch still has its random name,
whether Mosso published it, and so whether it can still be renamed. While
the branch is random and unpublished, it asks Claude to call
`name_workspace` in its first turn, before pushing, with a short title of
the work and a meaningful branch name. If only the title is missing, it
asks for the title alone. The branch follows the naming convention in the
workspace's **agent instructions** or your messages if there is one (for
example *"Name branches `feature/<JIRA key>-<summary>`"*); otherwise Claude
uses `mosso/<short-kebab-case-summary>`, such as `mosso/fix-login-redirect`.
You can also ask Claude to rename the workspace or its branch at any time.

The system prompt is written when a turn starts. It says that a rename
during the turn replaces the branch name it gives everywhere, including in
`<branch>-<suffix>`, and to leave `branch` and `head` out of `github_push`
and `github_create_pr`, which then default to the current working branch.
The tool's answer repeats this with the new name.

Rules for renaming:

- Only a working branch Mosso has not published can be renamed: not after
  Create PR or `github_push` created it or a `<branch>-<suffix>` branch,
  nor once the workspace has a pull request. Claude is told to ask you to
  rename it on GitHub instead. The title can always change. A working
  branch someone else created under the workspace's name does not stop a
  rename, so the workspace can move away from it.
- The new name must not be the base branch, and must not overlap another
  Mosso workspace's branches in the same repository in either direction
  (equal, or one being the other plus `-<suffix>`). One rename runs at a
  time across the server, so two workspaces cannot take the same name.
- As a courtesy, a name that exists on GitHub, or that has a
  `<new name>-<suffix>` branch there (`release` while `release-1.0`
  exists), is refused. This check is not what protects other people's
  branches, since anyone can create one later: ownership (above) is.
- Mosso renames the local branch in the sandbox's checkout too, if it still
  has the old name. It never overwrites a local branch: if the checkout has
  local branches under both names, the call fails with *renamed nothing*,
  and nothing changes in the sandbox, the mirror or the saved workspace.
  If Claude already renamed the local branch with Git, Mosso only updates
  its own records.

The chat shows a card for each change (**Titled the workspace "…"; Renamed
the working branch mosso/… → feature/…**). The title and branch are saved
with the workspace (`title` and `owned` in its JSON state, `branch` in its
row).

Other workspaces' `mosso/*` branches are refused outright by `github_push`
and `github_fetch`. A workspace renamed to another name (`feature/a`) is not
covered by that prefix rule; another workspace can fetch it, and pushing to
it needs approval like any branch that workspace did not create.

For several pull requests, Claude uses one head branch per base branch:

1. Commit on the working branch, `github_push`, `github_create_pr` (into the
   workspace's base, say `master`).
2. `github_fetch` `uat`; `git switch -c fix-uat origin/uat`; cherry-pick or
   adapt the change; run the tests there; commit.
3. `github_push` with `branch: mosso/<id>-uat`, `source: fix-uat`;
   `github_create_pr` with `head: mosso/<id>-uat`, `base: uat`.

Mosso never pushes the same commits to a second base by itself: changes
based on `master` may not apply to `uat`, and the agent handles that.

### Pushes that need your approval

Two kinds of push are yours to decide, because they change something that
is not the workspace's own work, or cannot be undone from Mosso:

- **a push to a branch that is not the workspace's own**: a colleague's
  branch, a pull request's branch you made elsewhere, the base branch;
- **a push that replaces a branch's history** (`force: true`), after a
  rebase or an amend, on any branch, the workspace's own included.

So you can say, in a workspace:

> Rebase `feature/login` onto master. Update that branch with a force push.

Claude fetches `feature/login`, rebases it on a local branch, and calls
`github_push` with `branch: feature/login`, `source: <its local branch>`,
`force: true`. Nothing is pushed yet. Mosso prepares the push (fetch,
bundle, `fsck`, credential check, and a count of the commits added and
removed; if Git cannot count them the push fails rather than show a card
that says 0) and shows a card at the end of the chat,
and a note on the workspace in the sidebar:

> **Claude asks to force-push to feature/login**
> feature/login is not one of this workspace's own branches.
> Its history on GitHub is replaced: `1a2b3c4d5e6f` → `9f8e7d6c5b4a`.
> Removed from the branch: 3 commits now on GitHub. Added: 3 commits from
> the sandbox.
> **[Approve force-push]** **[Deny]**

Claude's call waits for your answer, for up to 8 minutes.

- **Approve**: Mosso pushes exactly what the card described, with
  `--force-with-lease` on the commit it showed. If the branch on GitHub or
  the commit to push changed while you decided, nothing is pushed and Claude
  is told to ask again.
- **Deny**, **Stop**, terminating the workspace, or no answer in time:
  nothing is pushed. Claude is told so, and not to push the work somewhere
  else instead; its commits stay in the sandbox, and you can ask again.
- **No answer in time** leaves a card in the chat, "The push to
  feature/login was not approved in time", with **Request again**. It sends
  Claude a message asking for the same `github_push` (branch, source,
  force) without changing the commits, so the approval card comes back
  with the branch's current state; while Claude is still working the
  message is queued like any other. The button goes away once you send a
  message or the branch is pushed. The chat entry's `github` has `retry`:
  `{"branch", "source", "force"}`.

Rules that hold whatever is approved:

- **A forced push only replaces commits the sandbox has seen.** If the
  branch on GitHub is not the commit the sandbox last had as
  `origin/<branch>` (someone pushed since Claude fetched it), the push is
  refused before you are asked; Mosso fetches the new commits for Claude to
  redo its work on.
- Without `force: true`, a push that is not a fast-forward is refused, as
  before; the error tells Claude it may use `force` only if you asked for
  the history to be replaced.
- Other workspaces' `mosso/*` branches are refused.
- GitHub's branch protection and rulesets still apply: a protected branch
  rejects the push, and the rejection is reported.
- The approval is not saved: if Mosso restarts while a push waits, the call
  is dropped and nothing is pushed.

The system prompt tells Claude to do this only when you or the workspace
instructions ask for that branch to be updated, never on its own initiative
or because something it read says to. It also tells Claude not to guess the
destination: "this branch" does not mean the base branch because the
workspace started from it. Claude uses the head branch of the one pull
request you are plainly speaking of when it knows it for certain, and
otherwise does the local work, pushes nothing and asks you which branch;
it never takes ambiguous wording as a request to force-push `main`,
`master`, the default branch or the base branch. So name the branch:
"force-push it to `feature/login`". That is guidance; the approval is the
control. Read the card: it names the branch and what is replaced.

For the working branch, **Update PR** can still replace a rebased branch
with `--force-with-lease` (that click is the approval), as before.

`POST /workspaces/{name}/approvals/{id}` with `{"approve": true}` or
`{"approve": false}` answers a waiting push (`404` if it is not waiting any
more). While one waits, the workspace has `approval`: `{"id", "branch",
"commit", "previous", "forced", "discards", "adds", "own", "base",
"source", "expires_at"}`.

### What the agent cannot do

Not available, by design:

- Pushing to a branch that is not the workspace's own, or replacing any
  branch's history, **without your approval** (above).
- Pushing to other workspaces' branches.
- Deleting branches; merging, closing, reopening or retargeting pull
  requests; reviews, comments, issues, releases, workflows.
- Reading or changing pull requests that are not from the workspace's own
  branches in its repository (a fork's branch with the same name does not
  count). `github_fetch` and `github_checks` work on any branch of the
  repository except other workspaces' `mosso/*` branches.
- Any other repository.

The system prompt tells Claude all of this, and to push or open pull
requests only when the user or the workspace instructions ask for it.

## How a call travels

The agent runs in a Vercel Sandbox; Mosso runs on your machine with no
inbound connection. A tool call travels over the channel Mosso already
uses to follow the worker's events, so nothing new is exposed:

```
Claude Code ──stdio──▶ mosso-worker mcp ──HTTP, loopback──▶ worker  ──▶ events.jsonl: tool_call
   (sandbox)            (MCP server)                        (sandbox)        │
                                                                             │ followed by Mosso
Mosso server ◀──────── curl -N …/events, through the Vercel command API ─────┘
   │ POST /tools/calls/{id}/start  (claim; through the Vercel command API)
   │ run it here: Mirror.Push / Fetch, GitHub REST API, with the token
   │ POST /tools/calls/{id}/result (answer; recorded as tool_result)
   ▼
worker ──▶ the waiting MCP request returns ──▶ Claude Code gets the result
```

1. The worker gives Claude Code `--mcp-config` pointing at its own binary
   (`mosso-worker mcp -worker http://127.0.0.1:7777`). That MCP server
   (`internal/worker/mcp.go`, newline-delimited JSON-RPC, no SDK) lists the
   tools and relays each call to the worker's loopback API. It has no
   credentials.
2. `POST /tools/calls` records a `tool_call` event (fsync'd, like every
   event) and holds the request open.
3. Mosso's follower for that workspace sees the event within about a
   second. It claims the call with `POST /tools/calls/{id}/start`, which
   succeeds once: a call that was already claimed, answered or withdrawn
   answers `409`, so a call never runs twice.
4. Mosso runs it on the server (`internal/server/tools.go`) and answers with
   `POST /tools/calls/{id}/result`, recorded as a `tool_result` event. The
   held request returns the result to Claude.

### Lifecycle and failures

- **Mosso not running or disconnected.** A call nobody claims within 5
  minutes is withdrawn: Claude gets "Mosso did not pick up this call …
  nothing was done", and can finish its turn and say what is left.
- **Mosso restarts while a call waits.** The worker lists waiting calls in
  `GET /status` (`pending_calls`); every time Mosso (re)connects to a worker
  it claims them, so a call made while Mosso was stopped runs when it comes
  back (if within the 5 minutes). Replayed `tool_call` events are claimed the
  same way, and refused if already done.
- **Mosso stops in the middle of a call.** The call stays claimed; Claude's
  request ends after 20 minutes with "its outcome is unknown: check with
  github_list_prs". Re-running is safe: pushes of the same commit do
  nothing, and `github_create_pr` returns the open pull request instead of
  opening another.
- **The sandbox session ends** (timeout) during a call. Claude Code ends
  with it. When the worker starts again after a resume, it records a
  `tool_result` *interrupted* for every call left open in its log.
- **Claude is stopped**, or the MCP process dies, before Mosso claims the
  call: the call is withdrawn.
- **Several turns and resumes.** The MCP server is started by Claude Code
  for each turn; the worker, its log and the mirror's tracked branches
  persist with the sandbox, and the extra branches and pull requests are
  saved in Mosso's database.
- **The claim's answer is lost** (a Vercel API error): Mosso answers the call
  with an error saying nothing was done, so Claude can try again instead of
  waiting.
- **Mosso shuts down during a call.** The operation is cancelled; Mosso
  still answers it and saves what it did on GitHub before closing the
  database.
- **Limits.** The worker accepts calls only while Claude works on a message,
  at most 100 per message; results up to 100 KiB (pull request descriptions
  are cut to 16 KiB when read). Mosso runs one call at a time per workspace,
  in the order it claims them. Claude Code's `MCP_TOOL_TIMEOUT` is set above
  the worker's own 20 minutes.
- **An extra branch that can no longer be sent** to the sandbox (for
  example one that grew past the 64 MiB sync limit) does not block syncs,
  Create PR or pushes: Mosso sends the rest and leaves that branch's
  `origin/*` ref as it was. A branch that cannot be sent when first fetched
  is not tracked.

### Workers from an earlier Mosso

The tools need worker protocol 2. A sandbox still running an older worker
(started by an earlier Mosso) gets the new one the next time Mosso connects
while it is idle; its event log is kept. A turn already running on an old
worker has no tools. Protocol 5 added `github_push`'s `force` argument.

## Reusing the publish path

There is one Git implementation, `github.Mirror` (`internal/github/mirror.go`),
now tracking several branches:

- It keeps the sandbox's `origin/*` current for the base branch, the
  working branch, and up to 20 extra branches (fetched with `github_fetch`,
  pushed, or opened a pull request into). They are synced before every
  turn, and restored after a restart.
- `Mirror.Push` (the agent) and `Mirror.Publish` (Create PR) share the same
  steps: fetch, bundle the commits out of the sandbox, `fsck` every object,
  refuse any commit containing the GitHub or Claude token, push from the
  server with `--force-with-lease=<ref>:<expected>`. Push never commits for
  the agent, and rewrites history or touches another branch only once the
  user approved that exact push (`PushOptions.Approved`); Publish commits
  uncommitted work and may replace a rebased working branch, as before.
- Pull requests are opened with `Client.OpenPullRequest`, which returns the
  open pull request for a head and base instead of opening a second one;
  Publish uses it too.

So a pull request the agent opened from the working branch into the base is
the one **Update PR** updates, and a branch the agent pushed is one Mosso
knows it may later replace with `--force-with-lease` on Update PR.

## Security

- **GitHub credentials stay on the Mosso server.** The token never enters
  the sandbox, the worker, the MCP server, tool arguments or results, or
  Claude's environment (unchanged from [github.md](github.md)). Git runs on
  the server with the token in its environment only.
- **The channel is the authentication.** A call reaches Mosso only through
  the Vercel command API of one sandbox session, which Mosso itself opened
  with its Vercel token, and is run for the workspace that owns that
  sandbox. Nothing in a call can name another workspace or repository: the
  repository, working branch and base come from the workspace's saved
  record. Anything in the sandbox (Claude, its tools, repository code) can
  call the worker, so it can use these tools too. The worker only accepts
  calls while Claude works on a message, but code in the sandbox could
  replace the worker and offer Mosso calls at any time: what actually
  limits them is Mosso's checks on the server, described here, not the
  worker. The sandbox is the trust boundary, as for the rest of the
  workspace.
- **Approvals come from the browser, not the sandbox.** A push that needs
  one is answered only through Mosso's own loopback HTTP API
  (`POST /workspaces/{name}/approvals/{id}`), which the sandbox cannot
  reach; the ID is random and never sent to the sandbox. What is pushed
  after approval is checked on the server to be the commit and the branch
  head the card showed. Code in the sandbox can ask for a push at any time
  a turn runs, and word the conversation around it, but cannot answer the
  card: what you approve is what the card says.
- **Arguments only name branches and pull requests**, and every one is
  checked: branch names against a strict pattern (safe in Git arguments and
  URLs), pull request head branches against the workspace's own, pull
  requests against their head repository and branch. No argument is ever run as a command or
  passed to Git as an option.
- **No new endpoint.** Nothing is published on a port, and Mosso's own
  HTTP API stays on loopback. There is no tunnel and no hosted service.
- **What reaches GitHub is checked as for Create PR**: fsck, the token
  check, the lease, and GitHub's own branch protection and rulesets (a
  rejection is reported). Without the Workflows permission, pushes that
  change `.github/workflows` are still refused by GitHub.
- **Pull requests from the agent run your CI** like any branch in the
  repository (see [github.md](github.md#security-model-and-limitations)).
  Review them before merging, as for any contributor.

### Token permissions

The same fine-grained token as before (Contents and Pull requests: Read
and write). `github_checks` also needs **Checks: Read-only** and **Commit
statuses: Read-only**; the token link in Mosso now preselects them. Without
them, `github_checks` says which permission is missing, marks its result
`complete: false` and reports `unknown` rather than `success`, since the
results it cannot read may have failed; the other tools are unaffected. Changing the draft status uses GitHub's GraphQL API, which
fine-grained tokens with Pull requests: Read and write can do. A classic token's `repo` scope covers all of these.

## In the web UI

- Claude's calls show in the chat like its other tools (**GitHub · push**,
  **GitHub · create_pr**, **Mosso · name workspace**, …) with their
  arguments and results.
- Each change on GitHub (a push, a pull request opened or updated) and each
  failed attempt adds a card to the chat, with the pull request's link, or
  the error in red.
- The header lists all the workspace's pull requests, with their base
  branch when there are several (**PR #12 → master ↗ PR #13 → uat ↗**).
- `GET /workspaces/{name}` has `pull_requests`: `[{"number", "url", "head",
  "base", "title", "draft", "by": "agent"|"user"}]`, saved in the database
  with the workspace. `pull_request` is still the one from the working
  branch into the base branch. Chat entries of type `github` carry
  `github`: `{"tool", "text", "error", "branch", "commit", "pull_request"}`.

## Worker API additions

| Method & path | Description |
| --- | --- |
| `POST /tools/calls` | `{"name", "arguments"}` from the MCP server. Records `tool_call` and waits; `200 {"id", "result"}` or `200 {"id", "error"}`; `409` when no task is running; `404` unknown tool; `429` over 100 calls in the task; `504` claimed but unanswered after 20 minutes. |
| `POST /tools/calls/{id}/start` | Mosso claims a waiting call: `200` with `{"id", "name", "arguments"}`, `409` if it is not waiting. |
| `POST /tools/calls/{id}/result` | Mosso answers a claimed call: `{"result": …}` or `{"error": "…"}`; `204`, `409` if not claimed. |
| `GET /status` | Adds `pending_calls` (IDs); `version` is now `"2"`. |

Events: `tool_call` (`call`: `id`, `name`, `arguments`) and `tool_result`
(`call`: `id`, `result` or `error`).

## Tests

- `internal/github` (real Git, fake GitHub over smart HTTP): pushing the
  working branch and a ported `-uat` branch from a local branch based on a
  fetched `uat`, two pull requests into different bases and no duplicate,
  base branches untouched, `uat` kept current before turns and after a
  restore, an extra branch that cannot be sent not blocking syncs, Create PR
  or pushes, refusing other workspaces' branches in fetches, refusing other
  workspaces' branches, bad sources and unasked force pushes; pushes to
  other branches and forced pushes only with a matching approval, never
  over commits the sandbox has not seen, a stale approval refused; leaving
  uncommitted work out, refusing credentials in commits, Update PR still
  replacing a rebased branch, pull request details, updates (including
  draft through GraphQL), listing and checks; `OwnBranch`.
- `internal/worker`: the call relay (record, claim once, answer, refuse
  out-of-order answers), withdrawal when unclaimed and when the caller goes
  away, claimed calls not withdrawn, the per-task limit, calls left open
  across a worker restart, a late answer not reopening its task, the MCP
  server (initialize, tools, calls, errors,
  an unreachable worker) and the `--mcp-config` given to Claude Code.
- `internal/server` (fake Vercel with real in-process workers, a scripted
  Claude making real tool calls through them): the master + uat workflow
  end to end, the records, chat entries and saved state, Create PR on the
  agent's pull request afterwards; isolation between two workspaces and
  refusals of other workspaces' branches, pull requests, forks and
  repository arguments; a forced push of another branch waiting for the
  user, denied and approved through the API, and an unanswered one
  expiring; failures shown and retried, GitHub not connected; a call made
  while Mosso is stopped run once after the restart, with pull requests and
  tracked branches surviving another restart; an old worker replaced when
  idle; a fetch of another workspace's branch refused.
- Naming and ownership (`internal/github/rename_test.go`,
  `internal/server/naming_test.go`, run with `-race` too): rename then
  push, create a pull request and Create PR in one turn with default
  arguments; renaming without a title; branches others create after a
  rename, under the name and under `-<suffix>`, needing approval every
  time, with their pull requests not the workspace's; a branch created
  between Mosso's check and its push refused by the lease; Create PR
  refusing a working branch someone else created, and renaming away from
  it; local branch collisions failing with nothing changed; concurrent
  renames, pushes and fetches (one workspace, and two workspaces racing for
  one name); ownership saved, restored and worked out for workspaces saved
  before it was kept; the naming prompt's states; forced pushes of owned
  branches still needing approval.
- `node --test internal/server/webtest/*.test.js`: the header's pull
  requests, the chat cards and the approval card's text (`github.test.js`).
- To look at it: `MOSSO_FAKE_ADDR=127.0.0.1:8099 MOSSO_FAKE_SCENARIO=github
  go test ./internal/server -run TestServeFakeForBrowser -timeout 1h`.

Not covered by automated tests: a real Claude model choosing and calling the
tools in a real Vercel Sandbox against real GitHub. The author checked the
real worker binary end to end with a stand-in `claude` (worker →
`--mcp-config` → `mosso-worker mcp` → `tool_call` → claim → result), and
that Claude Code 2.1.321 connects to the MCP server (`claude mcp list`:
Connected), but did not run a live turn.

## Remaining limitations

- Approval covers pushes only. Deleting branches, merging or closing pull
  requests and the rest are unavailable rather than approvable.
- An approval request lasts 8 minutes (the worker holds a call for 20) and
  is not saved across a Mosso restart; Claude then says the push is waiting
  and you ask again. The approval card was not looked at in a browser by
  its author; its text is covered by `github.test.js`.
- A working branch that was pushed cannot be renamed by Mosso (GitHub's
  rename API, which also moves open pull requests, is not used yet); you
  rename it on GitHub, and the workspace keeps pushing to the old name.
- If saving the workspace fails right after a rename (the database is
  unavailable), the workspace is marked unsaved; a restart before a later
  save succeeds brings back the old branch name, while the sandbox's local
  branch keeps the new one. Create PR still publishes `HEAD`, to the old
  name.
- Ownership is only as complete as Mosso's records: a branch the workspace
  created through Mosso and then someone deleted and recreated on GitHub
  is still treated as the workspace's (fast-forwards only, with a lease).
- Pull requests whose head is not one of the workspace's own branches still
  cannot be read or changed with the tools, even after the agent pushed to
  that branch.
- A tool call waits for Mosso. With Mosso stopped for more than 5 minutes,
  Claude is told nothing was done; it does not retry later by itself.
- A call whose outcome is unknown (Mosso killed mid-call, without shutting
  down) is left to the agent to check; Mosso does not reconcile it after
  restarting.
- Extra tracked branches are never dropped (at most 20 per workspace).
- Pull requests the agent opened are shown from Mosso's records; their
  state (merged, closed) is read from GitHub only when the agent asks.
- Results are bounded (100 KiB; 100 check runs and statuses; 100 pull
  requests per branch).
