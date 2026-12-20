// Bundled pi extension for the sandbox image. Project extensions stay disabled.
// done and blocked end a run: each writes a marker under /work that
// sandbox-agent reads into the result it returns to the worker. Protected paths are refused here so pi
// learns before a later gate.

import { writeFileSync } from "node:fs";

const protectedPrefixes = [".github/workflows/", ".git/"];

function isProtected(path) {
  if (!path || typeof path !== "string") return false;
  const p = path.replace(/^\.?\//, "");
  if (p === ".github/workflows" || p === ".git") return true;
  return protectedPrefixes.some((prefix) => p.startsWith(prefix));
}

const workRoot = process.env.PAIRWITHME_WORK || "/work";

function marker(name, body) {
  writeFileSync(`${workRoot}/${name}.json`, JSON.stringify(body));
  return { content: [{ type: "text", text: JSON.stringify(body) }], details: body };
}

export default function pairwithme(pi) {
  pi.registerTool({
    name: "done",
    description: "End the run. summary is the Markdown the user will read: the answer, the spec, the review, or (for an implementation) the pull request description. title is the pull request title when you changed files. tests lists commands you ran and their outcome. For an implementation, set complete to false and list every unfinished spec item or task in remaining whenever the request is not fully done; otherwise omit complete or set it to true.",
    parameters: {
      type: "object",
      properties: {
        summary: { type: "string" },
        title: { type: "string" },
        tests: { type: "array", items: { type: "string" } },
        complete: { type: "boolean" },
        remaining: {
          type: "array",
          items: {
            type: "object",
            properties: {
              item: { type: "string" },
              note: { type: "string" },
            },
            required: ["item", "note"],
          },
        },
      },
      required: ["summary"],
    },
    execute(_id, params) {
      return marker("done", params);
    },
  });
  pi.registerTool({
    name: "blocked",
    description: "End the run because it cannot continue. reason is requires_decision, out_of_scope, dependency_change, or environment.",
    parameters: {
      type: "object",
      properties: {
        reason: { type: "string" },
        detail: { type: "string" },
      },
      required: ["reason"],
    },
    execute(_id, params) {
      return marker("blocked", params);
    },
  });
  pi.on("tool_call", (event) => {
    const input = event.input || {};
    const path = input.path || input.file_path || "";
    if ((event.toolName === "write" || event.toolName === "edit" || event.toolName === "bash") && isProtected(String(path))) {
      return { block: true, reason: "protected path; this file cannot be changed" };
    }
  });
}
