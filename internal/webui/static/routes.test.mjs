import assert from "node:assert/strict";
import fs from "node:fs";
import test from "node:test";

const source = fs.readFileSync(new URL("routes.js", import.meta.url), "utf8");
const codec = await import("data:text/javascript;base64," + Buffer.from(source).toString("base64"));

test("review locations round-trip without interpreting filename punctuation", () => {
  for (const [hash, route] of [
    ["/findings", {panel: "findings"}],
    ["/findings?redFlags=example.com%2Fmod", {panel: "findings", redFlags: "example.com/mod"}],
    ["/vendor", {panel: "files"}],
    ["/modules", {panel: "modules"}],
    ["/agents", {panel: "agents"}],
    ["/modules/github.com/jackc/pgx/v5", {panel: "module", path: "github.com/jackc/pgx/v5"}],
    ["/vendor/example.org/%C3%A9%20%2B%23%3F%25.go", {panel: "file", path: "example.org/é +#?%.go"}],
    ["/vendor/example.org/%252F.go?view=diff", {panel: "file", path: "example.org/%2F.go", view: "diff"}],
    ["/vendor/dir/a%5Cb.go?view=full", {panel: "file", path: "dir/a\\b.go", view: "full"}]
  ]) {
    assert.equal(codec.routePath(route), hash);
    assert.deepEqual({...codec.parseRoute(hash)}, route);
  }
  assert.deepEqual({...codec.parseRoute("")}, {panel: "modules"});
  assert.equal(codec.parseRoute("#"), null);
});

test("run links distinguish a project-wide handoff from an explicit filter", () => {
  const run = "913bf04c-7332-4158-a7f3-a40e3da83c0a";
  for (const [hash, route] of [
    ["/agents/" + run, {panel: "agents", run}],
    ["/findings?from=" + run, {panel: "findings", run}],
    ["/findings?from=" + run + "&note=n2", {panel: "findings", run, note: "n2"}],
    ["/findings?run=" + run, {panel: "findings", run, filtered: true}]
  ]) {
    assert.equal(codec.routePath(route), hash);
    assert.deepEqual({...codec.parseRoute(hash)}, route);
  }
  for (const hash of ["/agents/stale", "/findings?run=unknown", "/findings?from=" + run + "&run=" + run]) {
    assert.equal(codec.parseRoute(hash), null);
  }
});

test("invalid routes cannot name another view or path", () => {
  for (const hash of [
    null, undefined, "files", "#files", "/findings/", "/findings?view=full", "/vendor/", "/modules/",
    "/vendor//dir", "/vendor/a/", "/vendor/../a", "/vendor/%2E", "/vendor/a%2Fb", "/vendor/a#b",
    "/vendor/a?view=other", "/vendor/a?view=diff&view=full", "/vendor/a?foo=1", "/vendor/a?",
    "/modules/example.org?view=full", "/vendor/%", "/vendor/%C0%AF", "/vendor/%00", "/vendor/%0A"
  ]) assert.equal(codec.parseRoute(hash), null, String(hash));
  for (const route of [
    undefined, {panel: "unknown"}, {panel: "files", path: "a"}, {panel: "findings", view: "diff"},
    {panel: "module", path: "example.org", view: "full"}, {panel: "file"}, {panel: "file", path: "/a"},
    {panel: "file", path: "\uD800"}, {panel: "file", path: "a.go", view: "source"}
  ]) assert.equal(codec.routePath(route), null, JSON.stringify(route));
});

test("file links round-trip a saved note or an exact base or working line", () => {
  const file = {panel: "file", path: "example.org/a#b.go"};
  const prefix = "/vendor/example.org/a%23b.go?view=";
  for (const [suffix, target] of [
    ["diff&line=base-184", {view: "diff", line: 184, old: true}],
    ["full&line=working-187", {view: "full", line: 187}],
    ["diff&note=AI_n-1", {view: "diff", note: "AI_n-1"}],
    ["full&note=" + "a".repeat(64), {view: "full", note: "a".repeat(64)}]
  ]) {
    const route = {...file, ...target};
    assert.equal(codec.routePath(route), prefix + suffix);
    assert.deepEqual({...codec.parseRoute(prefix + suffix)}, route);
  }
  assert.equal(codec.routePath({...file, view: "diff", line: 1, old: false}), prefix + "diff&line=working-1");
});

test("file links reject malformed, ambiguous and out-of-scope targets", () => {
  const prefix = "/vendor/a.go?view=diff&";
  for (const query of [
    "note=", "note=with%20space", "note=n/1", "note=" + "a".repeat(65), "note=n1&note=n2",
    "note=n1&line=base-1", "line=working-1&note=n1", "line=base-1&line=working-2",
    "line=184", "line=other-2", "line=base--1", "line=working-0", "line=working-01",
    "line=base-1.5", "line=base-9007199254740992"
  ]) assert.equal(codec.parseRoute(prefix + query), null, query);
  for (const hash of ["/findings?note=n1", "/vendor/a.go?note=n1", "/modules/a?view=diff&note=n1"]) {
    assert.equal(codec.parseRoute(hash), null, hash);
  }
  for (const fields of [
    {note: ""}, {note: 1}, {note: "a".repeat(65)}, {note: "n1", line: 1}, {note: "n1", old: true},
    {line: "1"}, {line: 0}, {line: 1.5}, {line: Number.MAX_SAFE_INTEGER + 1}, {line: 1, old: "false"},
    {old: false}, {note: "n1", view: undefined}, {note: "n1", panel: "module"}, {line: 1, panel: "files"}
  ]) {
    assert.equal(codec.routePath({panel: "file", path: "a.go", view: "diff", ...fields}), null, JSON.stringify(fields));
  }
});
