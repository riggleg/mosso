// Run with: node --test internal/server/webtest/*.test.js
"use strict";
const test = require("node:test");
const assert = require("node:assert");
const Integrations = require("../web/assets/integrations.js");

const tracker = {
  id: "tracker",
  name: "Tracker",
  scopes: [
    { id: "issues:read", name: "Read issues" },
    { id: "issues:write", name: "Edit issues" },
    { id: "admin", name: "Administer" },
  ],
  fields: [
    { id: "site", label: "Site" },
    { id: "token", label: "API token", secret: true },
  ],
};
const conn = { id: 4, provider: "tracker", label: "octocat", scopes: ["issues:read", "issues:write"] };
const on = (...scopes) => ({ enabled: true, scopes });
const off = { enabled: false, scopes: [] };
const row = (section, workspace) => ({ connection: conn, section: section || null, workspace: workspace || null });

test("connections and scopes are named after their provider", () => {
  const p = Integrations.provider([tracker], conn);
  assert.strictEqual(Integrations.connectionName(p, conn), "Tracker · octocat");
  assert.deepStrictEqual(Integrations.scopeNames(p, ["issues:write", "issues:read"]), ["Edit issues", "Read issues"]);
  assert.strictEqual(Integrations.describe(p, { enabled: true, scopes: ["issues:read"] }), "on: Read issues");
  assert.strictEqual(Integrations.describe(p, { enabled: false, scopes: [] }), "off");
  assert.strictEqual(Integrations.describe(p, null), "off");
});

test("a connection of a provider that is gone is still listed, by its IDs", () => {
  const p = Integrations.provider([], conn);
  assert.strictEqual(p.missing, true);
  assert.strictEqual(Integrations.connectionName(p, conn), "tracker · octocat");
  assert.deepStrictEqual(Integrations.scopeNames(p, ["issues:read"]), ["issues:read"]);
});

test("a new section starts with every connection off", () => {
  const rows = Integrations.sectionRows([conn]);
  assert.strictEqual(rows.length, 1);
  assert.strictEqual(rows[0].section, null);
  assert.strictEqual(rows[0].access.enabled, false);
  assert.deepStrictEqual(Integrations.sectionRows(undefined), []);
});

test("a workspace follows its section unless it has a grant of its own", () => {
  assert.strictEqual(Integrations.mode(row(on("issues:read"))), "inherit");
  assert.strictEqual(Integrations.mode(row(on("issues:read"), on("issues:write"))), "on");
  assert.strictEqual(Integrations.mode(row(on("issues:read"), off)), "off");
  assert.strictEqual(Integrations.inheritText(tracker, row(on("issues:read")), true), "Follow the section (on: Read issues)");
  assert.strictEqual(Integrations.inheritText(tracker, row(), true), "Follow the section (off)");
  assert.strictEqual(Integrations.inheritText(tracker, row(), false), "Off (the workspace has no section)");
});

test("the scopes ticked at first are the grant's, else the section's, else none", () => {
  assert.deepStrictEqual(Integrations.startScopes(row(on("issues:read")), false), ["issues:read"]);
  assert.deepStrictEqual(Integrations.startScopes(row(), false), []);
  assert.deepStrictEqual(Integrations.startScopes(row(on("issues:read")), true), ["issues:read"]);
  assert.deepStrictEqual(Integrations.startScopes(row(on("issues:read"), on("issues:write")), true), ["issues:write"]);
  assert.deepStrictEqual(Integrations.startScopes(row(on("issues:read"), off), true), ["issues:read"]);
  // Nothing to choose between with a single scope.
  const single = { connection: { ...conn, scopes: ["issues:read"] }, section: null, workspace: null };
  assert.deepStrictEqual(Integrations.startScopes(single, false), ["issues:read"]);
});

test("a section's editor only sends what changed", () => {
  const change = (r, mode, scopes) => Integrations.change(r, false, { mode, scopes: scopes || [] });
  assert.strictEqual(change(row(), "off"), null);
  assert.strictEqual(change(row(on("issues:read")), "on", ["issues:read"]), null);
  assert.deepStrictEqual(change(row(), "on", ["issues:write", "issues:read"]), { method: "POST", body: { enabled: true, scopes: ["issues:read", "issues:write"] } });
  assert.deepStrictEqual(change(row(on("issues:read")), "on", ["issues:write"]), { method: "POST", body: { enabled: true, scopes: ["issues:write"] } });
  assert.deepStrictEqual(change(row(on("issues:read")), "off"), { method: "POST", body: { enabled: false, scopes: [] } });
  assert.ok(change(row(), "on", []).error);
  // Scopes the connection does not have are never sent.
  assert.ok(change(row(), "on", ["admin"]).error);
});

