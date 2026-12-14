// Mosso's web UI. Plain JavaScript, no build step. It talks to the local Go
// server's JSON API and follows each workspace's chat over server-sent
// events. Everything Claude produces is untrusted text: it is only ever put
// into the page with textContent (or the DOM-building Markdown renderer).
"use strict";

const $ = (id) => document.getElementById(id);

const state = {
  workspaces: [],
  listError: null,
  selected: null, // workspace name
  ws: null, // latest snapshot of the selected workspace
  source: null, // EventSource for the selected workspace
  entries: [], // the selected workspace's chat log
  tools: new Map(), // tool_use_id -> {details, state, body, children}
  drafts: Build.takeDrafts(sessionStorage), // workspace name -> unsent composer text
  pending: new Map(), // workspace name -> attachments being composed
  sending: false,
  publishing: false,
  resuming: false,
  resumingQueue: false,
  archiving: false,
  showArchived: false, // the sidebar's Archived section is open
  repos: null,
  github: null, // GET /github/auth: whether GitHub is connected (never the token)
  vercel: null, // GET /vercel/auth: whether sandboxes can be used at all
  settings: null, // GET /settings: the defaults for new workspaces and the models to choose from
  sections: [], // GET /sections: named groups of workspaces and their configuration
  integrations: null, // GET /integrations: the providers and the connected accounts (never credentials)
  // Sections collapsed in the sidebar, by ID ("unsectioned" for that
  // group): a preference of this browser, kept in localStorage.
  collapsed: new Set(JSON.parse(localStorage.getItem("mosso.collapsedSections") || "[]")),
  moving: false,
};

// ---------- helpers ----------

function h(tag, props, ...children) {
  const e = document.createElement(tag);
  for (const [k, v] of Object.entries(props || {})) {
    if (v === undefined || v === null || v === false) continue;
    if (k === "class") e.className = v;
    else if (k === "text") e.textContent = v;
    else if (k.startsWith("on")) e.addEventListener(k.slice(2), v);
    else e.setAttribute(k, v === true ? "" : v);
  }
  for (const c of children) {
    if (c === null || c === undefined || c === false) continue;
    e.appendChild(typeof c === "string" ? document.createTextNode(c) : c);
  }
  return e;
}

class APIError extends Error {
  constructor(status, message) {
    super(message);
    this.status = status;
  }
}

async function api(method, path, body) {
  // Mutating requests hold off a reload for a new build until they finish.
  const mutating = method !== "GET" && method !== "HEAD";
  if (mutating) build.begin();
  try {
    return await request(method, path, body);
  } finally {
    if (mutating) build.end();
  }
}

async function request(method, path, body) {
  const opts = { method, headers: {} };
  if (body !== undefined) {
    opts.headers["Content-Type"] = "application/json";
    opts.body = JSON.stringify(body);
  }
  let res;
  try {
    res = await fetch(path, opts);
  } catch (e) {
    throw new APIError(0, "Cannot reach the Mosso server. Is it still running?");
  }
  build.seen(res.headers.get("X-Mosso-Build"));
  if (res.status === 204) return null;
  let data = null;
  try {
    data = await res.json();
  } catch (e) {
    /* not JSON */
  }
  if (!res.ok) throw new APIError(res.status, (data && data.error) || `HTTP ${res.status}`);
  return data;
}

// ---------- reload when the server is rebuilt ----------

// The build this page was served by, written into index.html by the server
// (a hash of its binary, which embeds this UI). When responses name another
// build, the server was rebuilt and restarted, and the page reloads to pick
// up the new UI: after a poll of the workspace list, once no mutating
// request is in flight and the user is not in the middle of something.
const build = Build.watcher(document.querySelector('meta[name="mosso-build"]').content);

function reloadIfRebuilt() {
  const busy = !!document.querySelector("dialog[open]") || [...state.pending.values()].some((items) => items.length);
  const action = build.decide(busy);
  if (action === "wait") {
    showBanner("Mosso was updated. The page reloads when you finish what you are doing, or reload it now.");
  } else if (action === "reload") {
    if (state.selected) state.drafts.set(state.selected, $("prompt").value);
    Build.saveDrafts(sessionStorage, state.drafts);
    location.reload();
  }
}

const wsPath = (name) => "/workspaces/" + encodeURIComponent(name);

function showBanner(msg) {
  $("banner-text").textContent = msg;
  $("banner").classList.remove("hidden");
}
function hideBanner() {
  $("banner").classList.add("hidden");
}

function fmtDuration(ms) {
  const s = Math.max(0, Math.round(ms / 1000));
  if (s < 60) return `${s}s`;
  const m = Math.floor(s / 60);
  if (m < 60) return `${m}m ${String(s % 60).padStart(2, "0")}s`;
  return `${Math.floor(m / 60)}h ${m % 60}m`;
}

function shortRepo(repo) {
  return repo.slice(repo.indexOf("/") + 1);
}

function firstLine(text, max) {
  const line = (text || "").trim().split("\n")[0].trim();
  return line.length > max ? line.slice(0, max - 1) + "…" : line;
}

// noVercel reports that Mosso has no Vercel credentials: saved workspaces
// and their conversations can be read (and archived), but nothing that
// needs a sandbox works.
// modelName returns a model's display name, or its ID if it is no longer
// offered. Workspaces from before models could be chosen have none.
function modelName(id) {
  if (!id) return "Claude Code default";
  const m = ((state.settings && state.settings.models) || []).find((m) => m.id === id);
  return m ? m.name : id;
}

// agents are the agents a workspace can run (Claude Code, Codex).
function agents() {
  return (state.settings && state.settings.agents) || [{ id: "claude", name: "Claude Code" }];
}

// modelAgent returns the agent that runs a model; Claude Code for models
// that are no longer offered (and for workspaces from before agents).
function modelAgent(id) {
  const m = ((state.settings && state.settings.models) || []).find((m) => m.id === id);
  return (m && m.agent) || "claude";
}

function agentName(id) {
  const a = agents().find((a) => a.id === (id || "claude"));
  return a ? a.name : "Claude Code";
}

// agentLabel is how the chat calls the selected workspace's agent.
function agentLabel() {
  return state.ws && state.ws.agent === "codex" ? "Codex" : "Claude";
}

// modelOptions fills a <select> with the models, selecting one: one
// agent's models, or, without an agent, all of them grouped by agent.
// Extra options (for example "Default model") come first.
function modelOptions(select, selected, agent, ...extra) {
  const models = (state.settings && state.settings.models) || [];
  const option = (m) => h("option", { value: m.id, text: m.name });
  if (agent) {
    select.replaceChildren(...extra, ...models.filter((m) => (m.agent || "claude") === agent).map(option));
  } else {
    select.replaceChildren(
      ...extra,
      ...agents().map((a) => h("optgroup", { label: a.name }, ...models.filter((m) => (m.agent || "claude") === a.id).map(option))),
    );
  }
  select.value = selected;
}

// agentDefaultModel is the model a new workspace of an agent starts with:
// preferred if it is that agent's, else the default model if it is, else
// the agent's own default.
function agentDefaultModel(agent, preferred) {
  const s = state.settings || {};
  for (const m of [preferred, s.default_model]) if (m && modelAgent(m) === agent) return m;
  const a = agents().find((a) => a.id === agent);
  return (a && a.default_model) || s.default_model;
}

// imageName describes a sandbox image; "" is Mosso's built-in runtime.
function imageName(image) {
  return image || ((state.settings && state.settings.built_in_runtime) || "node22") + " (built-in)";
}

function noVercel() {
  return !!state.vercel && !state.vercel.configured;
}

const vercelHelp = "Vercel Sandbox is not configured: set VERCEL_TOKEN, VERCEL_TEAM_ID and VERCEL_PROJECT_ID and restart Mosso.";

const authHint = /\b(401|403)\b|auth|log ?in|oauth|token|credential|unauthori[sz]ed/i;

// ---------- configuration checks ----------

async function loadChecks() {
  const list = $("checks");
  const item = (label, ok, detail, action) =>
    h(
      "li",
      {},
      h("span", { class: ok ? "check-ok" : "check-bad", text: ok ? "●" : "○" }),
      h("span", { text: label }),
      h("span", { class: "check-detail", title: detail || "", text: detail || "" }),
      action || null,
    );
  const [claude, github, vercel, settings, codex] = await Promise.all([
    api("GET", "/claude/auth").catch((e) => ({ error: e.message })),
    api("GET", "/github/auth").catch((e) => ({ error: e.message })),
    api("GET", "/vercel/auth").catch(() => null),
    api("GET", "/settings").catch(() => null),
    api("GET", "/codex/auth").catch((e) => ({ error: e.message })),
    loadIntegrations(),
  ]);
  state.github = github;
  state.vercel = vercel;
  state.settings = settings;
  state.codex = codex;
  const ghOK = github.configured && !github.error;
  let ghDetail = !github.configured ? "not connected" : github.login ? "@" + github.login : "token problem";
  if (ghOK && github.kind === "classic") ghDetail += " · broad access";
  const days = github.expires_at ? Math.floor((new Date(github.expires_at).getTime() - Date.now()) / 86400000) : null;
  if (ghOK && days !== null && days < 14) ghDetail += days < 0 ? " · expired" : ` · expires in ${days}d`;
  const ghButton = h("button", { type: "button", class: "small check-action", text: github.configured ? "Replace" : "Connect", onclick: openGitHub });
  list.replaceChildren(
    item("Vercel", !noVercel(), noVercel() ? "not configured · read-only" : ""),
    item("Claude", claude.configured, claude.configured ? claude.source : "run mosso auth claude"),
    item(
      "Codex",
      codex.configured,
      codex.configured ? "ChatGPT sign-in" : "not signed in",
      h("button", { type: "button", class: "small check-action", text: codex.configured ? "Manage" : "Sign in", onclick: () => openSettings("codex") }),
    ),
    item("GitHub", ghOK, ghDetail, ghButton),
  );
  const ghItem = list.lastChild;
  if (settings) {
    const modelButton = h("button", { type: "button", class: "small check-action", text: "Change", onclick: openSettings });
    list.append(item("Model", true, modelName(settings.default_model), modelButton));
    list.lastChild.title = "Default model for new workspaces";
    const envButton = h("button", { type: "button", class: "small check-action", text: "Change", onclick: openSettings });
    list.append(item("Sandbox", true, imageName(settings.default_image) + (settings.default_setup_script ? " · setup script" : ""), envButton));
    list.lastChild.title = "Default image and setup script for new workspaces";
    // Only once this Mosso has something to connect.
    const integ = state.integrations;
    if (integ && (integ.providers.length || integ.connections.length)) {
      const n = integ.connections.length;
      const manage = h("button", { type: "button", class: "small check-action", text: "Manage", onclick: () => openSettings(true) });
      list.append(item("Integrations", n > 0, n ? `${n} connected` : "none connected", manage));
      list.lastChild.title = "External accounts connected in Settings, enabled per section or workspace";
    }
  }
  ghItem.title = github.error || (github.expires_at ? "Token expires " + new Date(github.expires_at).toLocaleDateString() : "");
  if (ghOK && days !== null && days < 14) ghItem.querySelector(".check-detail").classList.add("soon");
  render();
}

// ---------- connecting GitHub ----------

function openGitHub() {
  const gh = state.github || {};
  $("github-heading").textContent = gh.configured ? "Replace the GitHub token" : "Connect GitHub";
  const current = $("github-current");
  if (gh.configured) {
    const where = { keychain: "the macOS Keychain", env: "MOSSO_GITHUB_TOKEN", memory: "memory, until Mosso stops" }[gh.source] || gh.source;
    const kind = { classic: "classic token (broad access, within your organizations' policies)", "fine-grained": "fine-grained token" }[gh.kind] || "token";
    let text = gh.login ? `Connected as @${gh.login}, with a ${kind} from ${where}.` : `A token is configured (${where}), but GitHub reports a problem: ${gh.error || "unknown"}.`;
    if (gh.expires_at) text += ` It expires on ${new Date(gh.expires_at).toLocaleDateString()}.`;
    current.textContent = text + " A new token replaces it for every workspace, without a restart.";
    current.classList.remove("hidden");
  } else {
    current.classList.add("hidden");
  }
  $("github-create").href = gh.create_url || "https://github.com/settings/personal-access-tokens/new";
  $("github-classic").href = gh.classic_url || "https://github.com/settings/tokens/new?scopes=repo&description=Mosso";
  $("github-storage").textContent =
    gh.storage === "memory"
      ? "This system has no macOS Keychain, so Mosso keeps the token in memory until it stops (set MOSSO_GITHUB_TOKEN to keep it across restarts). The browser does not store it."
      : "Mosso checks the token with GitHub and saves it in your macOS Keychain; it is used for every workspace and never sent into a sandbox. The browser does not store it.";
  $("github-token").value = "";
  $("github-error").classList.add("hidden");
  $("github-submit").disabled = false;
  $("github-submit").textContent = "Connect";
  $("github-dialog").showModal();
  $("github-token").focus();
}

function closeGitHub() {
  $("github-token").value = "";
  $("github-dialog").close();
}

async function submitGitHub(ev) {
  ev.preventDefault();
  const input = $("github-token");
  const token = input.value.trim();
  if (!token) return;
  // Clear the field at once: the token lives only in this request.
  input.value = "";
  const err = $("github-error");
  err.classList.add("hidden");
  $("github-submit").disabled = true;
  $("github-submit").textContent = "Checking…";
  try {
    await api("POST", "/github/auth", { token });
    closeGitHub();
    state.repos = null; // the new token may see other repositories
    hideBanner();
    await loadChecks();
  } catch (e) {
    err.textContent = e.message;
    err.classList.remove("hidden");
    $("github-submit").disabled = false;
    $("github-submit").textContent = "Try again";
    input.focus();
  }
}

// ---------- settings for new workspaces ----------

