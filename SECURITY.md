# Security

Mosso runs coding agents capable of executing commands and reading repositories.
**Treat each agent sandbox as untrusted compute.** The initial MUP is experimental
and is not suitable for internet-facing deployment.

## Reporting vulnerabilities

Do not post credentials, exploit payloads containing live secrets, or sensitive
data in public issues. Contact the repository owner privately before disclosure.

## Credential rules

- Never commit actual credentials, `.env` files, private keys, or session recordings
  that might contain tokens.
- Inject credentials only at runtime, preferably with short-lived, scoped tokens.
- Do not place tokens in prompts, command arguments, git remotes, or URLs.
- Keep GitHub access scoped to the target repository and the permissions needed
  to create branches and pull requests.
- Avoid logging environment variables, request bodies containing secrets, agent
  tool input/output containing secrets, or process command lines containing secrets.
- Remove credentials and destroy the sandbox when the session ends.
- The Claude Code subscription token is stored in the macOS Keychain and passed
  to a sandbox only with each message, in the environment of the command that
  hands it to the Mosso worker, which keeps it in memory for that task and
  puts it in the Claude Code process environment. It is never written to the
  sandbox's disk or Mosso's data directory. Code running in that sandbox can
  still read it while a task runs, so only run Claude on trusted content; see
  [docs/claude-code.md](docs/claude-code.md#security-model-and-limitations)
  and [docs/worker.md](docs/worker.md#security).
- The worker's API in the sandbox listens on loopback only and is reached
  through Vercel's authenticated command API; no port is published.
- Mosso's database (`mosso.db` in `MOSSO_DATA_DIR`, by default
  `~/Library/Application Support/mosso`, or `MOSSO_DB_PATH`) holds workspace
  records and chat history (prompts and Claude's output), never credentials.
  It keeps a workspace's conversation after the workspace is terminated, and
  is created readable by its owner only.
- The GitHub token (a fine-grained personal access token limited to the target
  repositories, with Contents and Pull requests write access) is stored in the
  macOS Keychain, or in memory or `MOSSO_GITHUB_TOKEN` without one. It can be
  pasted into the local web UI (a password field, sent once over loopback and
  never stored by the browser). The Mosso server uses it for the GitHub API
  and for its own `git` fetches and pushes, which exchange commits with the
  sandbox as bundles. It enters a sandbox only in the environment of the
  initial `git clone` of a private repository, before any agent or repository
  code runs there; see [docs/github.md](docs/github.md#security-model-and-limitations).
  Before pushing, Mosso refuses commits that contain the GitHub or Claude token,
  but it only matches the literal values: an encoded copy, or exfiltration over
  the network from the sandbox, is not caught.
- Claude's GitHub tools (push, pull requests, checks) run on the Mosso server
  with that token. Tool calls carry only branch names and pull request
  numbers, are checked against the workspace that owns the sandbox they came
  from, and can only fast-forward that workspace's own `mosso/*` branches;
  no force push, merge or branch deletion is possible through them. See
  [docs/agent-github.md](docs/agent-github.md#security).
- Credentials of integration connections (external accounts connected in
  Settings) are stored on the Mosso host only: in the macOS Keychain, or
  elsewhere in files encrypted with AES-256-GCM under a key supplied at start
  (`MOSSO_SECRETS_KEY` or `MOSSO_SECRETS_KEY_FILE`), which must be kept
  outside Mosso's data directory. Without a key nothing is stored: there is no
  unencrypted fallback. They are never in the database, API responses or a
  sandbox.
  Provider code gets one only through the authorization interface, for a
  workspace and scope the user enabled; revoking a connection deletes it. See
  [docs/integrations.md](docs/integrations.md).
- Google (Drive and Sheets): Mosso stores an OAuth refresh token as such a
  credential and keeps access tokens in memory. Claude's Google tools run on
  the Mosso server; every call is checked against the workspace that owns
  the sandbox it came from and against the files the user gave that
  workspace or its section (read-only or read/write, none by default, never
  more than selected for the connection) before Google is asked. Sheet
  values are written RAW: agents cannot have Google evaluate a formula. The token
  itself can reach the account's whole Drive (`drive.readonly` or `drive`):
  the per-file restriction is Mosso's, not Google's. See
  [docs/google.md](docs/google.md).
- If a credential is exposed, **revoke or rotate it immediately**. Removing it
  from a subsequent commit does not make the exposure safe.

## CI secret scanning

Gitleaks runs on pull requests and pushes to `main` to catch common secret
patterns. It can miss secrets, and the GitHub history may already contain the
value by the time CI executes. Local pre-commit scanning and careful credential
handling are still necessary. AI code review is not a substitute for scanning.

## Initial local server

The MUP server binds to `127.0.0.1` by default and has no authentication.
Mosso refuses to start on a non-loopback address, and rejects requests with a
non-loopback `Host` or `Origin` header or a non-JSON `POST` body, to block
browser-based CSRF and DNS rebinding. Do not work around these checks until
access control is implemented.
