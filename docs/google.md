# Google Drive and Sheets

Mosso's first integration provider ([integrations.md](integrations.md)). It
lets the agent in a workspace read, and if you allow it change, **the Google
Drive files and Google spreadsheets you select**, and nothing else in your
Google account.

- You connect a Google account once, by signing in to Google in your browser
  (OAuth). Mosso keeps a refresh token on the machine it runs on and renews
  access tokens by itself.
- You select the files and spreadsheets Mosso may use, each **read-only** or
  **read/write**.
- You enable the connection for a section or a workspace, for reading or for
  reading and writing.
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
5. Start Mosso with the client's ID and secret:

   ```sh
   export MOSSO_GOOGLE_CLIENT_ID=…apps.googleusercontent.com
   export MOSSO_GOOGLE_CLIENT_SECRET=…        # from your secrets manager, not a file in the repository
   ```

   On Linux, integrations also need the credential encryption key
   (`MOSSO_SECRETS_KEY`, see
   [integrations.md](integrations.md#the-encryption-key-linux)).

Without the two variables Google is still listed in Settings, with a note
saying what to set, and nothing can be connected.

> While the consent screen's publishing status is **Testing**, Google
> expires refresh tokens after 7 days: the connection then stops working and
> has to be revoked and connected again. Publish the app (*In production*),
> or use an *Internal* app, to avoid that. An unverified app shows a warning
> on Google's consent page; that is expected for your own client.

## Use it

1. **Connect**: Settings → *Integrations* → *Connect Google*. Untick *Change
   selected files* if the connection should never write (Mosso then only
   asks Google for read-only access), and click **Sign in with Google**.
   Google asks for your consent and sends you back to Mosso.
2. **Select files**: back in Settings the account's **Files** panel is open.
   Search the account by file name, or paste a link (the address of the file
   or spreadsheet in your browser) or a file ID, and **Add** it. A file is
   added *Read only*; change it to *Read and write* to let agents change it.
   **Remove** takes it away. Folders cannot be selected: select the files.
3. **Enable**: edit a section (or use **Integrations** in a workspace's
   header), tick the Google account, and tick *Read selected files* and, to
   allow writing, *Change selected files*.

Then ask the agent, for example: *"Read the Budget spreadsheet and add a row
for March."*

What an agent can do with a file is the least of three things:

| Level | Where | Says |
| --- | --- | --- |
| The connection's scopes | chosen when signing in | whether this account may ever be written through Mosso |
| The section's or workspace's grant | section dialog, workspace *Integrations* | whether *this workspace* may read, or read and write |
| The file's access | the *Files* panel | whether *this file* may be read, or read and written |

A file that is not selected cannot be reached at all. The selection belongs
to the connection: every workspace the connection is enabled for sees the
same files. To give different workspaces different files of the same Google
account, connect it twice and select different files for each connection.

All of it is read again for every call the agent makes, so removing a file,
switching the integration off, or revoking the connection stops the next
call. **Revoke** deletes Mosso's refresh token, the selection and the
grants, and asks Google to invalidate the token.

## The agent's tools

They are listed to Claude by Mosso's MCP server in every workspace, and
refuse with an explanation unless Google is enabled for the workspace.

| Tool | Needs | Does |
| --- | --- | --- |
| `google_drive_list_files` | read or write | Lists the selected files with their IDs, kind and what this workspace may do with each. Asks Google nothing. |
| `google_drive_get_file` | read | A selected file's name, MIME type, size, modification time and link. |
| `google_drive_read_file` | read | A selected file's text: Google Docs as Markdown, Slides as plain text, a spreadsheet's first sheet as CSV, other files as they are if they are text (up to 10 MB). Long content comes in parts (`offset`, `next_offset`). |
| `google_drive_update_file` | write, file read/write | Replaces the content of a plain text file (`.txt`, `.md`, `.csv`, `.json`, … up to 200 KB). Not Google Docs, Sheets or Slides. |
| `google_sheets_get` | read | A spreadsheet's title and its sheets with their sizes. |
| `google_sheets_read` | read | The values of a range in A1 notation, as displayed, raw, or with formulas. |
| `google_sheets_update` | write, file read/write | Writes rows of values to a range. |
| `google_sheets_append` | write, file read/write | Appends rows after a table. |

There is deliberately no tool to create, rename, move, share, trash or
delete files, to list or search the account, or to change the selection.

All tools take an optional `connection` (a connection ID), only needed when
a workspace has several Google connections; Mosso's refusal then lists them.

Cell values are written **as given** (`valueInputOption=RAW`): `"=A1+1"` is
stored as text. With `"formulas": true` Google parses them as if typed, so
formulas work. Note that a formula is evaluated by Google with the
spreadsheet's own reach (for example `IMPORTRANGE` from a spreadsheet you
already linked to it), which Mosso does not control: mark a spreadsheet
read/write only if you would let the agent type into it.

Writes happen at once, without an approval step: marking a file *Read and
write* and granting *Change selected files* is the approval. Google keeps a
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
4. The file must be in the connection's selection
   (`Authorization.Resource`), with *Read and write* if the action changes
   it. Only then is Google asked anything.
5. A range is escaped into the URL path of the selected spreadsheet; it
   cannot name another spreadsheet, add parameters or climb the path.

The answer goes back to the sandbox as the tool's result. It contains file
content and metadata, never a token; errors from Google are passed on
shortened, with tokens removed in case. What a file contains is untrusted
input to the agent (it may hold instructions written by someone else), which
is one more reason to select only what a workspace needs and to keep write
access rare.

## Tokens

- **Refresh token**: what Mosso stores for a connection, in the host's
  secret store (macOS Keychain, or AES-256-GCM encrypted files elsewhere;
  [integrations.md](integrations.md#where-credentials-are-kept)). Never in
  the database, an API response, a log or a sandbox.
- **Access tokens**: made from the refresh token when a call needs one, kept
  in the Mosso process's memory only, reused until a minute before they
  expire, and remade when Google refuses one. A restart just makes new ones.
- **OAuth client secret**: from the environment; sent only to Google's token
  endpoint.
- The sign-in uses the authorization-code flow with PKCE and a random,
  single-use `state` that expires after 10 minutes, so a callback that this
  Mosso did not start connects nothing. The callback is on Mosso's loopback
  address.
- If Google stops accepting the refresh token (you removed Mosso under
  [Third-party access](https://myaccount.google.com/permissions), or the
  7-day limit of a *Testing* app passed), tools fail with a message saying to revoke the
  connection in Settings and connect again.

### Why these Google scopes

Mosso asks Google for `drive.readonly`, or `drive` if the connection may
write. Both cover the Sheets API for the same files. They are broader than
what agents get: the restriction to the files you selected is enforced by
Mosso, on its host, for every call, not by Google.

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
| *Google is not set up…* | Start Mosso with `MOSSO_GOOGLE_CLIENT_ID` and `MOSSO_GOOGLE_CLIENT_SECRET`. |
| Google shows `redirect_uri_mismatch` | Register the exact address you open Mosso at, plus `/integrations/oauth/callback`, on the OAuth client. |
| *That sign-in was not started from this Mosso, or it took too long* | The sign-in took more than 10 minutes, Mosso restarted meanwhile, or the page was reloaded. Start again from Settings. |
| *Google did not return a refresh token* | Remove Mosso under your Google account's third-party access and connect again. |
| *access to Google Drive was not granted* | The Drive permission was unticked on Google's consent page. |
| *Google refused … the API is not enabled* | Enable the Drive and Sheets APIs in the Google Cloud project. |
| *… is not one of the resources the user selected* | Add the file in Settings → Integrations → *Files*. |
| *… is read-only for Mosso* | Set the file to *Read and write* in the *Files* panel. |
| *… does not include the scope "files:write"* | Tick *Change selected files* for the section or workspace (and the connection must have it). |
| *Google no longer accepts this connection* | Revoke it in Settings and connect the account again. |

## API

In addition to [integrations.md](integrations.md#api):

| Method & path | Description |
| --- | --- |
| `POST /integrations/oauth/start` | Body `{"provider": "google", "scopes": ["files:read"]}`. `200` with `{"url", "redirect_uri"}`: send the browser to `url`. `503` if Google is not set up or credentials cannot be stored. |
| `GET /integrations/oauth/callback` | Where Google sends the browser back (`state`, `code` or `error`). Connects the account and redirects to `/?integration_connected=…&integration_connection=<id>` or `/?integration_error=…`. |
| `GET /integrations/connections/{id}/resources` | `{"resources": [{"id", "name", "kind", "url", "access"}]}`: the selected files. |
| `GET /integrations/connections/{id}/resources/search?q=` | `{"results": […]}`: files of the account whose name contains `q` (the most recent if empty). Selects nothing. |
| `POST /integrations/connections/{id}/resources` | Body `{"ref": link or ID, "access": "read" or "write"}`; `access` defaults to `read`. Mosso looks the file up with the account first. `200` with the selection; `502` with Google's reason if it cannot be selected. |
| `PATCH /integrations/connections/{id}/resources/{file}` | Body `{"access": "read" or "write"}`. |
| `DELETE /integrations/connections/{id}/resources/{file}` | Unselects. |

## Tests

- `go test ./internal/google`: the sign-in (`TestConnect`), token renewal,
  reuse and loss (`TestTokenRefresh`), revocation, **that only selected
  files are reached and only read/write ones changed, with Google asked
  nothing otherwise** (`TestOnlySelectedFiles`), the Drive and Sheets tools,
  and selecting by link (`TestSelectingFiles`). They run against
  `internal/google/googletest`, a fake Google; no test talks to Google.
- `go test ./internal/server -run 'Google|OAuth|Resources'`: the browser
  round trip and its state (`TestGoogleOAuth`), the selection API and what
  `Authorize` hands the provider (`TestConnectionResources`), and the whole
  path from Claude's tool call in a sandbox to Google and back, with nothing
  of Google's sent to the sandbox (`TestAgentUsesGoogle`).
- `node --test internal/server/webtest/integrations.test.js`: the UI's
  helpers.
- To look at the UI over the fake Google:
  `MOSSO_FAKE_ADDR=127.0.0.1:8099 MOSSO_FAKE_SCENARIO=integrations go test
  ./internal/server -run TestServeFakeForBrowser -timeout 1h`.

Not covered by automated tests: Google itself. The requests follow Google's
documented Drive v3, Sheets v4 and OAuth 2.0 APIs but have only been run
against the fake.
