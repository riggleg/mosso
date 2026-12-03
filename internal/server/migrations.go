package server

import (
	"database/sql"
	"fmt"
)

// migrations are the database's schema changes, in order. The database
// records how many it has applied (PRAGMA user_version); opening it applies
// the rest. Only ever append to this list: a released migration has run on
// real databases and must not change.
var migrations = []string{
	// 1: workspaces and their conversations.
	`CREATE TABLE workspaces (
		id          TEXT PRIMARY KEY, -- "mosso-<12 hex>"
		repo        TEXT NOT NULL,    -- "owner/repo"
		base        TEXT NOT NULL,    -- the branch the pull request targets
		branch      TEXT NOT NULL,    -- the working branch
		sandbox_id  TEXT NOT NULL,    -- the Vercel sandbox's name
		status      TEXT NOT NULL,    -- the sandbox as last known: running, stopped, gone or terminated
		state       TEXT NOT NULL,    -- JSON: sandbox session, Claude session, pull request, attachments, ...
		created_at  TEXT NOT NULL,    -- UTC, like 2006-01-02T15:04:05.000000Z
		updated_at  TEXT NOT NULL,
		archived_at TEXT              -- set while the workspace is archived
	);
	CREATE TABLE chat_entries (
		id           INTEGER PRIMARY KEY, -- grows with each entry: a conversation's order
		workspace_id TEXT NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
		entry        TEXT NOT NULL        -- JSON, as the web UI shows it
	);
	CREATE INDEX chat_entries_workspace ON chat_entries (workspace_id, id);`,
	// 2: each workspace's Claude model, and settings such as the default
	// model. Workspaces from before have no model: Claude Code's default.
	`ALTER TABLE workspaces ADD COLUMN model TEXT NOT NULL DEFAULT ''; -- passed to claude --model, fixed for the workspace's life
	CREATE TABLE settings (
		key   TEXT PRIMARY KEY, -- for example "default_model"
		value TEXT NOT NULL
	);`,
	// 3: each workspace's sandbox image and setup script, for reference.
	// Workspaces from before ran the built-in runtime with no setup script.
	`ALTER TABLE workspaces ADD COLUMN image TEXT NOT NULL DEFAULT '';        -- Vercel Container Registry image; '' for the built-in runtime
	ALTER TABLE workspaces ADD COLUMN setup_script TEXT NOT NULL DEFAULT ''; -- the Bash script run once after the clone; '' for none`,
	// 4: sections, named groups of workspaces with the configuration new
	// workspaces in them start from, and each workspace's section and
	// agent instructions. Workspaces from before are in no section
	// ("Unsectioned") and have no instructions.
	`CREATE TABLE sections (
		id           INTEGER PRIMARY KEY,
		name         TEXT NOT NULL COLLATE NOCASE UNIQUE,
		repo         TEXT NOT NULL DEFAULT '', -- "owner/repo"; '' to choose per workspace
		base         TEXT NOT NULL DEFAULT '', -- '' for the repository's default branch
		model        TEXT NOT NULL DEFAULT '', -- '' for the default model
		image        TEXT NOT NULL DEFAULT '', -- '' for the built-in runtime
		setup_script TEXT NOT NULL DEFAULT '', -- '' for none
		instructions TEXT NOT NULL DEFAULT '', -- added to the agent's system prompt; '' for none
		created_at   TEXT NOT NULL,
		updated_at   TEXT NOT NULL
	);
	ALTER TABLE workspaces ADD COLUMN section_id INTEGER REFERENCES sections (id) ON DELETE SET NULL; -- NULL: unsectioned; changes when the workspace is moved
	ALTER TABLE workspaces ADD COLUMN instructions TEXT NOT NULL DEFAULT ''; -- the agent instructions, fixed when the workspace is created`,
	// 5: integrations: connected external accounts, and the sections and
	// workspaces each is enabled for. Credentials are not in the database:
	// they are in the host's secret store, named after the connection's ID.
	`CREATE TABLE integration_connections (
		id         INTEGER PRIMARY KEY AUTOINCREMENT, -- never reused, so a new connection cannot pick up an old one's credential
		provider   TEXT NOT NULL,                     -- the provider's ID
		label      TEXT NOT NULL,                     -- the account, for the user
		scopes     TEXT NOT NULL,                     -- JSON array: the most a grant can give
		created_at TEXT NOT NULL
	);
	CREATE TABLE integration_grants (
		connection_id INTEGER NOT NULL REFERENCES integration_connections (id) ON DELETE CASCADE,
		section_id    INTEGER REFERENCES sections (id) ON DELETE CASCADE, -- the section the grant is for, or
		workspace_id  TEXT REFERENCES workspaces (id) ON DELETE CASCADE,  -- the workspace: its override of the section's grant
		enabled       INTEGER NOT NULL,                                   -- 0 only for a workspace that switches its section's grant off
		scopes        TEXT NOT NULL,                                      -- JSON array, from the connection's scopes
		updated_at    TEXT NOT NULL,
		CHECK ((section_id IS NULL) <> (workspace_id IS NULL))
	);
	CREATE UNIQUE INDEX integration_grants_section ON integration_grants (connection_id, section_id) WHERE section_id IS NOT NULL;
	CREATE UNIQUE INDEX integration_grants_workspace ON integration_grants (connection_id, workspace_id) WHERE workspace_id IS NOT NULL;`,
	// 6: each connection's credential is stored under a random identifier
	// of its own, not its row ID, which another database on the same
	// machine (sharing the Keychain, say) would have too. A connection
	// from before has none, and so no credential that can be found.
	`ALTER TABLE integration_connections ADD COLUMN secret_id TEXT NOT NULL DEFAULT ''; -- 32 hex digits, random; names the credential in the secret store
	CREATE UNIQUE INDEX integration_connections_secret ON integration_connections (secret_id) WHERE secret_id <> '';`,
	// 7: the resources (files, spreadsheets) the user selected for a
	// connection, and whether each may be changed. A connection of a
	// provider that limits connections to selected resources reaches
	// nothing else.
	`CREATE TABLE integration_resources (
		connection_id INTEGER NOT NULL REFERENCES integration_connections (id) ON DELETE CASCADE,
		resource_id   TEXT NOT NULL,                                       -- the service's ID of the resource
		name          TEXT NOT NULL,                                       -- as the service named it when it was selected
		kind          TEXT NOT NULL DEFAULT '',
		url           TEXT NOT NULL DEFAULT '',
		access        TEXT NOT NULL CHECK (access IN ('read', 'write')),   -- read only, or read and write
		added_at      TEXT NOT NULL,
		PRIMARY KEY (connection_id, resource_id)
	);`,
	// 8: the resources of a connection that a grant gives its section or
	// workspace, and how. A grant without rows here gives none: selecting
	// a file for a connection does not hand it to anyone. Rows go with the
	// selected resource, and so with the connection, and with the section
	// or the workspace.
	`CREATE TABLE integration_grant_resources (
		connection_id INTEGER NOT NULL,
		section_id    INTEGER REFERENCES sections (id) ON DELETE CASCADE, -- the grant is this section's, or
		workspace_id  TEXT REFERENCES workspaces (id) ON DELETE CASCADE,  -- this workspace's
		resource_id   TEXT NOT NULL,
		access        TEXT NOT NULL CHECK (access IN ('read', 'write')),  -- never more than the selected resource's
		CHECK ((section_id IS NULL) <> (workspace_id IS NULL)),
		FOREIGN KEY (connection_id, resource_id) REFERENCES integration_resources (connection_id, resource_id) ON DELETE CASCADE
	);
	CREATE UNIQUE INDEX integration_grant_resources_section ON integration_grant_resources (connection_id, section_id, resource_id) WHERE section_id IS NOT NULL;
	CREATE UNIQUE INDEX integration_grant_resources_workspace ON integration_grant_resources (connection_id, workspace_id, resource_id) WHERE workspace_id IS NOT NULL;`,
}

// migrate applies the migrations the database has not seen yet, each in
// its own transaction.
func (st *store) migrate() error {
	var version int
	if err := st.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return err
	}
	if version > len(migrations) {
		return fmt.Errorf("the database has schema version %d, but this Mosso only knows up to %d: it was written by a newer Mosso", version, len(migrations))
	}
	for i := version; i < len(migrations); i++ {
		err := st.tx(func(tx *sql.Tx) error {
			if _, err := tx.Exec(migrations[i]); err != nil {
				return err
			}
			// PRAGMA takes no parameters; the value is an int of ours.
			_, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, i+1))
			return err
		})
		if err != nil {
			return fmt.Errorf("schema migration %d: %w", i+1, err)
		}
	}
	return nil
}
