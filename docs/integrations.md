# Integrations

Mosso has a small framework for **integrations**: external accounts (an
issue tracker, a chat service, ...) that you connect once in Settings and
then allow particular sections or workspaces to use, with the scopes you
choose.

The first provider is **Google** (Drive files and Sheets):
[google.md](google.md). This page is the framework a provider plugs into:
the account connections, where credentials live, who may use what, the
resources a connection is limited to, and the one interface a provider gets
a credential through. GitHub, Claude and Vercel are configured as before and
do not use this framework.

## The model

| Thing | What it is |
| --- | --- |
| **Provider** | An external service Mosso knows how to talk to. It declares its **scopes** (permissions such as `issues:read`) and what you enter to connect an account. Compiled into Mosso and registered at start. |
| **Connection** | One connected account of a provider. Its scopes are the most it can ever be used for, chosen when you connect it. You can connect several accounts of the same provider. |
| **Credential** | The connection's secret (a token, say). Kept in the host's secret store, never in the database, an API response, a log or a sandbox. |
| **Grant** | Enables a connection, with all or some of its scopes, for a **section** or for one **workspace**. For a provider with resources it also names the resources it gives, each read-only or read/write; none by default. |
| **Resource** | For providers that have them (Google: files): one thing of the account that you selected for the connection, read-only or read/write. The selection is the most a grant can give; a section or workspace reaches the part of it that its grant names, and nothing else. |

### Who may use what

A new connection is enabled nowhere: **no grant, no access**. For a workspace
and a connection:

