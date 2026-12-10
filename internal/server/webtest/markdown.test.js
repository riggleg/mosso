// Run with: node --test internal/server/webtest/*.test.js
"use strict";
const test = require("node:test");
const assert = require("node:assert");

// A minimal DOM: enough for markdown.js, which only creates elements, text
// nodes and fragments and sets properties on them.
class Node {
  constructor(tag) {
    this.tagName = tag;
    this.childNodes = [];
    this.dataset = {};
    this.attrs = {};
    const classes = new Set();
    this.classList = {
      add: (...c) => c.forEach((x) => classes.add(x)),
      remove: (...c) => c.forEach((x) => classes.delete(x)),
      contains: (c) => classes.has(c),
    };
  }
  appendChild(n) {
    if (n.tagName === "#fragment") this.childNodes.push(...n.childNodes);
    else this.childNodes.push(n);
    return n;
  }
  set textContent(t) {
    this.childNodes = [text(t)];
  }
  get textContent() {
    return this.childNodes.map((c) => c.textContent).join("");
  }
  // find returns the descendants with tag.
  find(tag) {
    const out = [];
    for (const c of this.childNodes) {
      if (c.tagName === tag) out.push(c);
      if (c.find) out.push(...c.find(tag));
    }
    return out;
  }
}
const text = (t) => ({ tagName: "#text", textContent: String(t) });
global.document = {
  createElement: (tag) => new Node(tag),
  createDocumentFragment: () => new Node("#fragment"),
  createTextNode: text,
};
global.window = { isSecureContext: true };
const copied = [];
Object.defineProperty(global, "navigator", {
  value: { clipboard: { writeText: async (t) => void copied.push(t) } },
  configurable: true,
});
require("../web/assets/markdown.js");
const render = (md, opts) => window.renderMarkdown(md, opts);

test("an image the caller resolves is shown with the caller's node", () => {
  const seen = [];
  const image = (ref, alt) => {
    seen.push([ref, alt]);
    const n = new Node("mosso-image");
    n.ref = ref;
    return n;
  };
  const root = render('Here: ![Home page](screenshots/home.png) and ![chart](<out/my chart.svg> "Chart").', { image });
  assert.deepStrictEqual(seen, [
    ["screenshots/home.png", "Home page"],
    ["out/my chart.svg", "chart"],
  ]);
  const shown = root.find("mosso-image");
  assert.strictEqual(shown.length, 2);
  assert.strictEqual(root.find("img").length, 0, "markdown.js never creates an img itself");
  assert.match(root.textContent, /^Here:  and \.$/);
});

test("unresolved images never load their reference", () => {
  const cases = {
    "![x](javascript:void)": "[image: x]",
    "![x](data:image/svg+xml;base64,PHN2Zz4=)": "[image: x]",
    "![x](file:///etc/passwd)": "[image: x]",
    "![](missing.png)": "[image]",
  };
  for (const [md, shown] of Object.entries(cases)) {
    const root = render(md, { image: () => null });
    assert.strictEqual(root.find("img").length, 0, md);
    assert.strictEqual(root.find("a").length, 0, md);
    assert.strictEqual(root.textContent, shown, md);
  }
});

test("a remote image becomes a link, not an image load", () => {
  const root = render("![logo](https://example.com/logo.png)");
  const links = root.find("a");
  assert.strictEqual(links.length, 1);
  assert.strictEqual(links[0].href, "https://example.com/logo.png");
  assert.strictEqual(links[0].rel, "noopener noreferrer");
  assert.strictEqual(root.find("img").length, 0);
});

test("alt text and references are text, never markup", () => {
  let got;
  render('![<img src=x onerror=alert(1)>](a.png)', { image: (ref, alt) => ((got = alt), null) });
  assert.strictEqual(got, "<img src=x onerror=alert(1)>");
  const root = render('![<b>bold</b>](<script>.png)');
  assert.strictEqual(root.find("b").length + root.find("script").length + root.find("img").length, 0);
});

