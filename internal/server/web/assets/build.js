// Reload-after-rebuild helpers for the web UI. The server writes its build
// ID into index.html and sends it on every response (X-Mosso-Build); when a
// response names another build, the server was rebuilt and the page reloads
// once nothing is in progress. No DOM here, so it can be tested with Node
// (see webtest/build.test.js).
"use strict";

const Build = (() => {
  const draftsKey = "mosso.drafts";

  // watcher compares the builds responses name with loaded, the build of
  // this page, and counts the mutating requests in flight.
  function watcher(loaded) {
    let stale = false;
    let inFlight = 0;
    return {
      seen(id) {
        if (loaded && id && id !== loaded) stale = true;
      },
      begin() {
        inFlight++;
      },
      end() {
        if (inFlight > 0) inFlight--;
      },
      // decide says what to do now: "none" (same build), "wait" (a new
      // build, but a request is in flight or the user is busy) or "reload".
      decide(busy) {
        if (!stale) return "none";
        return inFlight > 0 || busy ? "wait" : "reload";
      },
    };
  }

  // saveDrafts keeps unsent composer text (workspace name -> text) across
  // the reload, in storage (sessionStorage: this tab only).
  function saveDrafts(storage, drafts) {
    const kept = [...drafts].filter(([, text]) => text);
    if (kept.length) storage.setItem(draftsKey, JSON.stringify(kept));
    else storage.removeItem(draftsKey);
  }

  // takeDrafts returns the drafts saved before a reload, once.
  function takeDrafts(storage) {
    const saved = storage.getItem(draftsKey);
    storage.removeItem(draftsKey);
    try {
      const entries = JSON.parse(saved || "[]");
      if (!Array.isArray(entries)) return new Map();
      return new Map(entries.filter((e) => Array.isArray(e) && typeof e[0] === "string" && typeof e[1] === "string"));
    } catch (e) {
      return new Map();
    }
  }

  return { watcher, saveDrafts, takeDrafts };
})();

if (typeof module !== "undefined") module.exports = Build;
