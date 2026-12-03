# Integrations

Mosso has a small framework for **integrations**: external accounts (an
issue tracker, a chat service, ...) that you connect once in Settings and
then allow particular sections or workspaces to use, with the scopes you
choose.

**No provider is implemented yet.** This is the framework a provider plugs
into: the account connections, where credentials live, who may use what,
and the one interface a provider gets a credential through. Until a provider
is registered, Settings says there is nothing to connect, and nothing else
in the UI changes. GitHub, Claude and Vercel are configured as before and do
not use this framework.

## The model

| Thing | What it is |
| --- | --- |
| **Provider** | An external service Mosso knows how to talk to. It declares its **scopes** (permissions such as `issues:read`) and what you enter to connect an account. Compiled into Mosso and registered at start. |
| **Connection** | One connected account of a provider. Its scopes are the most it can ever be used for, chosen when you connect it. You can connect several accounts of the same provider. |
| **Credential** | The connection's secret (a token, say). Kept in the host's secret store, never in the database, an API response, a log or a sandbox. |
| **Grant** | Enables a connection, with all or some of its scopes, for a **section** or for one **workspace**. |

### Who may use what

A new connection is enabled nowhere: **no grant, no access**. For a workspace
and a connection:

1. If the **workspace** has its own grant, that decides, alone. It can switch
   the integration on, switch it off, or give other scopes than the section
   does (fewer or more, within the connection's).
2. Otherwise the grant of the workspace's **section** decides.
3. Otherwise there is no access.

A scope the connection does not have is never given, whatever a grant says.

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
the connection and every grant of it. No workspace can use it afterwards,
and connecting the same account again does not bring the old grants back
(connection IDs are never reused). If the provider can invalidate the
credential with the service, Mosso asks it to; if that fails you get a
warning to revoke it in the service's own settings too. If the credential
cannot be deleted locally, nothing changes and you can try again.

To take access away from one place only, switch the integration off in the
section's dialog, or choose *Off for this workspace* in the workspace's.

## Use it

- **Connect an account**: open Settings (**Manage** next to *Integrations*
  in the sidebar, or any **Change** button) and scroll to *Integrations*.
  Expand *Connect <provider>*, fill in what it asks for, untick the scopes
  the connection should never have, and click **Connect**. The provider
  checks the credential before anything is saved.
- **Revoke an account**: **Revoke** next to it in the same place.
- **Enable it for a section**: edit the section (**⋯** on its header),
  expand *Integrations*, tick the account and the scopes, and save. It also
  works while creating a section.
- **Override it for a workspace**: **Integrations** in the workspace's
  header (shown once an account is connected). For each account choose
  *Follow the section*, *On for this workspace* (with scopes) or *Off for
  this workspace*.

## Where credentials are kept

On the machine Mosso runs on, and only there:

| System | Store |
| --- | --- |
| macOS | The login Keychain: generic passwords of the `mosso` service, account `integration-<connection id>`, encrypted at rest by macOS. |
| Elsewhere | Files named `integration-<connection id>` in `secrets/` next to the database (`$MOSSO_DATA_DIR/secrets`), mode `0600` in a `0700` directory. **They are not encrypted**: like the database, they are protected by file permissions, so keep the data directory on the host's own disk or a private volume. |

Settings shows which one is in use. The database only has the connection's
provider, label and scopes, and the grants.

A credential never reaches a workspace's sandbox. A provider's code runs on
the Mosso host, like Mosso's GitHub tools ([agent-github.md](agent-github.md)):
it asks for the credential, calls the service, and returns the result. The
credential type prints as `[REDACTED]` in logs, errors and JSON; error
messages from a provider's `Connect` and `Revoke` are scrubbed of the
secrets involved before they are shown or logged.

Limitations:

- If a credential goes missing from the store (a Keychain item deleted by
  hand, a lost volume), the connection is still listed but every use is
  refused with a message saying to revoke it and connect again.
- Mosso's server has no authentication and is bound to loopback (see
  [SECURITY.md](../SECURITY.md)): whoever can reach it can connect, enable
  and revoke integrations, as they can do everything else. They cannot read
  a credential back through the API.
- There is no OAuth redirect flow yet: a provider takes what the user pastes
  (a token, an API key). A provider that needs a browser round trip will
  need a callback route added to the framework.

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
```

Everything a provider does for a workspace afterwards goes through the
**authorization interface**, which is the only way to a credential:

```go
type Authorizer interface {
	Authorize(ctx context.Context, req Request) (*Authorization, error)
}