// openSettings opens the Settings dialog; toIntegrations scrolls to its
// Integrations part (true) or its Codex part ("codex").
function openSettings(toIntegrations) {
  const s = state.settings;
  if (!s) return;
  modelOptions($("settings-model"), s.default_model, "");
  $("settings-image").value = s.default_image || "";
  $("settings-image-help").textContent = `Empty uses Mosso's built-in ${imageName("")} runtime. Otherwise a Vercel Container Registry reference: a repository in Mosso's Vercel project ("my-image:v1"), one shared with your team ("team/project/my-image"), or a Vercel managed image ("vercel/sandbox/universal"). It needs bash, curl and git.`;
  $("settings-setup").value = s.default_setup_script || "";
  $("settings-error").classList.add("hidden");
  $("settings-submit").disabled = false;
  $("integrations-error").classList.add("hidden");
  $("integrations-note").classList.add("hidden");
  renderIntegrationSettings();
  codexError("");
  renderCodexAuth(state.codex || { configured: false });
  loadCodexAuth();
  $("settings-dialog").showModal();
  if (toIntegrations === true) $("integrations-heading").scrollIntoView();
  else if (toIntegrations === "codex") $("codex-heading").scrollIntoView();
  else $("settings-model").focus();
  // Another page may have connected or revoked accounts meanwhile. Only
  // then redraw, so a form being filled in is left alone.
  const before = JSON.stringify(state.integrations);
  loadIntegrations().then((now) => JSON.stringify(now) !== before && renderIntegrationSettings());
}

async function submitSettings(ev) {
  ev.preventDefault();
  const err = $("settings-error");
  err.classList.add("hidden");
  $("settings-submit").disabled = true;
  try {
    state.settings = await api("POST", "/settings", {
      default_model: $("settings-model").value,
      default_image: $("settings-image").value.trim(),
      default_setup_script: $("settings-setup").value,
    });
    $("settings-dialog").close();
    await loadChecks();
  } catch (e) {
    err.textContent = e.message;
    err.classList.remove("hidden");
    $("settings-submit").disabled = false;
  }
}

// ---------- Codex sign-in ----------

// A sign-in started here runs Codex's device code flow on Mosso's machine:
// the page shows the URL and code, and polls GET /codex/auth until the
// login is stored (or the sign-in failed or was cancelled).

let codexTimer = null;

async function loadCodexAuth() {
  clearTimeout(codexTimer);
  codexTimer = null;
  try {
    renderCodexAuth(await api("GET", "/codex/auth"));
  } catch (e) {
    codexError(e.message);
  }
}

function codexError(msg) {
  const err = $("codex-error");
  err.textContent = msg || "";
  err.classList.toggle("hidden", !msg);
}

async function codexAction(method, path, button) {
  codexError("");
  if (button) button.disabled = true;
  try {
    await api(method, path);
  } catch (e) {
    codexError(e.message);
  }
  await loadCodexAuth();
}

function renderCodexAuth(st) {
  const before = state.codex;
  state.codex = st;
  const login = st.login;
  const pending = login && (login.state === "waiting" || login.state === "starting");
  clearTimeout(codexTimer);
  codexTimer = pending && $("settings-dialog").open ? setTimeout(loadCodexAuth, 2000) : null;
  // Signed in or out: the sidebar says so too.
  if (before && before.configured !== st.configured) loadChecks();
  if (login && login.state === "failed") codexError("Codex sign-in failed: " + login.error);
  else if (pending || st.configured) codexError("");

  const button = (text, onclick, cls) => h("button", { type: "button", class: "small " + (cls || ""), text, onclick });
  const status = h(
    "p",
    { class: "codex-status" },
    h("span", { class: st.configured ? "check-ok" : "check-bad", text: st.configured ? "●" : "○" }),
    " ",
    st.configured ? "Signed in with ChatGPT" : "Not signed in",
    st.configured
      ? h("span", {
          class: "muted",
          text: ` · ${st.source}` + (st.last_refresh ? ` · refreshed ${new Date(st.last_refresh).toLocaleDateString()}` : ""),
        })
      : null,
  );
  let body;
  if (pending) {
    const cancel = button("Cancel", (e) => codexAction("DELETE", "/codex/auth/login", e.target));
    if (login.state === "starting") {
      body = h("div", { class: "codex-device" }, h("p", { class: "muted", text: "Starting codex login…" }), cancel);
    } else {
      const url = /^https:\/\//.test(login.url) ? login.url : "";
      const expires = login.expires_at ? new Date(login.expires_at).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" }) : "";
      body = h(
        "div",
        { class: "codex-device" },
        h("p", {}, "1. Open ", url ? h("a", { href: url, target: "_blank", rel: "noopener noreferrer", text: url }) : "Codex's link", " and sign in with your ChatGPT account."),
        h("p", {}, "2. Enter this one-time code: ", h("code", { class: "device-code", text: login.code }), window.copyButton ? window.copyButton(login.code) : null),
        h("p", {
          class: "muted small-text",
          text: (expires ? `The code expires at ${expires}. ` : "") + "This page updates once you are signed in. Only enter a code you started here.",
        }),
        cancel,
      );
    }
  } else {
    body = h(
      "div",
      { class: "codex-actions" },
      button(st.configured ? "Sign in again" : "Sign in with ChatGPT", (e) => startCodexLogin(e.target), st.configured ? "" : "primary"),
      st.configured
        ? button("Disconnect", (e) => {
            if (confirm("Disconnect Codex?\n\nMosso deletes its stored ChatGPT login. Codex workspaces cannot run until you sign in again; a turn already running finishes with the login it has.")) {
              codexAction("DELETE", "/codex/auth", e.target);
            }
          })
        : null,
    );
  }
  $("codex-auth").replaceChildren(status, body);
}

async function startCodexLogin(button) {
  codexError("");
  button.disabled = true;
  button.textContent = "Starting…";
  try {
    const login = await api("POST", "/codex/auth/login", {});
    renderCodexAuth({ ...state.codex, login });
  } catch (e) {
    codexError(e.message);
    await loadCodexAuth();
  }
}

// ---------- integrations ----------

async function loadIntegrations() {
  const data = await api("GET", "/integrations").catch(() => null);
  if (data) state.integrations = data;
  return state.integrations;
}

const connections = () => (state.integrations && state.integrations.connections) || [];
const providerOf = (conn) => Integrations.provider(state.integrations && state.integrations.providers, conn);

function integrationsError(msg) {
  const err = $("integrations-error");
  err.textContent = msg || "";
  err.classList.toggle("hidden", !msg);
}

// scopeBoxes builds a tick box for each scope; checked says which start
// ticked. It returns the element and a function for the ticked IDs.
function scopeBoxes(p, ids, checked) {
  const boxes = ids.map((id) => [id, h("input", { type: "checkbox", checked: checked.includes(id) })]);
  const el = h(
    "div",
    { class: "scope-list" },
    ...boxes.map(([id, box]) => {
      const scope = (p.scopes || []).find((x) => x.id === id);
      return h("label", { class: "inline", title: (scope && scope.description) || "" }, box, scope ? scope.name : id, h("span", { class: "muted scope-id", text: scope ? id : "" }));
    }),
  );
  return { el, ticked: () => boxes.filter(([, box]) => box.checked).map(([id]) => id) };
}

// openResources are the connections whose resource panel is open, so it
// stays open when the list is drawn again.
const openResources = new Set();

// loadResources fills a connection's resource panel: what is selected,
// each read-only or read/write, and a box to search the account or paste
// a link. Agents only ever reach what is selected here.
async function loadResources(conn, p, panel) {
  const base = `/integrations/connections/${conn.id}/resources`;
  const noun = p.resource_noun || "resources";
  const summary = h("p", { class: "muted small-text", text: "Loading…" });
  const list = h("ul", { class: "resources" });
  const results = h("ul", { class: "resources results" });
  const error = h("p", { class: "error-text hidden" });
  const box = h("input", { type: "text", placeholder: `Search this account's ${noun} by name, or paste a link`, autocomplete: "off", spellcheck: "false" });
  const find = h("button", { type: "button", class: "small", text: "Search" });
  let selected = [];
  let found = [];
  const fail = (msg) => {
    error.textContent = msg || "";
    error.classList.toggle("hidden", !msg);
  };
  // run makes a change and draws what the server says is selected now.
  const run = async (method, path, body) => {
    fail("");
    try {
      selected = (await api(method, path, body)).resources;
      draw();
      return true;
    } catch (e) {
      fail(e.message);
      return false;
    }
  };
  const link = (r) => (r.url ? h("a", { href: r.url, target: "_blank", rel: "noopener noreferrer", text: r.name }) : h("span", { text: r.name }));
  function draw() {
    summary.textContent = Integrations.resourceSummary(p, selected);
    list.replaceChildren(
      ...selected.map((r) => {
        const access = h("select", { class: "compact", "aria-label": `Access to ${r.name}` }, h("option", { value: "read", text: Integrations.accessName("read") }), h("option", { value: "write", text: Integrations.accessName("write") }));
        access.value = r.access;
        access.addEventListener("change", () => run("PATCH", `${base}/${encodeURIComponent(r.id)}`, { access: access.value }));
        return h(
          "li",
          {},
          h("span", { class: "res-name" }, link(r)),
          h("span", { class: "muted small-text", text: r.kind || "" }),
          access,
          h("button", { type: "button", class: "small", text: "Remove", title: "Agents can no longer reach it", onclick: () => run("DELETE", `${base}/${encodeURIComponent(r.id)}`) }),
        );
      }),
    );
    results.replaceChildren(
      ...Integrations.searchResults(found, selected).map((r) =>
        h(
          "li",
          {},
          h("span", { class: "res-name" }, link(r)),
          h("span", { class: "muted small-text", text: r.kind || "" }),
          r.selected ? h("span", { class: "muted small-text", text: "selected" }) : h("button", { type: "button", class: "small", text: "Add", title: "Select it, read only; you can allow writing afterwards", onclick: () => run("POST", base, Integrations.selectBody(r.id, "read")) }),
        ),
      ),
    );
  }
  const go = async () => {
    const text = box.value.trim();
    find.disabled = true;
    try {
      if (Integrations.isLink(text)) {
        if (await run("POST", base, Integrations.selectBody(text, "read"))) box.value = "";
        return;
      }
      fail("");
      found = (await api("GET", `${base}/search?q=${encodeURIComponent(text)}`)).results;
      draw();
      if (!found.length) fail(`No ${noun} with that in their name. You can also paste a link.`);
    } catch (e) {
      fail(e.message);
    } finally {
      find.disabled = false;
    }
  };
  find.addEventListener("click", go);
  box.addEventListener("keydown", (e) => {
    if (e.key !== "Enter") return;
    e.preventDefault(); // not the Settings form
    go();
  });
  panel.replaceChildren(summary, list, h("div", { class: "resource-search" }, box, find), results, error);
  try {
    selected = (await api("GET", base)).resources;
    draw();
  } catch (e) {
    summary.textContent = "";
    fail(e.message);
  }
}

// showOAuthReturn runs when the page loads: if the browser has just come
// back from a provider's sign-in, it opens Settings at Integrations with
// the outcome, and takes it out of the address.
function showOAuthReturn() {
  const back = Integrations.oauthReturn(location.search);
  if (!back) return;
  history.replaceState(null, "", location.pathname);
  if (back.ok) {
    // Open the new account's files: selecting them is the next thing to do.
    const conn = connections().find((c) => c.id === back.connection);
    if (conn && providerOf(conn).resources) openResources.add(conn.id);
  }
  openSettings(true);
  integrationsError(back.ok ? "" : back.message);
  const note = $("integrations-note");
  note.textContent = back.ok ? `${back.message} Select what Mosso may use below, then choose which of it each section or workspace gets, in the section's dialog or the workspace's Integrations.` : "";
  note.classList.toggle("hidden", !back.ok);
}

// renderIntegrationSettings fills the Integrations part of Settings: the
// connected accounts, and a form to connect one for each provider.
function renderIntegrationSettings() {
  const data = state.integrations || { providers: [], connections: [], storage: "" };
  $("integrations-storage").textContent = data.storage ? `Mosso keeps credentials in ${data.storage}, on the machine it runs on, not in its database.` : "";
  // Without somewhere safe to keep credentials nothing can be connected:
  // say why instead of offering forms that fail.
  const locked = $("integrations-locked");
  locked.textContent = data.storage_error ? `Accounts cannot be connected or used: ${data.storage_error}. Connected accounts can still be revoked.` : "";
  locked.classList.toggle("hidden", !data.storage_error);
  $("connections").replaceChildren(
    ...data.connections.map((c) => {
      const p = providerOf(c);
      const scopes = Integrations.scopeNames(p, c.scopes).join(", ");
      const panel = p.resources ? h("div", { class: "resource-panel" + (openResources.has(c.id) ? "" : " hidden") }) : null;
      const files =
        panel &&
        h("button", {
          type: "button",
          class: "small",
          text: p.resource_noun ? p.resource_noun[0].toUpperCase() + p.resource_noun.slice(1) : "Resources",
          title: `Choose the ${p.resource_noun || "resources"} of this account that Mosso may use`,
          onclick: () => {
            if (openResources.delete(c.id)) return panel.classList.add("hidden");
            openResources.add(c.id);
            panel.classList.remove("hidden");
            loadResources(c, p, panel);
          },
        });
      if (panel && openResources.has(c.id)) loadResources(c, p, panel);
      return h(
        "li",
        {},
        h("span", { class: "conn-name", text: Integrations.connectionName(p, c), title: `Connected ${new Date(c.created_at).toLocaleString()}` }),
        h("span", { class: "muted small-text conn-scopes", text: scopes, title: "Scopes: " + scopes }),
        files,
        h("button", { type: "button", class: "small danger", text: "Revoke", onclick: (e) => revokeConnection(c, e.target) }),
        panel,
      );
    }),
  );
  if (!data.connections.length) $("connections").append(h("li", { class: "muted", text: "No accounts are connected." }));
  $("integration-providers").replaceChildren(...(data.storage_error ? [] : data.providers.map(providerForm)));
  if (!data.providers.length) {
    $("integration-providers").append(h("p", { class: "muted small-text", text: "This version of Mosso has no integration providers yet, so there is nothing to connect. GitHub, Claude and Vercel are configured separately (see the sidebar)." }));
  }
}

