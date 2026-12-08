# Google Drive and Sheets

Mosso's first integration provider ([integrations.md](integrations.md)). It
lets the agent in a workspace read, and if you allow it change, **the Google
Drive files and Google spreadsheets you select**, and nothing else in your
Google account.

- You connect a Google account once, by signing in to Google in your browser
  (OAuth). Mosso keeps a refresh token on the machine it runs on and renews
  access tokens by itself.
- You select the files and spreadsheets Mosso may use, each **read-only** or
  **read/write**. That is the most anyone gets.
- You enable the connection for a section or a workspace and choose **which
  of those files it gets**, each read-only or read/write. A section or
  workspace gets no file until you choose: selecting a file for the account
  gives it to nobody.
- One Google account is connected **once**. Different sections and
  workspaces get different files of it through their own grants.
- The agent gets tools (`google_drive_*`, `google_sheets_*`) on Mosso's MCP
  server. Every call is sent to Mosso, which checks it and talks to Google
  itself. **No Google token ever enters a sandbox.**

## Set it up

Mosso is self-hosted, so it uses an OAuth client of your own Google Cloud
project. Once:

1. In the [Google Cloud console](https://console.cloud.google.com/), create
   or pick a project, and enable the **Google Drive API** and the **Google
   Sheets API** (*APIs & Services → Library*).
2. Configure the OAuth consent screen (*Google Auth Platform → Branding /
   Audience*). For a personal account choose *External* and add yourself as a
   test user; in a Google Workspace organisation choose *Internal*.
3. Under *Data access*, add the scopes `…/auth/drive.readonly` and
   `…/auth/drive` (see [Why these Google scopes](#why-these-google-scopes)).
4. Create an OAuth client of type **Web application** (*Clients → Create
   client*), with the authorised redirect URI

   ```
   http://127.0.0.1:8080/integrations/oauth/callback
   ```

   It must be the address you open Mosso at, exactly: if you use
   `http://localhost:8080` or another port (`MOSSO_LISTEN`), register that
   instead (or both).
5. Enter the client's ID and secret in Mosso: Settings → *Integrations* →
   *Connect Google* → *OAuth client*, then **Save OAuth client**. Signing in
   works at once, without a restart. Mosso keeps the client in its secret
   store (macOS Keychain, or encrypted files elsewhere; see
   [integrations.md](integrations.md#where-credentials-are-kept)), so it
   survives restarts. The secret is never shown again: leave the field
   empty to keep it when saving, or enter a new one to replace it.
   **Remove** forgets the client.

   On Linux, storing credentials needs the encryption key
   (`MOSSO_SECRETS_KEY`, see
   [integrations.md](integrations.md#the-encryption-key-linux)).

   For a headless deployment, set the client in the environment instead:

   ```sh
   export MOSSO_GOOGLE_CLIENT_ID=…apps.googleusercontent.com
   export MOSSO_GOOGLE_CLIENT_SECRET=…        # from your secrets manager, not a file in the repository
   ```

   If either variable is set, the environment **takes precedence**: a
   client saved in Settings is ignored, and Settings shows the client but
   cannot change it. Set both.

Without a client Google is still listed in Settings, with a note saying
what to set up, and nothing can be connected.

If you change to the client of another Google Cloud project, connected
accounts must sign in again (*Connect Google*, same account): Google
only renews a refresh token with the client it was given to.

> While the consent screen's publishing status is **Testing**, Google
> expires refresh tokens after 7 days: the connection then stops working
> until you sign in to the account again (its files and grants are kept). Publish the app (*In production*),
> or use an *Internal* app, to avoid that. An unverified app shows a warning
> on Google's consent page; that is expected for your own client.

## Use it

1. **Connect**: Settings → *Integrations* → *Connect Google*. Untick *Change
   allowed files* if the connection should never write (Mosso then only
   asks Google for read-only access), and click **Sign in with Google**.
   Google asks for your consent and sends you back to Mosso.
2. **Select files**: back in Settings the account's **Files** panel is open.
   Search the account by file name, or paste a link (the address of the file
   or spreadsheet in your browser) or a file ID, and **Add** it. A file is
   added *Read only*; change it to *Read and write* to make writing
   possible. **Remove** takes it away from everyone. Folders cannot be
   selected: select the files. This selection is the ceiling; it gives no
   section or workspace anything yet.
3. **Give files to a section or a workspace**: edit a section (or use
   **Integrations** in a workspace's header), tick the Google account, tick
   *Read allowed files* and, to allow writing, *Change allowed files*, and
   choose for each selected file *No access*, *Read only* or *Read and
   write*. Every file starts at *No access*. A file that is read-only for
   the connection cannot be given for writing.

Then ask the agent, for example: *"Read the Budget spreadsheet and add a row
for March."*

### Who can do what with a file

| Level | Where | Says |
| --- | --- | --- |
| The connection's scopes | chosen when signing in | whether this account may ever be written through Mosso |
| The connection's files | the *Files* panel in Settings | which files of the account Mosso may use at all, and whether each may ever be written |
| The grant's scopes | section dialog, workspace *Integrations* | whether *this section or workspace* may read, or read and write |
| The grant's files | the same place | which of the connection's files *this section or workspace* gets, and whether it may write each |

A workspace can do with a file the least of what all four allow. A grant
cannot give more than the connection has: the server refuses a grant that
names a file that is not selected, or asks to write one that is read-only
for the connection.

A workspace's own grant replaces its section's entirely (files included),
as for scopes: a workspace with its own grant gets the files chosen there
and none of its section's. Without any grant, or with a grant that names no
file, a workspace reaches no file.

So one connected account serves any number of sections and workspaces with
different files: *Finance* gets the budget to change, *Product* gets the
roadmap to read, and neither can reach the other's, whatever file ID its
agent asks for.

### Taking access away

All of it is read again for every call the agent makes, so each of these
stops the workspace's next call:

- setting a file to *No access* or *Read only* in a section's or workspace's
  grant, unticking *Change allowed files*, or switching the integration off
  there;
- setting a file to *Read only* in the connection's *Files* panel: every
  grant that gave it for writing is lowered to read-only, and stays so if
  you make the file read/write again later (you give writing back where
  you want it);
- **Remove** in the *Files* panel: the file leaves every grant, and
  selecting it again later gives it to nobody;
- moving the workspace out of the section, or deleting the section;
- **Revoke** next to the account: Mosso deletes its refresh token, the
  selection and every grant, and asks Google to invalidate the token.

Nothing that was taken away comes back by itself.

### One connection per account

Signing in to a Google account that is already connected does not make a
second connection: the existing one gets the new token and the scopes you
chose this time, and keeps its files and grants. That is also how you renew
a connection Google no longer accepts (see [Tokens](#tokens)), and how you
change a connection between read-only and read/write.

The reason is Google's: tokens that one account gives one OAuth client are
not independent. Revoking one with Google can end the access of the others,
so with two connections of an account, revoking one in Mosso could silently
break the other. For the same reason Mosso does not ask Google to revoke a
token it merely does not keep (a sign-in that failed half-way): it drops
it. Only **Revoke** on the account's one connection tells Google.

## The agent's tools

They are listed to Claude by Mosso's MCP server in every workspace, and
refuse with an explanation unless Google is enabled for the workspace.

| Tool | Needs | Does |
| --- | --- | --- |
| `google_drive_list_files` | read or write | Lists the files this workspace was given, with their IDs, kind and what it may do with each. Asks Google nothing. |
| `google_drive_get_file` | read | A given file's name, MIME type, size, modification time and link. |
| `google_drive_read_file` | read | A given file's text: Google Docs as Markdown, Slides as plain text, a spreadsheet's first sheet as CSV, other files as they are if they are text (up to 10 MB). Long content comes in parts (`offset`, `next_offset`). |
| `google_drive_update_file` | write, file given read/write | Replaces the content of a plain text file (`.txt`, `.md`, `.csv`, `.json`, … up to 200 KB). Not Google Docs, Sheets or Slides. |
| `google_sheets_get` | read | A spreadsheet's title and its sheets with their sizes. |
| `google_sheets_read` | read | The values of a range in A1 notation, as displayed, raw, or with formulas. |
| `google_sheets_update` | write, file given read/write | Writes rows of values to a range. |
| `google_sheets_append` | write, file given read/write | Appends rows after a table. |

There is deliberately no tool to create, rename, move, share, trash or
delete files, to list or search the account, or to change the selection.

All tools take an optional `connection` (a connection ID), only needed when
a workspace has several Google connections; Mosso's refusal then lists them.

Cell values are always written **as given** (`valueInputOption=RAW`): a
string such as `"=A1+1"` or `"=IMPORTRANGE(…)"` is stored as text, never as a
formula, and numbers, booleans and strings keep their type. There is no
argument that changes this, and unknown arguments are refused. A formula
would be evaluated by Google with the spreadsheet's own reach (other
spreadsheets linked to it, URLs on the web), which no file permission in
Mosso could bound, so agents cannot enter one. If a sheet needs a formula,
type it yourself; agents can still read formulas (`render: "formula"`) and
write the values next to them.

Writes happen at once, without an approval step: giving a section or
workspace a file for *Read and write*, with *Change allowed files*, is the
approval. Google keeps a
version history of Docs editors files and of most uploaded files.

## How a call is checked

```
Claude (sandbox) ──MCP──▶ mosso-worker (sandbox) ──event log──▶ Mosso server ──HTTPS──▶ Google
   tool name, file ID,        relays; has no              claims the call from that
   range, values              credentials                 sandbox; checks; uses the token
```

For every call, on the Mosso host (`internal/google/tools.go`, `access`):

1. **Which workspace** is decided by which sandbox's worker Mosso claimed the
   call from, never by anything in the call. The tools have no workspace
   argument, and unknown arguments are rejected.
2. The file ID must look like one (`[A-Za-z0-9_-]`); it is only ever
   compared and then placed in a fixed Google API URL.
3. `Authorize` (the [framework](integrations.md#who-may-use-what)) must give
   the workspace the scope the action needs: `files:read` or `files:write`.
4. The file must be one that the workspace's grant (its own, else its
   section's) gives, and still in the connection's selection
   (`Authorization.Resource`), with *Read and write* on both if the action
   changes it. Only then is Google asked anything.
5. A range is escaped into the URL path of the selected spreadsheet; it
   cannot name another spreadsheet, add parameters or climb the path.
6. Values are sent with `valueInputOption=RAW`, a constant.

The answer goes back to the sandbox as the tool's result. It contains file
content and metadata, never a token; errors from Google are passed on
shortened, with tokens removed in case. What a file contains is untrusted
input to the agent (it may hold instructions written by someone else), which
is one more reason to give a workspace only the files it needs and to keep
write access rare.

## Tokens

- **Refresh token**: what Mosso stores for a connection, in the host's
  secret store (macOS Keychain, or AES-256-GCM encrypted files elsewhere;
  [integrations.md](integrations.md#where-credentials-are-kept)). Never in
  the database, an API response, a log or a sandbox.
- **Access tokens**: made from the refresh token when a call needs one, kept
  in the Mosso process's memory only, reused until a minute before they
  expire, and remade when Google refuses one. A restart just makes new ones.
- **OAuth client secret**: from the environment, or entered in Settings
  and kept in the host's secret store like the refresh tokens (never in
  the database). Sent only to Google's token endpoint; the API only says
  whether there is one, and logs name the client ID at most.
- The sign-in uses the authorization-code flow with PKCE and a random,
  single-use `state` that expires after 10 minutes, so a callback that this
  Mosso did not start connects nothing. The callback is on Mosso's loopback
  address.
- If Google stops accepting the refresh token (you removed Mosso under
  [Third-party access](https://myaccount.google.com/permissions), or the
  7-day limit of a *Testing* app passed), tools fail with a message saying
  to sign in again: *Connect Google* in Settings, with the same account.
  The connection keeps its files and grants.

### Why these Google scopes

Mosso asks Google for `drive.readonly`, or `drive` if the connection may
write. Both cover the Sheets API for the same files. They are broader than
what agents get: the restriction to the files you selected, and to the ones
each section or workspace was given, is enforced by Mosso, on its host, for
every call, not by Google.

Google's narrower `drive.file` scope would have Google itself restrict the
token to chosen files, but only for files picked through Google's own Picker
widget (which needs an API key, Google's scripts in Mosso's page and a
public origin) or created by the app. That is a possible later hardening.
Until then, treat the Mosso host as holding access to the whole Drive of the
connected account: prefer a read-only connection when agents do not need to
write, and consider a dedicated Google account that only has the files
shared with it that agents should work on.

## Troubleshooting

| Message | Cause and fix |
| --- | --- |
| *Google is not set up…* | Enter the OAuth client in Settings → *Integrations* → *Connect Google*, or start Mosso with `MOSSO_GOOGLE_CLIENT_ID` and `MOSSO_GOOGLE_CLIENT_SECRET`. |
| *… configured with MOSSO_GOOGLE_CLIENT_ID and MOSSO_GOOGLE_CLIENT_SECRET, which take precedence* | Change the variables, or unset them and restart Mosso to configure the client in Settings. |
| *the client ID must be … ending in .apps.googleusercontent.com* | Paste the client ID, not the secret, into *Client ID*. |
| Google shows `redirect_uri_mismatch` | Register the exact address you open Mosso at, plus `/integrations/oauth/callback`, on the OAuth client. |
| *That sign-in was not started from this Mosso, or it took too long* | The sign-in took more than 10 minutes, Mosso restarted meanwhile, or the page was reloaded. Start again from Settings. |
| *Google did not return a refresh token* | Remove Mosso under your Google account's third-party access and connect again. |
| *access to Google Drive was not granted* | The Drive permission was unticked on Google's consent page. |
| *Google refused … the API is not enabled* | Enable the Drive and Sheets APIs in the Google Cloud project. |
| *… is not one of the resources … that the user allowed this workspace* | Give the file to the section or workspace (section dialog, or the workspace's *Integrations*). If it is not listed there, add it in Settings → Integrations → *Files* first. |
| *… is read-only for this workspace* | Set the file to *Read and write* in the section's or workspace's grant (and in the *Files* panel, if it is read-only there). |
| *… does not include the scope "files:write"* | Tick *Change allowed files* for the section or workspace (and the connection must have it). |
| *Google no longer accepts this connection* | Sign in to the account again: Settings → *Connect Google*. Files and grants are kept. |
| A cell shows `=SUM(…)` as text | Agents' values are stored as given; type formulas yourself. |

## API

In addition to [integrations.md](integrations.md#api):

| Method & path | Description |
| --- | --- |
| `PUT`, `DELETE /integrations/providers/google/oauth-client` | Saves or removes the OAuth client entered in Settings; see [integrations.md](integrations.md#api). |
| `POST /integrations/oauth/start` | Body `{"provider": "google", "scopes": ["files:read"]}`. `200` with `{"url", "redirect_uri"}`: send the browser to `url`. `503` if Google is not set up or credentials cannot be stored. |
| `GET /integrations/oauth/callback` | Where Google sends the browser back (`state`, `code` or `error`). Connects the account, or renews its connection if it has one, and redirects to `/?integration_connected=…&integration_connection=<id>` or `/?integration_error=…`. |
| `GET /integrations/connections/{id}/resources` | `{"resources": [{"id", "name", "kind", "url", "access"}]}`: the selected files. |
| `GET /integrations/connections/{id}/resources/search?q=` | `{"results": […]}`: files of the account whose name contains `q` (the most recent if empty). Selects nothing. |
| `POST /integrations/connections/{id}/resources` | Body `{"ref": link or ID, "access": "read" or "write"}`; `access` defaults to `read`. Mosso looks the file up with the account first. `200` with the selection; `502` with Google's reason if it cannot be selected. |
| `PATCH /integrations/connections/{id}/resources/{file}` | Body `{"access": "read" or "write"}`. `read` also lowers every grant of the file to read-only. |
| `DELETE /integrations/connections/{id}/resources/{file}` | Unselects, and removes the file from every grant. |
| `POST /sections/{id}/integrations/{connection}`, `POST /workspaces/{name}/integrations/{connection}` | As in [integrations.md](integrations.md#api), with `"resources": [{"id": file ID, "access": "read" or "write"}]`: the files the grant gives. Absent or empty gives none. `400` for a file that is not selected, or `write` on one that is read-only for the connection. |

## Tests

- `go test ./internal/google`: the sign-in (`TestConnect`), token renewal,
  reuse and loss (`TestTokenRefresh`), revocation, **that only the files a
  workspace was given are reached and only read/write ones changed, with
  Google asked nothing otherwise** (`TestOnlySelectedFiles`), **that values
  are always sent RAW and nothing asks for evaluation**
  (`TestFormulasAreNeverEvaluated`), the Drive and Sheets tools,
  selecting by link (`TestSelectingFiles`), and an OAuth client from
  Settings, checked, used at once, removed, and overridden by the
  environment (`TestOAuthClientFromSettings`). They run against
  `internal/google/googletest`, a fake Google; no test talks to Google.
- `go test ./internal/server -run 'Google|OAuth|Resources|Files|Revoking|SigningIn'`:
  the browser round trip and its state (`TestGoogleOAuth`), the selection
  API, grants' files and what `Authorize` hands the provider
  (`TestConnectionResources`), the whole path from Claude's tool call in a
  sandbox to Google and back, with nothing of Google's sent to the sandbox
  (`TestAgentUsesGoogle`), **two sections and their workspaces sharing one
  connection with different files** (`TestFilesAreIsolatedBetweenWorkspaces`),
  **every way of taking a file or write access away, none of which comes
  back by itself** (`TestRevokingFilePermissions`), signing in again
  (`TestSigningInAgainRenewsTheConnection`) and grants from before
  (`TestGrantResourcesMigration`).
- `go test ./internal/server -run OAuthClient`: the OAuth client entered
  in Settings, used without a restart, kept in the secret store and loaded
  again on the next start, never returned or logged
  (`TestOAuthClientInSettings`); the environment's taking precedence
  (`TestOAuthClientFromEnvTakesPrecedence`); nothing saved without an
  encryption key (`TestOAuthClientNeedsStorage`).
- `go test ./internal/integration -run 'GrantResources|AuthorizationResource'`:
  the rules themselves.
- `node --test internal/server/webtest/integrations.test.js`: the UI's
  helpers.
- To look at the UI over the fake Google:
  `MOSSO_FAKE_ADDR=127.0.0.1:8099 MOSSO_FAKE_SCENARIO=integrations go test
  ./internal/server -run TestServeFakeForBrowser -timeout 1h`.

Not covered by automated tests: Google itself. The requests follow Google's
documented Drive v3, Sheets v4 and OAuth 2.0 APIs but have only been run
against the fake.
