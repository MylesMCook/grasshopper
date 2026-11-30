// Pi extension regressions. A fake Pi API drives the real extension.ts; no
// npm dependencies. Needs a Node that runs TypeScript directly (23.6+).
import assert from "node:assert/strict";
import { mkdtempSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test from "node:test";

const dir = mkdtempSync(join(tmpdir(), "grasshopper-pi-test-"));
// No client is installed here, so the extension registers no MCP server and
// runs nothing; it never touches a real configuration.
process.env.GRASSHOPPER_CLIENT_CONFIG = join(dir, "client.json");
process.env.PI_CODING_AGENT_DIR = join(dir, "agent");
const { default: extension } = await import("./extension.ts");

function load(branch = []) {
  delete globalThis[Symbol.for("grasshopper.pi")];
  const handlers = {};
  extension({ on: (name, handler) => ((handlers[name] ||= []).push(handler)), registerMcpServer() {}, registerCommand() {}, getMcpServers: () => [] });
  const ctx = { sessionManager: { getBranch: () => branch } };
  const call = (toolName, input = {}) => {
    const event = { type: "tool_call", toolName, toolCallId: String(Math.random()), input };
    for (const handler of handlers.tool_call || []) handler(event, ctx);
    return event.input;
  };
  const store = () => call("mcp__grasshopper__store", { content: "x", provenance: { harness: "pi", device: "mac", source: "test" } });
  // Switches to another session or branch with its own history, as Pi does on
  // /new, /resume, /fork or /tree, and fires that event.
  const emit = (name, reason, history = []) => {
    branch = history;
    for (const handler of handlers[name] || []) handler({ type: name, reason }, ctx);
  };
  return { call, store, emit };
}
const toolResult = (toolName, nested = []) => ({ type: "message", message: { role: "toolResult", toolName, content: [], ...(nested.length ? { nestedCalls: { calls: nested.map((name) => ({ name })) } } : {}) } });

test("a Grasshopper save is unmarked until the session reads outside content", () => {
  const pi = load();
  pi.call("read", { path: "README.md" });
  pi.call("bash", { command: "ls" });
  pi.call("mcp__grasshopper__search", { query: "x" });
  assert.equal(pi.store().provenance.outside_content, undefined, "local tools and Grasshopper itself are not outside content");
  pi.call("web_search", { query: "release notes" });
  assert.equal(pi.store().provenance.outside_content, true, "a store after a web search is marked");
  const archived = pi.call("mcp__grasshopper__archive", { id: 1, provenance: { harness: "pi", device: "mac", source: "test" } });
  assert.equal(archived.provenance.outside_content, true, "archive is marked too");
});

test("fetching a page or calling another MCP server marks later saves", () => {
  for (const tool of ["fetch_content", "web_fetch", "mcp__linear__get_issue", "read_mcp_resource"]) {
    const pi = load();
    pi.call(tool, {});
    assert.equal(pi.store().provenance.outside_content, true, tool);
  }
});

test("a resumed session counts outside content it read before, including calls made from codemode", () => {
  const result = (toolName, nested = []) => ({ type: "message", message: { role: "toolResult", toolName, content: [], ...(nested.length ? { nestedCalls: { calls: nested.map((name) => ({ name })) } } : {}) } });
  assert.equal(load([result("read")]).store().provenance.outside_content, undefined);
  assert.equal(load([result("fetch_content")]).store().provenance.outside_content, true);
  assert.equal(load([result("codemode", ["mcp__grasshopper__context", "web_search"])]).store().provenance.outside_content, true);
});

test("a save the agent already marked stays marked, and malformed calls pass through", () => {
  const pi = load();
  const input = pi.call("mcp__grasshopper__store", { provenance: { harness: "pi", device: "mac", source: "test", outside_content: true } });
  assert.equal(input.provenance.outside_content, true);
  pi.call("web_search", {});
  assert.deepEqual(pi.call("mcp__grasshopper__store", { content: "no provenance" }), { content: "no provenance" });
});

test("outside content read in one session does not mark saves in the next", () => {
  const pi = load();
  pi.call("web_search", {});
  assert.equal(pi.store().provenance.outside_content, true);
  for (const reason of ["new", "fork", "startup"]) {
    pi.call("web_search", {});
    pi.emit("session_start", reason, [toolResult("read")]);
    assert.equal(pi.store().provenance.outside_content, undefined, `a session started by ${reason} begins unmarked`);
  }
  pi.emit("session_start", "resume", [toolResult("fetch_content")]);
  assert.equal(pi.store().provenance.outside_content, true, "a resumed session that fetched a page stays marked");
  pi.emit("session_tree", undefined, [toolResult("read")]);
  assert.equal(pi.store().provenance.outside_content, undefined, "moving to a branch that read nothing outside unmarks it");
});