// providerForm builds the form that connects an account of a provider. It
// lives inside the Settings form, so Enter in a field connects instead of
// submitting that.
function providerForm(p) {
  if (p.oauth) return oauthProviderForm(p);
  const inputs = (p.fields || []).map((f) => [f, h("input", { type: f.secret ? "password" : "text", autocomplete: f.secret ? "new-password" : "off", spellcheck: "false", autocapitalize: "off" })]);
  const scopes = scopeBoxes(p, p.scopes.map((x) => x.id), p.scopes.map((x) => x.id));
  const button = h("button", { type: "button", class: "primary small connect-button", text: "Connect" });
  const connect = async () => {
    integrationsError("");
    const values = Object.fromEntries(inputs.map(([f, input]) => [f.id, input.value]));
    const body = Integrations.connectBody(p, values, scopes.ticked());
    if (!body.scopes.length) return integrationsError(`${p.name}: choose at least one scope.`);
    button.disabled = true;
    button.textContent = "Connecting…";
    try {
      await api("POST", "/integrations/connections", body);
      await loadIntegrations();
      renderIntegrationSettings(); // also clears the fields, secrets included
      loadChecks();
    } catch (e) {
      integrationsError(`${p.name}: ${e.message}`);
      button.disabled = false;
      button.textContent = "Connect";
    }
  };
  button.addEventListener("click", connect);
  for (const [, input] of inputs) {
    input.addEventListener("keydown", (e) => {
      if (e.key !== "Enter") return;
      e.preventDefault();
      connect();
    });
  }
  return h(
    "details",
    { class: "env-section" },
    h("summary", { text: `Connect ${p.name}` }),
    p.description ? h("p", { class: "muted small-text", text: p.description }) : null,
    ...inputs.map(([f, input]) => h("label", {}, f.label, input, f.help ? h("span", { class: "muted small-text", text: f.help }) : null)),
    h("p", { class: "small-text", text: "Scopes this connection may be given. Sections and workspaces then get all or some of them." }),
    scopes.el,
    button,
  );
}

// oauthProviderForm is providerForm for a provider whose accounts are
// connected by signing in on the provider's own pages: the scopes, and a
// button that sends the browser there. It comes back to showOAuthReturn.
function oauthProviderForm(p) {
  const scopes = scopeBoxes(p, p.scopes.map((x) => x.id), p.scopes.map((x) => x.id));
  const button = h("button", { type: "button", class: "primary small connect-button", text: `Sign in with ${p.name}` });
  button.addEventListener("click", async () => {
    integrationsError("");
    const body = Integrations.oauthStartBody(p, scopes.ticked());
    if (!body.scopes.length) return integrationsError(`${p.name}: choose at least one scope.`);
    button.disabled = true;
    try {
      location.assign((await api("POST", "/integrations/oauth/start", body)).url);
    } catch (e) {
      integrationsError(`${p.name}: ${e.message}`);
      button.disabled = false;
    }
  });
  // Open while the provider cannot be used, so what to set up shows.
  const client = oauthClientForm(p);
  return h(
    "details",
    { class: "env-section", open: !!(p.unavailable && client) },
    h("summary", { text: `Connect ${p.name}` }),
    p.description ? h("p", { class: "muted small-text", text: p.description }) : null,
    ...(p.unavailable
      ? [h("p", { class: "error-text", text: p.unavailable })]
      : [h("p", { class: "small-text", text: "Scopes this connection may be given. Sections and workspaces then get all or some of them." }), scopes.el, button]),
    client,
  );
}

// oauthClientForm shows the OAuth client a provider signs in with and, if
// the environment does not set it, lets it be entered, changed or removed.
// The saved secret is never shown: the API does not return it.
function oauthClientForm(p) {
  const c = p.oauth_client;
  if (!c) return null;
  const text = h("p", { class: "muted small-text", text: Integrations.oauthClientText(p) });
  if (c.source === "environment") return h("div", { class: "oauth-client" }, text);
  const field = { type: "text", autocomplete: "off", spellcheck: "false", autocapitalize: "off" };
  const id = h("input", { ...field, value: c.client_id || "", placeholder: "Client ID" });
  const secret = h("input", { ...field, type: "password", autocomplete: "new-password", placeholder: c.secret_set ? "Saved; enter a new one to replace it" : "Client secret" });
  const save = h("button", { type: "button", class: "primary small", text: "Save OAuth client" });
  const remove =
    c.source === "settings"
      ? h("button", { type: "button", class: "small danger", text: "Remove", title: "Connected accounts are kept, but cannot be used or signed in to until an OAuth client is set up again." })
      : null;
  const run = async (method, body, btn) => {
    integrationsError("");
    btn.disabled = true;
    try {
      await api(method, Integrations.oauthClientPath(p), body);
      await loadIntegrations();
      renderIntegrationSettings(); // also clears the secret field
      loadChecks();
    } catch (e) {
      integrationsError(`${p.name}: ${e.message}`);
      btn.disabled = false;
    }
  };
  save.addEventListener("click", () => run("PUT", Integrations.oauthClientBody(id.value, secret.value), save));
  if (remove) remove.addEventListener("click", () => confirm(`Remove ${p.name}'s OAuth client from Mosso?\n\nConnected accounts are kept, but cannot be used or signed in to until an OAuth client is set up again.`) && run("DELETE", undefined, remove));
  for (const input of [id, secret]) {
    input.addEventListener("keydown", (e) => {
      if (e.key !== "Enter") return;
      e.preventDefault();
      save.click();
    });
  }
  return h(
    "div",
    { class: "oauth-client" },
    h("h4", { text: "OAuth client" }),
    text,
    h("p", { class: "muted small-text", text: `Register ${location.origin}/integrations/oauth/callback as an authorised redirect URI of the client.` }),
    h("label", {}, "Client ID", id),
    h("label", {}, "Client secret", secret),
    h("div", { class: "oauth-client-actions" }, save, remove),
  );
}

async function revokeConnection(conn, button) {
  const name = Integrations.connectionName(providerOf(conn), conn);
  if (!confirm(`Revoke ${name}?\n\nMosso deletes its stored credential, and every section and workspace loses access to this account at once. To use it again you have to connect it and enable it again.`)) return;
  integrationsError("");
  button.disabled = true;
  try {
    const res = await api("DELETE", "/integrations/connections/" + conn.id);
    openResources.delete(conn.id);
    await loadIntegrations();
    renderIntegrationSettings();
    loadChecks();
    if (res && res.warning) integrationsError(`${name}: ${res.warning}`);
  } catch (e) {
    integrationsError(`${name} was not revoked: ${e.message}`);
    button.disabled = false;
  }
}

// grantEditor builds one connection's controls: in the section dialog a
// tick box (on or off), in the workspace dialog a menu that can also
// follow the section. The scopes and, for a provider with resources, the
// files it gives show while it is on. value() is what the controls say,
// for Integrations.change.
function grantEditor(row, forWorkspace, hasSection) {
  const p = providerOf(row.connection);
  const name = Integrations.connectionName(p, row.connection);
  const scopes = scopeBoxes(p, row.connection.scopes, Integrations.startScopes(row, forWorkspace));
  let toggle, head;
  if (forWorkspace) {
    toggle = h(
      "select",
      { class: "compact", "aria-label": name },
      h("option", { value: "inherit", text: Integrations.inheritText(p, row, hasSection) }),
      h("option", { value: "on", text: "On for this workspace" }),
      h("option", { value: "off", text: "Off for this workspace" }),
    );
    toggle.value = Integrations.mode(row);
    head = h("div", { class: "grant-head" }, h("span", { text: name }), toggle);
  } else {
    toggle = h("input", { type: "checkbox", checked: !!(row.section && row.section.enabled) });
    head = h("label", { class: "inline" }, toggle, name);
  }
  const mode = () => (forWorkspace ? toggle.value : toggle.checked ? "on" : "off");
  // The files this grant gives, of the ones selected for the connection.
  // None unless chosen here: selecting a file in Settings gives it to no
  // section or workspace.
  const files = p.resources ? h("div", { class: "grant-resources" }) : null;
  let selection = row.resources;
  const chosen = Integrations.startResources(row, forWorkspace);
  const drawFiles = () => {
    if (!files) return;
    const noun = p.resource_noun || "resources";
    if (!selection) return files.replaceChildren(h("p", { class: "muted small-text", text: "Loading…" }));
    if (!selection.length) return files.replaceChildren(h("p", { class: "muted small-text", text: `No ${noun} are selected for this account yet, so there is nothing to give. Select them in Settings (${noun[0].toUpperCase() + noun.slice(1)}, next to the account).` }));
    files.replaceChildren(
      h("p", { class: "small-text", text: `Which of the account's selected ${noun} it gets. None unless you choose.` }),
      ...Integrations.resourceChoices(selection, chosen).map((c) => {
        const pick = h("select", { class: "compact", "aria-label": `${name}: ${c.name}` }, ...c.options.map((o) => h("option", { value: o, text: Integrations.choiceName(o) })));
        pick.value = c.value;
        chosen[c.id] = c.value;
        pick.addEventListener("change", () => (chosen[c.id] = pick.value));
        return h("div", { class: "grant-resource" }, h("span", { class: "res-name", text: c.name, title: c.options.includes("write") ? "" : "Read-only for the connection (Settings)" }), h("span", { class: "muted small-text", text: c.kind }), pick);
      }),
    );
  };
  drawFiles();
  if (files && !selection) {
    // A section that does not exist yet has no rows from the server.
    api("GET", `/integrations/connections/${row.connection.id}/resources`)
      .then((data) => (selection = data.resources))
      .catch(() => (selection = []))
      .then(drawFiles);
  }
  const sync = () => {
    scopes.el.classList.toggle("hidden", mode() !== "on");
    if (files) files.classList.toggle("hidden", mode() !== "on");
  };
  toggle.addEventListener("change", sync);
  sync();
  return {
    el: h("div", { class: "grant" }, head, scopes.el, files),
    row,
    name,
    mode,
    value: () => ({ mode: mode(), scopes: scopes.ticked(), resources: { ...chosen } }),
    selection: () => selection || [],
  };
}

// grantChanges works out the requests that save a dialog's editors. It
// throws if one of them cannot be saved, before anything is sent.
function grantChanges(editors, forWorkspace) {
  const out = [];
  for (const ed of editors) {
    const c = Integrations.change(ed.row, forWorkspace, ed.value(), ed.selection());
    if (c && c.error) throw new Error(`${ed.name}: ${c.error}`);
    if (c) out.push({ ...c, connection: ed.row.connection.id });
  }
  return out;
}

async function saveGrants(base, changes) {
  for (const c of changes) await api(c.method, `${base}/integrations/${c.connection}`, c.body);
}

// sectionEditors are the section dialog's integration editors.
let sectionEditors = [];

// fillSectionIntegrations shows the connected accounts in the section
// dialog, with the section's grants (none for a new section).
async function fillSectionIntegrations(sec) {
  sectionEditors = [];
  const box = $("section-integrations");
  box.classList.toggle("hidden", !connections().length);
  box.open = false;
  $("section-integration-list").replaceChildren();
  $("section-integrations-summary").textContent = "";
  if (!connections().length) return;
  let rows = Integrations.sectionRows(connections());
  if (sec) {
    try {
      rows = (await api("GET", `/sections/${sec.id}/integrations`)).integrations;
    } catch (e) {
      $("section-integrations-summary").textContent = "· could not be loaded: " + e.message;
      return;
    }
    if (editingSection !== sec) return; // the dialog moved on meanwhile
  }
  sectionEditors = rows.map((row) => grantEditor(row, false));
  $("section-integration-list").replaceChildren(...sectionEditors.map((ed) => ed.el));
  const update = () => {
    const n = sectionEditors.filter((ed) => ed.mode() === "on").length;
    $("section-integrations-summary").textContent = n ? `· ${n} on` : "· none on";
  };
  $("section-integration-list").onchange = update;
  update();
}

// wsEditors are the workspace integrations dialog's editors.
let wsEditors = [];

async function openWorkspaceIntegrations() {
  const ws = state.ws;
  if (!ws) return;
  const err = $("ws-integrations-error");
  err.classList.add("hidden");
  $("ws-integrations-submit").disabled = false;
  wsEditors = [];
  $("ws-integration-list").replaceChildren();
  const sec = state.sections.find((x) => x.id === ws.section_id);
  $("ws-integrations-help").textContent =
    (sec ? `This workspace follows its section, ${sec.name}, unless you choose otherwise here.` : "This workspace has no section, so an integration is off unless you switch it on here.") +
    " A choice made here stays with the workspace if it moves or its section changes. Changes take effect at once; Claude's sandbox never gets a credential.";
  $("ws-integrations-dialog").showModal();
  try {
    const data = await api("GET", wsPath(ws.name) + "/integrations");
    if (!state.ws || state.ws.name !== ws.name) return;
    wsEditors = data.integrations.map((row) => grantEditor(row, true, !!data.section_id));
    $("ws-integration-list").replaceChildren(...wsEditors.map((ed) => ed.el));
    if (!wsEditors.length) $("ws-integration-list").append(h("p", { class: "muted", text: "No accounts are connected. Connect one in Settings." }));
  } catch (e) {
    err.textContent = e.message;
    err.classList.remove("hidden");
  }
}

async function submitWorkspaceIntegrations(ev) {
  ev.preventDefault();
  const ws = state.ws;
  const err = $("ws-integrations-error");
  err.classList.add("hidden");
  $("ws-integrations-submit").disabled = true;
  try {
    await saveGrants(wsPath(ws.name), grantChanges(wsEditors, true));
    $("ws-integrations-dialog").close();
  } catch (e) {
    err.textContent = e.message;
    err.classList.remove("hidden");
    $("ws-integrations-submit").disabled = false;
  }
}

// ---------- sections ----------

// editingSection is the section the section dialog edits; null for a new one.
let editingSection = null;

// openSection opens the section dialog to edit a section, or to create one
// (null), prefilled with the defaults from Settings.
async function openSection(sec) {
  if (!state.settings) state.settings = await api("GET", "/settings").catch(() => null);
  editingSection = sec;
  const s = state.settings || {};
  const start = sec || { name: "", repo: "", base: "", model: "", image: s.default_image || "", setup_script: s.default_setup_script || "", instructions: "" };
  $("section-heading").textContent = sec ? `Section: ${sec.name}` : "New section";
  $("section-name").value = start.name;
  $("section-repo").value = start.repo;
  $("section-base").value = start.base;
  const models = s.models || [];
  modelOptions($("section-model"), "", "", h("option", { value: "", text: `Default model (${modelName(s.default_model)})` }));
  if (start.model && !models.some((m) => m.id === start.model)) $("section-model").append(h("option", { value: start.model, text: start.model + " (no longer offered)" }));
  $("section-model").value = start.model;
  $("section-instructions").value = start.instructions;
  $("section-image").value = start.image;
  $("section-image").placeholder = imageName("");
  $("section-setup").value = start.setup_script;
  $("section-env").open = false;
  updateSectionEnvSummary();
  $("section-default").checked = !!sec && s.default_section_id === sec.id;
  $("section-delete").classList.toggle("hidden", !sec);
  $("section-duplicate").classList.toggle("hidden", !sec);
  $("section-error").classList.add("hidden");
  setSectionBusy(false);
  if (start.repo) loadBranches(start.repo, "section-branch-options", "section-base");
  fillSectionIntegrations(sec);
  $("section-dialog").showModal();
  $("section-name").focus();
  if (!state.repos) {
    try {
      state.repos = (await api("GET", "/github/repos")).repos;
      $("repo-options").replaceChildren(...state.repos.map((r) => h("option", { value: r.full_name, label: r.private ? "private" : "" })));
    } catch (e) {
      /* typing a repository still works */
    }
  }
}