test("links and other inline syntax still work next to images", () => {
  const root = render("[docs](https://example.com) ![s](s.png) **bold** `![not](an image)`", { image: () => new Node("mosso-image") });
  assert.strictEqual(root.find("a").length, 1);
  assert.strictEqual(root.find("mosso-image").length, 1);
  assert.strictEqual(root.find("strong").length, 1);
  assert.strictEqual(root.find("code")[0].textContent, "![not](an image)");
});

test("images inside lists, quotes and tables are resolved too", () => {
  const refs = [];
  render("- ![a](a.png)\n\n> ![b](b.png)\n\n| x |\n| -- |\n| ![c](c.png) |", { image: (ref) => (refs.push(ref), null) });
  assert.deepStrictEqual(refs, ["a.png", "b.png", "c.png"]);
});

// click presses a copy button and waits for the clipboard write.
async function click(b) {
  b.onclick({ preventDefault() {}, stopPropagation() {} });
  await new Promise((r) => setTimeout(r, 0));
}

test("code blocks and code spans get a copy button", async () => {
  copied.length = 0;
  const root = render("Run `go test ./...` then:\n\n```sh\nmake worker\ngo vet ./...\n```");
  const buttons = root.find("button");
  assert.strictEqual(buttons.length, 2);
  await click(buttons[0]);
  await click(buttons[1]);
  assert.deepStrictEqual(copied, ["go test ./...", "make worker\ngo vet ./..."]);
  assert.ok(buttons[1].classList.contains("copied"));
  assert.strictEqual(buttons[1].title, "Copied");
  assert.strictEqual(root.textContent, "Run go test ./... then:make worker\ngo vet ./...", "buttons add no text");
});

test("code inside a link gets no copy button", () => {
  const root = render("[`docs`](https://example.com) and `x`");
  assert.strictEqual(root.find("a")[0].find("button").length, 0);
  assert.strictEqual(root.find("button").length, 1);
});

test("the user's message renders backtick code and keeps the rest as typed", async () => {
  copied.length = 0;
  const msg = "Run `go test ./...` on *this* branch, not my_other_branch:\n\n```sh\nmake worker\n\n# not a heading\n```\n- then push";
  const root = window.renderCode(msg);
  assert.deepStrictEqual(root.find("code").map((c) => c.textContent), ["go test ./...", "make worker\n\n# not a heading"]);
  assert.strictEqual(root.find("pre").length, 1);
  assert.strictEqual(root.find("code")[1].dataset.lang, "sh");
  for (const tag of ["em", "strong", "ul", "h3", "a"]) assert.strictEqual(root.find(tag).length, 0, tag);
  assert.strictEqual(root.childNodes[0].textContent, "Run ");
  assert.strictEqual(root.childNodes[2].textContent, " on *this* branch, not my_other_branch:\n");
  assert.strictEqual(root.childNodes[4].textContent, "- then push");
  for (const b of root.find("button")) await click(b);
  assert.deepStrictEqual(copied, ["go test ./...", "make worker\n\n# not a heading"]);
});

test("the user's stray backticks stay text", () => {
  const plain = (s) => {
    const root = window.renderCode(s);
    assert.strictEqual(root.find("code").length, 0, s);
    assert.strictEqual(root.textContent, s);
  };
  plain("a lone ` backtick");
  plain("one ` here\n\nand one ` in the next paragraph");
  plain("<b>not markup</b> & plain");
  const root = window.renderCode("use ``a ` b`` and ```inline```");
  assert.deepStrictEqual(root.find("code").map((c) => c.textContent), ["a ` b", "inline"]);
  assert.strictEqual(root.find("pre").length, 0);
});

test("the user's unclosed code block runs to the end", () => {
  const root = window.renderCode("see:\n```\nline 1\nline 2");
  assert.strictEqual(root.find("pre").length, 1);
  assert.strictEqual(root.find("code")[0].textContent, "line 1\nline 2");
});