auth, err := authorizer.Authorize(ctx, integration.Request{
	Workspace: workspaceID, // the workspace the agent runs in
	Provider:  "tracker",
	Scope:     "issues:write", // what this action needs
})
if err != nil {
	return err // wraps integration.ErrDenied; the message is safe to show the agent
}
// Use auth.Credential.Reveal() for this one request, then drop it.
```

Rules for providers:

- Call `Authorize` for **every** action, with the scope that action needs.
  Do not cache the credential or the answer: the next call may be refused
  because the user switched the integration off or revoked the connection.
- Never read the secret store or the database directly.
- Never send a credential into a sandbox (environment, files, arguments,
  prompts, tool results), and never put it in an error or a log line.
- If a workspace has several connections of the provider with the scope,
  `Authorize` refuses until `Request.Connection` names one.
- Declare scopes as narrowly as the actions allow (`issues:read` and
  `issues:write` rather than one `issues`): they are what users grant.

How an agent reaches a provider's actions (for example more tools on Mosso's
MCP server, see [agent-github.md](agent-github.md)) is up to the first
provider; the framework does not define it yet.

Every call to `Authorize` is logged with the workspace, provider, scope and
outcome (never the credential).

## API

Integrations only need the database, so they work without Vercel
credentials. No response contains a credential.

| Method & path | Description |
| --- | --- |
| `GET /integrations` | `{"providers": [{"id", "name", "description", "scopes": [{"id", "name", "description"}], "fields": [{"id", "label", "help", "secret"}]}], "connections": [{"id", "provider", "label", "scopes", "created_at"}], "storage": "…"}`. |
| `POST /integrations/connections` | Body: `{"provider": "tracker", "fields": {"token": "…"}, "scopes": ["issues:read"]}`; `scopes` defaults to all of the provider's. `201` with the connection. `400` unknown provider or scope, no scopes, or the provider refused what was entered; `500` if the credential could not be stored (nothing is connected then). |
| `DELETE /integrations/connections/{id}` | Revokes. `200` with `{"revoked": true}` and, if the service did not confirm, a `"warning"`. `404` unknown connection; `500` if the credential could not be deleted (nothing changes then). |
| `GET /sections/{id}/integrations` | `{"integrations": [{"connection", "section": grant or null, "access"}]}`, one per connection. A grant is `{"enabled", "scopes"}`; `access` is `{"enabled", "scopes", "source"}` with source `section` or `none`. |
| `POST /sections/{id}/integrations/{connection}` | Body: `{"enabled": true, "scopes": ["issues:read"]}` or `{"enabled": false}`. `200` with the section's integrations. `400` if a scope is not one of the connection's, or enabled without scopes. |
| `GET /workspaces/{name}/integrations` | `{"section_id", "integrations": [{"connection", "section": grant or null, "workspace": grant or null, "access"}]}`; source is `workspace`, `section` or `none`. |
| `POST /workspaces/{name}/integrations/{connection}` | Sets the workspace's own grant (same body); `{"enabled": false}` switches off what the section enables. `200` with the workspace's integrations; `409` while the workspace is not saved yet. |
| `DELETE /workspaces/{name}/integrations/{connection}` | Removes the workspace's own grant: it follows its section again. `200` with the workspace's integrations. |

## Storage

Migration 5 adds two tables (see [history.md](history.md#schema)):

- `integration_connections`: `id` (`AUTOINCREMENT`, so never reused),
  `provider`, `label`, `scopes` (JSON array), `created_at`.
- `integration_grants`: `connection_id`, then either `section_id` or
  `workspace_id` (exactly one), `enabled`, `scopes` (JSON array),
  `updated_at`. At most one per connection and section, and per connection
  and workspace. Rows go with their connection, section or workspace
  (`ON DELETE CASCADE`). A section only has a row while the integration is
  enabled for it; a workspace's row with `enabled = 0` is its "off".

## Tests

- `go test ./internal/integration`: the access rules (`TestResolve`,
  `TestSelect`), provider registration, scope checks, the credential type
  not leaking, and the secret stores (round trips, file permissions, names
  that cannot leave the directory).
- `go test ./internal/server -run 'Integration|Authorize|NoProviders|CredentialsStay'`,
  with a fake provider: connecting, listing and revoking, with the
  credential in the secret store only (`TestIntegrationConnections`);
  secret store failures (`TestIntegrationSecretStoreFailures`); section and
  workspace grants, overrides, moves and section deletion
  (`TestIntegrationGrants`); the authorization interface, including scopes,
  overrides, several connections, a missing credential, terminated
  workspaces and revocation (`TestAuthorize`); restarts
  (`TestIntegrationsSurviveRestart`); the migration of an existing database
  (`TestIntegrationsMigration`); and that nothing about a credential is sent
  to a sandbox (`TestCredentialsStayOutOfSandbox`).
- `node --test internal/server/webtest/integrations.test.js`: what the
  dialogs show and send.
- To look at the UI with a fake provider and sample connections:
  `MOSSO_FAKE_ADDR=127.0.0.1:8099 MOSSO_FAKE_SCENARIO=integrations go test
  ./internal/server -run TestServeFakeForBrowser -timeout 1h`.