function updateSectionEnvSummary() {
  const setup = $("section-setup").value.trim();
  $("section-env-summary").textContent = "· " + imageName($("section-image").value.trim()) + (setup ? " · setup script" : " · no setup script");
}

function setSectionBusy(on) {
  for (const id of ["section-submit", "section-delete", "section-duplicate"]) $(id).disabled = on;
}

function sectionError(e) {
  const err = $("section-error");
  err.textContent = e.message;
  err.classList.remove("hidden");
  setSectionBusy(false);
}

// setDefaultSection makes the section the default (or stops it being the
// default) if the checkbox says so.
async function setDefaultSection(id) {
  const want = $("section-default").checked;
  const current = state.settings && state.settings.default_section_id === id;
  if (want === current) return;
  state.settings = await api("POST", "/settings", { default_section_id: want ? id : 0 });
}

async function submitSection(ev) {
  ev.preventDefault();
  $("section-error").classList.add("hidden");
  setSectionBusy(true);
  const body = {
    name: $("section-name").value,
    repo: Sections.cleanRepo($("section-repo").value),
    base: $("section-base").value.trim(),
    model: $("section-model").value,
    image: $("section-image").value.trim(),
    setup_script: $("section-setup").value,
    instructions: $("section-instructions").value,
  };
  try {
    // Checked first, so a section is not saved with half its dialog.
    const grants = grantChanges(sectionEditors, false);
    const sec = editingSection ? await api("PATCH", "/sections/" + editingSection.id, body) : await api("POST", "/sections", body);
    editingSection = sec;
    await saveGrants("/sections/" + sec.id, grants);
    await setDefaultSection(sec.id);
    $("section-dialog").close();
    await refreshList();
    loadChecks();
  } catch (e) {
    sectionError(e);
  }
}

// duplicateSection copies the section being edited and opens the copy, to
// rename or change it.
async function duplicateSection() {
  if (!editingSection) return;
  setSectionBusy(true);
  try {
    const copy = await api("POST", "/sections/" + editingSection.id + "/duplicate", {});
    await refreshList();
    $("section-dialog").close();
    openSection(copy);
    $("section-name").select();
  } catch (e) {
    sectionError(e);
  }
}

async function deleteSection() {
  const sec = editingSection;
  if (!sec) return;
  const n = state.workspaces.filter((w) => w.section_id === sec.id).length;
  const what = n ? ` Its ${n} workspace${n === 1 ? "" : "s"} (history included) move to Unsectioned, keeping their configuration, sandbox and instructions.` : "";
  if (!confirm(`Delete the section "${sec.name}"?${what}`)) return;
  setSectionBusy(true);
  try {
    await api("DELETE", "/sections/" + sec.id);
    state.collapsed.delete(String(sec.id));
    localStorage.setItem("mosso.collapsedSections", JSON.stringify([...state.collapsed]));
    $("section-dialog").close();
    await refreshList();
    loadChecks();
  } catch (e) {
    sectionError(e);
  }
}

// ---------- workspace list ----------

