// Integration helpers for the web UI: naming connections and scopes, and
// working out what the section and workspace dialogs show and send. No DOM
// here, so it can be tested with Node (see webtest/integrations.test.js).
// The server decides access (internal/integration); these only describe it
// and build the requests.
"use strict";

const Integrations = (() => {
  // provider returns the provider of a connection. A connection whose
  // provider this Mosso no longer offers is still listed, so that it can be
  // revoked: its scopes are then named by their IDs.
  function provider(providers, conn) {
    const p = (providers || []).find((x) => x.id === conn.provider);
    return p || { id: conn.provider, name: conn.provider, scopes: [], fields: [], missing: true };
  }

  function connectionName(p, conn) {
    return `${p.name} · ${conn.label}`;
  }

  // scopeNames returns the names of the scopes, in the order given.
  function scopeNames(p, ids) {
    return (ids || []).map((id) => {
      const s = (p.scopes || []).find((x) => x.id === id);
      return s ? s.name : id;
    });
  }

  // describe says what an access or a grant gives: "on: Read issues" or
  // "off".
  function describe(p, access) {
    return access && access.enabled ? "on: " + scopeNames(p, access.scopes).join(", ") : "off";
  }

  // sectionRows are the rows of a section that is not created yet: every
  // connection, not enabled.
  function sectionRows(connections) {
    return (connections || []).map((connection) => ({ connection, section: null, access: { enabled: false, scopes: [], source: "none" } }));
  }

  // mode is what a workspace does about a connection: "inherit" (follow
  // its section), or its own "on" or "off".
  function mode(row) {
    if (!row.workspace) return "inherit";
    return row.workspace.enabled ? "on" : "off";
  }

  // inheritText is the label of the workspace dialog's "inherit" choice.
  function inheritText(p, row, hasSection) {
    if (!hasSection) return "Off (the workspace has no section)";
    return `Follow the section (${describe(p, row.section)})`;
  }

  // startScopes are the scopes ticked when an editor opens: the grant's
  // own, else (for a workspace) the ones its section gives, else the only
  // scope of a connection that has just one. Otherwise none: the user
  // chooses what to give.
  function startScopes(row, forWorkspace) {
    const own = forWorkspace ? row.workspace : row.section;
    if (own && own.enabled) return own.scopes;
    if (forWorkspace && row.section && row.section.enabled) return row.section.scopes;
    return row.connection.scopes.length === 1 ? row.connection.scopes : [];
  }

  const sameScopes = (a, b) => a.length === b.length && a.every((x) => b.includes(x));

  // change works out the request that makes a row what its editor says
  // ({mode, scopes}): null if nothing changes, {error} if it cannot be
  // saved, else {method, body} for the row's /integrations/{connection}.
  function change(row, forWorkspace, value) {
    const own = forWorkspace ? row.workspace : row.section;
    if (value.mode === "inherit") return forWorkspace && own ? { method: "DELETE" } : null;
    if (value.mode === "off") {
      // A section that is off has no grant; a workspace keeps an "off" of
      // its own, which overrides its section.
      if (forWorkspace ? own && !own.enabled : !own || !own.enabled) return null;
      return { method: "POST", body: { enabled: false, scopes: [] } };
    }
    const scopes = row.connection.scopes.filter((id) => value.scopes.includes(id));
    if (!scopes.length) return { error: "choose at least one scope, or switch it off" };
    if (own && own.enabled && sameScopes(own.scopes, scopes)) return null;
    return { method: "POST", body: { enabled: true, scopes } };
  }

  // connectBody is the body that connects an account: the provider's
  // fields and the scopes ticked.
  function connectBody(p, values, scopes) {
    const fields = {};
    for (const f of p.fields || []) fields[f.id] = values[f.id] || "";
    return { provider: p.id, fields, scopes: (p.scopes || []).map((s) => s.id).filter((id) => scopes.includes(id)) };
  }

  return { provider, connectionName, scopeNames, describe, sectionRows, mode, inheritText, startScopes, change, connectBody };
})();

if (typeof module !== "undefined") module.exports = Integrations;
