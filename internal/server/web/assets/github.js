// GitHub helpers for the web UI: the workspace's pull requests for the
// header, the agent's GitHub operations in the chat, and how Claude's calls
// of Mosso's tools are labelled. No DOM here, so it can be tested with Node
// (see webtest/github.test.js).
"use strict";

const GitHub = (() => {
  // MCP_PREFIX starts the names Claude Code gives Mosso's tools.
  const MCP_PREFIX = "mcp__mosso__";

  // pullRequests lists a workspace's pull requests for the header: every
  // one Mosso knows (opened with Create PR or by Claude), or, for a
  // workspace saved before Mosso kept a list, the one it published. The
  // base branch is named when a pull request does not target the
  // workspace's base, or when there are several.
  function pullRequests(ws) {
    if (!ws) return [];
    let list = ws.pull_requests || [];
    if (!list.length && ws.pull_request) list = [{ ...ws.pull_request, head: ws.branch, base: ws.base, by: "user" }];
    const several = list.length > 1;
    return list.map((pr) => ({
      number: pr.number,
      url: pr.url,
      label: `PR #${pr.number}` + (several || (pr.base && pr.base !== ws.base) ? ` → ${pr.base}` : "") + (pr.draft ? " (draft)" : "") + " ↗",
      title:
        (pr.title ? pr.title + "\n" : "") +
        `${pr.head} → ${pr.base}` +
        (pr.by === "agent" ? "\nOpened by Claude with Mosso's GitHub tools" : pr.by === "user" ? "\nOpened with Create PR" : ""),
    }));
  }

  // action describes a "github" chat entry: an operation Claude had Mosso
  // run on GitHub, or one that failed. The detail is left out when the
  // heading already says it.
  function action(a) {
    const out = { ok: !a.error, heading: a.text, detail: "", link: null, error: a.error || "", retry: a.retry || null };
    const pr = a.pull_request;
    if (pr) {
      out.link = { url: pr.url, text: `#${pr.number} ↗` };
      out.detail = `${pr.head} → ${pr.base}`;
    } else if (a.branch) {
      out.detail = a.branch;
    }
    if (out.detail && (a.text || "").includes(out.detail)) out.detail = "";
    return out;
  }

  // toolName labels a tool Claude called: Mosso's tools by their own name.
  function toolName(name) {
    if (!name || !name.startsWith(MCP_PREFIX)) return name;
    const tool = name.slice(MCP_PREFIX.length);
    return tool.startsWith("github_") ? "GitHub · " + tool.slice("github_".length) : "Mosso · " + tool.replace(/_/g, " ");
  }

  // toolSummary is a one-line summary of a call of one of Mosso's tools,
  // or "" for other tools.
  function toolSummary(name, input) {
    if (!name || !name.startsWith(MCP_PREFIX)) return "";
    input = input || {};
    switch (name.slice(MCP_PREFIX.length)) {
      case "github_push":
        return `${input.source || "HEAD"} → ${input.branch || "working branch"}` + (input.force ? " (force)" : "");
      case "github_create_pr":
        return `${input.head || "working branch"} → ${input.base || "base"}: ${input.title || ""}`;
      case "github_get_pr":
      case "github_update_pr":
        return input.number ? `#${input.number}` : "";
      case "github_checks":
        return input.pr ? `#${input.pr}` : input.branch || "";
      case "github_fetch":
        return input.branch ? `origin/${input.branch}` : "";
      case "github_list_prs":
        return input.state || "all";
      case "name_workspace":
        return [input.title, input.branch].filter(Boolean).join(" · ");
    }
    return "";
  }

  // approval describes a push that waits for the user's decision (the
  // workspace's "approval"), or returns null: what Claude wants to push
  // where, and what it would replace on GitHub.
  function approval(ws) {
    const a = ws && ws.approval;
    if (!a) return null;
    const sha = (s) => (s || "").slice(0, 12);
    const commits = (n) => (n === 1 ? "1 commit" : `${n} commits`);
    const whose = a.base
      ? "this workspace's base branch"
      : a.own
        ? "one of this workspace's own branches"
        : a.unclaimed
          ? "named like this workspace's branches, but someone else created it on GitHub"
          : "not one of this workspace's own branches";
    const lines = [`${a.branch} is ${whose}.`];
    if (a.forced) {
      lines.push(
        `Its history on GitHub is replaced: ${sha(a.previous)} → ${sha(a.commit)}.` +
          (a.discards ? ` Removed from the branch: ${commits(a.discards)} now on GitHub.` : "") +
          (a.adds ? ` Added: ${commits(a.adds)} from the sandbox.` : ""),
      );
    } else if (a.previous) {
      lines.push(`It moves forward from ${sha(a.previous)} to ${sha(a.commit)}` + (a.adds ? ` (${commits(a.adds)}).` : "."));
    } else {
      lines.push(`The branch does not exist on GitHub yet: it is created at ${sha(a.commit)}.`);
    }
    return {
      id: a.id,
      forced: !!a.forced,
      title: `Claude asks to ${a.forced ? "force-push" : "push"} to ${a.branch}`,
      lines,
      note: "Claude waits for your answer until " + new Date(a.expires_at).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" }) + "; after that nothing is pushed.",
      approve: a.forced ? "Approve force-push" : "Approve push",
    };
  }

  // retryPrompt is the message "Request again" sends Claude for a push
  // whose approval request expired: Claude pushes again, and Mosso asks
  // again.
  function retryPrompt(r) {
    return (
      `I did not answer Mosso's approval request in time. Request it again: call github_push with branch "${r.branch}", source "${r.source || "HEAD"}"` +
      (r.force ? " and force: true" : "") +
      ", exactly as before and without changing the commits. I am here to approve it."
    );
  }

  return { pullRequests, action, approval, retryPrompt, toolName, toolSummary };
})();

if (typeof module !== "undefined") module.exports = GitHub;