async function refreshList() {
  try {
    const [data, sections] = await Promise.all([api("GET", "/workspaces"), api("GET", "/sections").catch(() => null)]);
    state.workspaces = data.workspaces;
    if (sections) state.sections = sections.sections;
    const hadError = state.listError;
    state.listError = null;
    if (hadError) loadChecks();
  } catch (e) {
    state.listError = e;
    state.workspaces = [];
  }
  if (state.selected && !state.workspaces.some((w) => w.name === state.selected) && !state.listError) {
    select(null);
  } else if (!state.selected && state.workspaces.length) {
    // Open the workspace in the URL, else the one with a sandbox last active,
    // else the newest in the history. Archived ones only open when asked.
    const fromHash = decodeURIComponent(location.hash.replace(/^#\/?/, ""));
    const groups = Sections.group(state.workspaces, []);
    const pick = state.workspaces.find((w) => w.name === fromHash) || groups.unsectioned[0] || groups.history[0];
    if (pick) select(pick.name);
  }
  const cur = state.workspaces.find((w) => w.name === state.selected);
  if (cur) state.ws = cur;
  render();
  reloadIfRebuilt();
}

function renderSidebar() {
  const nav = $("workspace-list");
  if (state.listError) {
    nav.replaceChildren(h("div", { class: "list-empty error-text", text: state.listError.message }));
    return;
  }
  const sectionName = (id) => {
    const sec = id && state.sections.find((x) => x.id === id);
    return sec ? sec.name : "";
  };
  const item = (w) => {
    const past = isTerminated(w);
    const branch = w.branch.replace(/^mosso\//, "");
    // History and archived workspaces are not grouped, so they name
    // the section they belong to.
    const sec = past ? sectionName(w.section_id) : "";
    // A link to the workspace's URL, so that Cmd/Ctrl-click, middle-click
    // and the context menu open it in a new tab; a plain click selects it here.
    return h(
      "a",
      {
        href: "#" + encodeURIComponent(w.name),
        class: "ws-item" + (past ? " past" : "") + (w.name === state.selected ? " selected" : ""),
        title: (w.title ? `${w.title}\n` : "") + `${w.repo} (${w.name})\n${w.base} → ${w.branch}` + (sec ? `\nSection: ${sec}` : ""),
        onclick: (ev) => {
          if (ev.button !== 0 || ev.metaKey || ev.ctrlKey || ev.shiftKey || ev.altKey) return;
          ev.preventDefault();
          select(w.name);
        },
      },
      h(
        "div",
        { class: "ws-item-top" },
        h("span", { class: "dot " + w.status, title: statusLabel(w) }),
        // The title Claude gave the workspace, or its repository until then.
        h("span", { class: "ws-item-repo", text: w.title || shortRepo(w.repo) }),
        sec ? h("span", { class: "ws-item-section", text: sec }) : null,
      ),
      h("div", { class: "ws-item-sub", text: (past ? `${shortDate(w.created_at)} · ` : "") + (w.title ? `${shortRepo(w.repo)} · ${branch}` : past ? branch : `${w.base} → ${branch}`) }),
      w.approval ? h("div", { class: "ws-item-sub ws-item-approval", text: "Waiting for your approval to push" }) : null,
    );
  };
  const groups = Sections.group(state.workspaces, state.sections);
  const nodes = [];
  const canCreate = !state.listError && !noVercel();
  // group renders a collapsible section (or the Unsectioned group, for a
  // null section) with its workspaces.
  const group = (sec, list) => {
    const key = sec ? String(sec.id) : "unsectioned";
    // A collapsed section still opens to show the selected workspace.
    const open = !state.collapsed.has(key) || list.some((w) => w.name === state.selected);
    const isDefault = sec && state.settings && state.settings.default_section_id === sec.id;
    const actions = h(
      "span",
      { class: "section-actions" },
      h("button", {
        type: "button",
        class: "section-btn",
        text: "+",
        title: noVercel() ? vercelHelp : sec ? `New workspace in ${sec.name}` : "New workspace without a section",
        "aria-label": sec ? `New workspace in ${sec.name}` : "New workspace without a section",
        disabled: !canCreate,
        onclick: (e) => {
          e.preventDefault();
          openCreate(sec ? sec.id : null);
        },
      }),
      sec
        ? h("button", {
            type: "button",
            class: "section-btn",
            text: "⋯",
            title: `Configure ${sec.name}: rename, edit, duplicate or delete`,
            "aria-label": `Configure ${sec.name}`,
            onclick: (e) => {
              e.preventDefault();
              openSection(sec);
            },
          })
        : null,
    );
    const summary = h(
      "summary",
      { class: "section-head", title: sec ? sectionTitle(sec) : "Workspaces in no section" },
      h("span", { class: "section-name", text: sec ? sec.name : "Unsectioned" }),
      h("span", { class: "section-count", text: String(list.length) }),
      isDefault ? h("span", { class: "section-default", text: "default" }) : null,
      actions,
    );
    const details = h("details", { class: "section" + (sec ? "" : " unsectioned"), open }, summary, ...list.map(item));
    if (!list.length) details.append(h("div", { class: "list-empty section-empty", text: "No workspaces." }));
    details.addEventListener("toggle", () => {
      if (details.open) state.collapsed.delete(key);
      else state.collapsed.add(key);
      localStorage.setItem("mosso.collapsedSections", JSON.stringify([...state.collapsed]));
    });
    return details;
  };
  for (const g of groups.sections) nodes.push(group(g.section, g.workspaces));
  // Without sections, the list looks as it always did.
  if (groups.sections.length) {
    if (groups.unsectioned.length) nodes.push(group(null, groups.unsectioned));
  } else {
    nodes.push(...groups.unsectioned.map(item));
    if (!groups.unsectioned.length) nodes.push(h("div", { class: "list-empty", text: state.workspaces.length ? "No running workspaces." : "No workspaces yet." }));
  }
  nodes.push(h("button", { type: "button", class: "new-section", text: "+ New section", title: "Group workspaces with a repository, model, sandbox environment and agent instructions that new workspaces start from", onclick: () => openSection(null) }));
  if (groups.history.length) nodes.push(h("div", { class: "list-heading", text: "History" }), ...groups.history.map(item));
  if (groups.archived.length) {
    // Archived workspaces stay out of the way until asked for.
    const open = state.showArchived || groups.archived.some((w) => w.name === state.selected);
    const details = h("details", { class: "archived", open }, h("summary", { class: "list-heading", text: `Archived (${groups.archived.length})` }), ...groups.archived.map(item));
    details.addEventListener("toggle", () => (state.showArchived = details.open));
    nodes.push(details);
  }
  nav.replaceChildren(...nodes);
}

// sectionTitle describes a section's configuration, for tooltips.
function sectionTitle(sec) {
  const parts = [sec.repo ? sec.repo + (sec.base ? "@" + sec.base : "") : "any repository", modelName(sec.model || (state.settings && state.settings.default_model))];
  if (sec.image) parts.push(sec.image);
  if (sec.setup_script) parts.push("setup script");
  if (sec.instructions) parts.push("agent instructions");
  return parts.join(" · ");
}

// isTerminated reports whether the workspace is history: it was terminated,
// so its sandbox is deleted and only the conversation is left.
function isTerminated(ws) {
  return !!ws && ws.sandbox_state === "terminated";
}

function shortDate(iso) {
  const d = new Date(iso);
  const opts = { month: "short", day: "numeric" };
  if (d.getFullYear() !== new Date().getFullYear()) opts.year = "numeric";
  return d.toLocaleDateString(undefined, opts);
}

function statusLabel(ws) {
  switch (ws.status) {
    case "creating":
      return "Setting up";
    case "connecting":
      return "Connecting";
    case "working":
      return "Working";
    case "stopped":
      return "Stopped";
    case "terminated":
      return ws.archived_at ? "Archived" : "Terminated";
    case "error":
      return ws.sandbox_state === "gone" ? "Gone" : "Error";
    default:
      return "Ready";
  }
}

// sandboxGone reports whether the workspace has no sandbox any more: it was
// deleted outside Mosso or expired ("gone"), or the workspace was terminated.
function sandboxGone(ws) {
  return !!ws && (ws.sandbox_state === "gone" || isTerminated(ws));
}

function renderHeader() {
  const ws = state.ws;
  if (!ws) return;
  const repo = $("ws-repo");
  repo.textContent = ws.repo;
  repo.href = "https://github.com/" + ws.repo;
  const title = $("ws-name");
  title.textContent = ws.title || "";
  title.title = ws.title ? "Title Claude gave this workspace" : "";
  title.classList.toggle("hidden", !ws.title);
  $("ws-branch").textContent = `${ws.base} → ${ws.branch}`;
  $("ws-branch").title = "Base branch → working branch";
  const model = $("ws-model");
  model.textContent = (ws.agent === "codex" ? "Codex · " : "") + modelName(ws.model);
  model.title = ws.model ? `${agentName(ws.agent)} runs ${ws.model} in this workspace` : "This workspace predates model selection: Claude Code uses its default model";
  model.classList.remove("hidden");
  // The sandbox environment, if the workspace has a custom one.
  const env = $("ws-env");
  env.classList.toggle("hidden", !ws.image && !ws.setup_script);
  env.textContent = imageName(ws.image) + (ws.setup_script ? " · setup" : "");
  env.title =
    (ws.image ? `The sandbox was created from the image ${ws.image}.` : "The sandbox runs Mosso's built-in runtime.") +
    (ws.setup_script ? "\n\nSetup script, run once after the clone:\n\n" + ws.setup_script : "");
  const instr = $("ws-instructions");
  instr.classList.toggle("hidden", !ws.instructions);
  instr.title = ws.instructions ? "Agent instructions, added to Claude's system prompt on every turn:\n\n" + ws.instructions : "";
  renderSectionSelect(ws);
  $("ws-integrations").classList.toggle("hidden", !connections().length);
  const status = $("ws-status");
  status.textContent = statusLabel(ws);
  status.className = "status " + ws.status;

  // Every pull request of the workspace: Create PR's, and Claude's.
  const prs = $("ws-prs");
  prs.replaceChildren(
    ...GitHub.pullRequests(ws).map((pr) =>
      h("a", { class: "pr-link", href: pr.url, target: "_blank", rel: "noopener noreferrer", text: pr.label, title: pr.title }),
    ),
  );
  const busy = ws.status === "working" || ws.status === "creating" || ws.status === "connecting";
  // History is read-only: it can only be archived (or brought back).
  const past = isTerminated(ws);
  const archive = $("archive");
  archive.classList.toggle("hidden", !past);
  archive.disabled = state.archiving;
  archive.textContent = ws.archived_at ? "Unarchive" : "Archive";
  archive.title = ws.archived_at ? "Move this workspace back to the history" : "Move this workspace out of the history. It stays readable under Archived.";
  // A terminated workspace only keeps the button to save the termination
  // again, if the database write failed the first time.
  $("terminate").classList.toggle("hidden", past && !ws.unsaved);
  const publish = $("publish");
  publish.classList.toggle("hidden", past);
  publish.textContent = state.publishing ? "Publishing…" : ws.pull_request ? "Update PR" : "Create PR";
  publish.disabled = busy || state.publishing || sandboxGone(ws) || noVercel();
  publish.title = noVercel() ? vercelHelp : busy ? "Wait for the current task to finish" : "Commit and push the sandbox's changes as a pull request (a stopped sandbox is resumed first)";
  const terminateBtn = $("terminate");
  if (noVercel()) terminateBtn.disabled = true; // deleting a sandbox needs Vercel
  terminateBtn.title = noVercel() ? vercelHelp : past ? "The sandbox is deleted, but that could not be saved. Try saving it again." : "";
  if (!terminateBtn.disabled) terminateBtn.textContent = past ? "Save again" : "Terminate";
  const resume = $("resume");
  resume.classList.toggle("hidden", ws.status !== "stopped");
  resume.disabled = state.resuming || noVercel();
  resume.textContent = state.resuming ? "Resuming…" : "Resume sandbox";

  const err = $("ws-error");
  if (ws.error && ws.status === "error") {
    err.textContent = ws.error;
    err.classList.remove("hidden");
  } else if (ws.unsaved) {
    err.textContent =
      "Mosso could not save this workspace's latest changes to its database (the server log says why). They are kept in memory and saved with the next change; if Mosso restarts first, they are lost." +
      (past ? " The sandbox is deleted either way." : "");
    err.classList.remove("hidden");
  } else {
    err.classList.add("hidden");
  }
  renderExpiry();
}

// renderSectionSelect shows the workspace's section in the header, where
// choosing another moves it.
function renderSectionSelect(ws) {
  const sel = $("ws-section");
  const known = state.sections.some((x) => x.id === ws.section_id);
  const options = [h("option", { value: "0", text: "Unsectioned" }), ...state.sections.map((x) => h("option", { value: String(x.id), text: x.name }))];
  // Rebuild only when the choices change, so an open menu is not reset.
  const sig = JSON.stringify(state.sections.map((x) => [x.id, x.name]));
  if (sel.dataset.sig !== sig) {
    sel.replaceChildren(...options);
    sel.dataset.sig = sig;
  }
  sel.value = known ? String(ws.section_id) : "0";
  sel.disabled = state.moving || ws.status === "creating";
  sel.classList.toggle("hidden", !state.sections.length && !ws.section_id);
}

async function moveWorkspace() {
  const ws = state.ws;
  if (!ws) return;
  const id = Number($("ws-section").value);
  if (id === (ws.section_id || 0)) return;
  state.moving = true;
  render();
  try {
    state.ws = await api("POST", wsPath(ws.name) + "/section", { section_id: id });
    // Show the section the workspace moved to, even if it was collapsed.
    state.collapsed.delete(id ? String(id) : "unsectioned");
    localStorage.setItem("mosso.collapsedSections", JSON.stringify([...state.collapsed]));
  } catch (e) {
    showBanner("Could not move the workspace: " + e.message);
  } finally {
    state.moving = false;
    await refreshList();
  }
}

function renderExpiry() {
  const ws = state.ws;
  const el = $("ws-expiry");
  if (!ws) return;
  if (isTerminated(ws)) {
    el.textContent = ws.archived_at ? "Archived " + shortDate(ws.archived_at) : "Created " + shortDate(ws.created_at);
    el.className = "muted";
    el.title = "This workspace was terminated: its sandbox and snapshots are deleted. The conversation is kept as history.";
    return;
  }
  if (noVercel()) {
    el.textContent = "Not connected · as last saved";
    el.className = "muted";
    el.title = vercelHelp;
    return;
  }
  if (sandboxGone(ws)) {
    el.textContent = "Sandbox gone";
    el.className = "soon";
    el.title = "The sandbox was deleted or its snapshot expired. The conversation is kept; terminate the workspace to move it to the history.";
    return;
  }
  if (ws.status === "connecting") {
    el.textContent = "Checking the sandbox…";
    el.className = "muted";
    el.title = "Mosso restarted and is reconnecting to the sandbox.";
    return;
  }
  if (!ws.expires_at || ws.status === "stopped") {
    el.textContent = "Sandbox stopped";
    el.className = "muted";
    el.title = "The sandbox session ended (sessions last up to 45 minutes). Its files and the conversation are saved; sending a message or clicking Resume starts a new session.";
    return;
  }
  const left = new Date(ws.expires_at).getTime() - Date.now();
  if (left <= 0) {
    el.textContent = "Session ended";
    el.className = "muted";
  } else {
    el.textContent = "Session ends in " + (left < 60000 ? "under a minute" : Math.floor(left / 60000) + " min");
    el.className = left < 5 * 60000 ? "soon" : "muted";
  }
  el.title = "Vercel stops the sandbox session at " + new Date(ws.expires_at).toLocaleTimeString() + ". Claude's work is saved in the sandbox and resumes with your next message.";
}

function isWorking() {
  return state.ws && (state.ws.status === "working" || state.ws.status === "creating" || state.ws.status === "connecting");
}

function lastEntryOf(types) {
  for (let i = state.entries.length - 1; i >= 0; i--) if (types.includes(state.entries[i].type)) return state.entries[i];
  return null;
}

function claudeRunning() {
  // A turn is running if the latest prompt has not been followed by its end.
  // Notices during a turn (installing, fetching from GitHub) do not end it.
  for (let i = state.entries.length - 1; i >= 0; i--) {
    const e = state.entries[i];
    if (e.type === "user") return true;
    if (["result", "error", "pull_request"].includes(e.type)) return false;
    if (e.type === "notice" && /^(Stopped|Interrupted|Publishing|Nothing to publish)/.test(e.text)) return false;
  }
  return false;
}

function renderWorking() {
  const ws = state.ws;
  const working = $("working");
  const busy = isWorking();
  working.classList.toggle("hidden", !busy);
  if (busy) {
    const running = claudeRunning();
    let text = "Working…";
    let since = null;
    if (ws.status === "creating") {
      text =
        {
          cloning: "Setting up the workspace: cloning the repository…",
          setup: "Running the setup script…",
          installing: `Setting up the workspace: installing ${agentName(ws.agent)} and starting the worker…`,
        }[ws.step] || `Setting up the workspace: provisioning the sandbox, cloning and installing ${agentName(ws.agent)}…`;
      if (ws.step === "setup") since = lastEntryOf(["notice"]);
      // A first message given with the workspace waits for the setup.
      if (lastEntryOf(["user"])) text += ` ${agentLabel()} starts on your message when it is ready.`;
    }
    else if (ws.status === "connecting") text = "Reconnecting to the sandbox after a restart…";
    else if (running) {
      text = `${agentLabel()} is working…`;
      since = lastEntryOf(["user"]);
    } else if (state.publishing || (lastEntryOf(["notice"]) || {}).text?.startsWith("Publishing")) {
      text = "Publishing to GitHub…";
      since = lastEntryOf(["notice"]);
    }
    $("working-text").textContent = text;
    $("working-time").textContent = since ? fmtDuration(Date.now() - new Date(since.time).getTime()) : "";
    // Nothing runs until the workspace is set up, so there is nothing to stop.
    $("stop").classList.toggle("hidden", !running || ws.status === "creating");
  }

  const prompt = $("prompt");
  const send = $("send");
  const hint = $("composer-hint");
  const pending = (state.selected && state.pending.get(state.selected)) || [];
  const uploading = pending.some((i) => i.status !== "done");
  const gone = sandboxGone(ws);
  // Without Vercel a workspace is shown as last saved and cannot be used.
  const offline = noVercel() && !gone;
  // While Claude works, a message is queued and sent when it finishes.
  const queues = Queue.queuesNext(ws);
  const creating = !!ws && ws.status === "creating";
  const blocked = creating || state.sending || !ws || uploading || gone || offline;
  send.disabled = blocked;
  send.textContent = queues ? "Queue" : "Send";
  prompt.disabled = gone || offline;
  // Nothing can be sent to a terminated workspace, so there is no composer.
  $("composer").classList.toggle("hidden", isTerminated(ws));
  if (offline) {
    prompt.placeholder = "Read-only: this workspace is shown as Mosso last saved it. " + vercelHelp;
    hint.textContent = "Vercel is not configured";
  } else if (gone) {
    prompt.placeholder = "The sandbox is gone. The conversation is kept; terminate the workspace to move it to the history.";
    hint.textContent = "";
  } else if (ws && ws.status === "creating") {
    prompt.placeholder = "The workspace is being set up…";
    hint.textContent = "";
  } else if (queues) {
    prompt.placeholder = `${agentLabel()} is busy. Send your next message to queue it: queued messages are sent in order, each when ${agentLabel()} has finished the one before.`;
    hint.textContent = uploading ? "Waiting for attachments…" : "Busy: new messages are queued.";
  } else if (ws && ws.status === "stopped") {
    prompt.placeholder = `Ask ${agentLabel()} to make a change…  (the stopped sandbox resumes first, which takes a few seconds)`;
    hint.textContent = "Sandbox stopped; sending resumes it.";
  } else if (busy) {
    prompt.placeholder = "Mosso is reconnecting to the sandbox. You can type your next message.";
    hint.textContent = "Busy";
  } else {
    prompt.placeholder = `Ask ${agentLabel()} to make a change…  (Enter to send, Shift+Enter for a new line)`;
    hint.textContent = uploading ? "Waiting for attachments…" : state.entries.some((e) => e.type === "user") ? "Follow-ups continue the same conversation." : "";
  }
}

// renderApproval shows a push Claude asked for that needs the user's
// decision (replacing a branch's history, or a branch that is not the
// workspace's own), with Approve and Deny. Claude's tool call waits for it.
function renderApproval() {
  const box = $("approval");
  const v = GitHub.approval(state.ws);
  box.classList.toggle("hidden", !v);
  if (!v) {
    box.replaceChildren();
    state.shownApproval = null;
    return;
  }
  const name = state.selected;
  const busy = state.answeringApproval === v.id;
  box.replaceChildren(
    h(
      "div",
      { class: "entry approval-card" + (v.forced ? " forced" : "") },
      h("strong", { text: v.title }),
      ...v.lines.map((line) => h("span", { text: line })),
      h("span", { class: "muted", text: v.note }),
      h(
        "span",
        { class: "approval-actions" },
        h("button", { class: "small primary", type: "button", disabled: busy, onclick: () => answerApproval(name, v.id, true), text: v.approve }),
        h("button", { class: "small", type: "button", disabled: busy, onclick: () => answerApproval(name, v.id, false), text: "Deny" }),
      ),
    ),
  );
  if (state.shownApproval !== v.id) {
    // New: bring it into view, it blocks Claude.
    state.shownApproval = v.id;
    box.scrollIntoView({ block: "nearest" });
  }
}

// dropRetries removes the "Request again" buttons of expired approval
// requests that something later in the chat made stale: any message of the
// user's, or another push to the same branch.
function dropRetries(branch) {
  for (const b of document.querySelectorAll("#entries .request-again")) {
    if (!branch || b.dataset.branch === branch) b.remove();
  }
}

// requestAgain asks Claude to make a push again whose approval request
// expired; while Claude is working the message is queued like any other.
async function requestAgain(button, retry) {
  const name = state.selected;
  if (!name || isTerminated(state.ws)) return;
  button.disabled = true;
  try {
    await api("POST", wsPath(name) + "/chat", { prompt: GitHub.retryPrompt(retry) });
    button.textContent = "Requested";
    hideBanner();
  } catch (e) {
    button.disabled = false;
    showBanner("Could not ask Claude to push again: " + e.message);
  } finally {
    refreshList();
  }
}

async function answerApproval(name, id, approve) {
  state.answeringApproval = id;
  render();
  try {
    await api("POST", wsPath(name) + "/approvals/" + encodeURIComponent(id), { approve });
    hideBanner();
  } catch (e) {
    showBanner(e.status === 404 ? "That push is no longer waiting for approval; nothing was pushed by this click." : "Could not answer: " + e.message);
  } finally {
    state.answeringApproval = null;
    refreshList();
  }
}

// renderQueue shows the messages queued while Claude works at the end of
// the chat, marked Queued, each with a Cancel button until it is sent.
function renderQueue() {
  const box = $("queue");
  const v = state.ws && Queue.view(state.ws);
  box.classList.toggle("hidden", !v);
  if (!v) {
    box.replaceChildren();
    return;
  }
  const name = state.selected;
  box.replaceChildren(
    h(
      "div",
      { class: "queue-head" },
      h("strong", { text: v.title }),
      h("span", { class: "muted", text: v.note }),
      v.canResume ? h("button", { class: "small", type: "button", disabled: state.resumingQueue || noVercel(), onclick: resumeQueue, text: "Resume queue" }) : null,
    ),
    ...v.items.map((item) =>
      h(
        "div",
        { class: "entry user-msg queued" + (item.label === "Sending…" ? " sending" : "") },
        h(
          "span",
          { class: "who" },
          "You",
          h("span", { class: "queued-badge", text: item.label }),
          item.canCancel ? h("button", { class: "small queue-cancel", type: "button", title: "Remove this message from the queue", onclick: () => cancelQueued(name, item.id), text: "Cancel" }) : null,
        ),
        window.renderCode(item.text),
        item.attachments.length ? h("ul", { class: "attachments" }, ...item.attachments.map((a) => attachmentChip(a, { url: attachmentURL(name, a.id) }))) : null,
      ),
    ),
  );
}

function render() {
  renderSidebar();
  const hasWs = !!(state.selected && state.ws);
  $("workspace").classList.toggle("hidden", !hasWs);
  $("empty").classList.toggle("hidden", hasWs);
  const emptyErr = $("empty-error");
  if (state.listError || noVercel()) {
    emptyErr.textContent = state.listError ? state.listError.message : vercelHelp + " Saved workspaces can still be read.";
    emptyErr.classList.remove("hidden");
  } else {
    emptyErr.classList.add("hidden");
  }
  $("empty-new").disabled = !!state.listError || noVercel();
  $("empty-connect").classList.toggle("hidden", !state.github || !!state.github.configured);
  $("new-workspace").disabled = !!state.listError || noVercel();
  $("new-workspace").title = noVercel() ? vercelHelp : "Create a workspace";
  if (hasWs) {
    renderHeader();
    renderWorking();
    renderApproval();
    renderQueue();
    $("chat-empty").classList.toggle("hidden", state.entries.length > 0 || state.ws.status === "creating");
  }
}

// ---------- selecting a workspace and following its chat ----------

function select(name) {
  if (name === state.selected && state.source) return;
  if (state.selected) state.drafts.set(state.selected, $("prompt").value);
  if (state.source) state.source.close();
  state.source = null;
  state.selected = name;
  state.ws = state.workspaces.find((w) => w.name === name) || null;
  state.entries = [];
  state.tools = new Map();
  state.publishing = false;
  $("entries").replaceChildren();
  $("prompt").value = (name && state.drafts.get(name)) || "";
  renderAttachments();
  history.replaceState(null, "", name ? "#" + encodeURIComponent(name) : location.pathname);
  hideBanner();
  if (name) {
    follow(name);
    if (!isTerminated(state.ws)) setTimeout(() => $("prompt").focus(), 0);
  }
  render();
}

function follow(name) {
  const es = new EventSource(wsPath(name) + "/events");
  state.source = es;
  es.addEventListener("entry", (ev) => {
    if (state.source !== es) return;
    const entry = JSON.parse(ev.data);
    if (entry.id < state.entries.length) return; // already shown
    const chat = $("chat");
    const atBottom = chat.scrollHeight - chat.scrollTop - chat.clientHeight < 80;
    state.entries.push(entry);
    renderEntry(entry);
    render();
    if (atBottom) chat.scrollTop = chat.scrollHeight;
  });
  es.addEventListener("workspace", (ev) => {
    if (state.source !== es) return;
    const ws = JSON.parse(ev.data);
    state.ws = ws;
    const i = state.workspaces.findIndex((w) => w.name === ws.name);
    if (i >= 0) state.workspaces[i] = ws;
    render();
  });
  es.addEventListener("closed", () => {
    es.close();
    if (state.source === es) refreshList();
  });
  es.onopen = () => {
    if (state.source === es) hideBanner();
  };
  es.onerror = () => {
    if (state.source !== es) return;
    if (es.readyState === EventSource.CLOSED) {
      refreshList(); // the workspace is gone
    } else {
      showBanner("Lost the connection to Mosso; reconnecting… A running task keeps going on the server.");
    }
  };
}

// ---------- rendering chat entries ----------

function renderEntry(e) {
  const box = $("entries");
  switch (e.type) {
    case "user":
      // A message after an expired approval request: the user moved on,
      // or asked again.
      dropRetries();
      box.appendChild(
        h(
          "div",
          { class: "entry user-msg" },
          h("span", { class: "who", text: "You" }),
          window.renderCode(e.text),
          e.attachments && e.attachments.length
            ? h("ul", { class: "attachments" }, ...e.attachments.map((a) => attachmentChip(a, { url: attachmentURL(state.selected, a.id) })))
            : null,
        ),
      );
      break;
    case "claude":
      renderEvent(e.event);
      break;
    case "result": {
      const r = e.result;
      if (r.is_error) {
        box.appendChild(errorBox(r.text || agentName(state.ws && state.ws.agent) + " reported an error (" + (r.subtype || "unknown") + ").", r.text));
      }
      const bits = [r.is_error ? "Turn failed" : "Done", fmtDuration(r.duration_ms)];
      if (r.num_turns) bits.push(r.num_turns + (r.num_turns === 1 ? " step" : " steps"));
      box.appendChild(h("div", { class: "entry turn-end", text: bits.join(" · ") }));
      markPendingTools();
      break;
    }
    case "error":
      box.appendChild(errorBox(e.text, e.text));
      box.appendChild(h("div", { class: "entry turn-end", text: "Stopped with an error" }));
      markPendingTools();
      break;
    case "setup": {
      // Consecutive pieces of setup output share one log.
      let log = box.lastElementChild;
      if (!log || !log.classList.contains("setup-log")) {
        log = h("details", { class: "entry setup-log", open: state.ws && state.ws.status === "creating" }, h("summary", { text: "Setup script output" }), h("pre"));
        box.appendChild(log);
      }
      const pre = log.querySelector("pre");
      const atEnd = pre.scrollHeight - pre.scrollTop - pre.clientHeight < 20;
      pre.textContent += e.text;
      if (atEnd) pre.scrollTop = pre.scrollHeight;
      break;
    }
    case "notice":
      box.appendChild(h("div", { class: "entry notice", text: e.text }));
      if (e.text.startsWith("Stopped")) markPendingTools();
      break;
    case "github": {
      // Claude had Mosso push, or open or update a pull request.
      const a = GitHub.action(e.github);
      dropRetries(e.github.branch);
      box.appendChild(
        h(
          "div",
          { class: "entry pr-card agent" + (a.ok ? "" : " failed") },
          h("strong", { text: a.heading }),
          a.link ? h("a", { href: a.link.url, target: "_blank", rel: "noopener noreferrer", text: a.link.text }) : null,
          a.detail ? h("span", { class: "muted", text: a.detail }) : null,
          a.error ? h("span", { class: a.retry ? "muted" : "pr-error", text: a.error }) : null,
          a.retry
            ? h("button", {
                class: "small request-again",
                type: "button",
                "data-branch": a.retry.branch,
                title: "Asks Claude to push again, so Mosso asks you to approve again",
                onclick: (ev) => requestAgain(ev.target, a.retry),
                text: "Request again",
              })
            : null,
        ),
      );
      break;
    }
    case "pull_request": {
      const pr = e.pull_request;
      box.appendChild(
        h(
          "div",
          { class: "entry pr-card" },
          h("strong", { text: pr.created ? "Opened pull request" : pr.forced ? "Updated pull request (rebased, pushed with --force-with-lease)" : "Updated pull request" }),
          h("a", { href: pr.url, target: "_blank", rel: "noopener noreferrer", text: `#${pr.number} ↗` }),
          h("span", { class: "muted", text: `${pr.branch} @ ${pr.commit.slice(0, 7)}` }),
        ),
      );
      break;
    }
  }
}

function errorBox(text, forHint) {
  const box = h("div", { class: "entry error-box", text });
  if (authHint.test(forHint || "")) {
    box.appendChild(
      h("span", {
        class: "hint",
        text: "If this is an authentication problem, store a fresh token with `mosso auth claude`, or for GitHub errors use Connect GitHub (Replace) in the sidebar; Mosso uses the new token from the next request on, without a restart.",
      }),
    );
  }
  if (/github|token|push/i.test(forHint || "") && /expired|revoked|lacks access|not found/i.test(forHint || "")) {
    box.appendChild(h("button", { type: "button", class: "small", text: "Replace the GitHub token", onclick: openGitHub }));
  }
  return box;
}

function markPendingTools() {
  for (const t of state.tools.values()) {
    if (t.state.classList.contains("pending")) {
      t.state.className = "tool-state";
      t.state.textContent = "–";
    }
  }
}

// container returns where an event belongs: inside its subagent's tool, if any.
function container(ev) {
  if (ev.parent_tool_use_id) {
    const parent = state.tools.get(ev.parent_tool_use_id);
    if (parent) return parent.children;
  }
  return $("entries");
}

function renderEvent(ev) {
  const where = container(ev);
  const images = (ev.images || []).filter((img) => img.id);
  if (ev.type === "text") {
    const div = h("div", { class: "entry md" });
    // Markdown images show what the worker found at the reference.
    const image = (ref, alt) => {
      const img = images.find((i) => i.ref === ref);
      return img ? imageFigure(img, alt) : null;
    };
    div.appendChild(window.renderMarkdown(ev.text, { image }));
    where.appendChild(div);
  } else if (ev.type === "image") {
    if (images.length) where.appendChild(imageGallery(images));
  } else if (ev.type === "tool_use") {
    const input = ev.input || {};
    const stateEl = h("span", { class: "tool-state pending", text: "running" });
    const body = h("div", { class: "tool-body" });
    toolInput(ev.name, input, body);
    const children = h("div", { class: "subagent" });
    const details = h(
      "details",
      { class: "entry tool" },
      h(
        "summary",
        {},
        h("span", { class: "tool-name", text: GitHub.toolName(ev.name) }),
        h("span", { class: "tool-desc", text: GitHub.toolSummary(ev.name, input) || toolSummary(ev.name, input) }),
        stateEl,
      ),
      body,
    );
    if (ev.name === "Task" || ev.name === "Agent") details.appendChild(children);
    where.appendChild(details);
    state.tools.set(ev.tool_use_id, { details, state: stateEl, body, children });
  } else if (ev.type === "tool_result") {
    const tool = state.tools.get(ev.tool_use_id);
    const pre = h("pre", { class: ev.is_error ? "failed" : "", text: ev.content || (images.length ? "(image)" : "(no output)") });
    const output = ev.content ? copyable(pre, ev.content) : pre;
    // Images a tool returned or wrote show under the tool, outside its
    // collapsed details.
    const gallery = images.length ? imageGallery(images) : null;
    if (!tool) {
      const details = h("details", { class: "entry tool" }, h("summary", {}, h("span", { class: "tool-name", text: "Tool result" })), h("div", { class: "tool-body" }, output));
      where.appendChild(details);
      if (gallery) where.appendChild(gallery);
      return;
    }
    tool.state.className = "tool-state " + (ev.is_error ? "failed" : "ok");
    tool.state.textContent = ev.is_error ? "failed" : "✓";
    tool.body.appendChild(h("span", { class: "label", text: ev.is_error ? "Error" : "Result" }));
    tool.body.appendChild(output);
    if (gallery) tool.details.after(gallery);
  }
}

function relPath(p) {
  const dir = state.ws && state.ws.dir;
  if (dir && typeof p === "string" && p.startsWith(dir + "/")) return p.slice(dir.length + 1);
  return p;
}

function toolSummary(name, input) {
  const pick = (...keys) => {
    for (const k of keys) if (typeof input[k] === "string" && input[k]) return input[k];
    return "";
  };
  switch (name) {
    case "Bash":
      return firstLine(pick("command"), 200);
    case "Read":
    case "Write":
    case "Edit":
    case "MultiEdit":
    case "NotebookEdit":
      return relPath(pick("file_path", "notebook_path"));
    case "Glob":
      return pick("pattern");
    case "Grep":
      return pick("pattern") + (input.path ? "  in " + relPath(input.path) : "");
    case "WebFetch":
      return pick("url");
    case "WebSearch":
      return pick("query");
    case "Task":
    case "Agent":
      return pick("description", "prompt");
    case "TodoWrite":
      return Array.isArray(input.todos) ? `${input.todos.length} items` : "";
    case "FileChange": // Codex's file edits
      return Array.isArray(input.changes) ? input.changes.map((c) => relPath(c.path)).join(", ") : "";
    default: {
      const s = Object.values(input).find((v) => typeof v === "string");
      return s ? firstLine(s, 160) : "";
    }
  }
}

const maxShown = 20000;
function clip(s) {
  s = String(s ?? "");
  return s.length > maxShown ? s.slice(0, maxShown) + "\n… (truncated in the UI)" : s;
}

// codeBlock shows text (clipped) with a button that copies all of it.
function codeBlock(text) {
  text = String(text ?? "");
  return copyable(h("pre", { text: clip(text) }), text);
}

function diff(oldText, newText) {
  const pre = h("pre");
  for (const l of clip(oldText).split("\n")) pre.appendChild(h("span", { class: "diff-del", text: "- " + l + "\n" }));
  for (const l of clip(newText).split("\n")) pre.appendChild(h("span", { class: "diff-add", text: "+ " + l + "\n" }));
  return pre;
}

function toolInput(name, input, body) {
  const label = (t) => body.appendChild(h("span", { class: "label", text: t }));
  switch (name) {
    case "Bash":
      if (input.description) body.appendChild(h("div", { class: "muted", text: input.description }));
      label("Command");
      body.appendChild(codeBlock(input.command));
      return;
    case "Edit":
      label(relPath(input.file_path) || "Edit");
      body.appendChild(diff(input.old_string, input.new_string));
      return;
    case "MultiEdit":
      label(relPath(input.file_path) || "Edit");
      for (const ed of input.edits || []) body.appendChild(diff(ed.old_string, ed.new_string));
      return;
    case "Write":
      label(relPath(input.file_path) || "Write");
      body.appendChild(codeBlock(input.content));
      return;
    case "TodoWrite":
      body.appendChild(
        h(
          "ul",
          { class: "todo-list" },
          ...(input.todos || []).map((t) =>
            h("li", { class: t.status, text: (t.status === "completed" ? "☑ " : t.status === "in_progress" ? "▸ " : "☐ ") + (t.content || t.activeForm || "") }),
          ),
        ),
      );
      return;
    case "Task":
    case "Agent":
      label("Prompt");
      body.appendChild(codeBlock(input.prompt));
      return;
    case "FileChange":
      body.appendChild(h("ul", { class: "todo-list" }, ...(input.changes || []).map((c) => h("li", { text: `${c.kind || "update"} ${relPath(c.path)}` }))));
      return;
    default:
      label("Input");
      body.appendChild(codeBlock(JSON.stringify(input, null, 2)));
  }
}

// ---------- attachments ----------

const attachmentURL = (ws, id) => wsPath(ws) + "/attachments/" + encodeURIComponent(id);
const imageURL = (ws, id) => wsPath(ws) + "/images/" + encodeURIComponent(id);

// ---------- images in Claude's activity ----------

// imageGallery shows images a tool returned or wrote.
function imageGallery(images) {
  return h("div", { class: "entry shots" }, ...images.map((img) => imageFigure(img)));
}

// imageFigure shows one image Mosso serves: a thumbnail that opens the
// preview, its file name or caption, and a download button. An image that
// cannot be loaded (the sandbox is stopped and it is not cached, or it is
// gone) says so.
function imageFigure(img, alt) {
  const url = imageURL(state.selected, img.id);
  const name = img.name || "Image";
  const caption = alt || (img.path ? relPath(img.path) : name);
  const label = caption + (img.size ? " (" + Attach.formatSize(img.size) + ")" : "");
  const pic = h("img", { alt: alt || name, loading: "lazy" });
  pic.src = url;
  const status = h("span", { class: "sub" });
  const thumb = h("button", { class: "shot-img", type: "button", title: "Preview " + caption, "aria-label": "Preview " + label, onclick: () => openPreview(url, label, { name, url }) }, pic);
  const fig = h(
    "span",
    { class: "shot" },
    thumb,
    h(
      "span",
      { class: "shot-caption" },
      h("span", { class: "fname", text: caption, title: img.path || name }),
      h("button", { class: "retry", type: "button", title: "Download", "aria-label": "Download " + name, text: "⤓", onclick: () => downloadAttachment({ name }, url, status, fig) }),
    ),
    status,
  );
  pic.addEventListener("error", async () => {
    fig.classList.add("gone");
    thumb.disabled = true;
    thumb.replaceChildren(h("span", { class: "shot-missing", text: "Image unavailable" }));
    // The server says why: 410 for a stopped or gone sandbox, 404 for an
    // image no longer in it; otherwise the browser could not display it.
    let code = 0;
    try {
      code = (await fetch(url, { method: "HEAD" })).status;
    } catch (e) {}
    status.textContent =
      code === 410
        ? "Not available while the sandbox is stopped or gone; resume it and reload"
        : code === 404
          ? "The image is no longer in the sandbox"
          : code === 200
            ? "Cannot be displayed; download it instead"
            : "Could not load the image";
  });
  return fig;
}
let nextAttachmentKey = 0;

const pendingFor = (name) => {
  if (!state.pending.has(name)) state.pending.set(name, []);
  return state.pending.get(name);
};

// attachmentChip renders an attachment, in the composer (opts.item) or in
// the history (opts.url): a thumbnail for images, an icon for files.
function attachmentChip(a, opts) {
  const item = opts.item;
  const li = h("li", { class: "attachment" + (item && item.status === "error" ? " failed" : "") });
  const label = a.name + " (" + Attach.formatSize(a.size) + ")";
  const preview = item ? item.preview : opts.url;
  let visual;
  if (a.image && preview) {
    const img = h("img", { alt: a.name });
    img.src = preview;
    img.addEventListener("error", () => {
      li.classList.add("gone");
      visual.replaceChildren("—");
      visual.disabled = true;
      sub.textContent = "Not available while the sandbox is stopped or gone; resume it and reload";
    });
    visual = h("button", { class: "thumb", type: "button", title: "Preview " + a.name, "aria-label": "Preview " + label, onclick: () => openPreview(preview, label, item ? null : { name: a.name, url: preview }) }, img);
  } else {
    visual = h("span", { class: "file-icon", "aria-hidden": "true", text: Attach.extension(a.name) });
  }
  const sub = h("span", { class: "sub", text: Attach.formatSize(a.size) });
  const meta = h("span", { class: "meta" }, h("span", { class: "fname", text: a.name, title: a.name }), sub);
  if (item && item.status === "uploading") {
    const bar = h("progress", { max: 1, value: item.progress, "aria-label": "Uploading " + a.name });
    meta.appendChild(bar);
    sub.textContent = "Uploading… " + Math.round(item.progress * 100) + "%";
  } else if (item && item.status === "error") {
    sub.className = "sub err";
    sub.textContent = item.error;
  }
  li.append(visual, meta);
  if (item) {
    if (item.status === "error" && item.file) li.appendChild(h("button", { class: "retry", type: "button", title: "Retry", "aria-label": "Retry " + a.name, text: "↻", onclick: () => startUpload(item) }));
    li.appendChild(h("button", { class: "x", type: "button", title: "Remove", "aria-label": "Remove " + a.name, text: "✕", onclick: () => removeAttachment(item) }));
  } else if (!a.image || !preview) {
    li.appendChild(h("button", { class: "retry", type: "button", title: "Download", "aria-label": "Download " + label, text: "⤓", onclick: () => downloadAttachment(a, opts.url, sub, li) }));
  }
  return li;
}

// previewDownload is what the preview's Download button saves: { name,
// url } of a file Mosso serves, or null.
let previewDownload = null;

function openPreview(src, label, download) {
  $("preview-img").src = src;
  $("preview-img").alt = label;
  $("preview-name").textContent = label;
  previewDownload = download || null;
  $("preview-download").classList.toggle("hidden", !previewDownload);
  $("preview-dialog").showModal();
}

// downloadAttachment saves a file from the sandbox through a blob, so a
// workspace that is gone is reported instead of saving an error page.
async function downloadAttachment(a, url, sub, li) {
  try {
    const res = await fetch(url + "?download=1");
    if (!res.ok) throw new Error(res.status === 410 ? "gone" : "failed");
    const blobURL = URL.createObjectURL(await res.blob());
    const link = h("a", { download: a.name, href: blobURL });
    document.body.appendChild(link);
    link.click();
    link.remove();
    setTimeout(() => URL.revokeObjectURL(blobURL), 10000);
  } catch (e) {
    li.classList.add("gone");
    sub.textContent = e.message === "gone" ? "Not available while the sandbox is stopped or gone; resume it and try again" : "Download failed";
  }
}

function renderAttachments() {
  const list = $("attachments");
  const items = (state.selected && state.pending.get(state.selected)) || [];
  list.classList.toggle("hidden", items.length === 0);
  list.replaceChildren(...items.map((item) => attachmentChip({ name: item.name, size: item.size, image: item.image }, { item })));
  render();
}

// addFiles is where paste, drop and the file picker all end up.
function addFiles(files) {
  if (!state.ws || state.ws.status === "creating") {
    showBanner("The workspace is still being set up; attach files in a moment.");
    return;
  }
  if (sandboxGone(state.ws) || noVercel()) return; // read-only: no sandbox to upload to
  const name = state.selected;
  const items = pendingFor(name);
  for (const file of files) {
    const err = Attach.checkFile(file, items);
    if (err) {
      showBanner(err);
      continue;
    }
    const item = {
      key: ++nextAttachmentKey,
      file,
      workspace: name,
      name: Attach.nameFor(file),
      size: file.size,
      image: Attach.isImage(file),
      status: "uploading",
      progress: 0,
      preview: Attach.isImage(file) ? URL.createObjectURL(file) : null,
    };
    items.push(item);
    startUpload(item);
  }
  renderAttachments();
}

function startUpload(item) {
  item.status = "uploading";
  item.progress = 0;
  item.error = null;
  const refresh = () => state.selected === item.workspace && renderAttachments();
  item.upload = Attach.upload(item.workspace, item.file, item.name, (p) => {
    // Redraw only when the percentage changes.
    if (Math.round(p * 100) === Math.round(item.progress * 100)) return;
    item.progress = p;
    refresh();
  });
  item.upload.promise.then(
    (att) => {
      item.id = att.id;
      item.status = "done";
      item.file = null;
      refresh();
    },
    (err) => {
      if (err.aborted) return;
      item.status = "error";
      item.error = err.message;
      refresh();
    },
  );
  refresh();
}

function removeAttachment(item) {
  if (item.upload && item.status === "uploading") item.upload.abort();
  if (item.preview) URL.revokeObjectURL(item.preview);
  const items = pendingFor(item.workspace);
  items.splice(items.indexOf(item), 1);
  renderAttachments();
}

// onPaste turns pasted images and files into attachments. Plain text is
// left to the browser.
function onPaste(e) {
  const r = Attach.filesFromTransfer(e.clipboardData, "paste");
  if (!r.handled) return;
  e.preventDefault();
  if (r.message) showBanner(r.message);
  if (r.files.length) addFiles(r.files);
}

function onDrop(e) {
  e.preventDefault();
  $("composer").classList.remove("dragging");
  $("drop-hint").classList.add("hidden");
  const r = Attach.filesFromTransfer(e.dataTransfer, "drop");
  if (r.message) showBanner(r.message);
  if (r.files.length) addFiles(r.files);
}

// ---------- actions ----------

async function sendPrompt() {
  const prompt = $("prompt");
  const text = prompt.value;
  const name = state.selected;
  const items = (name && state.pending.get(name)) || [];
  if ((!text.trim() && items.length === 0) || !state.ws || state.ws.status === "creating" || state.sending) return;
  if (items.some((i) => i.status !== "done")) {
    showBanner("Wait for the attachments to finish uploading, or remove the ones that failed.");
    return;
  }
  state.sending = true;
  render();
  try {
    await api("POST", wsPath(name) + "/chat", { prompt: text, attachments: items.map((i) => i.id) });
    if (state.selected === name) prompt.value = "";
    state.pending.delete(name);
    if (state.selected === name) renderAttachments();
    state.drafts.delete(name);
    hideBanner();
  } catch (e) {
    showBanner(e.status === 409 ? "Claude is still working on the previous message." : "Could not send the message: " + e.message);
  } finally {
    state.sending = false;
    refreshList();
  }
}

// resumeSandbox resumes a stopped sandbox without sending a message, so
// attachments can be opened and Claude's last state is fetched.
async function resumeSandbox() {
  const ws = state.ws;
  if (!ws || state.resuming) return;
  state.resuming = true;
  render();
  try {
    await api("POST", wsPath(ws.name) + "/connect", {});
    hideBanner();
  } catch (e) {
    showBanner("Could not resume the sandbox: " + e.message);
  } finally {
    state.resuming = false;
    refreshList();
  }
}

async function cancelQueued(name, id) {
  try {
    await api("DELETE", wsPath(name) + "/queue/" + encodeURIComponent(id));
    hideBanner();
  } catch (e) {
    showBanner(e.status === 409 ? "That message is already on its way to Claude." : "Could not cancel the message: " + e.message);
  } finally {
    refreshList();
  }
}

async function resumeQueue() {
  const name = state.selected;
  if (!name || state.resumingQueue) return;
  state.resumingQueue = true;
  render();
  try {
    await api("POST", wsPath(name) + "/queue/resume", {});
    hideBanner();
  } catch (e) {
    showBanner("Could not resume the queue: " + e.message);
  } finally {
    state.resumingQueue = false;
    refreshList();
  }
}

async function stopTurn() {
  if (!state.selected) return;
  $("stop").disabled = true;
  try {
    await api("POST", wsPath(state.selected) + "/chat/stop", {});
  } catch (e) {
    if (e.status !== 409) showBanner("Could not stop Claude: " + e.message);
  } finally {
    $("stop").disabled = false;
  }
}

async function terminate() {
  const ws = state.ws;
  if (!ws) return;
  // Already terminated: this only saves it again, so there is nothing to confirm.
  const retry = isTerminated(ws);
  const msg =
    `Terminate the workspace for ${ws.repo}?\n\n` +
    "This permanently deletes the Vercel Sandbox with its files and snapshots. Unpublished changes are lost, and Claude cannot continue this conversation. " +
    (ws.pull_request ? `The branch and PR #${ws.pull_request.number} stay on GitHub. ` : "Nothing has been published yet. ") +
    "The conversation stays readable in Mosso's history.";
  if (!retry && !confirm(msg)) return;
  const btn = $("terminate");
  btn.disabled = true;
  btn.textContent = retry ? "Saving…" : "Terminating…";
  try {
    // The workspace stays selected: its event stream reports that it is
    // now history.
    await api("DELETE", wsPath(ws.name));
    state.drafts.delete(ws.name);
    state.pending.delete(ws.name);
  } catch (e) {
    showBanner("Could not terminate the workspace: " + e.message + (e.status === 502 ? "\nCheck the Vercel dashboard for a leftover sandbox." : ""));
  } finally {
    btn.disabled = false;
    refreshList(); // renders the button for the workspace's new state
  }
}

// toggleArchive archives the selected terminated workspace, or brings an
// archived one back into the history.
async function toggleArchive() {
  const ws = state.ws;
  if (!ws || state.archiving) return;
  state.archiving = true;
  render();
  try {
    const updated = await api("POST", wsPath(ws.name) + (ws.archived_at ? "/unarchive" : "/archive"), {});
    if (state.selected === updated.name) state.ws = updated;
    hideBanner();
  } catch (e) {
    showBanner(`Could not ${ws.archived_at ? "unarchive" : "archive"} the workspace: ` + e.message);
  } finally {
    state.archiving = false;
    refreshList();
  }
}

function openPublish() {
  const ws = state.ws;
  if (!ws) return;
  const update = !!ws.pull_request;
  const prompts = state.entries.filter((e) => e.type === "user");
  $("publish-heading").textContent = update ? `Update pull request #${ws.pull_request.number}` : "Create pull request";
  $("publish-title-label").textContent = update ? "Commit message" : "Title";
  const source = update ? prompts[prompts.length - 1] : prompts[0];
  $("publish-title").value = source ? firstLine(source.text, 72) : "";
  $("publish-body").value = "";
  $("publish-draft").checked = false;
  $("publish-body-field").classList.toggle("hidden", update);
  $("publish-draft-field").classList.toggle("hidden", update);
  $("publish-error").classList.add("hidden");
  $("publish-submit").disabled = false;
  $("publish-submit").textContent = update ? "Push update" : "Create pull request";
  $("publish-dialog").showModal();
  $("publish-title").select();
}

async function submitPublish(ev) {
  ev.preventDefault();
  const ws = state.ws;
  if (!ws) return;
  const title = $("publish-title").value.trim();
  if (!title) return;
  const body = { title };
  if (!ws.pull_request) {
    body.body = $("publish-body").value;
    body.draft = $("publish-draft").checked;
  }
  const err = $("publish-error");
  err.classList.add("hidden");
  $("publish-submit").disabled = true;
  $("publish-submit").textContent = "Publishing…";
  state.publishing = true;
  render();
  try {
    await api("POST", wsPath(ws.name) + "/pull-request", body);
    $("publish-dialog").close();
  } catch (e) {
    if (e.status === 422) {
      $("publish-dialog").close(); // the chat shows a "nothing to publish" notice
    } else {
      err.textContent = e.status === 409 ? "Claude is still working; publish when it has finished." : e.message;
      err.classList.remove("hidden");
      $("publish-submit").disabled = false;
      $("publish-submit").textContent = "Try again";
    }
  } finally {
    state.publishing = false;
    refreshList();
  }
}

// openCreate opens the New workspace dialog for a section: its ID, null
// for none, or undefined for the default section.
async function openCreate(sectionId) {
  if (!state.settings) state.settings = await api("GET", "/settings").catch(() => null);
  if (sectionId === undefined) sectionId = (state.settings && state.settings.default_section_id) || null;
  if (sectionId && !state.sections.some((x) => x.id === sectionId)) sectionId = null;
  const sel = $("create-section");
  sel.replaceChildren(
    h("option", { value: "0", text: "No section" }),
    ...state.sections.map((x) => h("option", { value: String(x.id), text: x.name + (state.settings && state.settings.default_section_id === x.id ? " (default)" : "") })),
  );
  sel.value = String(sectionId || 0);
  sel.closest("label").classList.toggle("hidden", !state.sections.length);
  fillCreate();
  $("create-env").open = false;
  $("create-instr").open = false;
  $("create-error").classList.add("hidden");
  createSeq++; // a create still running no longer owns the dialog
  setCreating(false);
  $("create-dialog").showModal();
  const repo = $("create-repo");
  if (repo.value) {
    $("create-prompt").focus();
  } else {
    repo.select();
  }
  if (!state.repos) {
    try {
      state.repos = (await api("GET", "/github/repos")).repos;
      $("repo-options").replaceChildren(...state.repos.map((r) => h("option", { value: r.full_name, label: r.private ? "private" : "" })));
    } catch (e) {
      /* typing a repository still works */
    }
  }
}

// createSection is the section chosen in the New workspace dialog, or null.
function createSection() {
  const id = Number($("create-section").value);
  return state.sections.find((x) => x.id === id) || null;
}

// fillCreate fills the New workspace dialog with what the chosen section
// (or, without one, the defaults) gives a new workspace. The first message
// is kept.
function fillCreate() {
  const sec = createSection();
  const start = Sections.startingPoint(sec, state.settings);
  $("create-repo").value = start.repo || (sec ? "" : localStorage.getItem("mosso.lastRepo") || "");
  $("create-base").value = start.base;
  if (state.settings) {
    const agent = modelAgent(start.model);
    $("create-agent").replaceChildren(...agents().map((a) => h("option", { value: a.id, text: a.name })));
    $("create-agent").value = agent;
    modelOptions($("create-model"), start.model, agent);
  }
  $("create-image").value = start.image;
  $("create-setup").value = start.setup_script;
  $("create-instructions").value = start.instructions;
  $("create-image").placeholder = imageName("");
  if ($("create-repo").value) loadBranches($("create-repo").value);
  updateCreateSummary();
}

// changeCreateAgent shows the chosen agent's models in the New workspace
// dialog, starting from its default.
function changeCreateAgent() {
  const agent = $("create-agent").value;
  const start = Sections.startingPoint(createSection(), state.settings);
  modelOptions($("create-model"), agentDefaultModel(agent, start.model), agent);
  updateCreateSummary();
}

// createValues are the New workspace dialog's configuration fields.
function createValues() {
  return {
    repo: Sections.cleanRepo($("create-repo").value),
    base: $("create-base").value.trim(),
    model: $("create-model").value,
    image: $("create-image").value.trim(),
    setup_script: $("create-setup").value,
    instructions: $("create-instructions").value,
  };
}

// updateCreateSummary says, in the New workspace dialog, what the chosen
// section gives the workspace and what has been changed for this one, and
// sums up the collapsed parts.
function updateCreateSummary() {
  const v = createValues();
  $("create-env-summary").textContent = "· " + imageName(v.image) + (v.setup_script.trim() ? " · setup script" : " · no setup script");
  const lines = v.instructions.trim() ? v.instructions.trim().split("\n").length : 0;
  $("create-instr-summary").textContent = lines ? `· ${lines} line${lines === 1 ? "" : "s"}` : "· none";
  const sec = createSection();
  const p = $("create-inherit");
  p.classList.toggle("hidden", !sec);
  if (!sec) return;
  const start = Sections.startingPoint(sec, state.settings);
  const labels = { repo: "repository", base: "base branch", model: "model", image: "image", setup_script: "setup script", instructions: "instructions" };
  const changed = Sections.changed(start, v);
  const parts = [start.repo || "any repository", start.base || "default branch", modelName(start.model), imageName(start.image)];
  if (start.setup_script) parts.push("setup script");
  if (start.instructions) parts.push("agent instructions");
  p.replaceChildren(
    h("span", { class: "muted", text: "From " }),
    h("strong", { text: sec.name }),
    h("span", { class: "muted", text: ": " + parts.join(" · ") }),
    changed.length ? h("span", { class: "changed", text: " · changed for this workspace: " + changed.map((f) => labels[f]).join(", ") }) : null,
  );
}

// branchesFor is the repository whose branches each branch list shows.
const branchesFor = new Map();
// loadBranches offers the repository's branches in a base branch field: the
// New workspace dialog's, or the section dialog's.
async function loadBranches(repo, listId = "branch-options", inputId = "create-base") {
  repo = Sections.cleanRepo(repo);
  if (!/^[\w.-]+\/[\w.-]+$/.test(repo) || repo === branchesFor.get(listId)) return;
  branchesFor.set(listId, repo);
  const list = $(listId);
  list.replaceChildren();
  const known = (state.repos || []).find((r) => r.full_name.toLowerCase() === repo.toLowerCase());
  $(inputId).placeholder = known ? `${known.default_branch} (default)` : "default branch";
  try {
    const { branches } = await api("GET", `/github/repos/${repo}/branches`);
    if (branchesFor.get(listId) === repo) list.replaceChildren(...branches.map((b) => h("option", { value: b })));
  } catch (e) {
    /* the create request reports a bad repository */
  }
}

function setCreating(on) {
  $("create-submit").disabled = on;
  $("create-submit").textContent = on ? "Creating… (about a minute)" : "Create";
  $("create-repo").disabled = on;
  $("create-base").disabled = on;
  $("create-model").disabled = on;
  $("create-agent").disabled = on;
  $("create-prompt").disabled = on;
  $("create-image").disabled = on;
  $("create-setup").disabled = on;
  $("create-section").disabled = on;
  $("create-instructions").disabled = on;
}

// createSeq identifies the dialog's current use: each create request and
// each opening of the dialog takes the next number. A create request only
// touches the dialog while it is still the current one, so one that ends
// late cannot close, clear or reset a dialog opened since.
let createSeq = 0;

async function submitCreate(ev) {
  ev.preventDefault();
  const values = createValues();
  const repo = values.repo;
  const prompt = $("create-prompt").value.trim();
  const sec = createSection();
  if (!repo) return;
  const err = $("create-error");
  err.classList.add("hidden");
  setCreating(true);
  const mine = ++createSeq;
  const current = () => mine === createSeq;
  const dialog = $("create-dialog");
  // As soon as the server lists the new workspace (provisioning takes a
  // few seconds; cloning and installing take the rest of the minute),
  // close the dialog and open it: the chat shows the first message and
  // "Setting up" until Claude starts.
  const before = new Set(state.workspaces.map((w) => w.name));
  let opened = null;
  const poll = setInterval(async () => {
    await refreshList();
    if (opened) return;
    const fresh = state.workspaces.find((w) => !before.has(w.name) && w.status === "creating" && w.repo.toLowerCase() === repo.toLowerCase());
    if (!fresh) return;
    opened = fresh.name;
    if (!current()) return; // the dialog was opened again meanwhile
    // The server has the first message now; clear it so the next
    // workspace starts empty (it is put back if this create fails).
    $("create-prompt").value = "";
    if (dialog.open) dialog.close();
    select(fresh.name);
  }, 1000);
  try {
    // What the dialog shows, the section's values and defaults included:
    // empty means none.
    const body = Sections.createBody(sec ? sec.id : null, { ...values, prompt }, !!state.settings);
    const ws = await api("POST", "/workspaces", body);
    if (!sec) localStorage.setItem("mosso.lastRepo", repo);
    if (!current()) {
      await refreshList(); // listed; the dialog belongs to a newer use
      return;
    }
    $("create-prompt").value = "";
    if (dialog.open) dialog.close();
    await refreshList();
    // Open it, unless the user has moved on to another workspace since.
    if (current() && (!opened || state.selected === opened)) select(ws.name);
  } catch (e) {
    if (current() && dialog.open) {
      err.textContent = e.message;
      err.classList.remove("hidden");
      err.scrollIntoView({ block: "nearest" });
      if (e.status === 503 && /GitHub is not connected/.test(e.message)) {
        dialog.close();
        openGitHub();
      }
      return;
    }
    // The dialog closed early or was opened again: report it in a banner,
    // and put the first message back unless the dialog is in use.
    await refreshList();
    let kept = false;
    if (prompt && !dialog.open) {
      if (!$("create-prompt").value) $("create-prompt").value = prompt;
      kept = $("create-prompt").value === prompt;
    }
    showBanner(`Could not create the ${repo} workspace: ${e.message}` + (kept ? " Your first message is kept in the New workspace dialog." : ""));
  } finally {
    clearInterval(poll);
    if (current()) setCreating(false);
  }
}

// ---------- wiring ----------

function init() {
  $("new-workspace").addEventListener("click", () => openCreate());
  $("empty-new").addEventListener("click", () => openCreate());
  $("create-section").addEventListener("change", fillCreate);
  $("create-agent").addEventListener("change", changeCreateAgent);
  for (const id of ["create-repo", "create-base", "create-model", "create-image", "create-setup", "create-instructions"]) {
    $(id).addEventListener("input", updateCreateSummary);
    $(id).addEventListener("change", updateCreateSummary);
  }
  $("ws-section").addEventListener("change", moveWorkspace);
  $("ws-integrations").addEventListener("click", openWorkspaceIntegrations);
  $("ws-integrations-form").addEventListener("submit", submitWorkspaceIntegrations);
  $("ws-integrations-cancel").addEventListener("click", () => $("ws-integrations-dialog").close());
  $("section-form").addEventListener("submit", submitSection);
  $("section-cancel").addEventListener("click", () => $("section-dialog").close());
  $("section-duplicate").addEventListener("click", duplicateSection);
  $("section-delete").addEventListener("click", deleteSection);
  $("section-repo").addEventListener("change", (e) => loadBranches(e.target.value, "section-branch-options", "section-base"));
  for (const id of ["section-image", "section-setup"]) $(id).addEventListener("input", updateSectionEnvSummary);
  $("create-form").addEventListener("submit", submitCreate);
  $("create-cancel").addEventListener("click", () => $("create-dialog").close());
  $("create-prompt").addEventListener("keydown", (e) => {
    if (e.key === "Enter" && (e.metaKey || e.ctrlKey)) {
      e.preventDefault();
      $("create-form").requestSubmit();
    }
  });
  $("create-repo").addEventListener("change", (e) => loadBranches(e.target.value));
  $("create-repo").addEventListener("input", (e) => {
    if ((state.repos || []).some((r) => r.full_name === e.target.value)) loadBranches(e.target.value);
  });
  // Closing the dialog while a create is running does not cancel it: the
  // workspace appears in the sidebar when it is ready.
  $("publish").addEventListener("click", openPublish);
  $("publish-form").addEventListener("submit", submitPublish);
  $("publish-cancel").addEventListener("click", () => $("publish-dialog").close());
  $("terminate").addEventListener("click", terminate);
  $("archive").addEventListener("click", toggleArchive);
  $("resume").addEventListener("click", resumeSandbox);
  $("empty-connect").addEventListener("click", openGitHub);
  $("github-form").addEventListener("submit", submitGitHub);
  $("settings-form").addEventListener("submit", submitSettings);
  $("settings-cancel").addEventListener("click", () => $("settings-dialog").close());
  // Polling stops with the dialog; the sign-in itself goes on in Mosso.
  $("settings-dialog").addEventListener("close", () => clearTimeout(codexTimer));
  $("github-cancel").addEventListener("click", closeGitHub);
  $("github-dialog").addEventListener("close", () => ($("github-token").value = ""));
  $("stop").addEventListener("click", stopTurn);
  $("banner-close").addEventListener("click", hideBanner);
  $("composer").addEventListener("submit", (e) => {
    e.preventDefault();
    sendPrompt();
  });
  $("prompt").addEventListener("keydown", (e) => {
    if (e.key === "Enter" && !e.shiftKey && !e.isComposing) {
      e.preventDefault();
      sendPrompt();
    }
  });
  // Paste, drop and the paperclip all feed addFiles.
  document.addEventListener("paste", (e) => {
    const t = e.target;
    if (document.querySelector("dialog[open]") || !state.ws) return;
    if (t !== document.body && t !== $("prompt") && !$("workspace").contains(t)) return;
    onPaste(e);
  });
  $("attach").addEventListener("click", () => $("file-input").click());
  $("file-input").addEventListener("change", (e) => {
    addFiles(Array.from(e.target.files));
    e.target.value = ""; // so choosing the same file again works
  });
  const hasFiles = (e) => Array.from((e.dataTransfer && e.dataTransfer.types) || []).some((t) => t === "Files" || t === "text/uri-list" || t === "text/html");
  let dragDepth = 0;
  // Always stop the browser from navigating to a file dropped anywhere.
  window.addEventListener("dragover", (e) => hasFiles(e) && e.preventDefault());
  window.addEventListener("drop", (e) => hasFiles(e) && e.preventDefault());
  const zone = $("workspace");
  zone.addEventListener("dragenter", (e) => {
    if (!hasFiles(e)) return;
    dragDepth++;
    $("composer").classList.add("dragging");
    $("drop-hint").classList.remove("hidden");
  });
  zone.addEventListener("dragleave", () => {
    if (--dragDepth > 0) return;
    dragDepth = 0;
    $("composer").classList.remove("dragging");
    $("drop-hint").classList.add("hidden");
  });
  zone.addEventListener("drop", (e) => {
    dragDepth = 0;
    if (hasFiles(e)) onDrop(e);
  });
  $("preview-close").addEventListener("click", () => $("preview-dialog").close());
  $("preview-download").addEventListener("click", () => previewDownload && downloadAttachment(previewDownload, previewDownload.url, $("preview-name"), $("preview-dialog")));
  $("preview-dialog").addEventListener("click", (e) => e.target === $("preview-dialog") && $("preview-dialog").close());
  $("preview-dialog").addEventListener("close", () => $("preview-img").removeAttribute("src"));
  $("prompt").addEventListener("input", (e) => {
    const t = e.target;
    t.style.height = "auto";
    t.style.height = t.scrollHeight + 2 + "px";
  });

  refreshList().then(loadChecks).then(showOAuthReturn);
  setInterval(refreshList, 5000);
  setInterval(() => {
    renderExpiry();
    if (isWorking()) renderWorking();
  }, 1000);
}

init();
