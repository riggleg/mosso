// Run with: node --test internal/server/webtest/*.test.js
"use strict";
const test = require("node:test");
const assert = require("node:assert");
const Build = require("../web/assets/build.js");

// memoryStorage stands in for sessionStorage.
function memoryStorage() {
  const m = new Map();
  return {
    getItem: (k) => (m.has(k) ? m.get(k) : null),
    setItem: (k, v) => m.set(k, String(v)),
    removeItem: (k) => m.delete(k),
    size: () => m.size,
  };
}

test("the same build never reloads", () => {
  const w = Build.watcher("aaa");
  w.seen("aaa");
  w.seen(null); // a response without the header
  assert.strictEqual(w.decide(false), "none");
});

test("another build reloads, and stays detected", () => {
  const w = Build.watcher("aaa");
  w.seen("bbb");
  assert.strictEqual(w.decide(false), "reload");
  w.seen("aaa"); // an old response arriving late does not undo it
  assert.strictEqual(w.decide(false), "reload");
});

test("a page without a build ID never reloads", () => {
  const w = Build.watcher("");
  w.seen("bbb");
  assert.strictEqual(w.decide(false), "none");
});

test("the reload waits for mutating requests in flight", () => {
  const w = Build.watcher("aaa");
  w.begin();
  w.begin();
  w.seen("bbb");
  assert.strictEqual(w.decide(false), "wait");
  w.end();
  assert.strictEqual(w.decide(false), "wait");
  w.end();
  assert.strictEqual(w.decide(false), "reload");
  w.end(); // an extra end does not go negative and hide a later request
  w.begin();
  assert.strictEqual(w.decide(false), "wait");
});

test("the reload waits while the user is busy", () => {
  const w = Build.watcher("aaa");
  w.seen("bbb");
  assert.strictEqual(w.decide(true), "wait");
  assert.strictEqual(w.decide(false), "reload");
});

test("drafts survive a reload once", () => {
  const s = memoryStorage();
  Build.saveDrafts(s, new Map([["ws-1", "half a thought"], ["ws-2", ""]]));
  assert.deepStrictEqual([...Build.takeDrafts(s)], [["ws-1", "half a thought"]]);
  assert.deepStrictEqual([...Build.takeDrafts(s)], []);
  assert.strictEqual(s.size(), 0);
});

test("no drafts saves nothing and clears an old save", () => {
  const s = memoryStorage();
  Build.saveDrafts(s, new Map([["ws-1", "old"]]));
  Build.saveDrafts(s, new Map([["ws-1", ""]]));
  assert.strictEqual(s.size(), 0);
});

test("corrupt saved drafts are ignored", () => {
  for (const bad of ["not json", '{"a":1}', '[["ws", 3], "x", ["ok", "kept"]]']) {
    const s = memoryStorage();
    s.setItem("mosso.drafts", bad);
    const got = [...Build.takeDrafts(s)];
    assert.deepStrictEqual(got, bad.includes("kept") ? [["ok", "kept"]] : []);
    assert.strictEqual(s.size(), 0);
  }
});