test("a workspace's editor sets, changes and removes its override", () => {
  const change = (r, mode, scopes) => Integrations.change(r, true, { mode, scopes: scopes || [] });
  const section = on("issues:read");
  assert.strictEqual(change(row(section), "inherit"), null);
  assert.deepStrictEqual(change(row(section, off), "inherit"), { method: "DELETE" });
  // Off is an override, even when the section is off too.
  assert.deepStrictEqual(change(row(section), "off"), { method: "POST", body: { enabled: false, scopes: [] } });
  assert.deepStrictEqual(change(row(), "off"), { method: "POST", body: { enabled: false, scopes: [] } });
  assert.strictEqual(change(row(section, off), "off"), null);
  // On with the section's scopes is still an override: it stays when the
  // section changes.
  assert.deepStrictEqual(change(row(section), "on", ["issues:read"]), { method: "POST", body: { enabled: true, scopes: ["issues:read"] } });
  assert.strictEqual(change(row(section, on("issues:read")), "on", ["issues:read"]), null);
  assert.deepStrictEqual(change(row(section, off), "on", ["issues:write"]), { method: "POST", body: { enabled: true, scopes: ["issues:write"] } });
  assert.ok(change(row(section), "on", []).error);
});

test("connecting sends the provider's fields and the scopes ticked, in the provider's order", () => {
  assert.deepStrictEqual(Integrations.connectBody(tracker, { site: "example", token: "t", other: "x" }, ["admin", "issues:read", "nope"]), {
    provider: "tracker",
    fields: { site: "example", token: "t" },
    scopes: ["issues:read", "admin"],
  });
  assert.deepStrictEqual(Integrations.connectBody(tracker, {}, []), { provider: "tracker", fields: { site: "", token: "" }, scopes: [] });
});

const google = {
  id: "google",
  name: "Google",
  oauth: true,
  resources: true,
  resource_noun: "files",
  scopes: [
    { id: "files:read", name: "Read selected files" },
    { id: "files:write", name: "Change selected files" },
  ],
  fields: [],
};

test("an OAuth provider is started with the scopes ticked, in the provider's order", () => {
  assert.deepStrictEqual(Integrations.oauthStartBody(google, ["files:write", "files:read", "admin"]), { provider: "google", scopes: ["files:read", "files:write"] });
  assert.deepStrictEqual(Integrations.oauthStartBody(google, []), { provider: "google", scopes: [] });
});

test("coming back from a sign-in says what happened", () => {
  assert.strictEqual(Integrations.oauthReturn(""), null);
  assert.strictEqual(Integrations.oauthReturn("?workspace=mosso-1"), null);
  assert.deepStrictEqual(Integrations.oauthReturn("?integration_connected=Google+%C2%B7+ada%40example.com&integration_connection=4"), { ok: true, message: "Connected Google · ada@example.com.", connection: 4 });
  assert.strictEqual(Integrations.oauthReturn("?integration_connected=x&integration_connection=nope").connection, 0);
  assert.deepStrictEqual(Integrations.oauthReturn("?integration_error=Google+did+not+give+Mosso+access"), { ok: false, message: "Google did not give Mosso access" });
  assert.strictEqual(Integrations.oauthReturn("?integration_error=").ok, false);
});

test("a connection's files are summarised, and nothing selected means nothing reachable", () => {
  assert.match(Integrations.resourceSummary(google, []), /No files selected yet: agents cannot reach anything/);
  assert.match(Integrations.resourceSummary({}, undefined), /No resources selected yet/);
  const files = [
    { id: "a", name: "Budget", access: "write" },
    { id: "b", name: "Roadmap", access: "read" },
  ];
  assert.match(Integrations.resourceSummary(google, files), /^2 selected, 1 of them read and write\. Agents reach nothing else/);
  assert.strictEqual(Integrations.accessName("read"), "Read only");
  assert.strictEqual(Integrations.accessName("write"), "Read and write");
  assert.strictEqual(Integrations.accessName(undefined), "Read only");
});

test("a link is added, anything else is searched for; a file is read-only unless write is chosen", () => {
  assert.strictEqual(Integrations.isLink(" https://docs.google.com/spreadsheets/d/abc/edit "), true);
  assert.strictEqual(Integrations.isLink("budget 2026"), false);
  assert.strictEqual(Integrations.isLink(""), false);
  assert.deepStrictEqual(Integrations.selectBody("  https://docs.google.com/d/abc ", "read"), { ref: "https://docs.google.com/d/abc", access: "read" });
  assert.deepStrictEqual(Integrations.selectBody("abc", "write"), { ref: "abc", access: "write" });
  assert.deepStrictEqual(Integrations.selectBody("abc", "admin"), { ref: "abc", access: "read" });
  assert.deepStrictEqual(Integrations.selectBody("abc"), { ref: "abc", access: "read" });
});

test("search results say which files are selected already", () => {
  const out = Integrations.searchResults([{ id: "a", name: "Budget" }, { id: "c", name: "Plan" }], [{ id: "a", name: "Budget", access: "read" }]);
  assert.deepStrictEqual(out.map((r) => [r.id, r.selected]), [["a", true], ["c", false]]);
  assert.deepStrictEqual(Integrations.searchResults(undefined, undefined), []);
});