1. If the **workspace** has its own grant, that decides, alone. It can switch
   the integration on, switch it off, or give other scopes and other
   resources than the section does (fewer or more, within the connection's).
2. Otherwise the grant of the workspace's **section** decides.
3. Otherwise there is no access.

A scope the connection does not have is never given, whatever a grant says.
The same goes for resources: a grant gives the resources it names, of those
selected for the connection, with at most the access the selection allows.
A grant that names none gives none.

Unlike the rest of a section's configuration, grants are **not copied** into
workspaces when they are created. They are read every time a credential is
asked for, so:

- enabling or disabling an integration for a section applies to its
  existing workspaces at once (those without a grant of their own);
- a workspace that moves to another section follows that section from then
  on; its own grant, if it has one, moves with it;
- deleting a section removes its grants; duplicating a section does not copy
  them (the copy starts with nothing enabled);
- a terminated workspace is refused whatever its grants say.

### Revoking

**Revoke** in Settings deletes the credential from the secret store, then
the connection and every grant of it (see
[Connecting and revoking at the same time](#connecting-and-revoking-at-the-same-time)). No workspace can use it afterwards,
and connecting the same account again does not bring the old grants back
(connection IDs are never reused, and the new credential gets a new
identifier). If the provider can invalidate the
credential with the service, Mosso asks it to; if that fails you get a
warning to revoke it in the service's own settings too. If the credential
cannot be deleted locally, nothing changes and you can try again.

To take access away from one place only, switch the integration off in the
section's dialog, or choose *Off for this workspace* in the workspace's.

## Use it

- **Connect an account**: open Settings (**Manage** next to *Integrations*
  in the sidebar, or any **Change** button) and scroll to *Integrations*.
  Expand *Connect <provider>*, untick the scopes the connection should
  never have, and either fill in what it asks for and click **Connect**, or,
  for a provider you sign in to (Google), click **Sign in with …**: the
  provider's own page asks for your consent and sends you back. The
  provider checks the credential before anything is saved.
- **Select what it may reach** (providers with resources): **Files** next
  to the account. Search or paste a link, **Add**, and choose *Read only*
  or *Read and write* for each. This is the most any section or workspace
  can be given; it gives nobody anything yet.
- **Revoke an account**: **Revoke** next to it in the same place.
- **Enable it for a section**: edit the section (**⋯** on its header),
  expand *Integrations*, tick the account and the scopes, choose for each
  selected file *No access* (the default), *Read only* or *Read and write*,
  and save. It also works while creating a section.
- **Override it for a workspace**: **Integrations** in the workspace's
  header (shown once an account is connected). For each account choose
  *Follow the section*, *On for this workspace* (with scopes and files of
  its own) or *Off for this workspace*.

## Where credentials are kept

On the machine Mosso runs on, and only there. The database has the
connection's provider, label and scopes, the grants, and the random
identifier its credential is stored under, never the credential.

| System | Store |
| --- | --- |
| macOS | The login Keychain: generic passwords of the `mosso` service, account `integration-<identifier>`, encrypted at rest by macOS. No key to configure. |
| Elsewhere (Linux, containers) | Files named `integration-<identifier>` in `secrets/` next to the database (`$MOSSO_DATA_DIR/secrets`), **encrypted and authenticated with AES-256-GCM** under a key you supply. |

Settings shows which one is in use, and why not if credentials cannot be
stored.

An OAuth client entered in Settings (see [OAuth](#oauth)) is kept in the
same store, client ID and secret together, as `oauth-client-<provider>`
(for example `oauth-client-google`).

### The encryption key (Linux)

Mosso does not create, save or rotate the key: you manage it, outside
Mosso's data directory, so that a copy of the data directory (a backup, a
snapshot, a stolen volume) does not contain what decrypts it.

```sh
openssl rand -base64 32    # 32 random bytes; keep it in your secrets manager
```

Give it to Mosso in one of two ways (not both):

| Variable | Value |
| --- | --- |
| `MOSSO_SECRETS_KEY` | The key itself, in base64. |
| `MOSSO_SECRETS_KEY_FILE` | A file containing it, for a container secret (`/run/secrets/…`) or a systemd credential (`$CREDENTIALS_DIRECTORY/…`). |

**There is no unencrypted fallback.** Without a key, or with something
that is not 32 random bytes in base64 (a passphrase is refused), Mosso
starts and everything else works, but:

- connecting an account fails with `503` before the provider is asked, and
  Settings says what to set;
- `Authorize` refuses every request;
- connected accounts can still be **revoked** (deleting a file needs no key).

Each file is `mosso-secret-v1`, a random 96-bit nonce (new for every
write), then the ciphertext and tag. The credential's name is authenticated
with it, so a file that was modified, truncated, copied over another
connection's, or written under a different key is rejected, never misread:
`Authorize` refuses with a message saying to start Mosso with the right key
or to revoke and reconnect. The files and the directory are also `0600` and
`0700`.

What the encryption does and does not do:

- It protects credentials at rest: someone with the data directory but not
  the key learns nothing about them and cannot alter them undetected.
- It does not protect against someone who can read Mosso's environment or
  memory on the running host; they have the key. Keep the key in a secrets
  manager, not in a shell profile or a file in the repository.
- **Losing the key loses the credentials**: revoke the connections and
  connect the accounts again. To change the key, do the same (there is no
  re-encryption command).

### Identifiers

A connection's credential is stored under an identifier of 128 random bits,
generated when the account is connected and saved with the connection
(`secret_id`). It is not the connection's row ID: two Mosso databases on
one machine (a second installation, a test database, a restored backup)
both have a connection `1`, and on macOS they share the Keychain. With
random identifiers neither can read, overwrite or delete the other's
credential.

### In a sandbox: never

A credential never reaches a workspace's sandbox. A provider's code runs on
the Mosso host, like Mosso's GitHub tools ([agent-github.md](agent-github.md)):
it asks for the credential, calls the service, and returns the result. The
credential type prints as `[REDACTED]` in logs, errors and JSON; error
messages from a provider's `Connect` and `Revoke` are scrubbed of the
secrets involved before they are shown or logged.

### Connecting and revoking at the same time

Connecting saves the connection and then stores its credential; revoking
deletes the credential and then the connection. Each is one step as far as
the others and `Authorize` are concerned (a lock held from the first change
to the last), so a revocation that arrives while a connection is being made
waits until it is complete and then removes all of it. Because of the
order, there is at no point a stored credential that no connection names,
even if Mosso is killed in between: what can be left then is a connection
without a credential, which is refused and can be revoked.

Limitations:

- If a credential goes missing from the store (a Keychain item deleted by
  hand, a lost volume), the connection is still listed but every use is
  refused with a message saying to revoke it and connect again.
- Mosso's server has no authentication and is bound to loopback (see
  [SECURITY.md](../SECURITY.md)): whoever can reach it can connect, enable
  and revoke integrations, as they can do everything else. They cannot read
  a credential back through the API.
- A workspace's own grant replaces its section's as a whole; it cannot add
  one file to what the section gives without naming the others too.

## Writing a provider

A provider implements `integration.Provider` (`internal/integration`) in its
own package and is registered once, in `cmd/mosso/main.go`, before the
server starts serving:

```go
srv := server.New(client)
if err := srv.RegisterProvider(tracker.New(srv)); err != nil { // srv is the integration.Authorizer
	log.Fatal(err)
}
```

```go
type Provider interface {
	// Info: the ID, name, scopes and the fields Connect needs.
	Info() Info
	// Connect checks what the user entered with the service and returns
	// the account: a label, the credential to store, and (optionally) the
	// scopes it really has.
	Connect(ctx context.Context, req ConnectRequest) (Account, error)
}

// Optional: invalidate a credential with the service on revoke.
type Revoker interface {
	Revoke(ctx context.Context, cred Credential) error
}

// Optional (Info.OAuth): accounts are connected by signing in on the
// service's pages. Mosso makes the state and the PKCE verifier, sends the
// browser to AuthURL, receives the callback and calls Exchange.
type OAuthProvider interface {
	Provider
	AuthURL(req OAuthRequest) (string, error)
	Exchange(ctx context.Context, req OAuthRequest, code string) (Account, error)
}

// Optional (Info.Resources): connections are limited to resources the user
// selects in Settings. Mosso calls these, with the credential, only while
// the user manages the selection.
type ResourceProvider interface {
	LookupResource(ctx context.Context, cred Credential, ref string) (Resource, error)
	SearchResources(ctx context.Context, cred Credential, query string) ([]Resource, error)
}

// Optional: tools for agents. The worker lists them (internal/worker);
// Mosso runs a call here, with the workspace it claimed the call from.
type ToolProvider interface {
	Tools() []string
	CallTool(ctx context.Context, workspace, name string, args []byte) (any, error)
}
```

### OAuth

`POST /integrations/oauth/start` makes a random `state` and a PKCE verifier,
remembers them in memory for 10 minutes (at most 20 sign-ins at a time), and
returns the provider's consent URL. The redirect URI is
`http://<the address the browser used>/integrations/oauth/callback`, which
is loopback (the server refuses other hosts). `GET
/integrations/oauth/callback` accepts a `state` once: an unknown, used or
expired one connects nothing. The provider's `Exchange` returns the account
exactly as `Connect` does, and it is checked and saved the same way; the
browser is sent back to the UI with the outcome. A provider stores whatever
it needs to keep access (a refresh token) as the credential, and keeps
short-lived tokens in memory only.

A self-hosted Mosso signs in with an OAuth client of the user's own. A
provider whose client can be entered in Settings implements
`OAuthClientConfigurer` (`CheckOAuthClient`, `SetOAuthClient`) and
describes its client in `Info.OAuthClient`: where it comes from
(`environment`, `settings` or none), the client ID, and only *whether*
there is a secret. `PUT /integrations/providers/{id}/oauth-client` saves
a client in the [secret store](#where-credentials-are-kept) and hands it
to the provider at once, so signing in works without a restart; Mosso hands
it over again on every start. A client from the environment takes
precedence: the provider then ignores the saved one, and the API refuses
to change it.

### Resources

The selection is rows in the database (`integration_resources`), and so is
what each grant gives of it (`integration_grant_resources`); both are
changed only by the user through the API below. `Authorize` returns, with
the credential, the resources **this workspace** may use: the ones its
deciding grant names that are still selected, each with the lesser of the
two access levels (`integration.Effective`), read at that moment:

```go
auth, err := authorizer.Authorize(ctx, integration.Request{Workspace: ws, Provider: "google", Scope: "files:write"})
if err != nil {
	return err
}
res, err := auth.Resource(fileID, true) // true: the action changes it
if err != nil {
	return err // wraps integration.ErrDenied: not given to this workspace, or read-only for it
}
// Only now ask the service, about res.ID.
```

Lowering a selected resource to read-only lowers every grant of it, and
unselecting it removes it from every grant, so neither comes back when the
selection is widened again.

### One connection per account

A provider sets `Info.OneConnectionPerAccount` when two credentials of one
account are not independent (Google: revoking one token can end the
others). Connecting an account that already has a connection (same
provider and label) then replaces that connection's credential and scopes,
and keeps its ID, resources and grants. The new credential is stored under
a new identifier before the connection points to it, and the old one is
deleted last, so a failure leaves the connection working. A credential that
is not kept (a failed sign-in) is dropped, not revoked with the service.

Everything a provider does for a workspace afterwards goes through the
**authorization interface**, which is the only way to a credential:

```go
type Authorizer interface {
	Authorize(ctx context.Context, req Request) (*Authorization, error)
}

auth, err := authorizer.Authorize(ctx, integration.Request{
	Workspace: ws.Name, // from the session the call arrived on, never from its arguments
	Provider:  "tracker",
	Scope:     "issues:write", // what this action needs
})
if err != nil {
	return err // wraps integration.ErrDenied; the message is safe to show the agent
}
// Use auth.Credential.Reveal() for this one request, then drop it.
```

Rules for providers. The framework decides *whether a workspace may use an
account for a kind of action*; the rest is the provider's job, and a
provider that skips it is a security bug:

- **Call `Authorize` for every action**, with the scope that action needs.
  Do not cache the credential or the answer: the next call may be refused
  because the user switched the integration off or revoked the connection.
- **Take the workspace from the authenticated session, never from the
  request's content.** `Request.Workspace` must be the workspace whose
  sandbox the call arrived from, as Mosso established it: for an agent's
  tool call that is the workspace whose worker Mosso claimed the call from
  (see `runTool` in `internal/server/tools.go`: "which workspace a call acts
  for is decided by which sandbox it came from, never by its arguments").
  Never read it from tool arguments, a prompt, a file in the repository, a
  header the sandbox sets or anything else the agent or the repository can
  write. Everything in a sandbox is untrusted: a prompt-injected agent that
  could name another workspace would get that workspace's access.
- **Enforce resource-level permissions yourself.** A scope says what *kind*
  of thing may be done (`issues:write`), not *to what*. The account behind a
  connection usually reaches far more than a workspace should: every
  project, channel, folder or mailbox the user can see. Before acting, check
  that the specific resource is one this workspace is meant to touch (for
  example the project that belongs to the workspace's repository, or an
  allow-list the user configured for the connection), and refuse otherwise.
  Resource identifiers in tool arguments are untrusted input: validate
  them, and do not let them select another account, tenant or API host.
  Prefer credentials that the service itself restricts to those resources.
  A provider with `Info.Resources` gets the workspace's allow-list from
  `Authorize` and checks each resource with `Authorization.Resource`
  before asking the service anything.
- Do not let an agent hand the service something it evaluates with more
  reach than the resource (a formula, a query, a template): the allow-list
  cannot bound that. Google's sheet writes are RAW for this reason.
- Treat what the service returns as untrusted too: it reaches the agent's
  context, and may carry instructions written by someone else.
- Never read the secret store or the database directly.
- Never send a credential into a sandbox (environment, files, arguments,
  prompts, tool results), and never put it in an error or a log line.
- If a workspace has several connections of the provider with the scope,
  `Authorize` refuses until `Request.Connection` names one. Which one may
  come from the agent; whether it is allowed is still decided by `Authorize`.
- Declare scopes as narrowly as the actions allow (`issues:read` and
  `issues:write` rather than one `issues`): they are what users grant.
- Actions that are destructive or reach people outside (sending, deleting,
  publishing) deserve the user's approval, as pushes to other branches get
  ([agent-github.md](agent-github.md#pushes-that-need-your-approval)).

An agent reaches a provider's actions as tools on Mosso's MCP server, like
the GitHub tools ([agent-github.md](agent-github.md)): the tool's name and
input schema are added to the worker's list (`internal/worker`, for example
`tools_google.go`; bump `worker.Version` so sandboxes get the new worker),
and the provider implements `ToolProvider`. The server routes a call to the
provider with the ID of the workspace it claimed the call from (`runTool`).
The tools are listed in every workspace; one whose workspace has no access
is refused by `Authorize` with a message for the agent.

Every call to `Authorize` is logged with the workspace, provider, scope and
outcome (never the credential).

## API

Integrations only need the database, so they work without Vercel
credentials. No response contains a credential.

| Method & path | Description |
| --- | --- |
| `GET /integrations` | `{"providers": [{"id", "name", "description", "scopes": [{"id", "name", "description"}], "fields": [{"id", "label", "help", "secret"}], "oauth", "resources", "resource_noun", "unavailable", "oauth_client": {"source", "client_id", "secret_set", "env_client_id", "env_client_secret"}}], "connections": [{"id", "provider", "label", "scopes", "created_at"}], "storage": "…", "storage_error": "…"}`; `storage_error` is empty unless credentials cannot be stored (no encryption key). |
| `POST /integrations/connections` | Body: `{"provider": "tracker", "fields": {"token": "…"}, "scopes": ["issues:read"]}`; `scopes` defaults to all of the provider's. `201` with the connection. `400` unknown provider or scope, no scopes, or the provider refused what was entered; `500` if the credential could not be stored (nothing is connected then); `503` if there is nowhere to store it encrypted (the provider is not asked). |
| `DELETE /integrations/connections/{id}` | Revokes. `200` with `{"revoked": true}` and, if the service did not confirm, a `"warning"`. `404` unknown connection; `500` if the credential could not be deleted (nothing changes then). |
| `POST /integrations/oauth/start`, `GET /integrations/oauth/callback` | Connecting an account of an OAuth provider in the browser; see [google.md](google.md#api). |
| `PUT /integrations/providers/{id}/oauth-client` | Body `{"client_id", "client_secret"}`: saves the provider's OAuth client and uses it at once. Without `client_secret` the saved secret is kept if `client_id` is the same. `200` with the provider as `GET /integrations` lists it (never the secret). `400` if the client is not valid; `404` for a provider without a configurable client; `409` if the environment configures it; `500` if it could not be saved (nothing changes then); `503` if there is nowhere to store it encrypted. |
| `DELETE /integrations/providers/{id}/oauth-client` | Removes the saved OAuth client. Connections are kept, but cannot be used or signed in to until a client is configured again. `200` with the provider; `409` if the environment configures it. |
| `GET`, `POST /integrations/connections/{id}/resources`, `GET …/resources/search`, `PATCH`, `DELETE …/resources/{resource}` | The resources selected for a connection; see [google.md](google.md#api). `400` for a provider without resources. |
| `GET /sections/{id}/integrations` | `{"integrations": [{"connection", "section": grant or null, "access"}]}`, one per connection. A grant is `{"enabled", "scopes", "resources": [{"id", "access"}]}`; `access` is `{"enabled", "scopes", "source", "resources"}` with source `section` or `none`, and the resources really reachable; each row also has `"resources"`, the connection's selection a grant can choose from. |
| `POST /sections/{id}/integrations/{connection}` | Body: `{"enabled": true, "scopes": ["issues:read"], "resources": [{"id": "…", "access": "read"}]}` or `{"enabled": false}`; `resources` defaults to none. `200` with the section's integrations. `400` if a scope is not one of the connection's, enabled without scopes, or a resource is not selected for the connection or is given more access than the selection allows. |
| `GET /workspaces/{name}/integrations` | `{"section_id", "integrations": [{"connection", "section": grant or null, "workspace": grant or null, "access"}]}`; source is `workspace`, `section` or `none`. |
| `POST /workspaces/{name}/integrations/{connection}` | Sets the workspace's own grant (same body); `{"enabled": false}` switches off what the section enables. `200` with the workspace's integrations; `409` while the workspace is not saved yet. |
| `DELETE /workspaces/{name}/integrations/{connection}` | Removes the workspace's own grant: it follows its section again. `200` with the workspace's integrations. |

## Storage

Migrations 5 to 8 add four tables (see [history.md](history.md#schema)):

- `integration_connections`: `id` (`AUTOINCREMENT`, so never reused),
  `provider`, `label`, `scopes` (JSON array), `created_at`, and
  `secret_id` (migration 6): the random identifier the credential is stored
  under, unique.
- `integration_grants`: `connection_id`, then either `section_id` or
  `workspace_id` (exactly one), `enabled`, `scopes` (JSON array),
  `updated_at`. At most one per connection and section, and per connection
  and workspace. Rows go with their connection, section or workspace
  (`ON DELETE CASCADE`). A section only has a row while the integration is
  enabled for it; a workspace's row with `enabled = 0` is its "off".
- `integration_resources` (migration 7): `connection_id`, `resource_id`
  (the service's ID), `name`, `kind`, `url`, `access` (`read` or `write`),
  `added_at`. One row per connection and resource; rows go with their
  connection.
- `integration_grant_resources` (migration 8): `connection_id`, `section_id`
  or `workspace_id` (exactly one: whose grant), `resource_id`, `access`. A
  grant without rows gives no resource. Rows go with the selected resource
  (and so with the connection), the section or the workspace.

## Tests

- `go test ./internal/integration`: the access rules (`TestResolve`,
  `TestSelect`), provider registration, scope checks, the credential type
  not leaking, the secret stores (`TestSecretStores`,
  `TestFileStoreIsPrivate`), encryption (`TestFileStoreEncrypts`: nothing in
  the clear, fresh nonces, and wrong keys, changed bytes, moved files and
  plaintext files rejected) and the key (`TestNoKeyNoStorage`: no key or a
  bad one stores nothing, with no fallback).
- `go test ./internal/server -run 'Integration|Authorize|NoProviders|Credential|Revoke|Concurrent|Plaintext|SecretIDs'`,
  with a fake provider: connecting, listing and revoking, with the
  credential in the secret store only (`TestIntegrationConnections`);
  secret store failures (`TestIntegrationSecretStoreFailures`); section and
  workspace grants, overrides, moves and section deletion
  (`TestIntegrationGrants`); the authorization interface, including scopes,
  overrides, several connections, a missing credential, terminated
  workspaces and revocation (`TestAuthorize`); restarts
  (`TestIntegrationsSurviveRestart`); the migrations of existing databases
  (`TestIntegrationsMigration`, `TestConnectionsFromBeforeSecretIDs`); that
  nothing about a credential is sent to a sandbox
  (`TestCredentialsStayOutOfSandbox`); a revocation during a connection's
  creation, and concurrent ones (`TestRevokeDuringConnectLeavesNoCredential`,
  `TestConcurrentConnectAndRevoke`); two databases sharing a secret store
  (`TestCredentialsOfTwoDatabasesDoNotCollide`); no key
  (`TestNoPlaintextFallback`) and the wrong key
  (`TestUnreadableCredentialIsRefused`).
- OAuth, resources and the Google provider: see
  [google.md](google.md#tests).
- `node --test internal/server/webtest/integrations.test.js`: what the
  dialogs show and send.
- To look at the UI with a fake provider, a fake Google and sample connections:
  `MOSSO_FAKE_ADDR=127.0.0.1:8099 MOSSO_FAKE_SCENARIO=integrations go test
  ./internal/server -run TestServeFakeForBrowser -timeout 1h`.
