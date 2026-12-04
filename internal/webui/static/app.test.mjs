import {randomUUID} from "node:crypto";
import test from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import vm from "node:vm";
import {fileURLToPath} from "node:url";

const dir = path.dirname(fileURLToPath(import.meta.url));
const appSource = fs.readFileSync(path.join(dir, "app.js"), "utf8");
const routeSource = fs.readFileSync(path.join(dir, "routes.js"), "utf8");
const indexHTML = fs.readFileSync(path.join(dir, "index.html"), "utf8");

class FakeClassList {
  constructor(el) {
    this.el = el;
    this.set = new Set();
  }
  _syncFrom(value) {
    this.set = new Set(String(value || "").split(/\s+/).filter(Boolean));
  }
  add(...names) {
    for (const n of names) if (n) this.set.add(n);
    this.el._className = [...this.set].join(" ");
  }
  remove(...names) {
    for (const n of names) this.set.delete(n);
    this.el._className = [...this.set].join(" ");
  }
  toggle(name, force) {
    const present = force === undefined ? !this.set.has(name) : Boolean(force);
    if (present) this.set.add(name);
    else this.set.delete(name);
    this.el._className = [...this.set].join(" ");
    return present;
  }
  contains(name) { return this.set.has(name); }
}

class FakeNode {
  constructor(tag, doc) {
    this.tagName = tag.toUpperCase();
    this.ownerDocument = doc;
    this.parentNode = null;
    this.children = [];
    this.childNodes = [];
    this.attributes = new Map();
    this.dataset = {};
    this.style = {
      setProperty() {}
    };
    this.listeners = new Map();
    this.classList = new FakeClassList(this);
    this._className = "";
    this._id = "";
    this.value = "";
    this.hidden = false;
    this.disabled = false;
    this.open = false;
    this.checked = false;
    this.scrollTop = 0;
  }
  get id() { return this._id; }
  set id(v) {
    if (this._id && this.ownerDocument._ids.get(this._id) === this) {
      this.ownerDocument._ids.delete(this._id);
    }
    this._id = String(v || "");
    if (this._id && this.isConnected) this.ownerDocument._ids.set(this._id, this);
  }
  get className() { return this._className; }
  set className(v) {
    this._className = String(v || "");
    this.classList._syncFrom(this._className);
  }
  get textContent() {
    return this.childNodes.map(c => typeof c === "string" ? c : c.textContent).join("");
  }
  set textContent(v) {
    this._disconnectChildren();
    this.children = [];
    this.childNodes = v == null || v === "" ? [] : [String(v)];
  }
  get childElementCount() { return this.children.length; }
  get isConnected() {
    let cur = this;
    while (cur) {
      if (cur === this.ownerDocument.body) return true;
      cur = cur.parentNode;
    }
    return false;
  }
  _registerTree(add) {
    if (this._id) {
      if (add) this.ownerDocument._ids.set(this._id, this);
      else if (this.ownerDocument._ids.get(this._id) === this) this.ownerDocument._ids.delete(this._id);
    }
    for (const c of this.children) c._registerTree(add);
  }
  _disconnectChildren() {
    for (const c of this.children) {
      c._registerTree(false);
      c.parentNode = null;
    }
  }
  _insertNodes(nodes, prepend = false) {
    const flat = [];
    for (const n of nodes) {
      if (n instanceof FakeFragment) {
        flat.push(...n.childNodes);
        n.children = [];
        n.childNodes = [];
      } else {
        flat.push(n);
      }
    }
    if (prepend) {
      for (let i = flat.length - 1; i >= 0; i--) {
        const item = flat[i];
        this.childNodes.unshift(item);
        if (item instanceof FakeNode) {
          if (item.parentNode) item.remove();
          item.parentNode = this;
          this.children.unshift(item);
          if (this.isConnected) item._registerTree(true);
        }
      }
      return;
    }
    for (const item of flat) {
      this.childNodes.push(item);
      if (item instanceof FakeNode) {
        if (item.parentNode) item.remove();
        item.parentNode = this;
        this.children.push(item);
        if (this.isConnected) item._registerTree(true);
      }
    }
  }
  append(...nodes) { this._insertNodes(nodes, false); }
  prepend(...nodes) { this._insertNodes(nodes, true); }
  after(node) {
    const p = this.parentNode;
    p.children.splice(p.children.indexOf(this) + 1, 0, node);
    p.childNodes.splice(p.childNodes.indexOf(this) + 1, 0, node);
    node.parentNode = p;
    if (p.isConnected) node._registerTree(true);
  }
  before(node) {
    node.remove();
    const p = this.parentNode;
    p.children.splice(p.children.indexOf(this), 0, node);
    p.childNodes.splice(p.childNodes.indexOf(this), 0, node);
    node.parentNode = p;
    if (p.isConnected) node._registerTree(true);
  }
  replaceChildren(...nodes) {
    this._disconnectChildren();
    this.children = [];
    this.childNodes = [];
    this.append(...nodes);
  }
  remove() {
    if (!this.parentNode) return;
    const p = this.parentNode;
    p.children = p.children.filter(c => c !== this);
    p.childNodes = p.childNodes.filter(c => c !== this);
    this._registerTree(false);
    this.parentNode = null;
  }
  replaceWith(next) {
    const p = this.parentNode;
    if (!p) return;
    const ci = p.children.indexOf(this);
    const ni = p.childNodes.indexOf(this);
    this._registerTree(false);
    this.parentNode = null;
    next.parentNode = p;
    if (ci >= 0) p.children[ci] = next;
    if (ni >= 0) p.childNodes[ni] = next;
    if (p.isConnected) next._registerTree(true);
  }
  setAttribute(k, v) {
    const val = String(v);
    this.attributes.set(k, val);
    if (k === "id") this.id = val;
    if (k === "class") this.className = val;
  }
  getAttribute(k) { return this.attributes.has(k) ? this.attributes.get(k) : null; }
  get href() {
    const href = this.getAttribute("href");
    return href === null ? "" : new URL(href, this.ownerDocument.baseURI).href;
  }
  set href(value) { this.setAttribute("href", value); }
  removeAttribute(k) { this.attributes.delete(k); }
  addEventListener(type, fn) {
    if (!this.listeners.has(type)) this.listeners.set(type, []);
    this.listeners.get(type).push(fn);
  }
  dispatchEvent(event) {
    event.target ??= this;
    event.currentTarget = this;
    event.preventDefault ??= () => { event.defaultPrevented = true; };
    for (const fn of this.listeners.get(event.type) || []) fn(event);
    if (event.type === "click" && typeof this.onclick === "function") this.onclick(event);
  }
  click() {
    if (this.disabled) return;
    this.dispatchEvent({type: "click", button: 0, detail: 1});
  }
  focus() { this.ownerDocument.activeElement = this; }
  scrollIntoView() { this.ownerDocument.scrolledElement = this; }
  getBoundingClientRect() { return {top: 0, bottom: 0, left: 0, right: 0, height: 0, width: 0}; }
  showModal() { this.open = true; }
  close() { this.open = false; }
  hidePopover() {}
  contains(node) {
    let cur = node;
    while (cur) {
      if (cur === this) return true;
      cur = cur.parentNode;
    }
    return false;
  }
  matches(selector) {
    return selector.split(",").some(part => matchesSimple(this, part.trim()));
  }
  closest(selector) {
    let cur = this;
    while (cur) {
      if (cur.matches(selector)) return cur;
      cur = cur.parentNode;
    }
    return null;
  }
  querySelectorAll(selector) {
    const out = [];
    const walk = el => {
      for (const child of el.children) {
        if (child.matches(selector)) out.push(child);
        walk(child);
      }
    };
    walk(this);
    return out;
  }
  querySelector(selector) { return this.querySelectorAll(selector)[0] || null; }
}

class FakeFragment {
  constructor() {
    this.children = [];
    this.childNodes = [];
  }
  append(...nodes) {
    for (const n of nodes) {
      this.childNodes.push(n);
      if (n instanceof FakeNode) this.children.push(n);
    }
  }
}

function matchesSimple(el, sel) {
  if (!sel) return false;
  const parts = sel.split(/\s+/);
  if (parts.length > 1) {
    if (!matchesAtom(el, parts[parts.length - 1])) return false;
    let cur = el.parentNode;
    let idx = parts.length - 2;
    while (cur && idx >= 0) {
      if (matchesAtom(cur, parts[idx])) idx--;
      cur = cur.parentNode;
    }
    return idx < 0;
  }
  return matchesAtom(el, sel);
}

function matchesAtom(el, atom) {
  let rest = atom;
  const notMatch = rest.match(/:not\(([^)]+)\)/);
  if (notMatch) {
    if (matchesAtom(el, notMatch[1])) return false;
    rest = rest.replace(notMatch[0], "");
  }
  if (rest.includes(":disabled")) {
    if (!el.disabled) return false;
    rest = rest.replace(":disabled", "");
  }
  const attrMatches = [...rest.matchAll(/\[([^=\]]+)(?:="([^"]*)")?\]/g)];
  for (const m of attrMatches) {
    const [, name, val] = m;
    if (name === "open" || name === "hidden") {
      if (!el[name]) return false;
    } else if (val === undefined) {
      if (el.getAttribute(name) === null) return false;
    } else if (el.getAttribute(name) !== val) {
      return false;
    }
    rest = rest.replace(m[0], "");
  }
  const tagMatch = rest.match(/^[a-zA-Z0-9-]+/);
  if (tagMatch && el.tagName !== tagMatch[0].toUpperCase()) return false;
  if (tagMatch) rest = rest.slice(tagMatch[0].length);
  for (const cls of rest.matchAll(/\.([a-zA-Z0-9_-]+)/g)) {
    if (!el.classList.contains(cls[1])) return false;
  }
  for (const idm of rest.matchAll(/#([a-zA-Z0-9_-]+)/g)) {
    if (el.id !== idm[1]) return false;
  }
  return true;
}

function pagePath(location) { return location.pathname + location.search; }

function browserHistory(initialURL, dispatch) {
  const entries = [{url: new URL(initialURL, "http://127.0.0.1:53601/example.org/app/modules"), state: null}];
  let index = 0;
  const current = () => entries[index];
  function write(state, url, replace) {
    const entry = {state: structuredClone(state), url: new URL(url ?? current().url, current().url)};
    assert.equal(entry.url.origin, current().url.origin);
    if (replace) entries[index] = entry;
    else entries.splice(++index, Infinity, entry);
  }
  function change(previous) {
    const {url, state} = current();
    dispatch("popstate", {type: "popstate", state: structuredClone(state)});
    if (previous.hash !== url.hash) {
      setImmediate(() => dispatch("hashchange", {type: "hashchange", oldURL: previous.href, newURL: url.href}));
    }
  }
  const history = {
    get state() { return structuredClone(current().state); },
    get length() { return entries.length; },
    pushState(state, title, url) { write(state, url, false); },
    replaceState(state, title, url) { write(state, url, true); },
    go(delta) {
      setImmediate(() => {
        const next = index + delta;
        if (next === index || !entries[next]) return;
        const previous = current().url;
        index = next;
        change(previous);
      });
    },
    back() { this.go(-1); },
    forward() { this.go(1); }
  };
  const location = {
    get href() { return current().url.href; },
    get origin() { return current().url.origin; },
    get pathname() { return current().url.pathname; },
    get search() { return current().url.search; },
    // Simulate arrival at another entry while asynchronous rendering is pending.
    visit(path) {
      const previous = current().url;
      const next = new URL(path, previous);
      if (next.href === previous.href) return;
      history.pushState(null, "", next);
      change(previous);
    }
  };
  return {location, history};
}

function createHarness(fetchImpl, readFlags = () => [], initialURL = "/example.org/app/findings", readJob = () => ({}), readLines = () => ({})) {
  const doc = {
    title: "",
    hidden: false,
    _ids: new Map(),
    listeners: new Map(),
    body: null,
    activeElement: null,
    documentElement: {clientWidth: 1200},
    createElement(tag) { return new FakeNode(tag, doc); },
    createDocumentFragment() { return new FakeFragment(); },
    getElementById(id) { return doc._ids.get(id) || null; },
    querySelector(sel) { return doc.body.querySelector(sel); },
    querySelectorAll(sel) { return doc.body.querySelectorAll(sel); },
    addEventListener(type, fn) {
      if (!doc.listeners.has(type)) doc.listeners.set(type, []);
      doc.listeners.get(type).push(fn);
    }
  };
  doc.body = new FakeNode("body", doc);
  doc.activeElement = doc.body;

  // Populate static element IDs declared in index.html.
  const idRegex = /<([a-z0-9-]+)[^>]*\bid="([^"]+)"[^>]*>/gi;
  for (const m of indexHTML.matchAll(idRegex)) {
    const node = doc.createElement(m[1]);
    node.id = m[2];
    const href = m[0].match(/\bhref="([^"]*)"/);
    if (href) node.setAttribute("href", href[1]);
    if (node.tagName === "DETAILS") node.open = /\sopen(?=[\s>])/.test(m[0]);
    doc.body.append(node);
  }

  const windowListeners = new Map();
  function dispatch(type, event) {
    for (const fn of windowListeners.get(type) || []) fn(event);
  }
  const {location, history} = browserHistory(initialURL, dispatch);
  Object.defineProperty(doc, "baseURI", {get: () => location.href});
  const intersections = new Map();
  class IntersectionObserver {
    constructor(callback) { this.callback = callback; }
    observe(target) { intersections.set(target, this); }
    disconnect() {
      for (const [target, observer] of intersections) {
        if (observer === this) intersections.delete(target);
      }
    }
  }
  function intersect(target, isIntersecting) {
    const observer = intersections.get(target);
    assert.ok(observer, "expected an observed element");
    observer.callback([{target, isIntersecting}], observer);
  }
  const resizes = new Map();
  class ResizeObserver {
    constructor(callback) { this.callback = callback; }
    observe(target) { resizes.set(target, this); }
    disconnect() {
      for (const [target, observer] of resizes) {
        if (observer === this) resizes.delete(target);
      }
    }
  }
  const sandbox = {
    document: doc,
    localStorage: {getItem: key => key === "vendorseal.access" ? JSON.stringify({project:"/example.org/app", token:"fixture-token", draftID:"fixture-run"}) : null},
    history, location, URL,
    IntersectionObserver, ResizeObserver,
    window: {
      history, location,
      IntersectionObserver,
      scrollX: 0,
      scrollY: 0,
      innerHeight: 800,
      scrollTo() {},
      matchMedia: () => ({matches: false}),
      addEventListener(type, fn) {
        if (!windowListeners.has(type)) windowListeners.set(type, []);
        windowListeners.get(type).push(fn);
      },
      dispatchEvent: dispatch
    },
    CSS: {supports: () => true},
    AbortController, Blob,
    Event: class { constructor(type) { this.type = type; } },
    TextDecoderStream,
    URLSearchParams,
    Map,
    Set,
    Promise,
    queueMicrotask,
    crypto: {randomUUID},
    setTimeout: (callback, ms) => setTimeout(callback, ms).unref(),
    clearTimeout,
    requestAnimationFrame: fn => fn(),
    getComputedStyle: () => ({paddingTop: "0", paddingBottom: "0", lineHeight: "20"}),
    fetch: async (path, opts) => {
      assert.ok(path.startsWith("/_vendorseal/api/"));
      assert.equal(opts.headers.Authorization, "Bearer fixture-token");
      const url = path.slice("/_vendorseal/".length);
      if (url === "api/module-lines") return jsonResponse(await readLines());
      if (url === "api/flags" && !opts.method) return jsonResponse({flags:await readFlags()});
      if (/^api\/ai-job(?:\?|$)/.test(url)) return jsonResponse(await readJob(url));
      return fetchImpl(url, opts);
    },
    console
  };
  vm.createContext(sandbox);
  vm.runInContext(routeSource, sandbox, {filename: path.join(dir, "routes.js")});
  for (const name of ["modules.js", "agents.js"]) vm.runInContext(fs.readFileSync(path.join(dir, name), "utf8"), sandbox, {filename: name});
  vm.runInContext(appSource, sandbox, {filename: path.join(dir, "app.js")});
  return {doc, sandbox, intersect, resize: target => resizes.get(target).callback()};
}

function jsonResponse(body, status = 200) {
  return {
    ok: status >= 200 && status < 300,
    status,
    async json() { return structuredClone(body); }
  };
}

test("reopening a launch link preserves the module draft after an invalid link", async () => {
  const values = new Map(), status = {}, listeners = new Map();
  let destination;
  const location = {hash:"#invalid", replace(path) { destination = path; }};
  const env = {
    location, window: {addEventListener: (type, fn) => listeners.set(type, fn)},
    history: {replaceState(_state, _title, path) { assert.equal(path, "/_open"); location.hash = ""; }},
    document: {getElementById: () => status}, crypto: {randomUUID},
    localStorage: {setItem: (k,v) => values.set(k,v), getItem: k => values.get(k)},
    fetch: async (path, opts) => {
      assert.equal(path, "/_vendorseal/open");
      assert.equal(location.hash, "");
      assert.equal(opts.method, "POST");
      return opts.headers.Authorization === "Bearer fresh" ? jsonResponse({project:"/example.org/app",token:"per-run"}) :
        jsonResponse({error:"Invalid link"}, 401);
    }
  };
  vm.runInNewContext(fs.readFileSync(path.join(dir, "open.js"), "utf8"), env);
  await flush();
  assert.match(status.textContent, /Invalid link/);
  assert.equal(values.size, 0);
  location.hash = "#fresh";
  listeners.get("hashchange")();
  await flush();
  assert.equal(destination, "/example.org/app/modules");
  const saved = values.get("vendorseal.access");
  assert.equal(JSON.parse(saved).token, "per-run");
  destination = null;
  location.hash = "#fresh";
  listeners.get("hashchange")();
  await flush();
  assert.equal(destination, "/example.org/app/modules");
  assert.equal(values.get("vendorseal.access"), saved);
});

function isNotesRead(url, opts) {
  return !opts?.method && (url === "api/notes" || url === "api/notes?summary=1");
}

async function flush() {
  for (let i = 0; i < 8; i++) await new Promise(r => setImmediate(r));
}

const baseReview = {
  project: "example.org/app",
  base: "HEAD",
  baseSource: "Checked-in files",
  workingSource: "From go.mod",
  capabilities: true,
  vulnerabilities: false,
  aiProviders: [
    {id: "codex", name: "Codex", auth: "API key"},
    {id: "claude", name: "Claude Code", unavailable: "not installed"}
  ],
  files: [
    {id: 0, path: "example.org/dep/file.go", module: "example.org/dep", status: "M", oldVersion: "v1.0.0", newVersion: "v1.1.0"},
    {id: 1, path: "example.org/dep/same.go", module: "example.org/dep", status: "=", oldVersion: "v1.1.0", newVersion: "v1.1.0"}
  ]
};

function navigationHarness(initialURL, files = baseReview.files) {
  const fileReads = [];
  const app = createHarness(async url => {
    if (url === "api/review" || url === "api/review?lines=1") return jsonResponse({...baseReview, capabilities: false, files});
    if (isNotesRead(url)) return jsonResponse({count: 0, notes: []});
    if (url.startsWith("api/file?id=")) {
      fileReads.push(url);
      return jsonResponse({patchID: "diff", sourceID: "source", source: ["added"], notes: [], rows: [{new: 1, text: "+added"}]});
    }
    throw new Error("unexpected fetch: " + url);
  }, () => [], initialURL);
  const get = id => app.doc.getElementById(id);
  const heading = () => get("view").querySelector("h1")?.textContent;
  const selectedMode = () => get("view").querySelector('.controls .switch [aria-pressed="true"]')?.textContent;
  return {...app.sandbox.window, get, heading, selectedMode, fileReads};
}

function authorButton(root, value) {
  return root.querySelectorAll(".switch").find(group => group.getAttribute("aria-label") === "Reviewer").querySelectorAll("button").find(b => b.value === value);
}

test("direct file links decode paths, restore the requested view on reload, and keep the project path", async () => {
  const files = [{...baseReview.files[0], path: "example.org/dep/f # % ? 巴.go"}];
  const route = "/example.org/app/files/example.org/dep/f%20%23%20%25%20%3F%20%E5%B7%B4.go";
  const file = navigationHarness(route, files);
  await flush();
  assert.equal(file.heading(), files[0].path);
  assert.equal(file.selectedMode(), "Diff");
  assert.equal(pagePath(file.location), route + "?view=diff");
  assert.equal(file.history.length, 1, "canonicalizing the initial URL replaces the current entry");
  file.get("view").querySelectorAll(".controls .switch button").find(b => b.textContent === "Full file").click();
  await flush();
  assert.equal(pagePath(file.location), route + "?view=full");
  assert.equal(pagePath(new URL(file.get("file-0").href)), pagePath(file.location));
  const skip = {type: "click", button: 0};
  file.get("skip-to-review").dispatchEvent(skip);
  assert.ok(skip.defaultPrevented);
  assert.equal(file.get("main").ownerDocument.activeElement, file.get("main"));
  assert.equal(pagePath(file.location), route + "?view=full");
  const reopened = navigationHarness(file.location.href, files);
  await flush();
  assert.equal(reopened.heading(), files[0].path);
  assert.equal(reopened.location.pathname, route);
  assert.equal(reopened.selectedMode(), "Full file");
  assert.deepEqual(reopened.fileReads, ["api/file?id=0"]);
  file.get("view").querySelectorAll(".controls .switch button").find(b => b.textContent === "Diff").click();
  await flush();
  assert.equal(pagePath(new URL(file.get("file-0").href)), route + "?view=diff");
  const unchanged = navigationHarness("http://127.0.0.1:53601/example.org/app/files/example.org/dep/same.go?view=diff");
  await flush();
  assert.equal(unchanged.location.pathname, "/example.org/app/files/example.org/dep/same.go");
  assert.equal(pagePath(unchanged.location), "/example.org/app/files/example.org/dep/same.go?view=full");
  assert.equal(unchanged.selectedMode(), "Full file");
  assert.equal(unchanged.get("all").getAttribute("aria-pressed"), "true");
});

test("reloading a Findings range and revisiting it with Forward scroll to the chosen note", async () => {
  const first = 184, last = 187;
  const notes = [true, false].map(old => ({id: old ? "before" : "after", version: "v1", file: 0,
    old, start: first, end: last, patchID: "diff", comment: old ? "Previous behavior" : "New behavior"}));
  const rows = [{text: "@@ -184,4 +184,4 @@"}];
  for (const n of notes) {
    for (let line = first; line <= last; line++) {
      rows.push(n.old ? {old: line, text: "-old()"} : {new: line, text: "+new()"});
    }
  }
  const load = url => createHarness(async endpoint => {
    if (endpoint === "api/review") return jsonResponse({...baseReview, capabilities: false});
    if (isNotesRead(endpoint)) return jsonResponse({count: notes.length, notes});
    if (endpoint === "api/file?id=0") return jsonResponse({patchID: "diff", source: [], rows, notes});
    throw new Error("unexpected fetch: " + endpoint);
  }, undefined, url);
  function checkTarget(doc, n) {
    assert.equal(doc.activeElement?.id, "note-" + n.id);
    assert.equal(doc.scrolledElement?.id, "note-" + n.id);
    assert.equal(doc.getElementById("view").querySelector('.controls .switch [aria-pressed="true"]').textContent, "Diff");
  }
  const {doc, sandbox} = load("/example.org/app/findings");
  await flush();
  for (const n of notes) {
    const link = doc.getElementById("note-actions-" + n.id).closest(".card").querySelector("a.jump");
    const address = link.href;
    link.click();
    await flush();
    assert.equal(sandbox.location.href, address);
    checkTarget(doc, n);
    const reopened = load(sandbox.location.href);
    await flush();
    checkTarget(reopened.doc, n);
    sandbox.history.back();
    await flush();
    assert.equal(pagePath(sandbox.location), "/example.org/app/findings");
    sandbox.history.forward();
    await flush();
    checkTarget(doc, n);
    doc.getElementById("findings-tab").click();
    await flush();
  }
});

test("missing and malformed bookmarks return to Findings without opening a different file", async () => {
  for (const hash of ["/example.org/app/files/example.org/dep/missing.go", "/example.org/app/modules/example.org/other", "/example.org/app/files/%ZZ"]) {
    const app = navigationHarness(hash);
    await flush();
    assert.equal(app.heading(), "Findings", hash);
    assert.equal(pagePath(app.location), "/example.org/app/findings", hash);
    assert.equal(app.history.length, 1, hash);
    assert.ok(app.get("warning").textContent, hash);
    assert.deepEqual(app.fileReads, [], hash);
  }
  const empty = navigationHarness("/example.org/app/files", []);
  await flush();
  assert.equal(pagePath(empty.location), "/example.org/app/files");
  assert.match(empty.get("view").textContent, /No dependency files/);
});

test("a link to a removed note keeps its file open and explains the missing target", async () => {
  const file = baseReview.files[0];
  const app = navigationHarness("/example.org/app/files/" + file.path + "?view=diff&note=gone");
  await flush();
  assert.equal(app.heading(), file.path);
  assert.equal(app.selectedMode(), "Diff");
  assert.match(app.get("warning").textContent, /note.*removed|note.*unavailable|note.*no longer/i);
});

test("a delayed capabilities report preserves a visible linked note's position and respects scrolling away", async () => {
  const file = baseReview.files[0];
  const note = {id: "late-scan", file: 0, patchID: "diff", start: 184, end: 187, comment: "Check this range."};
  for (const scrolledAway of [false, true]) {
    let finish;
    const {sandbox, doc} = createHarness(async url => {
      if (url === "api/review") return jsonResponse(baseReview);
      if (isNotesRead(url)) return jsonResponse({count: 1, notes: [note]});
      if (url === "api/file?id=0") return jsonResponse({patchID: "diff", capabilityPackage: file.module,
        notes: [note], source: [], rows: [{new: note.start, text: "+read()"}]});
      if (url === "api/capabilities?id=0&phase=working") return new Promise(resolve => { finish = resolve; });
      throw new Error("unexpected fetch: " + url);
    }, undefined, "/example.org/app/files/" + file.path + "?view=diff&note=" + note.id);
    sandbox.window.matchMedia = query => ({matches: query.includes("max-width")});
    const scroller = doc.scrollingElement = doc.documentElement;
    scroller.clientWidth = 390;
    scroller.clientHeight = sandbox.window.innerHeight;
    await flush();
    const anchor = doc.getElementById("note-" + note.id);
    assert.equal(doc.activeElement, anchor);
    const groups = doc.getElementById("file-capability-groups");
    // Model mobile WebKit: the panel occupies 215px once its results arrive.
    // The document is the scroll container and the browser applies no automatic correction.
    scroller.scrollTop = scrolledAway ? 1900 : 800;
    anchor.getBoundingClientRect = () => {
      const top = 1100 + (groups.childElementCount ? 215 : 0) - scroller.scrollTop;
      return {top, bottom: top + 60};
    };
    const before = anchor.getBoundingClientRect().top;
    finish(jsonResponse({capabilities: [{name: "FILES", type: "direct", locations: []}], gained: ["FILES"]}));
    await flush();
    assert.equal(groups.childElementCount, 1);
    if (scrolledAway) assert.equal(scroller.scrollTop, 1900);
    else assert.equal(anchor.getBoundingClientRect().top, before);
  }
});

test("a module link reveals its files when the current sidebar scope and search hide them", async () => {
  const module = "example.org/unchanged";
  const files = [baseReview.files[0], {...baseReview.files[1], module, path: module + "/same.go"}];
  const app = navigationHarness("/example.org/app/findings", files);
  await flush();
  const filter = app.get("filter");
  filter.value = "file.go";
  filter.dispatchEvent({type: "input"});
  app.location.visit("/example.org/app/modules/" + module);
  await flush();
  assert.equal(app.heading(), module);
  assert.equal(app.get("all").getAttribute("aria-pressed"), "true");
  assert.equal(filter.value, "");
  assert.ok(app.get("module-" + module).open);
});

test("the dependency sidebar opens files from Modules and Agents and keeps its filters across tabs", async () => {
  for (const route of ["/example.org/app/modules", "/example.org/app/agents"]) {
    const app = navigationHarness(route);
    await flush();
    assert.equal(app.get("sidebar").hidden, false);
    assert.ok(app.get("file-0"));
    app.get("all").click();
    await flush();
    const filter = app.get("filter");
    filter.value = "same.go";
    filter.dispatchEvent({type: "input"});
    const row = app.get("file-1");
    assert.ok(row);
    for (const tab of ["findings", "modules", "agents"]) {
      app.get(tab + "-tab").click();
      await flush();
      assert.equal(app.get("sidebar").hidden, false);
      assert.equal(app.get("all").getAttribute("aria-pressed"), "true");
      assert.equal(filter.value, "same.go");
      assert.equal(app.get("file-1"), row);
      assert.equal(app.get("file-0"), null);
    }
    row.click();
    await flush();
    assert.equal(pagePath(app.location), "/example.org/app/files/example.org/dep/same.go?view=full");
  }
});

test("tab, file and module navigation supports the address bar and real link gestures", async () => {
  const app = navigationHarness("");
  await flush();
  assert.equal(pagePath(app.location), "/example.org/app/modules");
  app.get("view").querySelector(".module-path").click();
  await flush();
  assert.equal(pagePath(app.location), "/example.org/app/modules/example.org/dep");
  assert.equal(app.heading(), "example.org/dep");
  const moduleLink = app.get("module-example.org/dep").querySelector("summary a");
  assert.equal(pagePath(new URL(moduleLink.href)), pagePath(app.location));
  assert.equal(moduleLink.tabIndex, -1, "the native details summary owns the keyboard stop");
  const row = app.get("file-0");
  assert.equal(row.tagName, "A");
  assert.equal(pagePath(new URL(row.href)).split("?")[0], "/example.org/app/files/example.org/dep/file.go");
  for (const mods of [{metaKey: true}, {ctrlKey: true}, {shiftKey: true}, {button: 1}]) {
    const event = {type: "click", button: 0, ...mods};
    row.dispatchEvent(event);
    await flush();
    assert.ok(!event.defaultPrevented);
    assert.equal(app.heading(), "example.org/dep");
    assert.equal(app.history.length, 2);
  }
  row.click();
  await flush();
  assert.equal(pagePath(app.location), "/example.org/app/files/example.org/dep/file.go?view=diff");
  app.history.back();
  await flush();
  assert.equal(app.heading(), "example.org/dep");
  app.history.forward();
  await flush();
  assert.equal(app.heading(), baseReview.files[0].path);
  app.get("findings-tab").click();
  await flush();
  assert.equal(app.heading(), "Findings");
  app.get("modules-tab").click();
  await flush();
  assert.equal(pagePath(app.location), "/example.org/app/modules");
});

test("canceling Back or Forward keeps the draft, original address and retryable history", async () => {
  const app = navigationHarness("/example.org/app/findings");
  const fileURL = "/example.org/app/files/example.org/dep/file.go?view=diff";
  await flush();
  app.get("file-0").click();
  await flush();
  async function edit() {
    app.get("view").querySelector(".codegrid").dispatchEvent({type: "click", target: app.get("line-working-1")});
    await flush();
    const comment = app.get("note-comment");
    comment.value = "Unsaved note";
    comment.dispatchEvent({type: "input"});
    return comment;
  }
  async function tryTwice(direction, destination) {
    const comment = await edit();
    const length = app.history.length;
    app.history[direction]();
    await flush();
    assert.ok(app.get("discard-draft").open);
    app.get("keep-editing").click();
    await flush();
    assert.equal(pagePath(app.location), fileURL);
    assert.equal(app.heading(), baseReview.files[0].path);
    assert.equal(app.get("note-comment"), comment);
    assert.equal(comment.value, "Unsaved note");
    assert.equal(app.history.length, length);
    app.history[direction]();
    await flush();
    assert.ok(app.get("discard-draft").open);
    app.get("confirm-discard").click();
    await flush();
    assert.equal(pagePath(app.location), destination);
    assert.equal(app.heading(), "Findings");
    assert.equal(app.get("note-comment"), null);
    assert.equal(app.history.length, length);
  }
  await tryTwice("back", "/example.org/app/findings");
  app.history.forward();
  await flush();
  app.get("findings-tab").click();
  await flush();
  app.history.back();
  await flush();
  await tryTwice("forward", "/example.org/app/findings");
});

test("a delayed file response cannot replace the last destination chosen in the address bar", async () => {
  let finishFirst;
  const detail = {source: ["ready"], notes: [], rows: [{new: 1, text: "+ready"}]};
  const files = [baseReview.files[0], {...baseReview.files[1], status: "M"}];
  const {doc, sandbox} = createHarness(async url => {
    if (url === "api/review") return jsonResponse({...baseReview, files, capabilities: false});
    if (isNotesRead(url)) return jsonResponse({count: 0, notes: []});
    if (url === "api/file?id=0") return new Promise(resolve => { finishFirst = resolve; });
    if (url === "api/file?id=1") return jsonResponse(detail);
    throw new Error("unexpected fetch: " + url);
  });
  await flush();
  sandbox.location.visit("/example.org/app/files/" + files[0].path);
  await flush();
  assert.equal(typeof finishFirst, "function");
  sandbox.location.visit("/example.org/app/files/" + files[1].path + "?view=full");
  await flush();
  finishFirst(jsonResponse(detail));
  await flush();
  assert.equal(pagePath(sandbox.location), "/example.org/app/files/" + files[1].path + "?view=full");
  const view = doc.getElementById("view");
  assert.equal(view.querySelector("h1").textContent, files[1].path);
  assert.equal(view.querySelector('.controls .switch [aria-pressed="true"]').textContent, "Full file");
});

test("repeated Back while confirming a draft restores the original entry or uses the final destination", async () => {
  const app = navigationHarness("/example.org/app/findings");
  await flush();
  app.get("module-example.org/dep").querySelector("summary").click();
  await flush();
  app.get("file-0").click();
  await flush();
  app.get("view").querySelector(".codegrid").dispatchEvent({type: "click", target: app.get("line-working-1")});
  await flush();
  const comment = app.get("note-comment");
  comment.value = "Keep this draft until I decide";
  comment.dispatchEvent({type: "input"});
  async function goBackTwice() {
    app.history.back();
    await flush();
    assert.ok(app.get("discard-draft").open);
    app.history.back();
    await flush();
    assert.equal(pagePath(app.location), "/example.org/app/findings");
    assert.ok(app.get("discard-draft").open);
  }
  await goBackTwice();
  app.get("keep-editing").click();
  await flush();
  assert.equal(pagePath(app.location), "/example.org/app/files/" + baseReview.files[0].path + "?view=diff");
  assert.equal(app.get("note-comment"), comment);
  assert.equal(app.history.length, 3);
  await goBackTwice();
  app.get("confirm-discard").click();
  await flush();
  assert.equal(pagePath(app.location), "/example.org/app/findings");
  assert.equal(app.heading(), "Findings");
  app.history.forward();
  await flush();
  assert.equal(app.heading(), baseReview.files[0].module);
});

test("Build details use the local review and only check for updates on request", async () => {
  const build = {version: "(devel)", revision: "aa32bf7", modified: true, goVersion: "go1.27.4", platform: "linux/arm64"};
  const updates = [];
  let finish;
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, build});
    if (isNotesRead(url, opts)) return jsonResponse({count: 0, notes: []});
    if (url === "api/updates") {
      updates.push(opts?.method);
      return new Promise(resolve => { finish = resolve; });
    }
    throw new Error("unexpected fetch: " + url);
  });
  await flush();
  const get = id => doc.getElementById(id);
  get("help-button").click();
  assert.equal(get("keyboard-shortcuts").open, true);
  const details = get("build-details");
  assert.equal(details.open, true);
  assert.equal(details.hidden, false);
  details.open = false;
  details.dispatchEvent({type: "toggle"});
  get("keyboard-shortcuts").close();
  get("help-button").click();
  assert.equal(details.open, false);
  details.open = true;
  details.dispatchEvent({type: "toggle"});
  await flush();
  assert.deepEqual(updates, []);
  assert.equal(get("build-version").textContent, "vendorseal (devel)");
  assert.match(get("build-revision").textContent, /aa32bf7.*modified/i);
  assert.equal(get("build-go-version").textContent, build.goVersion);
  assert.equal(get("build-platform").textContent, build.platform);

  const check = get("check-updates"), status = get("update-status"), link = get("github-releases");
  check.click();
  check.click();
  assert.deepEqual(updates, ["POST"]);
  finish(jsonResponse({status: "latest", version: "v1.10.0"}));
  await flush();
  assert.match(status.textContent, /latest published release.*v1\.10\.0/i);
  assert.equal(link.hidden, false);

  check.click();
  finish(jsonResponse({error: "GitHub is unavailable."}, 502));
  await flush();
  assert.match(status.textContent, /GitHub is unavailable/);
  assert.equal(check.textContent, "Try again");
  assert.equal(link.hidden, true);

  check.click();
  finish(jsonResponse({status: "none"}));
  await flush();
  assert.match(status.textContent, /no public release/i);
  assert.equal(link.hidden, true);
  assert.deepEqual(updates, ["POST", "POST", "POST"]);
});

test("update results distinguish a newer release from the currently installed one", async () => {
  let result = {status: "available", version: "v1.10.0"};
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, build: {
      version: "v1.9.0", goVersion: "go1.27.4", platform: "darwin/arm64"
    }});
    if (isNotesRead(url, opts)) return jsonResponse({count: 0, notes: []});
    if (url === "api/updates" && opts?.method === "POST") return jsonResponse(result);
    throw new Error("unexpected fetch: " + url);
  });
  await flush();
  const check = doc.getElementById("check-updates"), status = doc.getElementById("update-status");
  const link = doc.getElementById("github-releases");
  check.click();
  await flush();
  assert.match(status.textContent, /v1\.10\.0.*available/i);
  assert.equal(link.hidden, false);
  result = {status: "current", version: "v1.9.0"};
  check.click();
  await flush();
  assert.match(status.textContent, /latest release/i);
  assert.equal(link.hidden, true);
});

test("startup opens Findings and loads notes once while the vulnerability scan is pending", async () => {
  const requests = [];
  let finishScan, finishNotes;
  const {doc} = createHarness(async (url, opts) => {
    requests.push([opts?.method || "GET", url]);
    if (url === "api/ai-runs") return jsonResponse([]);
    if (url === "api/review") return jsonResponse({...baseReview, vulnerabilities: true, warning: "Notebook warning"});
    if (url === "api/vulnerabilities") return new Promise(resolve => { finishScan = resolve; });
    if (url === "api/notes") return new Promise(resolve => { finishNotes = resolve; });
    throw new Error("unexpected fetch: " + url);
  });
  await flush();
  assert.equal(doc.getElementById("findings-tab").getAttribute("aria-current"), "page");
  assert.equal(doc.getElementById("modules-tab").getAttribute("aria-current"), null);
  assert.equal(doc.getElementById("view").querySelector("h1").textContent, "Findings");
  assert.equal(doc.getElementById("notes-content").querySelector(".note-results").getAttribute("aria-busy"), "true");
  assert.equal(doc.getElementById("warning").textContent, "Notebook warning");
  assert.ok(doc.getElementById("file-0"));
  const note = {id: "n", file: 0, start: 2, end: 2, comment: "Check retries."};
  finishNotes(jsonResponse({notes: [note], count: 1, warning: "Notebook warning"}));
  await flush();
  assert.equal(doc.getElementById("findings-count").textContent, "1");
  assert.equal(doc.getElementById("notes-content").querySelector(".comment").textContent, note.comment);
  assert.match(doc.getElementById("view").textContent, /Checking the project/);
  finishScan(jsonResponse({findings: []}));
  await flush();
  assert.deepEqual(requests, [["GET", "api/review"], ["POST", "api/vulnerabilities"], ["GET", "api/ai-runs"], ["GET", "api/notes"]]);
});

test("Findings keeps the review banner hidden through failure, continuation and reconnect", async () => {
  const job = {id: randomUUID(), state: "failed", error: "Antigravity reported review status ERROR", added: 22};
  let disconnected = false;
  const {doc, sandbox} = createHarness(async url => {
    if (url === "api/review") return jsonResponse(baseReview);
    if (url === "api/ai-runs") return jsonResponse([]);
    if (isNotesRead(url)) return jsonResponse({notes: [], count: 0});
    throw new Error("unexpected fetch: " + url);
  }, undefined, "/example.org/app/findings", () => {
    if (disconnected) throw new Error("Disconnected");
    return {latest: job};
  });
  await flush();
  assert.equal(doc.getElementById("view").querySelector("h1").textContent, "Findings");
  const banner = doc.getElementById("job-status");
  assert.equal(banner.hidden, true);
  job.state = "running";
  await sandbox.refreshJobStatus();
  assert.equal(doc.getElementById("agents-state").hidden, false);
  assert.equal(banner.hidden, true);
  disconnected = true;
  await sandbox.refreshJobStatus();
  assert.equal(banner.hidden, true);
});

test("an initial Findings rendering error shows a retry that reopens the review", async () => {
  let attempts = 0;
  const {doc} = createHarness(async url => {
    if (url === "api/review") {
      const index = {...baseReview, capabilities: false};
      if (++attempts === 1) delete index.files;
      else index.files = index.files.map(f => ({...f, reviewed: true}));
      return jsonResponse(index);
    }
    if (isNotesRead(url)) return jsonResponse({count: 0, notes: []});
    throw new Error("unexpected fetch: " + url);
  });
  await flush();
  const view = doc.getElementById("view");
  assert.ok(view.querySelector('[role="alert"]'));
  assert.equal(view.getAttribute("aria-busy"), "false");
  const retry = view.querySelector("button");
  assert.equal(retry.textContent, "Try again");
  retry.click();
  await flush();
  assert.equal(attempts, 2);
  assert.equal(view.querySelector("h1").textContent, "Findings");
  assert.equal(doc.getElementById("review-file-0").checked, true);
  assert.match(doc.getElementById("review-progress").textContent, /1 of 1 changed file reviewed/);
});

test("the n shortcut opens Modules from Findings and mobile page arrows keep scrolling", async () => {
  const {doc, sandbox} = createHarness(async url => {
    if (url === "api/review") return jsonResponse({...baseReview, capabilities: false});
    if (isNotesRead(url)) return jsonResponse({count: 0, notes: []});
    throw new Error("unexpected fetch: " + url);
  });
  await flush();
  for (const handler of doc.listeners.get("keydown")) handler({key: "n", target: doc.body, preventDefault() {}});
  await flush();
  const heading = doc.getElementById("view").querySelector("h1");
  assert.equal(heading.textContent, "Modules");
  doc.getElementById("modules-tab").click();
  await flush();
  assert.equal(doc.getElementById("view").querySelector("h1"), heading);
  sandbox.window.matchMedia = () => ({matches: true});
  for (const key of ["ArrowDown", "ArrowUp"]) {
    const event = {key, target: doc.body, preventDefault() { this.defaultPrevented = true; }};
    for (const handler of doc.listeners.get("keydown")) handler(event);
    assert.ok(!event.defaultPrevented);
    assert.equal(doc.activeElement, doc.body);
  }
});

test("the file tree hides a generated modules.txt and Findings can still open it", async () => {
  const manifest = {id: 0, path: "modules.txt", module: "vendor", status: "M", generatedManifest: true};
  const files = [manifest, baseReview.files[1]];
  const note = {id: "n1", file: 0, start: 1, end: 1, comment: "Check replacement"};
  const {doc} = createHarness(async url => {
    if (url === "api/review") return jsonResponse({...baseReview, files, capabilities: false});
    if (url === "api/notes?summary=1" || url === "api/notes") return jsonResponse({count: 1, notes: [note]});
    if (url === "api/file?id=0") return jsonResponse({rows: [{new: 1, text: "+# dep"}], source: ["# dep"], notes: [note]});
    throw new Error("unexpected fetch: " + url);
  });
  await flush();
  const view = doc.getElementById("view");
  assert.equal(doc.getElementById("changed-count").textContent, "0");
  assert.equal(doc.getElementById("all-count").textContent, "1");
  const module = doc.getElementById("note-module");
  module.value = manifest.module;
  module.dispatchEvent({type: "change"});
  doc.getElementById("modules-tab").click();
  await flush();
  assert.equal(doc.getElementById("changed-count").textContent, "0");
  assert.equal(view.querySelectorAll(".module-path").length, 1);
  view.querySelectorAll(".switch button").find(b => b.value === "all").click();
  view.querySelector(".module-path").click();
  await flush();
  assert.equal(view.querySelector("h1").textContent, files[1].module);
  assert.equal(doc.getElementById("module-vendor"), null);
  doc.getElementById("findings-tab").click();
  await flush();
  assert.equal(doc.getElementById("note-module").value, module.value);
  assert.equal(view.querySelector(".review-heading button"), null);
  doc.getElementById("notes-content").querySelector(".file-path").click();
  await flush();
  assert.equal(view.querySelector("h1").textContent, "modules.txt");
  assert.equal(doc.getElementById("module-vendor"), null);
  assert.equal(doc.getElementById("review-current"), null);
});

test("review checkboxes track files independently of navigation, drafts, and the sidebar search", async () => {
  const files = [baseReview.files[0], {...baseReview.files[1], reviewed: true},
    {...baseReview.files[0], id: 2, path: "example.org/dep/added.go", status: "A", reviewed: true}];
  const writes = [];
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, files, capabilities: false});
    if (isNotesRead(url, opts)) return jsonResponse({count: 0, notes: []});
    if (url === "api/file?id=0") return jsonResponse({source: ["work"], rows: [{new: 1, text: "+work"}], notes: []});
    if (url === "api/reviewed" && opts?.method === "POST") {
      const body = JSON.parse(opts.body);
      writes.push(body);
      return jsonResponse({reviewed: body.reviewed});
    }
    throw new Error("unexpected fetch: " + url);
  });
  const get = id => doc.getElementById(id);
  async function toggle(id) {
    const checkbox = get(id);
    checkbox.checked = !checkbox.checked;
    checkbox.dispatchEvent({type: "change"});
    await flush();
  }
  await flush();
  assert.match(get("review-progress").textContent, /1 of 2 changed files reviewed/i);
  get("file-0").click();
  await flush();
  assert.deepEqual(writes, []);
  assert.equal(get("review-current").checked, false);
  assert.notEqual(get("review-current").tabIndex, -1);
  const grid = get("view").querySelector(".codegrid");
  grid.dispatchEvent({type: "click", target: get("line-working-1"), detail: 1});
  await flush();
  const editor = get("note-comment");
  editor.value = "Keep my draft";
  await toggle("review-file-2");
  assert.equal(get("view").querySelector("h1").textContent, files[0].path);
  assert.equal(get("note-comment"), editor);
  assert.equal(editor.value, "Keep my draft");
  assert.equal(get("review-current").checked, false);
  await toggle("review-current");
  assert.equal(get("review-file-0").checked, true);
  await toggle("review-file-0");
  assert.equal(get("review-current").checked, false);
  assert.deepEqual(writes, [{file: 2, reviewed: false}, {file: 0, reviewed: true}, {file: 0, reviewed: false}]);
  get("all").click();
  await flush();
  assert.equal(get("review-file-1").checked, true);
  assert.match(get("review-progress").textContent, /1 of 3 files reviewed/i);
  get("filter").value = "added.go";
  get("filter").dispatchEvent({type: "input"});
  assert.match(get("review-progress").textContent, /1 of 3 files reviewed/i);
  assert.equal(get("review-file-0"), null);
  assert.equal(get("review-file-2").checked, false);
});

test("the master review checkbox confirms scoped changes, including files hidden by search", async () => {
  const files = [baseReview.files[0], baseReview.files[1],
    {...baseReview.files[0], id:2, path:"example.org/dep/added.go", reviewed:true}];
  const writes = [];
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, files, capabilities:false});
    if (isNotesRead(url, opts)) return jsonResponse({count:0, notes:[]});
    if (url === "api/reviewed") {
      const body = JSON.parse(opts.body);
      writes.push(body);
      return jsonResponse({saved:body.files});
    }
    throw new Error(url);
  });
  const get = id => doc.getElementById(id);
  await flush();
  const master = get("review-scope");
  function toggle() {
    master.checked = !master.checked;
    master.dispatchEvent({type:"change"});
  }
  assert.equal(master.indeterminate, true);
  get("filter").value = "added.go";
  get("filter").dispatchEvent({type:"input"});
  toggle();
  assert.equal(get("review-scope-title").textContent, "Mark 1 changed file as reviewed?");
  assert.match(get("review-scope-description").textContent, /1 file hidden by the search/);
  get("cancel-review-scope").click();
  await flush();
  assert.equal(master.indeterminate, true);
  assert.deepEqual(writes, []);
  toggle();
  get("confirm-review-scope").click();
  await flush();
  assert.equal(master.checked, true);
  assert.equal(master.indeterminate, false);
  toggle();
  assert.equal(get("review-scope-title").textContent, "Mark 2 changed files as unreviewed?");
  get("confirm-review-scope").click();
  await flush();
  assert.equal(master.checked, false);
  assert.equal(get("review-file-2").checked, false);
  get("all").click();
  await flush();
  toggle();
  assert.equal(get("review-scope-title").textContent, "Mark 3 files as reviewed?");
  get("confirm-review-scope").click();
  await flush();
  assert.deepEqual(writes, [{files:[0],reviewed:true},{files:[0,2],reviewed:false},{files:[0,1,2],reviewed:true}]);
  assert.match(get("review-progress").textContent, /3 of 3 files reviewed/);
});

test("module review checkboxes update the whole scoped module immediately", async () => {
  const name = "example.org/dep", other = name + "/sub";
  const files = [baseReview.files[0], baseReview.files[1],
    {...baseReview.files[0], id:2, path:name+"/added.go", reviewed:true},
    {id:3, module:other, path:other+"/file.go", status:"M", reviewed:true}];
  const writes = [];
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, files, capabilities:false});
    if (isNotesRead(url, opts)) return jsonResponse({count:0, notes:[]});
    if (url === "api/reviewed") {
      const body = JSON.parse(opts.body);
      writes.push(body);
      return jsonResponse({saved:body.files});
    }
    throw new Error(url);
  });
  const get = id => doc.getElementById(id);
  const local = () => get("review-module-" + name);
  function toggle() {
    local().checked = !local().checked;
    local().dispatchEvent({type:"change"});
    assert.equal(get("review-scope-dialog").open, false);
  }
  await flush();
  assert.equal(local().indeterminate, true);
  assert.equal(get("review-module-" + other).checked, true);
  get("filter").value = "added.go";
  get("filter").dispatchEvent({type:"input"});
  assert.equal(local().indeterminate, true, "the only search match is already reviewed");
  const group = get("module-" + name);
  group.open = false;
  toggle();
  assert.equal(group.open, false);
  await flush();
  assert.equal(get("review-scope").checked, true);
  assert.equal(local().checked, true);
  get("all").click();
  await flush();
  assert.equal(local().indeterminate, true, "the unchanged file is unreviewed");
  toggle();
  await flush();
  toggle();
  await flush();
  assert.deepEqual(writes, [{files:[0],reviewed:true},{files:[1],reviewed:true},{files:[0,1,2],reviewed:false}]);
  assert.equal(local().checked, false);
  assert.equal(local().indeterminate, false);
  assert.equal(get("review-scope").indeterminate, true);
});

test("Space toggles the focused filename's review mark without opening the file", async () => {
  const writes = [];
  let settle;
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, capabilities: false});
    if (isNotesRead(url, opts)) return jsonResponse({count: 0, notes: []});
    if (url === "api/reviewed" && opts?.method === "POST") {
      writes.push(JSON.parse(opts.body));
      return new Promise(resolve => { settle = resolve; });
    }
    throw new Error("unexpected fetch: " + url);
  });
  await flush();
  const row = doc.getElementById("file-0");
  assert.equal(doc.getElementById("review-file-0").tabIndex, -1);
  assert.notEqual(row.tabIndex, -1);
  assert.equal(row.getAttribute("aria-description"), "Unreviewed");
  row.focus();
  function space(repeat = false) {
    const event = {type: "keydown", key: " ", repeat};
    row.dispatchEvent(event);
    assert.equal(event.defaultPrevented, true, "Space must suppress native button activation");
  }
  space();
  space(); // A second press while the first save is pending.
  assert.deepEqual(writes, [{file: 0, reviewed: true}]);
  settle(jsonResponse({reviewed: true}));
  await flush();
  space(true); // The key is still held after the first save finishes.
  assert.equal(writes.length, 1);
  assert.equal(doc.getElementById("review-file-0").checked, true);
  assert.equal(row.getAttribute("aria-description"), "Reviewed");
  space();
  assert.deepEqual(writes, [{file: 0, reviewed: true}, {file: 0, reviewed: false}]);
  settle(jsonResponse({reviewed: false}));
  await flush();
  assert.equal(doc.getElementById("review-file-0").checked, false);
  assert.equal(doc.getElementById("findings-tab").getAttribute("aria-current"), "page");
  assert.equal(doc.activeElement, row);
});

test("a pending review write stays with its file across view changes and can be retried after failure", async () => {
  let settle;
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, capabilities: false});
    if (isNotesRead(url, opts)) return jsonResponse({count: 0, notes: []});
    if (url === "api/file?id=0") return jsonResponse({source: ["work"], rows: [{new: 1, text: "+work"}], notes: []});
    if (url === "api/reviewed") return new Promise(resolve => { settle = resolve; });
    throw new Error("unexpected fetch: " + url);
  });
  const get = id => doc.getElementById(id);
  await flush();
  get("file-0").click();
  await flush();
  get("review-current").checked = true;
  get("review-current").dispatchEvent({type: "change"});
  const full = get("view").querySelectorAll("button").find(b => b.textContent === "Full file");
  full.click();
  await flush();
  settle(jsonResponse({error: "Could not save review progress."}, 500));
  await flush();
  assert.equal(get("review-current").checked, false);
  assert.equal(get("review-file-0").checked, false);
  assert.match(get("review-error").textContent, /could not save review progress/i);
  get("review-current").checked = true;
  get("review-current").dispatchEvent({type: "change"});
  settle(jsonResponse({reviewed: true}));
  await flush();
  assert.equal(get("review-current").checked, true);
  assert.equal(get("review-file-0").checked, true);
  assert.equal(get("review-error").hidden, true);
});

test("a stale file stops counting as reviewed without clearing another file's mark", async () => {
  const files = baseReview.files.map(f => ({...f, reviewed: true}));
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, files, capabilities: false});
    if (isNotesRead(url, opts)) return jsonResponse({count: 0, notes: []});
    if (url === "api/file?id=0") return jsonResponse({error: "File changed on disk. Reopen the review."}, 409);
    throw new Error("unexpected fetch: " + url);
  });
  const get = id => doc.getElementById(id);
  await flush();
  get("all").click();
  await flush();
  get("file-0").click();
  await flush();
  assert.equal(get("review-file-0").checked, false);
  assert.equal(get("review-file-0").disabled, true);
  assert.equal(get("review-file-1").checked, true);
  assert.match(get("review-progress").textContent, /1 of 2 files reviewed/);
});

test("line flags keep the exact side and anchor and leave the file's review mark alone", async () => {
  const mutations = [];
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, capabilities: false});
    if (isNotesRead(url, opts)) return jsonResponse({count: 0, notes: []});
    if (url === "api/file?id=0") return jsonResponse({patchID: "diff", sourceID: "source", notes: [], flags: [],
      source: ["context", "replacement", "outside"], rows: [{text: "@@ -1,2 +1,2 @@"},
        {old: 1, new: 1, text: " context"}, {old: 2, text: "-removed"}, {new: 2, text: "+replacement"}]});
    if (url === "api/flags" && opts?.method === "POST") {
      mutations.push(JSON.parse(opts.body));
      return jsonResponse({ok: true});
    }
    throw new Error("unexpected fetch: " + url);
  });
  const get = id => doc.getElementById(id);
  const flagAt = sideLine => get("line-" + sideLine).closest(".line").querySelector("button.line-flag");
  await flush();
  get("file-0").click();
  await flush();
  const grid = get("view").querySelector(".codegrid");
  assert.equal(grid.querySelectorAll("button.line-flag").length, 3, "the hunk header has no flag");
  assert.equal(flagAt("base-1"), flagAt("working-1"), "context rows have one pennant");
  assert.equal(flagAt("base-2").tabIndex, -1);
  flagAt("base-2").click();
  await flush();
  assert.equal(flagAt("base-2").getAttribute("aria-pressed"), "true");
  assert.equal(flagAt("working-2").getAttribute("aria-pressed"), "false");
  assert.equal(get("note-editor"), null);
  flagAt("base-2").click();
  await flush();
  assert.equal(flagAt("base-2").getAttribute("aria-pressed"), "false");
  grid.dispatchEvent({type: "click", target: get("line-working-2")});
  await flush();
  const form = get("note-editor");
  const primary = form.querySelector(".save");
  const setInput = (id, value) => {
    get(id).value = value;
    get(id).dispatchEvent({type: "input"});
  };
  assert.deepEqual(form.querySelectorAll("footer button").map(b => b.textContent), ["Flag line", "Cancel"]);
  setInput("note-comment", "Check this change.");
  assert.equal(primary.textContent, "Save note");
  setInput("note-range", "1-2");
  setInput("note-comment", "  ");
  assert.equal(primary.textContent, "Save note");
  assert.equal(primary.disabled, true);
  form.dispatchEvent({type: "submit"});
  assert.equal(mutations.length, 2);
  setInput("note-range", "2");
  assert.equal(primary.textContent, "Flag line");
  assert.equal(primary.disabled, false);
  assert.equal(get("note-comment").required, false);
  form.dispatchEvent({type: "submit"});
  await flush();
  assert.equal(get("note-editor"), null);
  assert.equal(flagAt("working-2").getAttribute("aria-pressed"), "true");
  grid.dispatchEvent({type: "click", target: get("line-working-2")});
  await flush();
  assert.equal(get("note-editor").querySelector(".save").textContent, "Remove flag");
  get("note-editor").dispatchEvent({type: "submit"});
  await flush();
  assert.equal(flagAt("working-2").getAttribute("aria-pressed"), "false");
  get("view").querySelectorAll("button").find(b => b.textContent === "Full file").click();
  await flush();
  flagAt("working-3").click();
  await flush();
  assert.equal(flagAt("working-3").getAttribute("aria-pressed"), "true");
  assert.equal(get("review-current").checked, false);
  assert.deepEqual(mutations, [
    {file: 0, old: true, line: 2, patchID: "diff", flagged: true},
    {file: 0, old: true, line: 2, patchID: "diff", flagged: false},
    {file: 0, old: false, line: 2, patchID: "diff", flagged: true},
    {file: 0, old: false, line: 2, patchID: "diff", flagged: false},
    {file: 0, old: false, line: 3, sourceID: "source", flagged: true}
  ]);
});

test("Findings interleaves notes and follow-up flags under a single heading for each file", async () => {
  const flags = [
    {file: 1, line: 9, old: false, sourceID: "full", excerpt: ""},
    {file: 0, line: 10, old: false, patchID: "diff", excerpt: "},", context: "Format: format,"},
    {file: 0, line: 5, old: false, sourceID: "full", excerpt: "return"},
    {file: 0, line: 10, old: true, patchID: "diff", excerpt: "oldValue"},
  ];
  const note = {id: "n", file: 0, start: 7, end: 9, comment: "Check this path.", createdAt: "2026-12-07T08:30:00Z"};
  const atFlag = {id: "same-line", file: 0, start: 10, end: 10, comment: "Already reviewed."};
  const previous = {...atFlag, patchID: "previous", path: baseReview.files[0].path, comment: "Earlier review."};
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse(baseReview);
    if (isNotesRead(url, opts)) return jsonResponse({count: 2, notes: [note, atFlag], otherDiffNotes: [previous]});
    throw new Error("unexpected fetch: " + url);
  }, () => flags);
  await flush();
  const list = doc.getElementById("notes-content").querySelector(".note-list");
  assert.ok(list.closest('section[aria-labelledby="notes-heading"]'));
  const order = list.querySelectorAll(".file-path, .flag-jump, .comment").map(el => el.textContent);
  assert.deepEqual(order, [
    baseReview.files[0].path, "Line 5", note.comment, "Base line 10", "Line 10", atFlag.comment,
    baseReview.files[1].path, "Line 9"
  ]);
  const excerpt = list.querySelectorAll(".flag-excerpt")[2];
  assert.deepEqual(excerpt.querySelectorAll("code").map(c => c.textContent), ["Format: format,", "},"]);
  assert.equal(list.querySelector(".blank-line").textContent, "Blank line");
  assert.equal(list.querySelector(".empty"), null);
  const history = doc.querySelector(".other-diff-notes");
  history.open = true;
  history.dispatchEvent({type: "toggle"});
  assert.equal(history.querySelector(".comment").textContent, previous.comment);
  assert.equal(history.querySelector(".follow-up-flag"), null);
});

test("Findings filters flags by file, module and status while counting notes separately", async () => {
  const mod = "example.org/flags";
  const files = [...baseReview.files, {...baseReview.files[0], id: 2, module: mod, path: mod + "/flags.go"}];
  const flags = files.map(f => ({file: f.id, line: 1, patchID: "diff", excerpt: f.path}));
  const note = {id: "n", file: 0, start: 1, end: 1, tool: "codex", comment: "Review this call."};
  let finishFlags, delayFlags = false;
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, files, capabilities: false});
    if (isNotesRead(url, opts)) return jsonResponse({count: 1, notes: [note]});
    if (url === "api/file?id=0") return jsonResponse({patchID: "diff", rows: [{new: 1, text: "+a"}],
      source: ["a"], notes: [note], flags: [flags[0]]});
    throw new Error("unexpected fetch: " + url);
  }, () => delayFlags ? new Promise(resolve => { finishFlags = resolve; }) : flags);
  const get = id => doc.getElementById(id);
  const paths = () => get("view").querySelectorAll(".flag-jump").filter(b => !b.closest("[hidden]"))
    .map(b => b.getAttribute("aria-label"));
  const path = f => "Working line 1 in " + f.path;
  const setModule = name => {
    const module = get("note-module");
    module.value = name;
    module.dispatchEvent({type: "change"});
  };
  await flush();
  assert.deepEqual(paths(), files.map(path));
  assert.equal(get("flag-count").textContent, "3 flags");
  assert.equal(get("note-count").textContent, "1 open of 1 note");
  assert.equal(get("findings-count").textContent, "1");
  authorButton(get("view"), "ai").click();
  assert.deepEqual(paths(), []);
  assert.equal(get("note-count").textContent, "1 open of 1 note");
  authorButton(get("view"), "human").click();
  assert.deepEqual(paths(), files.map(path));
  assert.equal(get("note-count").textContent, "0 open of 1 note");
  const status = text => get("view").querySelectorAll(".switch button").find(b => b.textContent === text);
  status("Resolved").click();
  assert.deepEqual(paths(), []);
  status("All").click();
  assert.deepEqual(paths(), files.map(path));
  assert.deepEqual(get("note-module").querySelectorAll("option").map(o => o.textContent), [
    "All modules", files[0].module + " (1 note, 2 flags)", mod + " (1 flag)"
  ]);
  setModule(mod);
  assert.deepEqual(paths(), [path(files[2])]);
  assert.equal(get("flag-count").textContent, "1 of 3 flags");
  assert.equal(get("notes-content").querySelector(".note-list .empty"), null, "a flag-only module has a result");
  assert.equal(get("note-count").textContent, "0 of 1 note");
  get("file-0").click();
  await flush();
  delayFlags = true;
  get("findings-tab").click();
  await flush();
  finishFlags(flags);
  await flush();
  assert.equal(get("note-module").value, mod, "loading notes first preserves the flag-only module");
  assert.deepEqual(paths(), [path(files[2])]);
  get("note-scope").querySelectorAll("button").find(b => b.textContent === "This file").click();
  assert.deepEqual(paths(), [], "the file and module must both match");
  setModule("");
  assert.deepEqual(paths(), [path(files[0])]);
  assert.equal(get("findings-count").textContent, "1");
});

test("Findings keeps flags and notes available when the other request fails", async t => {
  for (const failed of ["flags", "notes"]) {
    await t.test(failed + " request fails", async () => {
      let rejectRequest;
      const pending = new Promise((_, reject) => { rejectRequest = reject; });
      const note = {id: "n", file: 0, start: 1, end: 1, comment: "Review this call."};
      const flag = {file: 0, line: 1, patchID: "diff", excerpt: "work()"};
      const {doc} = createHarness(async (url, opts) => {
        if (url === "api/review") return jsonResponse(baseReview);
        if (isNotesRead(url, opts)) return failed === "notes" ? pending : jsonResponse({count: 1, notes: [note]});
        throw new Error("unexpected fetch: " + url);
      }, () => failed === "flags" ? pending : [flag]);
      const view = doc.getElementById("view");
      const item = () => failed === "flags" ? view.querySelector(".comment") : view.querySelector(".flag-excerpt");
      const expected = failed === "flags" ? note.comment : flag.excerpt;
      await flush();
      assert.equal(item()?.textContent, expected, "the faster request renders immediately");
      rejectRequest(new Error(failed + " unavailable"));
      await flush();
      assert.match(view.querySelector('[role="alert"]').textContent, new RegExp(failed + " unavailable"));
      assert.equal(item()?.textContent, expected, "the other request's error leaves this item available");
    });
  }
});

test("Findings opens an off-hunk flag and can retry clearing it after its note is saved", async () => {
  const row = {position: 2123, old: 0, new: 2123, kind: "source", text: "return configPath"};
  const flag = {file: 0, line: row.new, old: false, sourceID: "contents", excerpt: row.text, row};
  const source = Array.from({length: 2300}, () => "");
  source[flag.line - 1] = flag.excerpt;
  let flagged = true, note, rejectSave = true, rejectClear = true;
  const writes = [];
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, capabilities: false});
    if (isNotesRead(url, opts)) return jsonResponse({count: note ? 1 : 0, notes: note ? [note] : []});
    if (url === "api/file?id=0") return jsonResponse({patchID: "diff", sourceID: "contents", source,
      rows: [{new: 1, text: "+"}], notes: note ? [note] : [], flags: flagged ? [flag] : []});
    if (url === "api/notes" && opts?.method === "POST") {
      const req = JSON.parse(opts.body);
      writes.push(["note", req]);
      if (rejectSave) return jsonResponse({error: "Could not save this note."}, 500);
      note = {id: "n1", version: "v1", file: 0, sourceID: "contents", start: flag.line, end: flag.line, comment: req.comment};
      return jsonResponse({ok: true});
    }
    if (url === "api/flags" && opts?.method === "POST") {
      const req = JSON.parse(opts.body);
      writes.push(["flag", req]);
      if (rejectClear) return jsonResponse({error: "Try again."}, 500);
      flagged = req.flagged;
      return jsonResponse({ok: true});
    }
    throw new Error("unexpected fetch: " + url);
  }, () => flagged ? [flag] : []);
  const get = id => doc.getElementById(id);
  const writeButton = () => get("notes-content").querySelectorAll("button").find(b => b.textContent === "Write note");
  await flush();
  assert.equal(get("notes-content").querySelector(".finding-code code").textContent, row.text);
  assert.equal(get("findings-count").textContent, "0");
  writeButton().click();
  await flush();
  assert.equal(get("view").querySelector(".codebox").getAttribute("aria-label"), "File contents");
  assert.equal(get("note-range").value, String(flag.line));
  assert.ok(get("line-working-" + flag.line));
  assert.equal(doc.activeElement, get("note-comment"));
  get("note-editor").querySelectorAll("button").find(b => b.textContent === "Cancel").click();
  await flush();
  get("findings-tab").click();
  await flush();
  assert.deepEqual(writes, []);
  writeButton().click();
  await flush();
  get("note-comment").value = "Confirm which configuration supplies this path.";
  get("note-comment").dispatchEvent({type: "input"});
  get("note-editor").dispatchEvent({type: "submit"});
  await flush();
  assert.match(get("note-editor").textContent, /Could not save this note/);
  assert.equal(flagged, true);
  rejectSave = false;
  get("note-editor").dispatchEvent({type: "submit"});
  await flush();
  assert.equal(flagged, true);
  assert.equal(get("note-editor"), null, "retrying cleanup must not submit the note again");
  assert.match(get("warning").textContent, /note saved.*flag/i);
  assert.deepEqual(writes.map(([type]) => type), ["note", "note", "flag"]);
  assert.deepEqual(writes.at(-1)[1], {file: 0, line: flag.line, old: false, sourceID: "contents", flagged: false});
  assert.equal(writes[1][1].sourceID, "contents");
  assert.equal(writes[1][1].range, String(flag.line));
  get("findings-tab").click();
  await flush();
  assert.equal(get("findings-count").textContent, "1");
  rejectClear = false;
  get("notes-content").querySelector(".dismiss-flag").click();
  await flush();
  assert.equal(flagged, false);
  assert.deepEqual(writes.map(([type]) => type), ["note", "note", "flag", "flag"]);
  assert.equal(writeButton(), undefined);
});

test("the Findings pennant dismisses only its saved anchor and can retry a failed write", async () => {
  const path = baseReview.files[0].path;
  const shared = {file: 0, line: 12, old: false};
  let flags = [{...shared, sourceID: "full", excerpt: "full anchor"}, {...shared, patchID: "diff", excerpt: "diff anchor"}];
  const writes = [];
  let finish;
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse(baseReview);
    if (isNotesRead(url, opts)) return jsonResponse({count: 0, notes: []});
    if (url === "api/flags" && opts?.method === "POST") {
      const request = JSON.parse(opts.body);
      writes.push(request);
      if (writes.length === 1) return new Promise(resolve => { finish = resolve; });
      flags = flags.filter(f => f.patchID !== request.patchID || f.sourceID !== request.sourceID);
      return jsonResponse({ok: true});
    }
    throw new Error("unexpected fetch: " + url);
  }, () => flags);
  const row = excerpt => doc.querySelectorAll(".follow-up-flag").find(el => el.querySelector(".flag-excerpt").textContent === excerpt);
  const pennant = excerpt => row(excerpt).querySelector("button.dismiss-flag");
  await flush();
  for (const [excerpt, mode] of [["full anchor", "Full file"], ["diff anchor", "Diff"]]) {
    const dismiss = pennant(excerpt);
    assert.equal(dismiss.getAttribute("aria-label"), "Dismiss flag on working line 12 in " + path + " (" + mode + ")");
    assert.match(dismiss.title, /Dismiss flag/);
    assert.equal(row(excerpt).querySelectorAll("button").some(b => b.textContent === "Remove flag"), false);
  }
  const diffRequest = {...shared, patchID: "diff", flagged: false};
  pennant("diff anchor").click();
  pennant("diff anchor").click();
  assert.deepEqual(writes, [diffRequest], "repeated activation sends one write");
  finish(jsonResponse({error: "Disk unavailable."}, 500));
  await flush();
  assert.match(row("diff anchor").querySelector('[role="alert"]').textContent, /Disk unavailable/);
  assert.equal(pennant("diff anchor").disabled, false);
  pennant("diff anchor").click();
  await flush();
  assert.equal(row("diff anchor"), undefined);
  assert.ok(pennant("full anchor"));
  pennant("full anchor").click();
  await flush();
  assert.deepEqual(writes, [diffRequest, diffRequest, {...shared, sourceID: "full", flagged: false}]);
  assert.equal(doc.querySelector(".follow-up-flag"), null);
  assert.equal(doc.getElementById("flag-count").hidden, true);
});

test("filtering during a flag dismissal keeps the visible controls pending and allows retry on failure", async () => {
  const row = {position: 5, hunk: 1, new: 45, kind: "add", text: "call()"};
  const flag = {file: 0, patchID: "diff", old: false, line: 45, excerpt: row.text, row};
  const request = {file: 0, patchID: "diff", old: false, line: 45, flagged: false};
  const writes = [];
  let finish, saved = true;
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, capabilities: false});
    if (isNotesRead(url, opts)) return jsonResponse({count: 0, notes: []});
    if (url === "api/flags" && opts?.method === "POST") {
      writes.push(JSON.parse(opts.body));
      if (writes.length === 1) return new Promise(resolve => { finish = resolve; });
      saved = false;
      return jsonResponse({ok: true});
    }
    throw new Error("unexpected fetch: " + url);
  }, () => saved ? [flag] : []);
  await flush();
  const list = doc.getElementById("notes-content").querySelector(".note-list");
  list.querySelector(".finding-code .dismiss-flag").click();
  authorButton(doc, "human").click();
  const flagRow = () => list.querySelector(".finding-code");
  const dismiss = () => flagRow().querySelector(".dismiss-flag");
  const write = () => flagRow().querySelector(".write-flag");
  assert.equal(flagRow().querySelector("code").textContent, row.text);
  assert.equal(dismiss().disabled, true, "the replacement row keeps the pending dismissal");
  assert.equal(write().disabled, true);
  dismiss().click();
  assert.deepEqual(writes, [request]);
  finish(jsonResponse({error: "Disk unavailable."}, 500));
  await flush();
  assert.match(flagRow().querySelector('[role="alert"]').textContent, /Disk unavailable/);
  assert.equal(dismiss().disabled, false);
  assert.equal(write().disabled, false);
  dismiss().click();
  await flush();
  assert.deepEqual(writes, [request, request]);
  assert.equal(flagRow(), null);
});

test("moving an ordinary draft away from its flagged line preserves the flag", async () => {
  const flag = {file: 0, old: false, line: 12, patchID: "diff", excerpt: "original"};
  const writes = [];
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, capabilities: false});
    if (isNotesRead(url, opts)) return jsonResponse({count: 0, notes: []});
    if (url === "api/file?id=0") return jsonResponse({patchID: "diff", notes: [], source: [], flags: [flag],
      rows: [{new: 12, text: "+original"}, {new: 13, text: "+next"}]});
    if (opts?.method === "POST") {
      writes.push([url, JSON.parse(opts.body)]);
      return jsonResponse({ok: true});
    }
    throw new Error("unexpected fetch: " + url);
  });
  const get = id => doc.getElementById(id);
  await flush();
  get("file-0").click();
  await flush();
  async function saveRange(value) {
    get("view").querySelector(".codegrid").dispatchEvent({type: "click", target: get("line-working-12")});
    await flush();
    get("note-range").value = value;
    get("note-range").dispatchEvent({type: "input"});
    get("note-comment").value = "Check range " + value;
    get("note-editor").dispatchEvent({type: "submit"});
    await flush();
  }
  await saveRange("13");
  assert.deepEqual(writes.map(([url]) => url), ["api/notes"]);
  await saveRange("12-13");
  assert.deepEqual(writes.map(([url]) => url), ["api/notes", "api/notes", "api/flags"]);
  assert.deepEqual(writes.at(-1)[1], {file: 0, old: false, line: 12, patchID: "diff", flagged: false});
});

test("Findings never opens a stale flag on the same line of another diff", async () => {
  const current = {file: 0, old: true, line: 1, patchID: "current", excerpt: "removed"};
  const {doc, sandbox} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, capabilities: false});
    if (isNotesRead(url, opts)) return jsonResponse({count: 0, notes: []});
    if (url === "api/file?id=0") return jsonResponse({patchID: "current", flags: [current], notes: [], source: [],
      rows: [{old: 1, text: "-removed"}]});
    throw new Error("unexpected fetch: " + url);
  }, () => [{...current, patchID: "earlier", excerpt: "earlier content"}]);
  const get = id => doc.getElementById(id);
  await flush();
  for (const selector of ["a.flag-jump", "button.write-flag"]) {
    const row = get("notes-content").querySelector(".follow-up-flag");
    assert.match(row.textContent, /earlier content/);
    row.querySelector(selector).click();
    await flush();
    assert.ok(get("line-base-1"));
    assert.equal(get("note-editor"), null);
    assert.match(get("warning").textContent, /flag is no longer available/i);
    assert.equal(pagePath(sandbox.location), "/example.org/app/files/" + baseReview.files[0].path + "?view=diff");
    get("findings-tab").click();
    await flush();
  }
});

test("returning to an interrupted file open loads its capabilities once", async () => {
  const file = baseReview.files[0];
  const detail = {capabilityPackage: file.module, rows: [{new: 1, text: "+read()"}], notes: [], source: ["read()"]};
  const cap = {name: "FILES", type: "direct", locations: [{path: file.path, line: 1, function: "read", end: 4}]};
  let firstFile, fileRequests = 0, scanRequests = 0;
  const {doc} = createHarness(async url => {
    if (url === "api/review") return jsonResponse(baseReview);
    if (url === "api/notes?summary=1" || url === "api/notes") return jsonResponse({count: 0, notes: []});
    if (url.startsWith("api/capabilities?module=")) return jsonResponse({capabilities: []});
    if (url === "api/file?id=0") {
      if (++fileRequests === 1) return new Promise(resolve => { firstFile = resolve; });
      return jsonResponse(detail);
    }
    if (url === "api/capabilities?id=0&phase=working") {
      scanRequests++;
      return jsonResponse({capabilities: [cap], gained: ["FILES"]});
    }
    throw new Error("unexpected fetch: " + url);
  });
  await flush();
  const view = doc.getElementById("view");
  doc.getElementById("file-0").click();
  await flush();
  doc.getElementById("findings-tab").click();
  await flush();
  firstFile(jsonResponse(detail));
  await flush();
  assert.equal(view.querySelector("h1").textContent, "Findings");
  assert.equal(scanRequests, 0);
  for (let revisit = 0; revisit < 2; revisit++) {
    doc.getElementById("file-0").click();
    await flush();
    assert.equal(view.querySelector(".cap-call")?.textContent, "read");
    assert.equal(view.querySelector("#file-capabilities summary small")?.textContent, "direct");
    assert.equal(scanRequests, 1);
    doc.getElementById("findings-tab").click();
    await flush();
  }
});

test("file scan errors and retry stay visible while the capability drawer is closed", async () => {
  const file = baseReview.files[0];
  const cap = {name: "FILES", type: "direct", locations: [{path: file.path, line: 1, function: "read", end: 4}]};
  let finish, attempts = 0;
  const methods = [];
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse(baseReview);
    if (isNotesRead(url, opts)) return jsonResponse({count: 0, notes: []});
    if (url.startsWith("api/capabilities?module=")) {
      assert.equal(opts.method, "POST");
      return jsonResponse({capabilities: []});
    }
    if (url === "api/file?id=0") return jsonResponse({capabilityPackage: file.module, rows: [{new: 1, text: "+read()"}], notes: [], source: ["read()"]});
    if (url === "api/capabilities?id=0&phase=working") {
      assert.equal(opts.method, "POST");
      if (++attempts === 1) return new Promise(resolve => { finish = resolve; });
      return jsonResponse({capabilities: [cap], comparisonPending: true, locationWarning: "Some call positions are ambiguous."});
    }
    if (url === "api/capabilities?id=0&phase=comparison") {
      methods.push(opts.method);
      return opts.method === "POST" ? jsonResponse({gained: ["FILES"]}) : jsonResponse({error: "base timed out"}, 504);
    }
    throw new Error("unexpected fetch: " + url);
  });
  await flush();
  doc.getElementById("file-0").click();
  await flush();
  const section = doc.getElementById("file-capabilities");
  assert.equal(section.hidden, false);
  assert.match(section.textContent, /Analyzing working-tree capabilities/);
  finish(jsonResponse({error: "working scan failed"}, 500));
  await flush();
  const status = section.querySelector('[role="status"]');
  assert.equal(section.hidden, false);
  assert.match(status.textContent, /working scan failed/);
  status.querySelector("button").click();
  await flush();
  assert.deepEqual(methods, ["GET"]);
  assert.equal(section.hidden, false);
  assert.match(status.textContent, /base timed out/);
  status.querySelector("button").click();
  await flush();
  assert.equal(attempts, 2);
  assert.deepEqual(methods, ["GET", "POST"]);
  assert.equal(status.textContent, "");
  assert.match(section.querySelector(".coverage").textContent, /positions are ambiguous/);
  assert.equal(doc.getElementById("view").querySelector(".cap-call").textContent, "read");
});

test("leaving a file cancels the capability request and returning resumes it", async () => {
  let release, signal, fileRequests = 0, plans = 0;
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, vulnerabilities: true});
    if (url === "api/notes" || url === "api/notes?summary=1") return jsonResponse({count: 0, notes: []});
    if (url === "api/vulnerabilities") {
      assert.equal(opts.method, "POST");
      return jsonResponse({findings: []});
    }
    if (url.startsWith("api/capabilities?module=")) return jsonResponse({capabilities: []});
    if (url === "api/file?id=0") return jsonResponse({capabilityPackage: "dep", source: ["read()"], rows: [{new: 1, text: "+read()"}], notes: []});
    if (url === "api/capabilities?id=0&phase=working") {
      if (++fileRequests === 1) {
        signal = opts.signal;
        return new Promise(resolve => { release = resolve; });
      }
      return jsonResponse({capabilities: []});
    }
    if (url.startsWith("api/ai-plan?")) {
      plans++;
      return jsonResponse({eligible: 1, total: 1, batches: 1, bytes: 42});
    }
    throw new Error("unexpected fetch: " + url);
  });
  await flush();
  doc.getElementById("file-0").click();
  await flush();
  doc.getElementById("findings-tab").click();
  await flush();
  assert.equal(signal.aborted, true);
  assert.match(doc.getElementById("view").textContent, /No known vulnerabilities/);
  doc.getElementById("agents-tab").click();
  await flush();
  release(jsonResponse({capabilities: []}));
  await flush();
  assert.equal(plans, 0, "an abandoned file scan should not plan a review");
  doc.getElementById("findings-tab").click();
  await flush();
  doc.getElementById("file-0").click();
  await flush();
  assert.equal(fileRequests, 2);
});

test("inline capabilities decorate working calls when a scan finishes without replacing the editor", async () => {
  const file = baseReview.files[0];
  const source = "read(); env(); read()";
  const read = {path: file.path, line: 1, function: "os.ReadFile", start: 0, end: 4, docURL: "https://pkg.go.dev/os#ReadFile"};
  const env = {path: file.path, line: 1, function: "pkg.env", start: 8, end: 11, docURL: "http://pkg.go.dev/os#Getenv",
    chainID: 37};
  const files = {name: "FILES", type: "direct", locations: [read, {...read, start: 15, end: 19}]};
  const state = {name: "READ_SYSTEM_STATE", type: "transitive", locations: [env]};
  let finish, compare, chainRequests = 0;
  const scan = new Promise(resolve => { finish = resolve; });
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse(baseReview);
    if (isNotesRead(url, opts)) return jsonResponse({count: 0, notes: []});
    if (url.startsWith("api/capabilities?module=")) return jsonResponse({capabilities: []});
    if (url === "api/capabilities?id=0&phase=working") return scan;
    if (url === "api/capabilities?id=0&phase=comparison") return new Promise(resolve => { compare = resolve; });
    if (url === "api/capability-chains") {
      chainRequests++;
      assert.deepEqual(JSON.parse(opts.body), [37]);
      return jsonResponse({37: [{function: "helper"}, {function: "lookup"}, {function: "os.Getenv", docURL: "https://pkg.go.dev/os#Getenv"}]});
    }
    if (url === "api/file?id=0") return jsonResponse({patchID: "p", capabilityPackage: file.module, compareURL: "https://example.org/compare",
      source:[source], rows: [{old: 0, new: 0, text: "@@ -1 +1 @@"}, {old: 1, new: 0, text: "-env()"}, {old: 0, new: 1, text: "+"+source}], notes: []});
    throw new Error("unexpected fetch: " + url);
  });
  await flush();
  doc.getElementById("file-0").click();
  await flush();
  // The fake DOM doesn't bubble pointer events. Dispatch the gutter click on its grid.
  const view = doc.getElementById("view");
  view.querySelector(".codegrid").dispatchEvent({type: "click", target: doc.getElementById("line-working-1"), detail: 1});
  await flush();
  const editor = doc.getElementById("note-comment");
  editor.value = "unsaved draft";
  finish(jsonResponse({capabilities: [files, state], comparisonPending: true}));
  await flush();
  const section = view.querySelector("#file-capabilities");
  assert.equal(section.hidden, false);
  assert.match(section.textContent, /Comparing with base/);
  assert.equal(view.querySelector(".cap-label"), null);
  compare(jsonResponse({gained: ["READ_SYSTEM_STATE"]}));
  await flush();
  assert.equal(doc.getElementById("note-comment"), editor);
  assert.equal(editor.value, "unsaved draft");
  assert.equal(doc.activeElement, editor);
  assert.equal(view.querySelector(".del").querySelector(".cap-label"), null);
  assert.equal(view.querySelector(".cap-label").textContent, "Read system state");
  assert.equal(view.querySelector(".cap-call").textContent, "env");
  assert.equal(view.querySelector(".cap-margin a"), null);
  assert.equal(view.querySelector(".file-actions a"), null);
  assert.equal(view.querySelector(".add .source-text").textContent, source);
  assert.equal(chainRequests, 0);
  view.querySelector(".cap-label").click();
  await flush();
  assert.equal(chainRequests, 1);
  const panel = view.querySelector(".cap-detail");
  assert.equal(panel.hidden, false);
  assert.equal(panel.querySelector(".cap-steps summary").textContent, "2 intermediate calls");
  const steps = panel.querySelector(".cap-steps");
  steps.open = true;
  steps.dispatchEvent({type: "toggle"});
  assert.deepEqual(steps.querySelectorAll("li").map(el => el.textContent), ["helper", "lookup"]);
  assert.equal(panel.querySelector(".symbol-doc").href, "https://pkg.go.dev/os#Getenv");
  panel.dispatchEvent({type: "keydown", key: "Escape"});
  assert.equal(panel.hidden, true);
  assert.equal(doc.activeElement, view.querySelector(".cap-label"));
  editor.value = "";
  view.querySelectorAll("button").find(b => b.textContent === "Full file").click();
  await flush();
  assert.equal(view.querySelector(".cap-label").textContent, "Files +1");
  assert.deepEqual(view.querySelectorAll(".cap-call").map(b => b.textContent), ["read", "env", "read"]);
  const entry = view.querySelector("#file-capabilities details");
  entry.open = true;
  entry.dispatchEvent({type: "toggle"});
  assert.equal(entry.querySelectorAll("li").length, 1);
  assert.equal(entry.querySelector("li button").textContent, "1");
  view.querySelector(".cap-call").click();
  assert.equal(view.querySelector(".cap-detail strong").textContent, "Files");
  assert.equal(view.querySelector(".cap-detail small").textContent, "direct");
  view.querySelector(".cap-label").click();
  assert.ok(view.querySelector(".cap-steps"));
  assert.equal(chainRequests, 1);
});

test("capability line links preserve the file view when the working line is visible", async () => {
  const file = baseReview.files[0];
  const locations = [2, 3, 4].map(line => ({path: file.path, line, function: "os.ReadFile"}));
  const {doc} = createHarness(async url => {
    if (url === "api/review") return jsonResponse(baseReview);
    if (isNotesRead(url)) return jsonResponse({count: 0, notes: []});
    if (url.startsWith("api/capabilities?module=")) return jsonResponse({capabilities: []});
    if (url === "api/file?id=0") return jsonResponse({
      capabilityPackage: file.module,
      capabilityReport: {gained: ["FILES"], capabilities: [{name: "FILES", type: "direct", locations}]},
      source: ["package dep", "readA()", "readB()", "readC()"], notes: [],
      rows: [{text: "@@ -2,3 +2,2 @@"}, {old: 2, text: "-before()"}, {old: 3, text: "-beforeMore()"},
        {new: 2, text: "+readA()"}, {old: 4, new: 3, text: " readB()"}]
    });
    throw new Error("unexpected fetch: " + url);
  });
  await flush();
  doc.getElementById("file-0").click();
  await flush();
  const view = doc.getElementById("view");
  async function jump(line, expectedMode) {
    if (doc.getElementById("file-capability-groups").hidden) {
      view.querySelector('button[aria-controls="file-capability-groups"]').click();
    }
    const group = doc.querySelector("#file-capabilities details");
    group.open = true;
    group.dispatchEvent({type: "toggle"});
    group.querySelectorAll("li button").find(b => b.textContent === String(line)).click();
    await flush();
    assert.equal(view.querySelector('.controls .switch button[aria-pressed="true"]').textContent, expectedMode);
    const row = doc.getElementById("line-working-" + line).closest(".line");
    assert.equal(doc.activeElement, row);
    assert.deepEqual(view.querySelectorAll("#reported-line"), [row]);
  }
  await jump(2, "Diff"); // Added line.
  await jump(3, "Diff"); // Unchanged context in the hunk.
  await jump(4, "Full file"); // Only the base side of the diff has a line numbered 4.
  await jump(2, "Full file"); // Already viewing the full file.
});

test("file evidence batches missing chains, shares pending requests, and retries failed expansions", async () => {
  const file = baseReview.files[0];
  const source = "one(); two()";
  const location = (start, name, chainID) => ({path: file.path, line: 1, start, end: start + 3, function: name, chainID});
  const direct = {name: "FILES", type: "direct", locations: [location(0, "one", 4)]};
  const calls = {name: "NETWORK", type: "transitive", locations: [location(7, "two", 7), location(7, "other", 9)]};
  let finish, compare;
  const requests = [];
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse(baseReview);
    if (isNotesRead(url, opts)) return jsonResponse({count: 0, notes: []});
    if (url.startsWith("api/capabilities?module=")) return jsonResponse({capabilities: []});
    if (url === "api/file?id=0") return jsonResponse({capabilityPackage: file.module, source: [source],
      rows: [{new: 1, text: "+" + source}], notes: [], capabilityReport: {capabilities: [direct, calls],
        comparisonPending: true, directChains: {4: [{function: "os.ReadFile"}]}}});
    if (url === "api/capabilities?id=0&phase=comparison") return new Promise(resolve => { compare = resolve; });
    if (url === "api/capability-chains") {
      requests.push(JSON.parse(opts.body));
      return new Promise(resolve => { finish = resolve; });
    }
    throw new Error("unexpected fetch: " + url);
  });
  await flush();
  doc.getElementById("file-0").click();
  await flush();
  const view = doc.getElementById("view");
  view.querySelectorAll("button").find(b => b.textContent === "Full file").click();
  await flush();
  const [directCall, transitiveCall] = view.querySelectorAll(".cap-call");
  const panel = view.querySelector(".cap-detail");
  directCall.click();
  assert.match(panel.textContent, /os.ReadFile/);
  assert.deepEqual(requests, []);
  transitiveCall.click();
  view.querySelector(".cap-label").click();
  assert.deepEqual(requests, [[7, 9]]);
  finish(jsonResponse({error: "temporarily unavailable"}, 503));
  await flush();
  assert.match(panel.textContent, /temporarily unavailable/);
  panel.querySelector("button").click();
  assert.equal(doc.activeElement, panel);
  directCall.click();
  finish(jsonResponse({7: [{function: "net.Dial"}], 9: [{function: "net.Listen"}]}));
  await flush();
  assert.doesNotMatch(panel.textContent, /net.Dial|net.Listen/);
  transitiveCall.click();
  assert.match(panel.textContent, /net.Dial/);
  assert.match(panel.textContent, /net.Listen/);
  assert.deepEqual(requests, [[7, 9], [7, 9]]);
  transitiveCall.focus();
  compare(jsonResponse({comparisonUnavailable: "baseline failed"}));
  await flush();
  assert.equal(doc.activeElement, transitiveCall);
  assert.equal(view.querySelector(".cap-detail"), panel);
  assert.equal(panel.hidden, false);
  assert.match(panel.textContent, /net.Dial/);
  view.querySelectorAll("button").find(b => b.textContent === "Diff").click();
  await flush();
  assert.equal(view.querySelector(".cap-call"), null);
  assert.match(view.querySelector("#file-capabilities").textContent, /Base comparison unavailable. baseline failed/);
});

test("single-file AI review sends model and capability hints and renders notes inline", async () => {
  const requests = [];
  const {doc} = createHarness(async (url, opts) => {
    requests.push({url, opts});
    if (url === "api/review") return jsonResponse(baseReview);
    if (url === "api/ai-models?provider=codex") return jsonResponse([{id: "gpt-5.4", name: "GPT-5.4"}]);
    if (isNotesRead(url, opts)) return jsonResponse({count: 0, notes: []});
    if (url.startsWith("api/capabilities?module=")) return jsonResponse({platform: "darwin/arm64", capabilities: [], newCapabilities: []});
    if (url === "api/file?id=0") {
      return jsonResponse({
        patchID: "patch-0",
        binary: false,
        capabilityPackage: "example.org/dep",
        capabilityReport: {
          platform: "darwin/arm64",
          capabilities: [{name: "NETWORK", type: "direct", locations: [{path: "example.org/dep/file.go", line: 2, function: "net.Dial"}]}],
          gained: ["NETWORK"]
        },
        rows: [
          {old: 0, new: 0, text: "@@ -1,2 +1,2 @@"},
          {old: 1, new: 1, text: " package dep"},
          {old: 2, new: 0, text: "-var x = 1"},
          {old: 0, new: 2, text: "+var x = <script>alert(1)</script>"}
        ],
        source: ["package dep", "var x = <script>alert(1)</script>"],
        notes: [],
        warning: ""
      });
    }
    if (url === "api/file?id=1") {
      return jsonResponse({patchID: "", binary: false, rows: [], source: ["package dep"], notes: [], warning: ""});
    }
    if (url === "api/ai-review") {
      const body = JSON.parse(opts.body);
      assert.equal(body.file, 0);
      assert.equal(body.patchID, "patch-0");
      assert.equal(body.provider, "codex");
      assert.equal(body.model, "gpt-5.4");
      assert.equal(body.capabilities, true);
      return jsonResponse({
        findings: 1,
        added: 1,
        model: "gpt-5.4-resolved",
        notes: [{
          id: "n1", version: "v1", file: 0, patchID: "patch-0",
          old: false, start: 2, end: 2,
          tool: "codex", model: "gpt-5.4-resolved",
          comment: "<b>Check untrusted input</b>",
          rawComment: "<b>Check untrusted input</b>"
        }]
      });
    }
    throw new Error("unexpected fetch: " + url);
  });
  await flush();

  // Open changed file 0.
  doc.getElementById("file-0").click();
  await flush();
  const aiButton = doc.getElementById("view").querySelector(".file-actions button");
  assert.ok(aiButton && aiButton.textContent === "AI review");
  aiButton.click();
  await flush();

  const section = doc.getElementById("ai-review");
  assert.equal(section.hidden, false);
  assert.equal(doc.getElementById("ai-disclosure").textContent, "");
  const model = section.querySelector('[aria-label="Model"]');
  assert.ok(model.querySelectorAll("option").some(o => o.value === "gpt-5.4"));
  model.value = "gpt-5.4";
  model.dispatchEvent({type: "change"});

  const runBtn = section.querySelectorAll("button").find(b => b.textContent === "Run review");
  runBtn.click();
  await flush();

  const noteEl = doc.getElementById("note-n1");
  assert.ok(noteEl, "AI finding should render inline immediately");
  assert.equal(noteEl.querySelector(".comment").textContent, "<b>Check untrusted input</b>");
  assert.match(section.querySelector('[role="status"]').textContent, /gpt-5\.4-resolved/);

  // Unchanged file 1 must not show an AI review button.
  doc.getElementById("all").click();
  await flush();
  doc.getElementById("file-1").click();
  await flush();
  const unchangedButtons = doc.getElementById("view").querySelectorAll(".file-actions button").map(b => b.textContent);
  assert.ok(!unchangedButtons.includes("AI review"));
});

test("reopening a file keeps AI capability hints from a scan completed during reload", async () => {
  const detail = {capabilityPackage: "dep", patchID: "p", source: ["x"], rows: [{new: 1, text: "+x"}], notes: []};
  let reload, scan, finishAI, loads = 0;
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse(baseReview);
    if (isNotesRead(url)) return jsonResponse({count: 0, notes: []});
    if (url.startsWith("api/capabilities?module=")) return jsonResponse({capabilities: []});
    if (url.startsWith("api/capabilities?id=0")) return new Promise(resolve => { scan = resolve; });
    if (url === "api/file?id=0") {
      if (++loads === 1) return jsonResponse(detail);
      return new Promise(resolve => { reload = resolve; });
    }
    if (url === "api/ai-review") {
      assert.equal(JSON.parse(opts.body).capabilities, true);
      return new Promise(resolve => { finishAI = resolve; });
    }
    if (url === "api/ai-job/cancel") {
      assert.match(JSON.parse(opts.body).id, /^[a-f0-9-]{36}$/);
      finishAI(jsonResponse({error: "context canceled"}, 409));
      return jsonResponse({});
    }
    throw new Error("unexpected fetch: " + url);
  });
  await flush();
  doc.getElementById("file-0").click();
  await flush();
  doc.getElementById("view").querySelector(".file-actions button").click();
  doc.getElementById("file-0").click();
  await flush();
  scan(jsonResponse({capabilities: [], gained: ["FILES"]}));
  await flush();
  reload(jsonResponse(detail));
  await flush();
  assert.equal(doc.getElementById("ai-disclosure").textContent, "");
  const ai = doc.getElementById("ai-review");
  ai.querySelectorAll("button").find(b => b.textContent === "Run review").click();
  ai.querySelectorAll("button").find(b => b.textContent === "Cancel review").click();

  await flush();
  assert.equal(ai.querySelector('[role="status"]').textContent, "Review canceled.");
});

test("reopening the same file while AI finishes keeps the saved findings", async () => {
  const file = {patchID: "p", source: ["package dep"], rows: [{new: 1, text: "+package dep"}], notes: []};
  let finishReview, finishReload, reads = 0;
  const {doc} = createHarness(async url => {
    if (url === "api/review") return jsonResponse({...baseReview, capabilities: false});
    if (isNotesRead(url)) return jsonResponse({count: file.notes.length, notes: file.notes});
    if (url === "api/file?id=0") {
      if (++reads === 2) return new Promise(resolve => { finishReload = resolve; });
      return jsonResponse(file);
    }
    if (url === "api/ai-review") return new Promise(resolve => { finishReview = resolve; });
    throw new Error("unexpected fetch: " + url);
  });
  await flush();
  doc.getElementById("file-0").click();
  await flush();
  doc.getElementById("view").querySelector(".file-actions button").click();
  const section = doc.getElementById("ai-review");
  section.querySelectorAll("button").find(b => b.textContent === "Run review").click();
  doc.getElementById("file-0").click();
  await flush();
  assert.equal(doc.getElementById("cancel-ai-review"), null);
  const stale = jsonResponse({...file, notes: []});
  file.notes.push({file: 0, id: "n1", patchID: "p", start: 1, end: 1, tool: "codex", comment: "Check input."});
  finishReview(jsonResponse({findings: 1, added: 1, notes: file.notes}));
  await flush();
  finishReload(stale);
  await flush();
  assert.ok(doc.getElementById("note-n1"));
  assert.match(section.querySelector('[role="status"]').textContent, /Review complete/);
});

test("a single-file AI response preserves concurrent note actions and the active draft", async t => {
  const note = id => ({id, patchID: "p", version: "v1", file: 0, start: 1, end: 1, comment: id});
  const notes = [note("resolved"), note("deleted")];
  for (const humanFirst of [true, false]) await t.test(humanFirst ? "notes return first" : "AI returns first", async () => {
    let finishAI;
    const mutations = [];
    const {doc} = createHarness(async (url, opts) => {
      if (url === "api/review") return jsonResponse({...baseReview, capabilities: false});
      if (isNotesRead(url, opts)) return jsonResponse({count: 2, notes});
      if (url === "api/file?id=0") return jsonResponse({patchID: "p", source: ["a","b"], rows: [{new: 1, text: "+a"}, {new: 2, text: "+b"}], notes});
      if (url === "api/ai-review") return new Promise(resolve => { finishAI = resolve; });
      if (url === "api/notes" && opts.method === "POST") return new Promise(resolve => mutations.push(resolve));
      throw new Error("unexpected fetch: " + url);
    });
    await flush();
    doc.getElementById("file-0").click();
    await flush();
    const view = doc.getElementById("view");
    view.querySelector(".file-actions button").click();
    doc.getElementById("ai-review").querySelectorAll("button").find(b => b.textContent === "Run review").click();
    doc.getElementById("note-resolved").querySelector(".resolve-note").click();
    doc.getElementById("note-deleted").querySelector('[role="menuitem"]').click();
    doc.getElementById("note-deleted").querySelector(".danger").click();
    const row = doc.getElementById("line-working-2");
    const grid = view.querySelector(".codegrid");
    grid.dispatchEvent({type: "click", target: row});
    await flush();
    const draft = doc.getElementById("note-comment");
    draft.value = "unsaved";
    draft.dispatchEvent({type: "input"});
    const finishNotes = () => {
      mutations[0](jsonResponse({...notes[0], version: "v2", resolved: true}));
      mutations[1](jsonResponse({ok: true}));
    };
    if (humanFirst) { finishNotes(); await flush(); }
    finishAI(jsonResponse({findings: 1, added: 1, notes: [...notes, {...note("new"), tool: "codex"}]}));
    await flush();
    if (!humanFirst) { finishNotes(); await flush(); }
    assert.ok(doc.getElementById("note-new"));
    assert.ok(doc.getElementById("note-resolved").querySelector(".note-status"));
    assert.equal(doc.getElementById("note-deleted"), null);
    assert.equal(doc.getElementById("note-comment"), draft);
    assert.equal(draft.value, "unsaved");
    assert.equal(doc.getElementById("line-working-2"), row);
    grid.dispatchEvent({type: "click", target: doc.getElementById("line-working-1")});
    await flush();
    assert.equal(doc.getElementById("note-comment"), draft);
    assert.equal(doc.getElementById("note-range").value, "1-2");
    view.querySelector(".editor .quiet").click();
    await flush();
    doc.getElementById("confirm-discard").click();
    await flush();
    assert.equal(doc.getElementById("note-comment"), null);
    assert.equal(doc.getElementById("line-working-2"), row);
    assert.ok(doc.getElementById("note-resolved").querySelector(".note-status"));
  });
});

test("AI cannot restore a note added and deleted during the same review", async () => {
  const human = {id: "late", version: "v1", file: 0, patchID: "p", start: 1, end: 1, comment: "Checked locally"};
  const finding = {...human, id: "finding", tool: "codex", comment: "Check bounds."};
  let notes = [], finishAI;
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, capabilities: false});
    if (isNotesRead(url, opts)) return jsonResponse({count: notes.length, notes});
    if (url === "api/file?id=0") return jsonResponse({patchID: "p", source: ["a"], rows: [{new: 1, text: "+a"}], notes});
    if (url === "api/ai-review") return new Promise(resolve => { finishAI = resolve; });
    if (url === "api/notes" && opts.method === "POST") {
      const {action, patchID, sourceID} = JSON.parse(opts.body);
      assert.ok(action === "add" || action === "delete");
      assert.equal(patchID, "p");
      assert.equal(sourceID, undefined);
      notes = action === "add" ? [human] : [];
      return jsonResponse({ok: true});
    }
    throw new Error("unexpected fetch: " + url);
  });
  await flush();
  doc.getElementById("file-0").click();
  await flush();
  const view = doc.getElementById("view");
  view.querySelector(".file-actions button").click();
  doc.getElementById("ai-review").querySelectorAll("button").find(b => b.textContent === "Run review").click();
  view.querySelector(".codegrid").dispatchEvent({type: "click", target: doc.getElementById("line-working-1")});
  await flush();
  doc.getElementById("note-comment").value = human.comment;
  doc.getElementById("note-editor").dispatchEvent({type: "submit"});
  await flush(); // Saving a note reopens the file while the review continues.
  doc.getElementById("note-late").querySelector('[role="menuitem"]').click();
  doc.getElementById("note-late").querySelector(".danger").click();
  await flush();
  assert.equal(doc.getElementById("note-late"), null);
  finishAI(jsonResponse({findings: 1, added: 1, notes: [human, finding]}));
  await flush();
  assert.ok(doc.getElementById("note-finding"));
  assert.equal(doc.getElementById("note-late"), null);
});

test("a completed AI review refreshes findings after a concurrent delete", async t => {
  const outcomes = ["review recreated it", "delete landed last", "file changed on disk", "left the file", "selected unavailable provider"];
  for (const outcome of outcomes) await t.test(outcome, async () => {
    const restored = outcome === "review recreated it";
    const finding = {id: "finding", file: 0, patchID: "p", version: "v1", start: 1, end: 1, tool: "codex", comment: "Bounds."};
    const next = {...finding, id: "another", comment: "Also new."};
    let finishReview, finishDelete, finishRefresh, refreshSignal;
    const {doc, sandbox} = createHarness(async (url, opts) => {
      if (url === "api/review") return jsonResponse({...baseReview, capabilities: false});
      if (url === "api/notes?summary=1") return jsonResponse({count: 1});
      if (url === "api/file?id=0") return jsonResponse({patchID: "p", source: ["a"], rows: [{new: 1, text: "+a"}], notes: [finding]});
      if (url === "api/ai-review") return new Promise(resolve => { finishReview = resolve; });
      if (url === "api/notes" && opts?.method === "POST") return new Promise(resolve => { finishDelete = resolve; });
      if (url === "api/file?id=0&notes=1") {
        refreshSignal = opts.signal;
        return new Promise(resolve => { finishRefresh = resolve; });
      }
      if (url === "api/notes") return jsonResponse({notes: [next], count: 1});
      throw new Error("unexpected fetch: " + url);
    });
    await flush();
    doc.getElementById("file-0").click();
    await flush();
    doc.getElementById("view").querySelector(".file-actions button").click();
    const section = doc.getElementById("ai-review");
    const run = section.querySelectorAll("button").find(b => b.textContent === "Run review");
    const stop = section.querySelectorAll("button").find(b => b.textContent === "Cancel review");
    const status = section.querySelector('[role="status"]');
    run.click();
    doc.getElementById("note-finding").querySelector('[role="menuitem"]').click();
    doc.getElementById("note-finding").querySelector(".danger").click();
    stop.focus(); // The reviewer can reach this control while a deletion is pending.
    const result = jsonResponse({findings: 2, added: restored ? 2 : 1, notes: [finding, next]});
    if (restored) {
      finishDelete(jsonResponse({ok: true}));
      await flush();
      finishReview(result);
    } else {
      finishReview(result);
      await flush();
      assert.equal(finishRefresh, undefined);
      assert.equal(stop.hidden, true);
      stop.click(); // A late click cannot cancel a completed review's refresh.
      finishDelete(jsonResponse({ok: true}));
    }
    await flush();
    assert.ok(finishRefresh);
    assert.equal(run.disabled, true);
    assert.equal(stop.hidden, true);
    assert.equal(doc.activeElement, status);
    assert.match(status.textContent, /Review complete.*Refreshing saved notes/);
    let warned = false;
    sandbox.window.dispatchEvent("beforeunload", {preventDefault() { warned = true; }});
    assert.equal(warned, false);
    const select = section.querySelector("select");
    const switched = outcome === "selected unavailable provider";
    if (switched) {
      assert.equal(select.disabled, false);
      select.value = "claude";
      select.dispatchEvent({type: "change"});
      doc.body.focus();
    }
    if (outcome === "left the file") {
      doc.getElementById("findings-tab").click();
      await flush();
      assert.equal(doc.getElementById("cancel-ai-review"), null);
      assert.equal(doc.getElementById("findings-tab").getAttribute("aria-current"), "page");
      assert.equal(refreshSignal.aborted, true);
    }
    if (outcome === "file changed on disk") finishRefresh(jsonResponse({error: "changed since opening the review"}, 409));
    else finishRefresh(jsonResponse({notes: restored ? [finding, next] : [next]}));
    await flush();
    if (outcome === "left the file") {
      assert.equal(doc.getElementById("note-another"), null);
      return;
    }
    assert.equal(run.disabled, switched);
    assert.ok(doc.activeElement === (switched ? section.querySelector("select") : run), "focus returns to an available review control");
    if (outcome === "file changed on disk") {
      assert.match(status.textContent, /1 new note.*changed on disk.*Reopen the review.*saved notes/);
      assert.equal(doc.getElementById("note-another"), null);
      return;
    }
    assert.equal(Boolean(doc.getElementById("note-finding")), restored);
    assert.ok(doc.getElementById("note-another"));
    assert.doesNotMatch(status.textContent, /Refreshing|Reopen/);
  });
});

test("leaving immediately after starting a file review preserves its request without warning", async () => {
  let finishReview;
  const {doc, sandbox} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse(baseReview);
    if (url === "api/notes?summary=1") return jsonResponse({count: 0});
    if (url === "api/notes") return jsonResponse({count: 0, notes: [], warning: ""});
    if (url.startsWith("api/capabilities")) return jsonResponse({platform: "darwin/arm64", capabilities: [], newCapabilities: []});
    if (url === "api/file?id=0") {
      return jsonResponse({
        patchID: "patch-0", sourceID: "source-0", binary: false,
        rows: [{old: 0, new: 0, text: "@@ -1 +1 @@"}, {old: 0, new: 1, text: "+added"}],
        source: ["added"], notes: [], warning: ""
      });
    }
    if (url === "api/ai-review") {
      assert.equal(opts.keepalive, true);
      assert.equal(opts.signal, undefined);
      return new Promise(resolve => { finishReview = resolve; });
    }
    throw new Error("unexpected fetch: " + url);
  });
  await flush();

  doc.getElementById("file-0").click();
  await flush();
  doc.getElementById("view").querySelector(".file-actions button").click();
  const runBtn = doc.getElementById("ai-review").querySelectorAll("button").find(b => b.textContent === "Run review");
  runBtn.click();
  await flush();

  doc.getElementById("findings-tab").click();
  await flush();
  assert.equal(doc.getElementById("findings-tab").getAttribute("aria-current"), "page");
  finishReview(jsonResponse({findings: 0, added: 0, notes: []}));
  await flush();
  let warned = false;
  sandbox.window.dispatchEvent("beforeunload", {preventDefault() { warned = true; }});
  assert.equal(warned, false);
});

test("comparing a module preserves its open working-tree group", async () => {
  const file = baseReview.files[0];
  const group = {name: "FILES", type: "direct", count: 1};
  const analyzed = [file.module, file.module + "/codec.go"];
  const skipped = {package: file.module + "/dep.go", reason: "No package directory at this path in the reviewed vendor tree."};
  let compare;
  const phases = [];
  const {doc} = createHarness(async url => {
    if (url === "api/review") return jsonResponse(baseReview);
    if (isNotesRead(url)) return jsonResponse({count: 0, notes: []});
    if (url.startsWith("api/capabilities?module=")) {
      const phase = new URLSearchParams(url.split("?")[1]).get("phase");
      phases.push(phase);
      if (phase === "working") return jsonResponse({capabilities: [group], analyzed, skipped: [skipped], comparisonPending: true});
      if (phase === "comparison") return new Promise(resolve => { compare = resolve; });
    }
    if (url.startsWith("api/capability-locations?")) return jsonResponse([{path: file.path, line: 2, function: "os.Open"}]);
    throw new Error("unexpected fetch: " + url);
  });
  await flush();
  doc.getElementById("module-example.org/dep").querySelector("summary").click();
  await flush();
  const section = doc.getElementById("view").querySelector(".module-capabilities");
  const all = section.querySelector(".module-all details");
  all.open = true;
  all.dispatchEvent({type: "toggle"});
  await flush();
  const link = all.querySelector("li button");
  link.focus();
  assert.match(section.textContent, /Comparing with base/);
  assert.equal(section.querySelector(".module-gains"), null);
  compare(jsonResponse({newCapabilities: [{...group, packages: [file.module]}]}));
  await flush();
  assert.deepEqual(phases, ["working", "comparison"]);
  assert.doesNotMatch(section.textContent, /Comparing with base/);
  assert.equal(doc.activeElement, link);
  assert.equal(section.querySelector(".module-all details"), all);
  assert.ok(all.open && !all.parentNode.hidden);
  section.querySelectorAll(".switch button").find(b => b.value === "new").click();
  assert.equal(section.querySelector(".module-gains").hidden, false);
  assert.match(section.querySelector(".module-gains summary").textContent, /1 call site$/);
  const coverage = section.querySelectorAll("details.coverage");
  assert.equal(coverage.length, 2);
  const disclosure = label => coverage.find(group => group.querySelector("summary").textContent.startsWith(label));
  assert.deepEqual(disclosure("Packages analyzed").querySelectorAll("li").map(row => row.textContent), analyzed);
  assert.equal(disclosure("Packages skipped").querySelector("li code").textContent, skipped.package);
  assert.equal(disclosure("Packages skipped").querySelector("li span").textContent, skipped.reason);
});

test("a module with no gains keeps its working evidence visible", async () => {
  let compare;
  const {doc} = createHarness(async url => {
    if (url === "api/review") return jsonResponse(baseReview);
    if (isNotesRead(url)) return jsonResponse({count: 0, notes: []});
    if (url.endsWith("&phase=working")) return jsonResponse({capabilities: [{name: "FILES", type: "direct", count: 0}], comparisonPending: true,
      locationWarnings: [{package: baseReview.files[0].module, reason: "Source positions are ambiguous."}]});
    if (url.endsWith("&phase=comparison")) return new Promise(resolve => { compare = resolve; });
    throw new Error("unexpected fetch: " + url);
  });
  await flush();
  doc.getElementById("module-example.org/dep").querySelector("summary").click();
  await flush();
  const section = doc.getElementById("view").querySelector(".module-capabilities");
  const group = section.querySelector(".module-all details");
  group.open = true;
  assert.equal(section.querySelector(".switch"), null);
  compare(jsonResponse({newCapabilities: []}));
  await flush();
  assert.equal(section.querySelector(".switch"), null);
  assert.ok(group.isConnected && group.open && !group.parentNode.hidden);
  assert.match(section.textContent, /found no new package capabilities/);
  assert.equal(section.querySelectorAll("details.coverage").length, 1);
  assert.match(section.querySelector("details.coverage").textContent, /Call sites unavailable.*ambiguous/);
});

test("module capability links choose a file view for the selected tab and working line", async () => {
  const file = baseReview.files[0];
  const group = {name: "FILES", type: "transitive", count: 3};
  const {doc} = createHarness(async url => {
    if (url === "api/review") return jsonResponse(baseReview);
    if (isNotesRead(url)) return jsonResponse({count: 0, notes: []});
    if (url.startsWith("api/capabilities?module=")) return jsonResponse({capabilities: [group], newCapabilities: [group]});
    if (url.startsWith("api/capability-locations?")) return jsonResponse([1, 2, 3].map(line => ({path: file.path, line})));
    if (url === "api/file?id=0") return jsonResponse({
      source: ["one()", "two()", "three()"], notes: [],
      rows: [{text: "@@ -1,3 +1,2 @@"}, {old: 1, text: "-removed()"}, {old: 2, new: 1, text: " one()"},
        {old: 3, text: "-before()"}, {new: 2, text: "+two()"}]
    });
    throw new Error("unexpected fetch: " + url);
  });
  await flush();
  doc.getElementById("module-example.org/dep").querySelector("summary").click();
  await flush();
  const view = doc.getElementById("view");
  async function jump(tab, line, expectedMode) {
    const section = view.querySelector(".module-capabilities");
    section.querySelectorAll(".switch button").find(b => b.value === tab).click();
    const entry = section.querySelector(tab === "new" ? ".module-gains details" : ".module-all details");
    entry.open = true;
    entry.dispatchEvent({type: "toggle"});
    await flush();
    entry.querySelectorAll("li button").find(b => b.textContent === file.path + ":" + line).click();
    await flush();
    assert.equal(view.querySelector('.controls .switch button[aria-pressed="true"]').textContent, expectedMode);
    const row = doc.getElementById("line-working-" + line).closest(".line");
    assert.equal(doc.activeElement, row);
    assert.equal(doc.getElementById("reported-line"), row);
    doc.getElementById("module-" + file.module).querySelector("summary").click();
    await flush();
  }
  await jump("new", 2, "Diff"); // Added working line.
  await jump("all", 2, "Full file");
  await jump("new", 1, "Diff"); // Context in the hunk.
  await jump("new", 3, "Full file"); // The diff only displays base line 3.
});

test("module groups load their own call sites on expansion and retry independently", async () => {
  const module = baseReview.files[0].module;
  const group = {name: "FILES", type: "direct", count: 2};
  const empty = {name: "RPC", type: "", count: 0};
  const sites = [
    {path: baseReview.files[0].path, line: 7, function: "os.Open", docURL: "https://pkg.go.dev/os#Open"},
    {path: baseReview.files[1].path, line: 3, function: "os.Stat"}
  ];
  const requests = [];
  let finish;
  const {doc} = createHarness(async url => {
    if (url === "api/review") return jsonResponse(baseReview);
    if (isNotesRead(url)) return jsonResponse({count: 0, notes: []});
    if (url.startsWith("api/capabilities?module=")) return jsonResponse({
      capabilities: [group, empty], newCapabilities: [{...group, count: 1, packages: [module]}]
    });
    if (url.startsWith("api/capability-locations?")) {
      const q = new URLSearchParams(url.split("?")[1]);
      assert.equal(q.get("module"), module);
      assert.equal(q.get("name"), "FILES");
      assert.equal(q.get("type"), "direct");
      requests.push(q.get("scope"));
      if (q.get("scope") === "new") return new Promise(resolve => { finish = resolve; });
      return jsonResponse(sites);
    }
    throw new Error("unexpected fetch: " + url);
  });
  await flush();
  doc.getElementById("module-example.org/dep").querySelector("summary").click();
  await flush();
  const view = doc.getElementById("view");
  const [gained, all, noSites] = view.querySelectorAll(".module-capabilities details");
  assert.match(gained.querySelector("summary").textContent, /1 call site$/);
  assert.match(all.querySelector("summary").textContent, /2 call sites$/);
  assert.deepEqual(requests, []);
  function toggle(entry, open) {
    entry.open = open;
    entry.dispatchEvent({type: "toggle"});
  }
  toggle(gained, true);
  assert.match(gained.textContent, /Gained by example.org/);
  toggle(gained, false);
  toggle(gained, true);
  assert.deepEqual(requests, ["new"]);
  view.querySelectorAll(".module-capabilities .switch button").find(b => b.value === "all").click();
  toggle(noSites, true);
  assert.match(noSites.textContent, /No source locations reported/);
  toggle(all, true);
  await flush();
  assert.equal(all.querySelectorAll("li").length, 2);
  assert.equal(all.querySelector(".symbol-doc").href, sites[0].docURL);
  finish(jsonResponse({error: "temporarily unavailable"}, 503));
  await flush();
  assert.equal(gained.querySelector('[role="alert"]').textContent, "temporarily unavailable");
  view.querySelectorAll(".module-capabilities .switch button").find(b => b.value === "new").click();
  gained.querySelector("button").click();
  finish(jsonResponse(sites.slice(1)));
  await flush();
  assert.equal(gained.querySelectorAll("li").length, 1);
  assert.equal(gained.querySelector("li button").textContent, baseReview.files[1].path + ":3");
  toggle(gained, false);
  toggle(gained, true);
  assert.deepEqual(requests, ["new", "all", "new"]);
});

test("the Modules overview pairs line changes and counts changed files", async () => {
  const files = [
    {module: "example.org/new", status: "A", newVersion: "v1"},
    {module: "example.org/gone", status: "D", oldVersion: "v2"},
    {module: "example.org/update", status: "M", oldVersion: "v3", newVersion: "v4"},
    {module: "example.org/same", status: "=", oldVersion: "v5", newVersion: "v5"}
  ].map((f, id) => ({...f, id, path: f.module + "/file.go"}));
  const {doc} = createHarness(async url => {
    if (url === "api/review?lines=1") return jsonResponse({...baseReview, files});
    if (isNotesRead(url)) return jsonResponse({count: 0, notes: []});
    throw new Error("unexpected fetch: " + url);
  }, undefined, "", undefined, () => Object.fromEntries(files.map(f => [f.module, {added: 3, deleted: 2}])));
  await flush();
  const view = doc.getElementById("view");
  assert.deepEqual(view.querySelectorAll("th").map(th => th.textContent), ["Module", "Version", "Dependency", "Files", "Changes"]);
  const rows = () => view.querySelectorAll("tbody tr").map(row => row.querySelectorAll("td").map(td => td.textContent));
  assert.deepEqual(rows(), [
    ["example.org/gone", "v2 (removed)", "—", "1", "+3", "−2"], ["example.org/new", "v1 (new)", "—", "1", "+3", "−2"],
    ["example.org/update", "v3 → v4", "—", "1", "+3", "−2"]
  ]);
  view.querySelectorAll(".switch button").find(b => b.value === "all").click();
  const filter = doc.getElementById("module-filter");
  filter.value = "same";
  filter.dispatchEvent({type: "input"});
  assert.deepEqual(rows(), [["example.org/same", "v5", "—", "0", "0", "0"]]);
});

test("module sorting uses total changes, changed files, and dependency type across filters", async () => {
  const files = ["a", "b", "b", "c"].map((module, id) => ({module, id, path: module + "/" + id, status: "M"}));
  const moduleDependencies = {a: {kind: "Indirect"}, b: {kind: "Unavailable"}, c: {kind: "Direct"}};
  let finishLines;
  const {doc} = createHarness(async url => {
    if (url === "api/review?lines=1") return jsonResponse({...baseReview, files, moduleDependencies});
    if (isNotesRead(url)) return jsonResponse({count: 0, notes: []});
    throw new Error("unexpected fetch: " + url);
  }, undefined, "/example.org/app/modules", undefined, () => new Promise(resolve => { finishLines = resolve; }));
  await flush();
  const table = doc.querySelector(".module-table");
  const order = () => table.querySelectorAll(".module-path").map(a => a.textContent);
  const sort = key => table.querySelectorAll("th button").find(b => b.textContent === key).click();
  sort("Changes");
  finishLines({a: {added: 10, deleted: 0}, b: {added: 3, deleted: 8}, c: {added: 0, deleted: 40}});
  await flush();
  assert.deepEqual(order(), ["c", "b", "a"]);
  assert.equal(table.querySelector('[aria-sort="descending"]').textContent, "Changes");
  sort("Changes");
  assert.deepEqual(order(), ["a", "b", "c"]);
  sort("Files");
  assert.deepEqual(order(), ["b", "a", "c"]);
  sort("Dependency");
  assert.deepEqual(order(), ["c", "a", "b"]);
  sort("Dependency");
  assert.deepEqual(order(), ["a", "c", "b"]);
  const filter = doc.getElementById("module-filter");
  filter.value = "c";
  filter.dispatchEvent({type: "input"});
  assert.deepEqual(order(), ["c"]);
  filter.value = "";
  filter.dispatchEvent({type: "input"});
  assert.deepEqual(order(), ["a", "c", "b"]);
  sort("Module");
  assert.deepEqual(order(), ["a", "b", "c"]);
});

test("the inline dependency and module details share the same import path", async () => {
  const name = "example.org/dep";
  const moduleDependencies = {[name]: {kind: "Indirect", file: "go.mod", line: 12}};
  let requests = 0, finishLines;
  const {doc} = createHarness(async url => {
    if (url === "api/review?lines=1") return jsonResponse({...baseReview, moduleDependencies, capabilities: false});
    if (isNotesRead(url)) return jsonResponse({count: 0, notes: []});
    if (url === "api/module-why?module=" + encodeURIComponent(name)) {
      requests++;
      return jsonResponse({tool: true, packages: ["example.org/tools/check", name + "/pkg"], platform: "linux/amd64"});
    }
    throw new Error("unexpected fetch: " + url);
  }, undefined, "/example.org/app/modules", undefined, () => new Promise(resolve => { finishLines = resolve; }));
  await flush();
  assert.equal(requests, 0);
  const view = doc.getElementById("view");
  const why = view.querySelector(".dependency-toggle");
  assert.equal(why.textContent, "Indirect");
  why.click();
  await flush();
  finishLines({[name]: {added: 10, deleted: 5}});
  await flush();
  assert.equal(view.querySelector(".dependency-toggle"), why);
  assert.equal(why.getAttribute("aria-expanded"), "true");
  const evidence = () => view.querySelector(".import-evidence").textContent;
  const inline = evidence();
  assert.match(inline, /Indirect requirement · go.mod:12 · From a Go tool/);
  assert.deepEqual(view.querySelectorAll(".import-chain li").map(li => li.textContent), ["example.org/tools/check", name + "/pkg"]);
  why.click();
  assert.equal(why.getAttribute("aria-expanded"), "false");
  assert.equal(view.querySelector(".import-evidence"), null);
  view.querySelector(".module-path").click();
  await flush();
  assert.equal(view.querySelector(".module-why summary").textContent, "Why this module?");
  assert.equal(evidence(), inline);
  assert.equal(requests, 1);
});

test("module pages check only the selected module and reuse known updates", async () => {
  const name = "example.org/dep";
  let lookups = 0;
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review" || url === "api/review?lines=1") return jsonResponse({...baseReview, capabilities:false, moduleDependencies:{[name]: {kind:"Direct", file:"go.mod"}}});
    if (isNotesRead(url)) return jsonResponse({count:0, notes:[]});
    if (url.startsWith("api/module-why?")) return jsonResponse({packages:[]});
    if (url === "api/module-versions?module=" + encodeURIComponent(name)) {
      assert.equal(opts.method, "POST");
      lookups++;
      if (lookups > 1) return jsonResponse({checked:1});
      return jsonResponse({checked:1, newer:[{path:name, before:"v1.1.0", after:"v1.2.0"}]});
    }
    throw new Error("unexpected fetch: " + url);
  }, undefined, "/example.org/app/modules/" + name);
  await flush();
  assert.equal(lookups, 0);
  const check = doc.querySelector(".check-versions");
  assert.equal(check.textContent, "Check for newer versions");
  check.click();
  await flush();
  assert.equal(lookups, 1);
  assert.equal(doc.querySelector(".module-update .module-outdated").textContent, "Outdated");
  assert.equal(doc.querySelector(".module-update code").textContent, "v1.2.0");
  doc.getElementById("modules-tab").click();
  await flush();
  assert.equal(doc.querySelector(".module-table .module-outdated").textContent, "Outdated");
  doc.querySelector(".module-path").click();
  await flush();
  assert.equal(lookups, 1);
  assert.equal(doc.querySelector(".module-update code").textContent, "v1.2.0");
  doc.querySelector(".check-versions").click();
  await flush();
  assert.equal(lookups, 2);
  assert.equal(doc.querySelector(".module-update .module-outdated"), null);
  assert.match(doc.querySelector(".module-update").textContent, /No newer version found/);
});

test("Modules checks versions on demand without building or changing the review selection", async () => {
  const name = "example.org/dep";
  let calls = 0;
  const {doc} = createHarness(async (url, opts) => {
    if (url.startsWith("api/review")) return jsonResponse({...baseReview, capabilities:false, moduleDependencies:{[name]: {kind:"Direct"}}});
    if (isNotesRead(url)) return jsonResponse({count:0, notes:[]});
    if (url === "api/module-versions") {
      assert.equal(opts.method, "POST");
      calls++;
      if (calls > 1) return jsonResponse({checked:1, replaced:["example.org/replaced"]});
      return jsonResponse({checked:1, newer:[{path:name, before:"v1.1.0", after:"v1.2.0"}], unchecked:["example.org/offline"]});
    }
    throw new Error("unexpected fetch: " + url);
  }, undefined, "/example.org/app/modules");
  await flush();
  assert.equal(calls, 0);
  const check = doc.querySelector(".check-versions");
  assert.equal(check.textContent, "Show available updates");
  const marker = doc.querySelector(".module-table .module-outdated");
  assert.equal(marker.textContent, "");
  const selected = doc.querySelector(".module-table tbody input");
  const checked = selected.checked;
  check.click();
  await flush();
  assert.equal(calls, 1);
  const panel = doc.querySelector(".version-results");
  assert.equal(check.textContent, "Show available updates");
  assert.equal(marker.textContent, "Outdated");
  assert.match(panel.textContent, /1 module has a newer version/);
  assert.match(panel.textContent, /v1.1.0v1.2.0/);
  assert.match(panel.textContent, /1 module couldn’t be checked/);
  assert.equal(panel.querySelector(".module-path").getAttribute("href"), "/example.org/app/modules/example.org/dep");
  assert.equal(selected.checked, checked);
  check.click();
  await flush();
  assert.equal(marker.textContent, "");
  assert.match(panel.textContent, /No newer versions found/);
  assert.match(panel.textContent, /1 module skipped/);
  assert.equal(panel.querySelector("table"), null);
  assert.equal(panel.querySelector(".update-instructions"), null);
});

test("update instructions copy module commands and keep workspace vendoring separate", async () => {
  for (const workspace of [false, true]) for (const vendored of [false, true]) {
    const {doc, sandbox} = createHarness(async url => {
      if (url.startsWith("api/review")) return jsonResponse({...baseReview, workspace, vendored});
      if (isNotesRead(url)) return jsonResponse({count:0, notes:[]});
      if (url === "api/module-versions") return jsonResponse({checked:1, newer:[
        {path:"example.org/dep", before:"v1.1.0", after:"v1.2.0"}
      ]});
      throw new Error("unexpected fetch: " + url);
    }, undefined, "/example.org/app/modules");
    await flush();
    assert.equal(doc.querySelector(".update-instructions"), null);
    doc.querySelector(".check-versions").click();
    await flush();
    const guide = doc.querySelector(".update-instructions");
    assert.equal(guide.open, false);
    guide.open = true;
    assert.match(guide.textContent, /rerun vendorseal web/);
    assert.equal(guide.textContent.includes("each workspace module"), workspace);
    assert.equal(guide.textContent.includes("go work vendor"), workspace && vendored);
    const expected = "go get -u -t ./...\ngo mod tidy" + (vendored && !workspace ? "\ngo mod vendor" : "");
    const copy = guide.querySelector("button");
    let copied;
    sandbox.navigator = {clipboard:{writeText: async text => { copied = text; }}};
    copy.click();
    await flush();
    assert.equal(copied, expected);
    assert.equal(copy.textContent, "Copied");
    sandbox.navigator = {};
    copy.click();
    await flush();
    assert.match(guide.textContent, /Select and copy/);
    assert.equal(guide.querySelector("pre").textContent, expected);
  }
});

test("a review can use a completed capability scan without rebuilding a preview", async () => {
  let finishScan, submission;
  let previews = 0;
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse(baseReview);
    if (isNotesRead(url, opts)) return jsonResponse({count: 0, notes: []});
    if (url.startsWith("api/capabilities?module=")) return new Promise(resolve => { finishScan = resolve; });
    if (url === "api/ai-models?provider=codex") return jsonResponse([]);
    if (url.startsWith("api/ai-plan")) previews++;
    if (url === "api/ai-review") {
      submission = JSON.parse(opts.body);
      return jsonResponse({});
    }
    throw new Error("unexpected fetch: " + url);
  }, undefined, "/example.org/app/modules/example.org/dep");
  await flush();
  doc.getElementById("module-review").click();
  await flush();
  finishScan(jsonResponse({capabilities: []}));
  await flush();
  doc.getElementById("ai-review").querySelector(".ai-controls button").click();
  await flush();
  assert.equal(submission.capabilities, true);
  assert.equal(previews, 0);
});

test("Agents opens a saved finding in project context with optional run filtering", async () => {
  const id = randomUUID();
  const job = {id, provider:"codex", started:"2026-01-05T12:00:00Z", state:"complete", target:"example.org/dep", total:1, reviewed:1, skipped:0, added:1};
  const notes=[{id:"fromrun",runID:id,tool:"codex",file:0,start:1,end:1,comment:"Review result"},
    {id:"human",file:1,start:1,end:1,comment:"Human note"}];
  const {doc, sandbox} = createHarness(async url => {
    if(url==="api/review?lines=1")return jsonResponse(baseReview);
    if(isNotesRead(url))return jsonResponse({count:2,notes});
    if(url==="api/ai-runs")return jsonResponse([job]);
    if(url.startsWith("api/ai-runs?id="))return jsonResponse({job,modules:[{target:job.target}],events:[
      {at:job.started,text:"Saved a finding in example.org/dep/main.go at 1.",note:"fromrun"}
    ]});
    throw new Error("unexpected fetch: "+url);
  },undefined,"/example.org/app/agents/"+id);
  await flush();
  assert.equal(doc.querySelector(".run-activity").open, false);
  assert.equal(doc.querySelector(".stream-status").hidden, true);
  assert.equal(doc.querySelector(".ai-skips").hidden, true);
  const finding = doc.querySelector(".run-events a");
  assert.equal(finding.textContent, "main.go:1");
  assert.equal(finding.getAttribute("href"), "/example.org/app/findings?from=" + id + "&note=fromrun");
  assert.equal(doc.querySelector(".run-progress").open, true);
  assert.deepEqual(doc.querySelector(".run-actions").querySelectorAll("a").map(a => a.textContent), ["Open Findings"]);
  assert.ok(doc.querySelector(".run-actions a").classList.contains("action"));
  assert.equal(doc.querySelector(".run-actions a").getAttribute("href"), "/example.org/app/findings");
  doc.getElementById("main").scrollTop = 850;
  doc.querySelector(".run-actions a").click();
  await flush();
  assert.equal(doc.getElementById("view").querySelector("h1").textContent,"Findings");
  assert.ok(doc.getElementById("finding-human"));
  assert.equal(pagePath(sandbox.location), "/example.org/app/findings");
  assert.equal(doc.getElementById("main").scrollTop, 0);
  assert.notEqual(doc.scrolledElement?.id, "finding-fromrun");
  sandbox.history.back();
  await flush();
  doc.querySelector(".run-events a").click();
  await flush();
  assert.equal(doc.activeElement.id,"finding-fromrun");
  doc.querySelector(".run-context").querySelectorAll("a").find(a=>a.textContent==="Show only this run").click();
  await flush();
  assert.equal(doc.getElementById("finding-human"),null);
  assert.ok(doc.getElementById("finding-fromrun"));
  doc.getElementById("findings-tab").click();
  await flush();
  assert.ok(doc.getElementById("finding-human"));
});

test("live activity groups consecutive findings across polls and keeps the disclosure open", async () => {
  const id = randomUUID(), at = new Date(2026, 11, 31, 23, 59, 59).toISOString();
  const module = "example.org/dep";
  const job = {id, provider:"codex", started:at, state:"running", target:module, total:3, reviewed:0, skipped:1, added:1};
  const modules = [{...job, target:module}, {...job, target:module + "/sub"}];
  const events = [
    {at, text:"Review started."},
    {at, path:module + "/sub/internal/a.go", location:"14-19", note:"a"}
  ];
  const offsets = [];
  const {doc, sandbox} = createHarness(async url => {
    if (url === "api/review?lines=1") return jsonResponse(baseReview);
    if (isNotesRead(url)) return jsonResponse({count:0, notes:[]});
    if (url === "api/ai-runs") return jsonResponse([job]);
    if (url.startsWith("api/ai-runs?id=")) {
      const offset = Number(new URL(url, "http://localhost").searchParams.get("after"));
      offsets.push(offset);
      return jsonResponse({job, modules, skips:[{path:"large.go", reason:"diff too large"}], offset, events:events.slice(offset)});
    }
    throw new Error("unexpected fetch: " + url);
  }, undefined, "/example.org/app/agents/" + id, () => ({latest:job}));
  await flush();
  const disclosure = doc.querySelector(".run-activity");
  assert.equal(disclosure.open, false);
  const skips = doc.querySelector(".ai-skips");
  assert.equal(skips.open, true);
  assert.equal(skips.hidden, false);
  assert.equal(doc.querySelector(".stream-status").hidden, false);
  skips.open = false;
  disclosure.open = true;
  const first = disclosure.querySelector("a");
  first.focus();
  events.push(
    {at, path:module + "/sub/internal/a.go", location:"old 27-29", note:"b"},
    {at, text:"Reviewed 2 of 3 files."},
    {at, path:module + "/b.go", location:"2", note:"c"}
  );
  await sandbox.refreshJobStatus();
  assert.equal(disclosure.open, true);
  assert.equal(skips.open, false);
  assert.equal(doc.activeElement, first);
  assert.deepEqual(disclosure.querySelectorAll(".run-finding-count").map(el => el.textContent), ["2 findings saved", "1 finding saved"]);
  assert.deepEqual(disclosure.querySelectorAll("a").map(a => a.textContent), ["internal/a.go:14–19", "internal/a.go:old 27–29", "b.go:2"]);
  assert.equal(disclosure.querySelectorAll("time").length, 4);
  assert.equal(first.title, module + "/sub/internal/a.go:14–19");
  disclosure.open = false;
  const midnight = new Date(2027, 0, 1).toISOString();
  const resumed = new Date(2027, 0, 4, 8).toISOString();
  events.push({at:midnight, path:module + "/b.go", location:"3", note:"d"}, {at:resumed, text:"Review continued."});
  await sandbox.refreshJobStatus();
  assert.equal(disclosure.open, false);
  const dayFormat = new Intl.DateTimeFormat(undefined, {dateStyle:"long"});
  assert.deepEqual(disclosure.querySelectorAll(".run-event-day").map(el => el.textContent),
    [at, midnight, resumed].map(value => dayFormat.format(new Date(value))));
  assert.deepEqual(disclosure.querySelectorAll(".run-finding-count").map(el => el.textContent),
    ["2 findings saved", "1 finding saved", "1 finding saved"]);
  assert.deepEqual(offsets, [0, 2, 5]);
});

test("Agents streams the conversation on demand and keeps a run failure inside Activity", async () => {
  const id = randomUUID(), at = "2026-01-05T12:00:00Z";
  const job = {id, provider:"agy", target:"example.org/dep", started:at, state:"running", total:2, reviewed:0, skipped:0};
  const events = [{at, role:"request", message:"requestkey"}];
  const bodies = [];
  let latest = job;
  const {doc, sandbox} = createHarness(async url => {
    if (url === "api/review?lines=1") return jsonResponse(baseReview);
    if (isNotesRead(url)) return jsonResponse({count:0, notes:[]});
    if (url === "api/ai-runs") return jsonResponse([job]);
    const q = new URL(url, "http://localhost").searchParams;
    if (url.startsWith("api/ai-runs?id=")) {
      const offset = Number(q.get("after"));
      return jsonResponse({job, offset, events:events.slice(offset),
        draft:q.has("conversation") && !job.done ? "Visible reply in progress" : ""});
    }
    if (url.startsWith("api/ai-message?")) {
      bodies.push(q.get("message"));
      return jsonResponse("<button>message text</button>");
    }
    throw new Error(url);
  }, undefined, "/example.org/app/agents/" + id, () => ({latest}));
  await flush();
  const panel = doc.querySelector(".run-conversation");
  assert.equal(panel.open, false);
  assert.deepEqual(bodies, []);
  panel.open = true;
  panel.dispatchEvent({type:"toggle"});
  await sandbox.refreshJobStatus();
  assert.equal(panel.querySelector(".conversation-draft").textContent, "Visible reply in progress");
  const input = panel.querySelector(".conversation-message");
  input.open = true;
  input.dispatchEvent({type:"toggle"});
  await flush();
  assert.equal(input.querySelector("pre").textContent, "<button>message text</button>");
  assert.equal(input.querySelector("button"), null);
  events.push({at, role:"partial", message:"replykey"});
  Object.assign(job, {done:true, state:"failed", error:"Antigravity reported review status ERROR"});
  await sandbox.refreshJobStatus();
  await flush();
  assert.deepEqual(bodies, ["requestkey", "replykey"]);
  assert.equal(panel.querySelector(".conversation-draft").hidden, true);
  assert.equal(panel.querySelectorAll(".conversation-message").length, 2);
  assert.equal(doc.querySelector(".agents-page").querySelector(".warning").textContent, "");
  assert.equal(doc.querySelector(".run-history .job-state").textContent, "Failed");
  assert.equal(doc.querySelector(".run-activity").open, false);
  assert.match(doc.querySelector(".run-activity").textContent, /review status ERROR/);
  latest = {...job, id:randomUUID(), state:"running", done:false};
  await sandbox.refreshJobStatus();
  assert.equal(doc.querySelector(".continue-run").disabled, true);
  assert.deepEqual(bodies, ["requestkey", "replykey"]);
  latest = {...latest, state:"complete", done:true};
  Object.assign(job, {done:true, state:"interrupted", error:""});
  await sandbox.refreshJobStatus();
  assert.equal(doc.querySelector(".continue-run").hidden, false);
  assert.equal(doc.querySelector(".continue-run").disabled, false);
});

test("Modules shows inventory totals while job status is pending", async () => {
  const name=baseReview.files[0].module;
  let finishJob, requests=0;
  const {doc}=createHarness(async url=>{
    if(url==="api/review?lines=1")return jsonResponse({...baseReview,moduleLines:{[name]:{added:10,deleted:1}}});
    if(isNotesRead(url))return jsonResponse({count:0,notes:[]});
    if(url.startsWith("api/ai-models?"))return jsonResponse([]);
    throw new Error(url);
  },undefined,"/example.org/app/modules",()=>new Promise(resolve=>{finishJob=resolve}),()=>{requests++;return {}});
  await flush();
  assert.equal(doc.querySelector(".module-table .lines-added").textContent,"+10");
  assert.equal(doc.getElementById("ai-estimate").textContent,"1 changed file in 1 selected module");
  const launch=doc.querySelector(".review-toolbar .ai-controls button");
  assert.equal(launch.disabled,true);
  finishJob({});
  await flush();
  assert.equal(launch.disabled,false);
  assert.equal(requests,0);
});

test("AI notes read as prose, with optional paragraphs and the run link in the header", async () => {
  const runID = randomUUID();
  const notes = [
    "Negative capacity now makes NewWeighted panic.",
    "NewWeighted panics for negative capacities, which can interrupt startup.\n\nValidate the configured capacity before calling it."
  ].map((comment, i) => ({id: "prose" + i, file: 0, start: i+1, end: i+1, tool: "codex", runID, comment}));
  const {doc} = createHarness(async url => {
    if (url === "api/review") return jsonResponse(baseReview);
    if (isNotesRead(url)) return jsonResponse({count: notes.length, notes});
    throw new Error("unexpected fetch: " + url);
  });
  await flush();
  for (const note of notes) {
    const card = doc.getElementById("finding-" + note.id);
    assert.equal(card.querySelector(".comment").textContent, note.comment);
    assert.equal(card.querySelector("details"), null);
    assert.equal(card.querySelector("header .note-run").getAttribute("href"), "/example.org/app/agents/" + runID);
    assert.equal(card.querySelectorAll(".note-run").length, 1);
  }
});

test("Module red flags link to open AI findings and follow the reviewer's decision", async () => {
  const name = baseReview.files[0].module;
  const flagged = {id: "flagged", file: 0, patchID: "diff", version: "v1", tool: "codex", redFlag: true,
    start: 1, end: 1, category: "Authentication", comment: "Consumer impact", evidence: "Specific evidence", check: "Check configuration"};
  const ordinary = {...flagged, id: "ordinary", redFlag: false, comment: "Ordinary note"};
  const {doc} = createHarness(async (url, opts) => {
    if (url.startsWith("api/review")) return jsonResponse({...baseReview, capabilities: false});
    if (isNotesRead(url, opts)) return jsonResponse({count: 2, notes: [flagged, ordinary], redFlags: flagged.resolved ? {} : {[name]: 1}});
    if (url === "api/notes") {
      const {id, action} = JSON.parse(opts.body);
      assert.equal(id, flagged.id);
      assert.equal(action, flagged.resolved ? "reopen" : "resolve");
      flagged.resolved = action === "resolve";
      return jsonResponse(flagged);
    }
    throw new Error("unexpected fetch: " + url);
  }, undefined, "/example.org/app/modules");
  await flush();
  const marker = () => doc.querySelector(".module-red-flags");
  assert.equal(marker().textContent, "1 red flag");
  assert.equal(marker().getAttribute("href"), "/example.org/app/findings?redFlags=example.org%2Fdep");
  const scope = doc.querySelectorAll(".switch").find(group => group.getAttribute("aria-label") === "Module scope");
  scope.children.find(b => b.value === "flagged").click();
  assert.equal(doc.querySelectorAll(".module-table tbody tr").length, 1);
  scope.children.find(b => b.value === "changed").click();
  doc.querySelector(".module-path").click();
  await flush();
  assert.equal(marker().textContent, "1 red flag");
  marker().click();
  await flush();
  const card = () => doc.getElementById("finding-flagged");
  assert.equal(doc.getElementById("finding-ordinary"), null);
  assert.equal(card().querySelector(".red-flag").textContent, "Red flag");
  assert.ok(!card().textContent.includes(flagged.category));
  assert.equal(card().querySelector(".comment").textContent, "Consumer impact Specific evidence\n\nCheck configuration");
  assert.equal(card().querySelector("details"), null);
  card().querySelector(".resolve-note").click();
  await flush();
  assert.equal(card(), null);
  doc.getElementById("modules-tab").click();
  await flush();
  assert.ok(marker().hidden);
  doc.getElementById("findings-tab").click();
  await flush();
  doc.querySelectorAll("button").find(b => b.textContent === "Resolved").click();
  assert.equal(card().querySelector(".note-status").textContent, "Resolved");
  card().querySelector(".resolve-note").click();
  await flush();
  doc.getElementById("modules-tab").click();
  await flush();
  assert.equal(marker().textContent, "1 red flag");
});

test("Modules selects all changed modules initially and updates a filtered selection from the inventory", async () => {
  const files = [baseReview.files[0], ...["other", "third"].map((name, i) => ({
    id: i+1, module: "example.org/" + name, path: "example.org/" + name + "/b.go", status: "A"
  }))];
  const runs = [];
  let previews = 0;
  let release, finishLines, lineRequests = 0;
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review?lines=1") return jsonResponse({...baseReview, files, capabilities: false});
    if (isNotesRead(url, opts)) return jsonResponse({count: 0, notes: []});
    if (url === "api/ai-models?provider=codex") return jsonResponse([]);
    if (url.startsWith("api/ai-plan")) previews++;
    if (url === "api/ai-review") {
      runs.push(JSON.parse(opts.body));
      assert.equal(opts.headers.Prefer, "respond-async");
      assert.ok(opts.headers["X-Vendorseal-Job"]);
      assert.ok(opts.keepalive);
      return new Promise(resolve => { release = resolve; });
    }
    throw new Error("unexpected fetch: " + url);
  }, undefined, "/example.org/app/modules", undefined, () => {
    lineRequests++;
    return new Promise(resolve => { finishLines = resolve; });
  });
  await flush();
  assert.equal(doc.getElementById("review-all-changes"), null);
  const form = doc.getElementById("view");
  const button = form.querySelector(".ai-controls button");
  assert.equal(button.textContent, "Review 3 changes");
  const master = form.querySelector(".module-table thead input");
  const filter = doc.getElementById("module-filter");
  const checks = () => form.querySelectorAll(".module-table tbody input");
  const changes = () => form.querySelectorAll(".module-table tbody tr").map(row =>
    row.querySelectorAll("td").slice(-2).map(cell => cell.textContent));
  function toggle(check, value) {
    check.checked = value;
    check.dispatchEvent({type: "change"});
  }
  function search(query) {
    filter.value = query;
    filter.dispatchEvent({type: "input"});
  }
  assert.equal(master.checked, true);
  assert.equal(master.getAttribute("aria-label"), "Select visible modules");
  assert.ok(checks().every(c => c.checked));
  assert.equal(button.disabled, false);
  assert.deepEqual(form.querySelectorAll(".module-table th").map(th => th.textContent), ["Module", "Version", "Dependency", "Files", "Changes"]);
  assert.deepEqual(changes()[0], ["—", "—"]);
  toggle(master, false);
  assert.ok(checks().every(c => !c.checked));
  assert.equal(button.disabled, true);
  toggle(checks()[1], true);
  assert.equal(master.indeterminate, true);
  search("third");
  assert.equal(master.getAttribute("aria-label"), "Select visible modules");
  assert.equal(form.querySelector(".selection-outside").textContent, "1 selected module outside this view.");
  assert.equal(master.indeterminate, false);
  assert.equal(master.checked, false);
  toggle(master, true);
  assert.equal(master.checked, true);
  assert.equal(doc.getElementById("ai-estimate").textContent, "2 changed files in 2 selected modules");
  const focused = checks()[0];
  focused.focus();
  finishLines({"example.org/other": {added: 0, deleted: 2}, "example.org/third": {added: 7, deleted: 0}});
  await flush();
  assert.equal(checks()[0], focused);
  assert.equal(doc.activeElement, focused);
  assert.deepEqual(changes(), [["+7", "0"]]);
  search("no-such-module");
  assert.equal(master.disabled, true);
  assert.equal(form.querySelector(".module-table thead input"), master);
  assert.equal(form.querySelector(".module-table tbody").textContent, "No matching modules.");
  search("");
  assert.equal(master.indeterminate, true);
  assert.deepEqual(changes(), [["—", "—"], ["0", "−2"], ["+7", "0"]]);
  assert.deepEqual(checks().map(c => c.checked), [false, true, true]);
  assert.equal(doc.getElementById("ai-estimate").textContent, "2 changed files in 2 selected modules");
  assert.deepEqual(runs, []);
  button.click();
  button.click();
  doc.getElementById("findings-tab").click();
  await flush();
  release(jsonResponse({}));
  await flush();
  assert.deepEqual(runs, [{scope: "modules", modules: ["example.org/other", "example.org/third"], skipAnalyzed:true, provider: "codex", capabilities: false}]);
  assert.equal(previews, 0);
  assert.equal(lineRequests, 1);
  assert.equal(doc.getElementById("view").querySelector("h1").textContent, "Findings");
});

test("Modules prices and launches only outstanding modules unless the user includes analyzed modules", async () => {
  const full = "example.org/done", partial = "example.org/partial";
  const files = [full, partial, partial].map((module, id) => ({module,id,status:"M",path:module+"/"+id+".go"}));
  const prices = [], launches = [];
  let analyzedModules = {[full]:true};
  const {doc, sandbox} = createHarness(async (url, opts) => {
    if (url === "api/review?lines=1") return jsonResponse({...baseReview,files,capabilities:false});
    if (url.startsWith("api/ai-models?")) return jsonResponse([{id:"first",name:"First"}]);
    if (isNotesRead(url, opts)) return jsonResponse({notes:[],count:0});
    if (url === "api/ai-estimate") {
      prices.push(JSON.parse(opts.body).promptTokens);
      return jsonResponse({inputTokens:10,outputTokensLow:500,outputTokensHigh:2000,totalUSD:{low:1,high:2}});
    }
    if (url === "api/ai-review") {
      launches.push(JSON.parse(opts.body));
      return jsonResponse({error:"Test launch"},409);
    }
    throw new Error(url);
  }, undefined, "/example.org/app/modules", () => ({analyzedModules}));
  await flush();
  const launch = doc.querySelector(".review-toolbar .ai-controls button");
  const include = doc.querySelector(".include-analyzed input");
  assert.equal(launch.textContent,"Review 2 changes");
  assert.match(doc.getElementById("ai-estimate").textContent,/1 previously analyzed module skipped/);
  assert.equal(doc.querySelector(".module-analyzed").textContent,"AI analyzed");
  assert.equal(prices.at(-1).length,1);
  launch.click();
  await flush();
  assert.deepEqual(launches[0],{scope:"module",module:partial,skipAnalyzed:true,capabilities:false,provider:"codex",model:"first"});
  analyzedModules = {[full]:true,[partial]:true};
  await sandbox.refreshJobStatus();
  assert.equal(launch.disabled,true);
  assert.equal(doc.querySelector(".review-cost").hidden,true);
  include.checked = true;
  include.dispatchEvent({type:"change"});
  await flush();
  assert.equal(launch.disabled,false);
  assert.equal(launch.textContent,"Review 3 changes");
  assert.equal(prices.at(-1).length,2);
  assert.equal(doc.querySelector(".review-cost").hidden,false);
  launch.click();
  await flush();
  assert.deepEqual(launches[1],{scope:"all",skipAnalyzed:false,capabilities:false,provider:"codex",model:"first"});
});

test("Modules can select unchanged modules and retains selections across inventory scopes", async () => {
  const other = "example.org/unchanged";
  const files = [...baseReview.files, ...["a.go", "b.go"].map((name, i) => ({
    id: i + 2, module: other, path: other + "/" + name, status: "="
  }))];
  let submission;
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review?lines=1") return jsonResponse({...baseReview, files, capabilities: false});
    if (isNotesRead(url, opts)) return jsonResponse({count: 0, notes: []});
    if (url === "api/ai-models?provider=codex") return jsonResponse([]);
    if (url === "api/ai-review") {
      submission = JSON.parse(opts.body);
      return jsonResponse({});
    }
    throw new Error("unexpected fetch: " + url);
  }, undefined, "/example.org/app/modules");
  await flush();
  const form = doc.getElementById("view");
  const [changed, all] = form.querySelectorAll(".switch button");
  const master = form.querySelector(".module-table thead input");
  const estimate = doc.getElementById("ai-estimate");
  assert.equal(changed.textContent, "Changed 1");
  assert.equal(all.textContent, "All modules 2");
  assert.equal(changed.getAttribute("aria-pressed"), "true");
  all.click();
  assert.equal(all.getAttribute("aria-pressed"), "true");
  assert.equal(master.indeterminate, true);
  assert.deepEqual(form.querySelectorAll("tbody input").map(input => input.checked), [true, false]);
  master.checked = true;
  master.dispatchEvent({type: "change"});
  assert.equal(estimate.textContent, "1 changed file and 2 unchanged files in 2 selected modules");
  changed.click();
  assert.equal(form.querySelectorAll("tbody input").length, 1);
  master.checked = false;
  master.dispatchEvent({type: "change"});
  assert.equal(estimate.textContent, "2 unchanged files in 1 selected module");
  form.querySelector(".ai-controls button").click();
  await flush();
  assert.deepEqual(submission, {scope: "module", module: other, includeUnchangedModules: true, skipAnalyzed:true, provider: "codex", capabilities: false});
});

test("Review module changes opens Modules with just that module selected", async () => {
  const name = baseReview.files[0].module;
  let submission;
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, capabilities: false});
    if (isNotesRead(url, opts)) return jsonResponse({count: 0, notes: []});
    if (url === "api/ai-models?provider=codex") return jsonResponse([]);
    if (url === "api/ai-review") {
      submission = JSON.parse(opts.body);
      return jsonResponse({});
    }
    throw new Error("unexpected fetch: " + url);
  }, undefined, "/example.org/app/modules/" + name);
  await flush();
  doc.getElementById("module-review").click();
  await flush();
  const form = doc.getElementById("view");
  assert.equal(form.querySelector(".module-table tbody input").checked, true);
  assert.equal(form.querySelector(".ai-controls button").textContent, "Review 1 change");
  assert.equal(form.querySelector(".ai-controls button").disabled, false);
  form.querySelector(".ai-controls button").click();
  await flush();
  assert.equal(submission.scope, "module");
  assert.equal(submission.module, name);
});

test("Modules opens the full inventory when the project has no changed modules", async () => {
  const files = [{...baseReview.files[1], id: 0}];
  const {doc} = createHarness(async url => {
    if (url === "api/review?lines=1") return jsonResponse({...baseReview, files, capabilities: false});
    if (isNotesRead(url)) return jsonResponse({count: 0, notes: []});
    if (url.startsWith("api/ai-models?")) return jsonResponse([]);
    throw new Error("unexpected fetch: " + url);
  }, undefined, "/example.org/app/modules");
  await flush();
  const form = () => doc.getElementById("view");
  assert.equal(form().querySelector('.switch [aria-pressed="true"]').textContent, "All modules 1");
  assert.equal(form().querySelector("tbody input").checked, false);
  assert.equal(form().querySelector(".ai-controls button").disabled, true);
  doc.getElementById("all").click();
  doc.getElementById("module-" + files[0].module).querySelector("summary").click();
  await flush();
  const launch = doc.getElementById("module-review");
  assert.equal(launch.textContent, "Review module");
  assert.equal(launch.hidden, false);
  launch.click();
  await flush();
  assert.equal(form().querySelector("tbody input").checked, true);
  assert.equal(doc.getElementById("ai-estimate").textContent, "1 unchanged file in 1 selected module");
});

test("a valid gutter selection clears a draft's range warning", async () => {
  const {doc} = createHarness(async url => {
    if (url === "api/review") return jsonResponse({...baseReview, capabilities: false});
    if (isNotesRead(url)) return jsonResponse({count: 0, notes: []});
    if (url === "api/file?id=0") return jsonResponse({patchID: "p", notes: [], source: [], rows: [
      {old: 1, new: 1, text: " context"}, {new: 2, text: "+added"},
      {text: "@@ -9 +10 @@"}, {old: 9, new: 10, text: " later"}
    ]});
    throw new Error("unexpected fetch: " + url);
  });
  await flush();
  doc.getElementById("file-0").click();
  await flush();
  const grid = doc.getElementById("view").querySelector(".codegrid");
  const select = id => grid.dispatchEvent({type: "click", target: doc.getElementById("line-" + id)});
  select("working-1");
  await flush();
  const hint = doc.getElementById("range-hint");
  const instruction = hint.textContent;
  select("base-1"); // Both numbers on this context row refer to one line.
  assert.equal(doc.getElementById("note-range").value, "1");
  for (const invalid of ["base-9", "working-10"]) {
    select(invalid);
    assert.match(hint.textContent, /same hunk/);
    select("working-2");
    assert.equal(doc.getElementById("note-range").value, "1-2");
    assert.equal(hint.textContent, instruction);
  }
});

test("leaving a new note uses the same Unicode whitespace rules as saving it", async () => {
  const {doc} = createHarness(async url => {
    if (url === "api/review") return jsonResponse({...baseReview, capabilities: false});
    if (isNotesRead(url)) return jsonResponse({count: 0, notes: []});
    if (url === "api/file?id=0") return jsonResponse({patchID: "p", source: ["added"], notes: [], rows: [{new: 1, text: "+added"}]});
    throw new Error("unexpected fetch: " + url);
  });
  await flush();
  doc.getElementById("file-0").click();
  await flush();
  doc.getElementById("view").querySelector(".codegrid").dispatchEvent({type: "click", target: doc.getElementById("line-working-1")});
  await flush();
  const comment = doc.getElementById("note-comment");
  comment.value = "\uFEFF";
  comment.dispatchEvent({type: "input"});
  doc.getElementById("file-0").click();
  await flush();
  assert.equal(doc.getElementById("discard-draft").open, true);
  doc.getElementById("keep-editing").click();
  await flush();
  assert.equal(doc.getElementById("note-comment").value, "\uFEFF");
  comment.value = "\u0085";
  comment.dispatchEvent({type: "input"});
  doc.getElementById("file-0").click();
  await flush();
  assert.equal(doc.getElementById("discard-draft").open, false);
  assert.equal(doc.getElementById("note-comment"), null);
});

test("dragging a new range replaces an empty draft and can end on a removed line", async () => {
  const {doc, sandbox} = createHarness(async url => {
    if (url === "api/review") return jsonResponse({...baseReview, capabilities: false});
    if (isNotesRead(url)) return jsonResponse({count: 0, notes: []});
    if (url === "api/file?id=0") return jsonResponse({patchID: "p", source: [], notes: [], rows: [
      {new: 1, text: "+first"}, {text: "@@ -9 +10 @@"}, {new: 10, text: "+other"},
      {new: 11, text: "+again"}, {old: 9, text: "-removed"}
    ]});
    throw new Error("unexpected fetch: " + url);
  });
  await flush();
  doc.getElementById("file-0").click();
  await flush();
  const grid = doc.getElementById("view").querySelector(".codegrid");
  grid.dispatchEvent({type: "click", target: doc.getElementById("line-working-1")});
  await flush();
  const first = doc.getElementById("line-working-10"), last = doc.getElementById("line-base-9");
  first.setPointerCapture = () => {};
  doc.elementFromPoint = () => last.closest(".line").querySelector(".code");
  grid.dispatchEvent({type: "pointerdown", target: first, pointerId: 1, isPrimary: true, button: 0});
  grid.dispatchEvent({type: "pointerup", target: first, pointerId: 1});
  await flush();
  assert.equal(doc.getElementById("note-range").value, "new 10-11 → old 9");
  let warned = false;
  sandbox.window.dispatchEvent("beforeunload", {preventDefault() { warned = true; }});
  assert.equal(warned, false);
});

test("a replacement note covers both sides, appears once and reopens in the diff", async () => {
  const rows = [
    {text: "@@ -37,4 +43,4 @@"}, {old: 37, new: 43, text: " func options() {"},
    {old: 38, text: "-    oldCall()"}, {old: 39, text: "-    oldLimit()"},
    {new: 44, text: "+    newCall()"}, {new: 45, text: "+    newLimit()"},
    {old: 40, new: 46, text: " }"}
  ];
  const source = Array(46).fill("source"), writes = [];
  let notes = [];
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, capabilities: false});
    if (url === "api/notes?summary=1") return jsonResponse({count: notes.length});
    if (url === "api/file?id=0") return jsonResponse({patchID: "diff", sourceID: "source", source, rows, notes});
    if (url === "api/notes" && opts?.method === "POST") {
      const request = JSON.parse(opts.body);
      writes.push(request);
      notes = [{id: "replacement", file: 0, patchID: "diff", version: "v1", old: true,
        start: 38, end: 39, otherStart: 44, otherEnd: 45, comment: request.comment, rawComment: request.comment}];
      return jsonResponse({ok: true});
    }
    if (url === "api/notes") return jsonResponse({count: notes.length, notes});
    throw new Error("unexpected fetch: " + url);
  });
  await flush();
  doc.getElementById("file-0").click();
  await flush();
  const view = doc.getElementById("view");
  const grid = view.querySelector(".codegrid");
  const gutter = id => doc.getElementById("line-" + id);
  const tap = async id => { grid.dispatchEvent({type: "click", target: gutter(id)}); await flush(); };
  const selection = () => grid.querySelectorAll(".selected-line").map(g => g.id);
  await tap("working-43");
  await tap("working-45");
  assert.equal(doc.getElementById("note-range").value, "43-45");
  assert.deepEqual(selection(), ["line-working-43", "line-working-44", "line-working-45"]);
  await tap("base-39");
  assert.equal(doc.getElementById("note-range").value, "new 43 → old 37-39");
  assert.deepEqual(selection(), ["line-base-37", "line-working-43", "line-base-38", "line-base-39"]);
  doc.getElementById("note-editor").querySelector("button.quiet").click();
  await flush();
  const first = gutter("base-39");
  first.setPointerCapture = () => {};
  doc.elementFromPoint = () => gutter("working-44");
  grid.dispatchEvent({type: "pointerdown", target: first, pointerId: 1, isPrimary: true, button: 0});
  grid.dispatchEvent({type: "pointermove", target: first, pointerId: 1});
  assert.deepEqual(selection(), ["line-base-39", "line-working-44"]);
  grid.dispatchEvent({type: "pointerup", target: first, pointerId: 1});
  await flush();
  assert.equal(doc.getElementById("note-range").value, "old 39 → new 44");
  doc.getElementById("note-editor").querySelector("button.quiet").click();
  await flush();

  await tap("working-45");
  await tap("base-38");
  const expected = "old 38-39 → new 44-45";
  const bothSides = ["line-base-38", "line-base-39", "line-working-44", "line-working-45"];
  assert.equal(doc.getElementById("note-range").value, expected);
  assert.deepEqual(selection(), bothSides);
  doc.getElementById("note-comment").value = "Why did both defaults change?";
  doc.getElementById("note-editor").dispatchEvent({type: "submit"});
  await flush();
  assert.deepEqual(writes[0], {action: "add", file: 0, patchID: "diff", range: expected, comment: notes[0].comment});
  const marked = () => view.querySelectorAll(".line.marked").map(r => r.querySelector("button.gutter").id);
  assert.deepEqual(marked(), bothSides);
  assert.equal(view.querySelectorAll(".annotation").length, 1);
  assert.match(view.querySelector(".annotation header strong").textContent, /old 38-39 → new 44-45/);
  view.querySelectorAll("button").find(b => b.textContent === "Full file").click();
  await flush();
  assert.deepEqual(marked(), ["line-working-44", "line-working-45"]);
  assert.equal(view.querySelectorAll(".annotation").length, 1);
  view.querySelector(".annotation").querySelectorAll("button").find(b => b.textContent === "Edit").click();
  await flush();
  assert.ok(gutter("base-38"));
  assert.equal(doc.getElementById("note-range").value, expected);
  doc.getElementById("note-comment").value = "Check both defaults.";
  doc.getElementById("note-editor").dispatchEvent({type: "submit"});
  await flush();
  assert.deepEqual(writes[1], {action: "edit", file: 0, patchID: "diff", id: "replacement", version: "v1",
    range: expected, comment: "Check both defaults."});
  doc.getElementById("findings-tab").click();
  await flush();
  const jump = view.querySelector(".card .jump");
  assert.equal(jump.textContent, "old 38-39 → new 44-45");
  jump.click();
  await flush();
  assert.equal(doc.activeElement.id, "note-replacement");
  assert.deepEqual(marked(), bothSides);
});

test("Full file accepts ranges on short unchanged, changed and deleted files", async t => {
  const source = Array.from({length: 27}, (_, i) => "// " + (i + 1));
  for (const status of ["=", "M", "D"]) await t.test(status, async () => {
    const file = {...baseReview.files[0], path: "github.com/henvic/pgtools/sqltest/quick.go", module: "github.com/henvic/pgtools", status};
    let rows = [];
    if (status === "M") rows = [{old: 2, new: 2, text: " // 2"}, {text: "@@ -20 +20 @@"}, {old: 20, new: 20, text: " // 20"}];
    if (status === "D") rows = source.map((text, i) => ({old: i + 1, text: "-" + text}));
    let request;
    const {doc} = createHarness(async (url, opts) => {
      if (url === "api/review") return jsonResponse({...baseReview, files: [file], capabilities: false});
      if (isNotesRead(url, opts)) return jsonResponse({count: 0, notes: []});
      if (url === "api/file?id=0") return jsonResponse({patchID: "diff", sourceID: "contents", rows, notes: [], source});
      if (url === "api/notes" && opts?.method === "POST") {
        request = JSON.parse(opts.body);
        return jsonResponse({ok: true});
      }
      throw new Error("unexpected fetch: " + url);
    }, undefined, "/example.org/app/files/" + file.path + "?view=full");
    await flush();
    const view = doc.getElementById("view");
    view.querySelectorAll("button").find(b => b.textContent === "Full file").click();
    await flush();
    const grid = view.querySelector(".codegrid");
    assert.equal(grid.querySelectorAll("button.gutter").length, 27);
    const side = status === "D" ? "base" : "working";
    for (const line of [27, 1]) {
      grid.dispatchEvent({type: "click", target: doc.getElementById("line-" + side + "-" + line)});
      await flush();
    }
    const range = (status === "D" ? "old " : "") + "1-27";
    assert.equal(doc.getElementById("note-range").value, range);
    doc.getElementById("note-comment").value = "Check the whole file.";
    doc.getElementById("note-editor").dispatchEvent({type: "submit"});
    await flush();
    assert.deepEqual(request, {action: "add", file: 0, sourceID: "contents", range, comment: "Check the whole file."});
  });
});

test("large Full file opens offscreen capability and Findings links with their annotations", async () => {
  const file = baseReview.files[0];
  const source = Array.from({length: 4097}, (_, i) => "// " + (i + 1));
  source[source.length - 1] = 'os.ReadFile("last")';
  const location = {path: file.path, line: source.length, start: 0, end: 11, function: "os.ReadFile"};
  const note = {id: "late", version: "v1", file: 0, old: false, sourceID: "contents",
    start: 2123, end: 2124, comment: "Check the generated value."};
  const load = initialURL => createHarness(async url => {
    if (url === "api/review") return jsonResponse({...baseReview, files: [file]});
    if (url === "api/notes?summary=1" || url === "api/notes") return jsonResponse({count: 1, notes: [note]});
    if (url.startsWith("api/capabilities?module=")) return jsonResponse({capabilities: []});
    if (url === "api/file?id=0") return jsonResponse({patchID: "diff", sourceID: "contents", source,
      rows: [{new: 1, text: "+// 1"}], notes: [note], capabilityPackage: file.module,
      capabilityReport: {gained: ["FILES"], capabilities: [{name: "FILES", type: "direct", locations: [location]}]}});
    throw new Error("unexpected fetch: " + url);
  }, undefined, initialURL);
  const {doc, intersect, sandbox} = load();
  await flush();
  doc.getElementById("file-0").click();
  await flush();
  const view = doc.getElementById("view");
  view.querySelectorAll("button").find(b => b.textContent === "Full file").click();
  await flush();
  const grid = view.querySelector(".codegrid");
  assert.ok(doc.getElementById("line-working-1"));
  assert.ok(grid.querySelectorAll("button.gutter").length < 1024);
  assert.equal(doc.getElementById("line-working-" + location.line), null);
  assert.equal(doc.getElementById("note-late"), null);
  assert.ok(grid.textContent.includes(source.at(-1)), "offscreen source text is available to browser Find");

  if (doc.getElementById("file-capability-groups").hidden) {
    view.querySelector('button[aria-controls="file-capability-groups"]').click();
  }
  const group = doc.querySelector("#file-capabilities details");
  group.open = true;
  group.dispatchEvent({type: "toggle"});
  group.querySelector("li button").click();
  await flush();
  const target = doc.getElementById("line-working-" + location.line).closest(".line");
  assert.equal(doc.activeElement, target);
  assert.equal(target.querySelector(".cap-call").textContent, "os.ReadFile");
  assert.equal(view.querySelector(".codebox").getAttribute("aria-label"), "File contents");

  doc.getElementById("findings-tab").click();
  await flush();
  doc.getElementById("notes-content").querySelector(".jump").click();
  await flush();
  const anchor = doc.getElementById("note-late");
  assert.equal(anchor.querySelector(".comment").textContent, note.comment);
  // The initial observation can describe the old scroll position.
  intersect(view.querySelector(".source-chunk"), true);
  assert.equal(doc.getElementById("note-late"), anchor);
  assert.equal(doc.activeElement, anchor);
  for (const n of [note.start, note.end]) {
    assert.ok(doc.getElementById("line-working-" + n).closest(".line").classList.contains("marked"));
  }
  assert.ok(view.querySelectorAll("button.gutter").length < 1024);
  const reopened = load(sandbox.location.href);
  await flush();
  assert.equal(reopened.doc.activeElement?.id, anchor.id);
  assert.equal(reopened.doc.scrolledElement?.id, anchor.id);
  assert.equal(reopened.doc.getElementById("view").querySelector(".codebox").getAttribute("aria-label"), "File contents");
});

test("scrolling away and back keeps a pending note resolution disabled", async () => {
  const source = Array(4097).fill("value()");
  const note = {id: "n1", version: "v1", file: 0, old: false, sourceID: "contents",
    start: 5, end: 5, comment: "Check this call."};
  let requests = 0, finish;
  const {doc, intersect} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, capabilities: false});
    if (isNotesRead(url, opts)) return jsonResponse({count: 1, notes: [note]});
    if (url === "api/file?id=0") return jsonResponse({patchID: "diff", sourceID: "contents",
      source, notes: [note], rows: [{new: 1, text: "+value()"}]});
    if (url === "api/notes" && opts?.method === "POST") {
      assert.equal(JSON.parse(opts.body).action, "resolve");
      requests++;
      return new Promise(resolve => { finish = resolve; });
    }
    throw new Error("unexpected fetch: " + url);
  });
  await flush();
  doc.getElementById("file-0").click();
  await flush();
  const view = doc.getElementById("view");
  view.querySelectorAll("button").find(b => b.textContent === "Full file").click();
  await flush();
  const chunks = view.querySelectorAll(".source-chunk");
  const toggle = () => doc.getElementById("note-n1").querySelector(".resolve-note");
  const original = toggle();
  intersect(chunks[0], true);
  original.click();
  await flush();
  assert.ok(original.disabled);
  view.querySelector(".codebox").focus();
  function scroll(away) {
    intersect(chunks[0], !away);
    intersect(chunks.at(-1), away);
  }
  scroll(true);
  scroll(false);
  assert.ok(toggle() === original, "the pending Resolve button survives scrolling");
  assert.ok(toggle().disabled);
  toggle().click();
  assert.equal(requests, 1);
  finish(jsonResponse({...note, version: "v2", resolved: true}));
  await flush();
  assert.equal(toggle().textContent, "Reopen");
  scroll(true);
  assert.equal(doc.getElementById("note-n1"), null, "completed action releases its offscreen chunk");
  scroll(false);
  assert.equal(toggle().textContent, "Reopen");
  assert.equal(toggle().disabled, false);
});

test("pending note actions survive file mode and Findings filter changes", async t => {
  for (const screen of ["file", "Findings"]) {
    for (const action of ["resolve", "reopen", "delete"]) await t.test(screen + " · " + action, async () => {
      const note = {id: "n1", version: "v1", file: 0, patchID: "diff", old: false, start: 1, end: 1,
        comment: "First note", resolved: action === "reopen"};
      const other = {...note, id: "n2", start: 2, end: 2, comment: "Second note"};
      let notes = [other, note], finish;
      const writes = [];
      const {doc} = createHarness(async (url, opts) => {
        if (url === "api/review") return jsonResponse({...baseReview, capabilities: false});
        if (url === "api/notes?summary=1" || (url === "api/notes" && !opts?.method)) return jsonResponse({count: notes.length, notes});
        if (url === "api/file?id=0") return jsonResponse({patchID: "diff", sourceID: "contents", notes,
          source: ["a", "b"], rows: [{new: 1, text: "+a"}, {new: 2, text: "+b"}]});
        if (url === "api/notes" && opts?.method === "POST") {
          writes.push(JSON.parse(opts.body).action);
          return new Promise(resolve => { finish = resolve; });
        }
        throw new Error("unexpected fetch: " + url);
      });
      await flush();
      const findings = screen === "Findings";
      doc.getElementById(findings ? "findings-tab" : "file-0").click();
      await flush();
      const view = doc.getElementById("view");
      const button = (parent, label) => parent.querySelectorAll("button").find(b => b.textContent === label);
      if (findings) button(view, "All").click();
      else if (action === "reopen") button(view, "Full file").click();
      function card(n) {
        if (!findings) return doc.getElementById("note-" + n.id);
        return view.querySelectorAll(".card").find(c => c.querySelector(".comment")?.textContent === n.comment);
      }
      function startWrite() {
        const c = card(note);
        if (action === "delete") {
          c.querySelector('[role="menuitem"]').click();
          c.querySelector(".danger").click();
        } else c.querySelector(".resolve-note").click();
      }
      const original = card(note);
      startWrite();
      if (findings) {
        authorButton(view, "human").click();
      } else button(view, action === "reopen" ? "Diff" : "Full file").click();
      await flush();

      const current = card(note);
      assert.ok(current !== original, "the current view rebuilt the note controls");
      assert.equal(card(other).querySelector(".resolve-note").disabled, false);
      for (const b of [current.querySelector(".resolve-note"), button(current, "Edit"), current.querySelector(".more-actions")]) {
        assert.equal(b.disabled, true);
        b.click();
      }
      assert.equal(doc.getElementById("note-editor"), null);
      assert.deepEqual(writes, [action]);
      if ((!findings && action === "delete") || (findings && action === "reopen")) {
        finish(jsonResponse({error: "Write interrupted"}, 503));
        await flush();
        assert.match(card(note).textContent, /Write interrupted/);
        assert.equal(card(note).querySelector(".more-actions").disabled, false);
        startWrite();
        assert.deepEqual(writes, [action, action]);
        assert.doesNotMatch(view.textContent, /Write interrupted/);
      }
      doc.body.focus();
      if (action === "delete") {
        notes = [other];
        finish(jsonResponse({ok: true}));
      } else {
        finish(jsonResponse({...note, resolved: action === "resolve", version: "v2"}));
      }
      await flush();
      if (action === "delete") {
        assert.ok(!card(note));
        assert.ok(card(other));
      } else {
        const toggle = card(note).querySelector(".resolve-note");
        assert.equal(toggle.textContent, action === "resolve" ? "Reopen" : "Resolve");
        assert.equal(toggle.disabled, false);
        if (findings) assert.ok(doc.activeElement === toggle, "focus returns to the affected note after filtering");
        else assert.equal(view.querySelectorAll("#note-" + note.id).length, 1);
      }
    });
  }
});

test("resolving in Findings follows the note when its file opens during the write", async t => {
  for (const fileFirst of [true, false]) await t.test(fileFirst ? "file arrives first" : "write arrives first", async () => {
    let note = {id: "n1", version: "v1", file: 0, patchID: "diff", old: false, start: 1, end: 1, comment: "Check this call."};
    let finishFile, finishWrite, writes = 0;
    const {doc} = createHarness(async (url, opts) => {
      if (url === "api/review") return jsonResponse({...baseReview, capabilities: false});
      if (url === "api/notes?summary=1" || (url === "api/notes" && !opts?.method)) return jsonResponse({count: 1, notes: [note]});
      if (url === "api/file?id=0") {
        const snapshot = jsonResponse({patchID: "diff", sourceID: "contents", source: ["a"], rows: [{new: 1, text: "+a"}], notes: [note]});
        if (finishFile) return snapshot;
        return new Promise(resolve => { finishFile = () => resolve(snapshot); });
      }
      if (url === "api/notes" && opts?.method === "POST") {
        assert.equal(JSON.parse(opts.body).action, "resolve");
        writes++;
        return new Promise(resolve => {
          finishWrite = () => {
            note = {...note, version: "v2", resolved: true};
            resolve(jsonResponse(note));
          };
        });
      }
      throw new Error("unexpected fetch: " + url);
    });
    await flush();
    doc.getElementById("findings-tab").click();
    await flush();
    const card = doc.getElementById("notes-content").querySelector(".card");
    card.querySelector(".resolve-note").click();
    card.querySelector(".jump").click();
    await flush();
    const toggle = () => doc.getElementById("note-n1").querySelector(".resolve-note");
    if (fileFirst) {
      finishFile();
      await flush();
      assert.equal(toggle().disabled, true);
      toggle().click();
      finishWrite();
    } else {
      finishWrite();
      await flush();
      finishFile();
    }
    await flush();
    assert.equal(writes, 1);
    assert.equal(toggle().textContent, "Reopen");
    assert.equal(toggle().disabled, false);
    assert.ok(doc.getElementById("note-n1").querySelector(".note-status"));
  });
});

test("a draft on deleted source keeps its base range across offscreen chunks", async () => {
  const source = Array.from({length: 4097}, (_, i) => "// " + (i + 1));
  const file = {...baseReview.files[0], status: "D"};
  let request;
  const {doc, intersect} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, files: [file], capabilities: false});
    if (url === "api/notes?summary=1" || (url === "api/notes" && !opts?.method)) return jsonResponse({count: 0, notes: []});
    if (url === "api/file?id=0") return jsonResponse({patchID: "diff", sourceID: "contents", source,
      rows: source.map((text, i) => ({old: i + 1, text: "-" + text})), notes: []});
    if (url === "api/notes" && opts?.method === "POST") {
      request = JSON.parse(opts.body);
      return jsonResponse({ok: true});
    }
    throw new Error("unexpected fetch: " + url);
  });
  await flush();
  doc.getElementById("file-0").click();
  await flush();
  const view = doc.getElementById("view");
  view.querySelectorAll("button").find(b => b.textContent === "Full file").click();
  await flush();
  const grid = view.querySelector(".codegrid");
  const chunks = grid.querySelectorAll(".source-chunk");
  const gutter = n => doc.getElementById("line-base-" + n);
  // Extending upward moves the editor to the earlier chunk. Cancel should
  // leave keyboard focus beside the editor's last position.
  intersect(chunks.at(-1), true);
  grid.dispatchEvent({type: "click", target: gutter(source.length)});
  await flush();
  intersect(chunks[0], true);
  intersect(chunks.at(-1), false);
  grid.dispatchEvent({type: "click", target: gutter(2)});
  await flush();
  const reverseEditor = doc.getElementById("note-editor");
  assert.equal(reverseEditor.closest(".source-chunk"), chunks[0]);
  reverseEditor.querySelectorAll("button").find(b => b.textContent === "Cancel").click();
  assert.equal(doc.getElementById("discard-draft").open, false);
  await flush();
  assert.equal(doc.activeElement, gutter(2));

  grid.dispatchEvent({type: "click", target: gutter(2)});
  await flush();
  const editor = doc.getElementById("note-editor");
  doc.getElementById("note-comment").value = "Inspect the removed block.";
  intersect(chunks[0], false);
  intersect(chunks.at(-1), true);
  grid.dispatchEvent({type: "click", target: gutter(source.length)});
  await flush();
  const range = "old 2-" + source.length;
  assert.equal(doc.getElementById("note-editor"), editor);
  assert.equal(doc.getElementById("note-range").value, range);
  assert.ok(gutter(source.length).classList.contains("selected-line"));
  // Scroll back through the draft. Every newly mounted chunk must show the
  // selection while earlier chunks can release their individual controls.
  for (let i = chunks.length - 2; i > 0; i--) {
    intersect(chunks[i], true);
    intersect(chunks[i + 1], false);
    assert.ok(chunks[i].querySelector("button.gutter").classList.contains("selected-line"));
  }
  assert.equal(gutter(source.length), null);
  assert.ok(editor.isConnected);
  assert.ok(grid.querySelectorAll("button.gutter").length < 1024);
  editor.dispatchEvent({type: "submit"});
  await flush();
  assert.deepEqual(request, {action: "add", file: 0, sourceID: "contents", range, comment: "Inspect the removed block."});
});

test("Findings opens a source note outside the diff and its actions preserve the anchor", async () => {
  const note = {id: "n1", version: "v1", file: 0, old: false, sourceID: "contents", start: 3, end: 4, comment: "Check this.", rawComment: "Check this."};
  const patch = {id: "n2", version: "v1", file: 0, old: false, patchID: "diff", start: 1, end: 1, comment: "Check the change.", rawComment: "Check the change."};
  const listed = [
    {...note, excerpt: {lines: [{position: 3, new: 3, kind: "source", text: "c"}, {position: 4, new: 4, kind: "source", text: "d"}]}},
    {...patch, excerpt: {lines: [{position: 1, hunk: 1, new: 1, kind: "add", text: "a"}]}}
  ];
  const requests = [];
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, capabilities: false});
    if (isNotesRead(url, opts)) return jsonResponse({count: listed.length, notes: listed});
    if (url === "api/file?id=0") return jsonResponse({patchID: "diff", sourceID: "contents", notes: [note, patch],
      source: ["a", "b", "c", "d"], rows: [{new: 1, text: "+a"}]});
    if (url === "api/notes" && opts?.method === "POST") {
      const req = JSON.parse(opts.body);
      requests.push(req);
      return jsonResponse({...note, resolved: req.action === "resolve", version: "v" + (requests.length + 1)});
    }
    throw new Error("unexpected fetch: " + url);
  });
  await flush();
  doc.getElementById("file-0").click();
  await flush();
  assert.equal(doc.getElementById("note-n1"), null);
  doc.getElementById("findings-tab").click();
  await flush();
  const jump = doc.getElementById("note-actions-" + note.id).closest(".card").querySelector(".jump");
  assert.equal(jump.title, "Open note in full file");
  jump.click();
  await flush();
  assert.equal(doc.getElementById("view").querySelector(".codebox").getAttribute("aria-label"), "File contents");
  for (const id of ["n2", "n1"]) {
    doc.getElementById("note-" + id).querySelectorAll("button").find(b => b.textContent === "Edit").click();
    await flush();
    doc.getElementById("note-comment").value = "Revised.";
    doc.getElementById("note-editor").dispatchEvent({type: "submit"});
    await flush();
  }
  for (const label of ["Resolve", "Reopen"]) {
    const toggle = doc.getElementById("note-n1").querySelector(".resolve-note");
    assert.equal(toggle.textContent, label);
    toggle.click();
    await flush();
  }
  doc.getElementById("note-n1").querySelector('[role="menuitem"]').click();
  doc.getElementById("note-n1").querySelector(".danger").click();
  await flush();
  assert.equal(doc.getElementById("note-n1"), null);
  assert.deepEqual(requests.map(r => [r.action, r.sourceID, r.patchID]), [
    ["edit", undefined, "diff"], ["edit", "contents", undefined], ["resolve", "contents", undefined],
    ["reopen", "contents", undefined], ["delete", "contents", undefined]
  ]);
});

test("Diff lists full-file notes by their starting side and jumps to an offscreen note", async () => {
  const source = Array.from({length: 2400}, (_, i) => "// " + (i + 1));
  let fileLoads = 0;
  const notes = [
    {id: "spanning", start: 2, end: 4, comment: "Starts before the hunk."},
    {id: "inline", start: 4, end: 6, comment: "Starts inside the hunk."},
    {id: "late", start: 2300, end: 2301, comment: "Check near the end."}
  ].map(n => ({...n, file: 0, old: false, sourceID: "contents"}));
  const {doc, intersect} = createHarness(async url => {
    if (url === "api/review") return jsonResponse({...baseReview, capabilities: false});
    if (isNotesRead(url)) return jsonResponse({count: notes.length, notes});
    if (url === "api/file?id=0") {
      fileLoads++;
      return jsonResponse({patchID: "diff", sourceID: "contents", source, notes,
        rows: [{old: 2, new: 3, text: " context"}, {new: 4, text: "+change"}]});
    }
    throw new Error("unexpected fetch: " + url);
  });
  await flush();
  doc.getElementById("file-0").click();
  await flush();
  const view = doc.getElementById("view");
  const group = view.querySelector(".outside-diff-notes");
  assert.equal(group.open, false);
  assert.equal(group.querySelector("summary").textContent, "2 notes start outside this diff");
  group.open = true;
  assert.deepEqual(group.querySelectorAll(".comment").map(c => c.textContent), [notes[0].comment, notes[2].comment]);
  assert.equal(doc.getElementById("line-working-3").closest(".line").classList.contains("marked"), false);
  assert.ok(doc.getElementById("note-inline"));
  assert.equal(doc.getElementById("note-spanning"), null);
  assert.ok(doc.getElementById("line-working-4").closest(".line").classList.contains("marked"));
  group.querySelectorAll("button")[1].click();
  await flush();
  assert.equal(view.querySelector(".outside-diff-notes"), null);
  assert.equal(view.querySelector(".codebox").getAttribute("aria-label"), "File contents");
  assert.equal(fileLoads, 1, "jumping within the loaded file should reuse its source");
  intersect(view.querySelector(".source-chunk"), true);
  assert.equal(doc.activeElement, doc.getElementById("note-late"));
  assert.ok(doc.getElementById("line-working-2301").closest(".line").classList.contains("marked"));
});

test("a mode-only diff lists its full-file note until a pending deletion finishes", async () => {
  const n = {id: "n", file: 0, sourceID: "contents", start: 1, end: 1, comment: "Check mode."};
  let finishDelete;
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, capabilities: false});
    if (isNotesRead(url, opts)) return jsonResponse({count: 1, notes: [n]});
    if (url === "api/file?id=0") return jsonResponse({patchID: "diff", sourceID: "contents", source: ["// contents"],
      notes: [n], rows: [{text: "old mode 100644"}, {text: "new mode 100755"}]});
    if (url === "api/notes" && JSON.parse(opts.body).action === "delete") {
      return new Promise(resolve => { finishDelete = () => resolve(jsonResponse({})); });
    }
    throw new Error("unexpected fetch: " + url);
  });
  await flush();
  doc.getElementById("file-0").click();
  await flush();
  const view = doc.getElementById("view");
  assert.equal(view.querySelector(".outside-diff-notes summary").textContent, "1 note starts outside this diff");
  view.querySelector(".outside-diff-notes").open = true;
  view.querySelector(".outside-diff-notes button").click();
  await flush();
  doc.getElementById("note-n").querySelector('[role="menuitem"]').click();
  doc.getElementById("note-n").querySelector(".danger").click();
  view.querySelectorAll("button").find(b => b.textContent === "Diff").click();
  await flush();
  assert.ok(view.querySelector(".outside-diff-notes"));
  finishDelete();
  await flush();
  assert.equal(view.querySelector(".outside-diff-notes"), null);
  assert.equal(view.querySelector(".line.marked"), null);
});

test("off-hunk status and provenance stay current while editing preserves the original Unicode", async () => {
  const n = {id: "n", file: 0, sourceID: "contents", start: 1, end: 1, tool: "codex", model: "test-model", edited: true,
    comment: "Quoted ⟦U+200B⟧", rawComment: "Quoted \u200b"};
  let finish;
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, capabilities: false});
    if (isNotesRead(url, opts)) return jsonResponse({count: 1, notes: [n]});
    if (url === "api/file?id=0") return jsonResponse({patchID: "p", sourceID: "contents", source: ["old"], notes: [n], rows: []});
    if (url === "api/notes" && opts.method === "POST") return new Promise(resolve => { finish = resolve; });
    throw new Error("unexpected fetch: " + url);
  });
  await flush();
  doc.getElementById("file-0").click();
  await flush();
  const view = doc.getElementById("view");
  const offscreen = () => doc.getElementById("outside-diff-notes");
  const jump = () => offscreen().querySelector("button");
  const toggleMode = name => view.querySelectorAll("button").find(b => b.textContent === name).click();
  for (const resolved of [true, false]) {
    offscreen().open = true;
    jump().click();
    await flush();
    doc.getElementById("note-n").querySelector(".resolve-note").click();
    toggleMode("Diff");
    await flush();
    offscreen().open = true;
    const button = jump();
    button.focus();
    finish(jsonResponse({resolved, version: String(resolved)}));
    await flush();
    assert.equal(jump(), button);
    assert.equal(doc.activeElement, button);
    assert.equal(Boolean(offscreen().querySelector(".note-status")), resolved);
    assert.equal(offscreen().querySelector(".tool-label").textContent, "Codex test-model (edited)");
  }
  jump().click();
  await flush();
  doc.getElementById("note-n").querySelectorAll("button").find(b => b.textContent === "Edit").click();
  await flush();
  assert.equal(doc.getElementById("note-comment").value, n.rawComment);
  assert.equal(doc.getElementById("note-comment").getAttribute("aria-describedby"), "note-escaped-hint");
  assert.equal(doc.getElementById("note-editor").querySelector(".escaped-comment .comment").textContent, n.comment);
});

test("note highlighting visits displayed diff rows across gaps and overlapping ranges", async () => {
  let endReads = 0;
  const notes = [
    {start: 2, end: 3, old: true, tool: "codex", otherStart: 98, otherEnd: 98},
    {start: 10, end: 99, old: true},
    {start: 99, end: 120, old: false, tool: "codex"}
  ].map((n, i) => ({...n, id: "n" + i, comment: "Note", get end() { endReads++; return n.end; }}));
  const {doc} = createHarness(async url => {
    if (url === "api/review") return jsonResponse({...baseReview, capabilities: false});
    if (isNotesRead(url)) return jsonResponse({count: notes.length, notes});
    if (url === "api/file?id=0") return {ok: true, json: async () => ({
      patchID: "p", notes, source: [], rows: [
        {old: 2, new: 2, text: " first"},
        {old: 0, new: 0, text: "@@ -98,3 +98,3 @@"},
        {old: 98, new: 0, text: "-removed"}, {old: 0, new: 98, text: "+added"},
        {old: 99, new: 99, text: " shared"}, {old: 100, new: 100, text: " tail"},
        {old: 121, new: 121, text: " outside"}
      ]
    })};
    throw new Error("unexpected fetch: " + url);
  });
  await flush();
  doc.getElementById("file-0").click();
  await flush();
  const marked = doc.getElementById("view").querySelectorAll(".line.marked");
  assert.deepEqual(marked.map(row => row.querySelector(".code").textContent), [" first", "-removed", "+added", " shared", " tail"]);
  assert.deepEqual(marked.filter(row => row.classList.contains("tool-range")).map(row => row.querySelector(".code").textContent),
    [" first", "+added", " tail"]);
  assert.ok(endReads < 30, "highlighting should not enumerate omitted lines");
});

test("Findings groups visible notes and flags under their own file and counts each kind", async () => {
  const lines = ["prepare()", "check()", "finish()"].map((text, i) =>
    ({position: i + 1, hunk: 1, new: i + 1, kind: "add", text}));
  const notes = lines.map((row, i) => ({
    id: "n" + i, file: i === 2 ? 1 : 0, patchID: i === 2 ? "p1" : "p0", start: row.new, end: row.new,
    comment: "Review " + row.text, tool: i === 0 ? "" : "codex", createdAt: "2026-12-0" + (i + 1) + "T12:00:00Z",
    excerpt: {lines: [row]}
  }));
  let flags = [notes[0], notes[2]].map(n => ({
    file: n.file, patchID: n.patchID, old: false, line: n.start, excerpt: n.excerpt.lines[0].text, row: n.excerpt.lines[0]
  }));
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, capabilities: false});
    if (isNotesRead(url, opts)) return jsonResponse({count: notes.length, notes});
    if (url === "api/flags" && opts?.method === "POST") {
      const request = JSON.parse(opts.body);
      flags = flags.filter(f => f.file !== request.file);
      return jsonResponse({ok: true});
    }
    throw new Error("unexpected fetch: " + url);
  }, () => flags);
  await flush();
  const list = doc.getElementById("notes-content").querySelector(".note-list");
  const groups = () => list.querySelectorAll("section.finding-file");
  function checkGroup(group, file, selectedNotes, flagCount, expectedLines) {
    const heads = group.querySelectorAll("header.finding-file-head");
    assert.equal(heads.length, 1);
    assert.equal(heads[0].querySelector("h3").textContent, baseReview.files[file].path);
    const counts = heads[0].querySelector(".finding-file-count").textContent;
    assert.equal(Number(counts.match(/(\d+) notes?\b/)?.[1] || 0), selectedNotes.length, counts);
    assert.equal(Number(counts.match(/(\d+) flags?\b/)?.[1] || 0), flagCount, counts);
    assert.deepEqual(group.querySelectorAll(".comment").map(c => c.textContent), selectedNotes.map(n => n.comment));
    assert.equal(group.querySelectorAll(".dismiss-flag").length, flagCount);
    assert.deepEqual(group.querySelectorAll(".finding-code code").map(c => c.textContent), expectedLines.map(l => l.text));
  }
  assert.equal(groups().length, 2);
  assert.deepEqual(groups().map(group => group.querySelector(".finding-file-version").textContent),
    ["v1.0.0 → v1.1.0", "v1.1.0"]);
  checkGroup(groups()[0], 0, notes.slice(0, 2), 1, lines.slice(0, 2));
  checkGroup(groups()[1], 1, [notes[2]], 1, [lines[2]]);
  const firstGroup = groups()[0];
  authorButton(doc.getElementById("notes-content"), "human").click();
  checkGroup(groups()[0], 0, [notes[0]], 1, [lines[0]]);
  checkGroup(groups()[1], 1, [], 1, [lines[2]]);
  groups()[1].querySelector(".dismiss-flag").click();
  await flush();
  assert.equal(groups().length, 1, "remove the section once its last visible finding disappears");
  assert.ok(groups()[0] === firstGroup, "the other visible file retains its section");
  checkGroup(groups()[0], 0, [notes[0]], 1, [lines[0]]);
});

test("Default order interleaves full-file ranges, diff notes and flags at their file locations", async () => {
  const source = n => ({position: n, new: n, kind: "source", text: "source " + n});
  const range = Array.from({length: 9}, (_, i) => source(78 + i));
  const removed = {position: 5, hunk: 1, old: 100, before: 100, kind: "del", text: "removed"};
  const added = {position: 6, hunk: 1, new: 100, kind: "add", text: "added"};
  const shifted = {position: 2, hunk: 1, old: 20, before: 90, kind: "del", text: "removed before working line 90"};
  function note(id, anchor, lines) {
    const first = lines[0], last = lines.at(-1);
    return {id, ...anchor, file: 0, version: "v1", old: !first.new, start: first.new || first.old,
      end: last.new || last.old, comment: id, excerpt: {lines}};
  }
  const diff = {patchID: "diff"}, full = {sourceID: "source"};
  const notes = [note("added", diff, [added]), note("removed", diff, [removed]),
    note("range", full, range), note("end", full, [source(120)]), note("shifted", diff, [shifted])];
  const flag = {file: 0, ...diff, line: 42, row: {position: 1, hunk: 1, new: 42, kind: "add", text: "flagged"}};
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse(baseReview);
    if (isNotesRead(url, opts)) return jsonResponse({count: notes.length, notes});
    throw new Error("unexpected fetch: " + url);
  }, () => [flag]);
  await flush();
  const group = doc.querySelector(".finding-file");
  assert.doesNotMatch(group.textContent, /Full file|Diff/);
  assert.deepEqual(group.querySelectorAll(".comment").map(el => el.textContent), ["range", "shifted", "removed", "added", "end"]);
  assert.deepEqual(group.querySelectorAll(".finding-code code").map(el => el.textContent),
    ["flagged", ...range.map(line => line.text), shifted.text, removed.text, added.text, "source 120"]);
});

test("Findings shares diff rows across flags and comments and labels each line by side", async () => {
  const removed = {position: 38, hunk: 2, old: 38, new: 0, kind: "del", text: "switch fileType {"};
  const removedCase = {position: 39, hunk: 2, old: 39, new: 0, kind: "del", text: "case plain:"};
  const added = {position: 40, hunk: 2, old: 0, new: 38, kind: "add", text: "switch kind {"};
  const later = {position: 52, hunk: 3, old: 0, new: 87, kind: "add", text: "return lookup()"};
  const source = {position: 38, old: 0, new: 38, kind: "source", text: added.text};
  const base = {file: 0, patchID: "diff", version: "v1"};
  const notes = [
    {...base, id: "addition", start: 38, end: 38, comment: "Check new cases.", excerpt: {lines: [added]}},
    {...base, id: "switch", old: true, start: 38, end: 39, comment: "Check both deleted lines.", excerpt: {lines: [removed, removedCase]}},
    {...base, id: "case", old: true, start: 39, end: 39, comment: "Why remove plain?", excerpt: {lines: [removedCase]}},
    {...base, id: "later", start: 87, end: 87, comment: "Verify lookup.", excerpt: {lines: [later]}},
    {id: "full", version: "v2", file: 0, sourceID: "source0", start: 38, end: 38, comment: "Full-file anchor.", excerpt: {lines: [source]}},
    {id: "second", version: "v2", file: 1, sourceID: "source1", start: 38, end: 38, comment: "Another file.", excerpt: {lines: [source]}}
  ];
  const flag = {file: 0, patchID: "diff", old: true, line: 38, excerpt: removed.text, row: removed};
  const writes = [];
  const resolutions = [];
  let flags = [flag];
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, capabilities: false});
    if (isNotesRead(url, opts)) return jsonResponse({count: notes.length, notes});
    if (url === "api/flags" && opts?.method === "POST") {
      writes.push(JSON.parse(opts.body));
      flags = [];
      return jsonResponse({ok: true});
    }
    if (url === "api/notes" && opts?.method === "POST") {
      const {id, action} = JSON.parse(opts.body);
      resolutions.push([id, action]);
      return jsonResponse({resolved: true, version: "v2"});
    }
    throw new Error("unexpected fetch: " + url);
  }, () => flags);
  await flush();
  const list = doc.getElementById("notes-content").querySelector(".note-list");
  assert.deepEqual(list.querySelectorAll("h3").map(h => h.textContent), baseReview.files.map(f => f.path));
  assert.equal(list.querySelector(".finding-columns"), null);
  const rows = () => list.querySelectorAll(".finding-code");
  const code = row => row.querySelector("code").textContent;
  assert.deepEqual(rows().filter(r => !r.classList.contains("source")).map(code),
    [removed, removedCase, added, later].map(r => r.text), "physical patch order, including the deletion before working line 38");
  assert.deepEqual(rows().filter(r => r.classList.contains("source")).map(code), [source.text, source.text],
    "the same coordinate on another snapshot or file has independent source evidence");
  const comments = () => list.querySelectorAll(".comment").map(c => c.textContent).sort();
  assert.deepEqual(comments(), notes.map(n => n.comment).sort(), "overlap shares source text while retaining every comment");
  const flagged = rows().find(r => code(r) === removed.text);
  const entries = flagged.parentNode.children;
  assert.equal(entries[entries.indexOf(flagged) - 1].querySelector(".comment").textContent, "Check both deleted lines.");
  assert.match(flagged.getAttribute("aria-label"), /Removed, Base line 38/);
  assert.match(rows().find(r => code(r) === later.text).getAttribute("aria-label"), /Added, Working line 87/);
  assert.equal(flagged.querySelector("a.flag-jump.excerpt-old").textContent, "38");
  assert.equal(flagged.querySelector(".excerpt-new").textContent, "");
  const write = flagged.querySelectorAll("button").find(b => b.textContent === "Write note");
  assert.ok(write, "the flag can still be converted to a note on this code row");
  flagged.querySelector(".dismiss-flag").click();
  await flush();
  assert.deepEqual(writes, [{file: 0, patchID: "diff", old: true, line: 38, flagged: false}]);
  assert.equal(list.querySelector(".dismiss-flag"), null);
  assert.equal(rows().filter(r => code(r) === removed.text).length, 1, "the note still owns the code after flag dismissal");
  assert.deepEqual(comments(), notes.map(n => n.comment).sort());
  doc.getElementById("note-actions-switch").querySelector(".resolve-note").click();
  await flush();
  assert.deepEqual(resolutions, [["switch", "resolve"]]);
  assert.deepEqual(rows().filter(r => r.classList.contains("del")).map(code), [removedCase.text]);
  assert.deepEqual(comments(), notes.filter(n => n.id !== "switch").map(n => n.comment).sort());
});

test("Findings gutters open the exact side and row, and notes share the Files header and actions", async () => {
  const first = {position: 2, hunk: 1, old: 38, new: 44, kind: "context", text: "setup()"};
  const second = {position: 3, hunk: 1, old: 39, new: 45, kind: "context", text: "call()"};
  const removed = {position: 4, hunk: 1, old: 40, new: 0, kind: "del", text: "previous()"};
  const anchor = {version: "v1", file: 0, patchID: "diff"};
  const range = {...anchor, id: "range", start: 44, end: 45, comment: "Check both calls.", excerpt: {lines: [first, second]}};
  const single = {...anchor, id: "single", old: true, start: 40, end: 40, comment: "Why remove this?", tool: "codex", edited: true, excerpt: {lines: [removed]}};
  const notes = [range, single];
  const load = initialURL => createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, capabilities: false});
    if (isNotesRead(url, opts)) return jsonResponse({count: notes.length, notes});
    if (url === "api/file?id=0") return jsonResponse({patchID: "diff", notes, source: [], rows: [
      {text: "@@ -38,3 +44,2 @@"},
      ...[first, second, removed].map(row => ({old: row.old, new: row.new, text: (row.kind === "del" ? "-" : " ") + row.text}))
    ]});
    throw new Error("unexpected fetch: " + url);
  }, undefined, initialURL);
  const {doc, sandbox} = load();
  await flush();
  const get = id => doc.getElementById(id);
  for (const [column, label, gutter] of [["old", "Base line 39", "line-base-39"], ["new", "Working line 45", "line-working-45"]]) {
    const row = get("notes-content").querySelectorAll(".finding-code").find(r => r.querySelector("code").textContent === second.text);
    const jump = row.querySelector("a.finding-jump.excerpt-" + column);
    assert.ok(jump.getAttribute("aria-label").includes(label));
    jump.click();
    await flush();
    assert.equal(sandbox.location.href, jump.href);
    assert.equal(get("modules-tab").getAttribute("aria-current"), "page");
    assert.equal(doc.activeElement.id, gutter, "navigate to the selected coordinate inside the range");
    const reopened = load(sandbox.location.href);
    await flush();
    assert.equal(reopened.doc.activeElement?.id, gutter);
    assert.equal(reopened.doc.scrolledElement?.id, gutter);
    get("findings-tab").click();
    await flush();
  }
  assert.equal(get("note-actions-range").closest("header").querySelector("strong").textContent, "Note · Lines 44-45");
  const actions = () => get("note-actions-single");
  const header = actions().closest("header");
  assert.equal(header.querySelector("strong").textContent, "Note · Base line 40");
  assert.equal(header.querySelector(".tool-label").textContent, "Codex (edited)");
  const more = actions().querySelector(".more-actions");
  const menu = actions().querySelector('[role="menu"]');
  assert.equal(more.popoverTargetElement, menu);
  assert.deepEqual(actions().children.filter(c => c.tagName === "BUTTON").map(b => b.textContent), ["Resolve", "Edit", "⋯"]);
  assert.deepEqual(menu.querySelectorAll('[role="menuitem"]').map(b => b.textContent), ["Delete note…"]);
  header.querySelector(".jump").click();
  await flush();
  assert.equal(doc.activeElement.id, "note-single");
  assert.equal(actions().closest("header").textContent, header.textContent);
  get("findings-tab").click();
  await flush();
  actions().children.find(b => b.textContent === "Edit").click();
  await flush();
  assert.equal(get("note-range").value, "old 40", "editing preserves the removed line as the anchor");
});

test("Findings puts both flag buttons before the line numbers and keeps each side's note action after the code", async () => {
  const row = {position: 5, hunk: 1, old: 48, new: 45, kind: "context", text: "return value"};
  const anchor = {file: 0, patchID: "diff", excerpt: row.text, row};
  let flags = [{...anchor, old: true, line: row.old}, {...anchor, old: false, line: row.new}];
  let finishDismiss;
  const writes = [];
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, capabilities: false});
    if (isNotesRead(url, opts)) return jsonResponse({count: 0, notes: []});
    if (url === "api/file?id=0") return jsonResponse({patchID: "diff", flags, notes: [], source: [], rows: [
      {text: "@@ -48 +45 @@"}, {old: row.old, new: row.new, text: " " + row.text}
    ]});
    if (url === "api/flags" && opts?.method === "POST") {
      const request = JSON.parse(opts.body);
      writes.push(request);
      if (writes.length === 1) return new Promise(resolve => { finishDismiss = resolve; });
      flags = flags.filter(f => f.old !== request.old);
      return jsonResponse({ok: true});
    }
    throw new Error("unexpected fetch: " + url);
  }, () => flags);
  await flush();
  const get = id => doc.getElementById(id);
  const code = () => get("notes-content").querySelector(".finding-code");
  const rowOrder = () => code().querySelectorAll(".dismiss-flag, .excerpt-old, .excerpt-new, code, .write-flag")
    .map(el => el.tagName === "BUTTON" ? el.getAttribute("aria-label").split(" ")[0] : el.textContent);
  assert.deepEqual(rowOrder(), ["Dismiss", "Dismiss", "48", "45", row.text, "Write", "Write"]);
  for (const [side, range] of [["base line 48", "old 48"], ["working line 45", "45"]]) {
    const write = code().querySelectorAll(".write-flag").find(b => b.getAttribute("aria-label").includes(side));
    write.click();
    await flush();
    assert.equal(get("note-range").value, range);
    get("findings-tab").click();
    await flush();
  }
  assert.deepEqual(writes, [], "opening a draft leaves both flags intact");
  const list = get("notes-content").querySelector(".note-list");
  assert.equal(list.querySelectorAll(".finding-code").length, 1);
  const pennants = () => list.querySelectorAll(".finding-code .dismiss-flag");
  assert.deepEqual(pennants().map(b => b.title.split(" in ")[0]), ["Dismiss flag on base line 48", "Dismiss flag on working line 45"]);
  pennants().find(b => b.title.includes("base line 48")).click();
  for (const control of code().querySelectorAll(".dismiss-flag, .write-flag")) {
    assert.equal(control.disabled, control.getAttribute("aria-label").includes("base line 48"));
  }
  finishDismiss(jsonResponse({error: "Disk unavailable."}, 500));
  await flush();
  assert.match(code().querySelector('[role="alert"]').textContent, /Disk unavailable/);
  assert.ok(code().querySelectorAll(".dismiss-flag, .write-flag").every(el => !el.disabled));
  pennants().find(b => b.title.includes("base line 48")).click();
  await flush();
  assert.equal(pennants().length, 1);
  assert.deepEqual(rowOrder(), ["Dismiss", "48", "45", row.text, "Write"]);
  assert.match(pennants()[0].title, /working line 45/);
  pennants()[0].click();
  await flush();
  assert.deepEqual(writes, [
    {file: 0, patchID: "diff", old: true, line: 48, flagged: false},
    {file: 0, patchID: "diff", old: true, line: 48, flagged: false},
    {file: 0, patchID: "diff", old: false, line: 45, flagged: false}
  ]);
  assert.equal(list.querySelector(".finding-code"), null);
  assert.equal(list.querySelector(".finding-columns"), null);
});

test("late flags preserve keyboard focus on the same Findings gutter and side", async () => {
  const first = {position: 5, hunk: 1, old: 37, new: 44, kind: "context", text: "previous()"};
  const second = {position: 6, hunk: 1, old: 38, new: 45, kind: "context", text: "call()"};
  const note = {id: "range", file: 0, patchID: "diff", start: 44, end: 45, comment: "Check both.", excerpt: {lines: [first, second]}};
  let finishFlags;
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, capabilities: false});
    if (isNotesRead(url, opts)) return jsonResponse({count: 1, notes: [note]});
    throw new Error("unexpected fetch: " + url);
  }, () => new Promise(resolve => { finishFlags = resolve; }));
  await flush();
  const list = doc.getElementById("notes-content").querySelector(".note-list");
  const before = list.querySelectorAll("a.finding-jump.excerpt-new").find(b => b.textContent === "45");
  before.focus();
  finishFlags([first, second].flatMap(row => [true, false].map(old => ({
    file: 0, patchID: "diff", line: old ? row.old : row.new, old, excerpt: row.text, row
  }))));
  await flush();
  const after = list.querySelectorAll("a.flag-jump.excerpt-new").find(b => b.textContent === "45");
  assert.equal(after.href, before.href);
  assert.ok(after, "working line 45 now opens its flag");
  assert.ok(doc.activeElement === after, "focus follows the replaced working gutter on the second row");
});

test("Findings displays complete overlapping ranges and keeps flags on their shared rows", async () => {
  const lines = Array.from({length: 120}, (_, i) =>
    ({position: i + 1, hunk: 1, new: i + 20, kind: "add", text: "value" + i}));
  const location = {file: 0, patchID: "diff", version: "v1"};
  const long = {...location, id: "range", tool: "codex", start: 20, end: 139, comment: "Check the range.", excerpt: {lines}};
  const sameRange = {...long, id: "another-range", comment: "Second note on the range."};
  const single = {...location, id: "single", start: 24, end: 24, comment: "Check this one.", excerpt: {lines: [lines[4]]}};
  let finishFlags;
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, capabilities: false});
    if (isNotesRead(url, opts)) return jsonResponse({count: 3, notes: [long, sameRange, single]});
    throw new Error("unexpected fetch: " + url);
  }, () => new Promise(resolve => { finishFlags = resolve; }));
  await flush();
  const list = doc.getElementById("notes-content").querySelector(".note-list");
  const codes = () => list.querySelectorAll(".finding-code code").map(c => c.textContent);
  assert.deepEqual(codes(), lines.map(line => line.text));
  assert.deepEqual(list.querySelectorAll(".finding-code.tool-range code").map(c => c.textContent),
    lines.filter(line => line.new !== single.start).map(line => line.text));
  const entries = list.querySelector(".finding-file").children;
  const first = entries.indexOf(list.querySelector(".finding-code"));
  assert.deepEqual(entries.slice(first - 2, first).map(n => n.querySelector(".comment").textContent),
    [long.comment, sameRange.comment]);
  finishFlags([{file: 0, patchID: "diff", line: 24, row: {...lines[4], text: "val…"}}]);
  await flush();
  assert.equal(list.querySelector(".dismiss-flag").closest(".finding-code").querySelector("code").textContent, lines[4].text);
  assert.deepEqual(codes(), lines.map(line => line.text));

});

test("Findings shows the selected rows and comment for single and mixed ranges", async () => {
  const removed = {old: 4, kind: "del", text: "\tvalue := cache[key]"};
  const added = {new: 7, kind: "add", text: "\tvalue, ok := cache[key]"};
  const guard = {new: 8, kind: "add", text: "\tif !ok { return nil }"};
  const last = {old: 5, new: 9, kind: "context", text: "\treturn value"};
  const shared = {file: 0, patchID: "diff", version: "v1", old: true, start: 4, end: 4};
  const notes = [
    {...shared, id: "removed", comment: "Check removed call", excerpt: {lines: [removed]}},
    {...shared, id: "mixed", end: 5, otherStart: 7, otherEnd: 9, comment: "Check both sides",
      excerpt: {lines: [removed, added, guard, last]}},
    {file: 1, id: "source", version: "v2", sourceID: "src", start: 1, end: 1, comment: "Blank in source",
      excerpt: {lines: [{new: 1, kind: "source", text: ""}]}}
  ];
  const unexpected = [];
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/ai-runs") return jsonResponse([]);
    if (url === "api/review") return jsonResponse(baseReview);
    if (isNotesRead(url, opts)) return jsonResponse({count: notes.length, notes});
    unexpected.push(url);
    throw new Error("unexpected fetch: " + url);
  });
  await flush();
  const cards = doc.getElementById("notes-content").querySelectorAll(".card.note-thread");
  assert.equal(cards.length, notes.length);
  for (const [i, card] of cards.entries()) {
    const {lines} = notes[i].excerpt;
    const rows = card.querySelectorAll(".excerpt-row");
    assert.equal(rows.length, lines.length);
    for (const [j, row] of rows.entries()) {
      const line = lines[j];
      assert.equal(row.querySelector(".excerpt-old").textContent, line.old ? String(line.old) : "");
      assert.equal(row.querySelector(".excerpt-new").textContent, line.new ? String(line.new) : "");
      assert.equal(row.querySelector(".excerpt-mark").textContent, {add: "+", del: "−"}[line.kind] || "");
      assert.ok(row.classList.contains(line.kind));
      if (line.text) assert.equal(row.querySelector("code").textContent, line.text);
      else assert.match(row.querySelector(".blank-line").textContent, /blank line/i);
    }
    assert.equal(card.querySelector(".excerpt-toggle"), null);
    assert.equal(card.querySelector(".excerpt-more"), null);
    assert.equal(card.querySelector(".comment").textContent, notes[i].comment);
    assert.ok(card.textContent.indexOf(notes[i].comment) < card.textContent.indexOf(rows[0].textContent));
  }
  assert.match(cards[0].querySelector(".excerpt-row.del").getAttribute("aria-label"), /Removed.*Base line 4/);
  assert.match(cards[1].querySelector(".excerpt-row.add").getAttribute("aria-label"), /Added.*Working line 7/);
  assert.match(cards[1].querySelector(".excerpt-row.context").getAttribute("aria-label"), /Base line 5.*Working line 9/);
  assert.deepEqual(cards.map(card => card.querySelector(".jump").textContent),
    ["Base line 4", "old 4-5 → new 7-9", "Line 1"]);
  assert.deepEqual(unexpected, [], "short selections arrive in the list response");
});

test("Findings shows notes from other diffs in a read-only disclosure on an empty review", async () => {
  const path = "example.org/dep/removed.go";
  const unexpected = [];
  const otherDiffNotes = [
    {path, old: true, start: 4, end: 7, comment: "Check the old bound", resolved: true, tool: "codex", model: "fixture-model", edited: true},
    {path, old: false, start: 12, end: 12, comment: "Follow up"}
  ];
  const {doc} = createHarness(async url => {
    if (url === "api/ai-runs") return jsonResponse([]);
    if (url === "api/review") return jsonResponse({...baseReview, files: [], capabilities: false});
    if (url === "api/notes?summary=1") return jsonResponse({count: 0});
    if (url === "api/notes") return jsonResponse({count: 0, notes: [], otherDiffNotes});
    unexpected.push(url);
    throw new Error("unexpected fetch: " + url);
  });
  await flush();
  doc.getElementById("findings-tab").click();
  await flush();
  const content = doc.getElementById("notes-content");
  assert.equal(doc.getElementById("findings-count").textContent, "0");
  assert.equal(content.querySelector(".empty").textContent, "No open notes in this review.");
  const history = content.querySelector("details");
  assert.equal(history.open, false);
  assert.equal(history.querySelector("summary").textContent, "Notes from other diffs (2)");
  history.open = true;
  history.dispatchEvent({type: "toggle"});
  assert.deepEqual(history.querySelectorAll("h3").map(el => el.textContent), [path]);
  const [tool, human] = history.querySelectorAll("article");
  assert.equal(tool.querySelector("header").textContent, "Original base lines 4-7 · Resolved · Codex fixture-model (edited)");
  assert.equal(tool.querySelector(".comment").textContent, otherDiffNotes[0].comment);
  assert.match(human.textContent, /Original working-tree line 12 · Open · Human-written/);
  assert.equal(human.querySelector(".comment").textContent, otherDiffNotes[1].comment);
  assert.equal(history.querySelector("button, a, input, textarea"), null);
  assert.equal(history.querySelector(".note-excerpt"), null);
  for (const [author, expected] of [["ai", otherDiffNotes[0]], ["human", otherDiffNotes[1]]]) {
    authorButton(doc, author).click();
    const filtered = content.querySelector("details");
    assert.equal(filtered.open, true);
    filtered.dispatchEvent({type: "toggle"});
    assert.deepEqual(filtered.querySelectorAll(".comment").map(el => el.textContent), [expected.comment]);
  }
  assert.deepEqual(unexpected, [], "historical notes must not fetch current file contents");
});

test("historical source and diff notes identify their original context", async () => {
  const {sandbox} = createHarness(async url => {
    if (url === "api/review") return jsonResponse({...baseReview, files: [], capabilities: false});
    if (isNotesRead(url)) return jsonResponse({count: 0, notes: []});
    throw new Error("unexpected fetch: " + url);
  });
  await flush();
  const n = {path: "example.org/dep/file.go", start: 5, end: 5, comment: "Check bounds."};
  const history = sandbox.otherDiffNotes([{...n, sourceID: "contents"}, {...n, patchID: "diff"}]);
  assert.equal(history.querySelector("summary").textContent, "Notes from earlier reviews (2)");
  history.open = true;
  history.dispatchEvent({type: "toggle"});
  const [source, patch] = history.querySelectorAll("article");
  assert.match(source.textContent, /Earlier file contents · Original working-tree line 5/);
  assert.match(patch.textContent, /Other diff · Original working-tree line 5/);
  assert.equal(history.querySelector("button, a, input, textarea"), null);
});

test("Findings list resolves notes, filters by status and author", async () => {
  const noteRecords = [
    {id: "n1", version: "v1", file: 0, patchID: "patch-0", old: false, start: 1, end: 1, comment: "Human review note", rawComment: "Human review note", resolved: false},
    {id: "n2", version: "v2", file: 0, patchID: "patch-0", old: false, start: 2, end: 2, tool: "codex", model: "gpt-5.4", comment: "AI note", rawComment: "AI note", resolved: false}
  ];
  const {doc, sandbox} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, capabilities: false});
    if (url === "api/notes?summary=1") return jsonResponse({count: noteRecords.length});
    if (url === "api/notes" && !opts?.method) return jsonResponse({count: noteRecords.length, notes: noteRecords, warning: ""});
    if (url === "api/notes" && opts?.method === "POST") {
      const req = JSON.parse(opts.body);
      const target = noteRecords.find(n => n.id === req.id);
      target.resolved = req.action === "resolve";
      target.version = target.version + "-next";
      return jsonResponse(target);
    }
    throw new Error("unexpected fetch: " + url);
  });
  await flush();

  doc.getElementById("findings-tab").click();
  await flush();
  assert.equal(doc.getElementById("notes-content").querySelectorAll(".card").length, 2);

  authorButton(doc, "human").click();
  assert.equal(doc.getElementById("notes-content").querySelectorAll(".card").length, 1);
  authorButton(doc, "all").click();
  assert.equal(doc.getElementById("notes-content").querySelectorAll(".card").length, 2);

  // Resolve first note -> disappears from default Open filter, appears under Resolved filter.
  doc.getElementById("notes-content").querySelector(".resolve-note").click();
  await flush();
  assert.equal(doc.getElementById("notes-content").querySelectorAll(".card").length, 1);
  const resolvedBtn = doc.getElementById("notes-content").querySelectorAll(".switch button").find(b => b.textContent === "Resolved");
  resolvedBtn.click();
  assert.equal(doc.getElementById("notes-content").querySelectorAll(".card").length, 1);

});

test("module filtering combines with file scope and follows navigation and writes", async () => {
  const first = baseReview.files[0], mod = "example.org/dep/sub";
  const files = [first, {...first, id: 1, module: mod, path: mod + "/sub.go"},
    {...first, id: 2, module: "example.org/empty", path: "example.org/empty/file.go"}];
  const n = {version: "v1", file: 0, patchID: "diff", start: 1, end: 1, comment: "Parent note"};
  let notes = [{...n, id: "parent"}, {...n, file: 1, id: "open", comment: "Submodule note"},
    {...n, file: 1, id: "ai", tool: "codex", comment: "AI note"}, {...n, file: 1, id: "done", resolved: true}];
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, files, capabilities: false});
    if (url === "api/notes?summary=1") return jsonResponse({count: notes.length, vulnerabilities: 2});
    if (url === "api/file?id=0") return jsonResponse({patchID: "diff", sourceID: "contents", source: ["a"],
      rows: [{new: 1, text: "+a"}], notes: notes.filter(note => !note.file)});
    if (url === "api/notes" && !opts?.method) return jsonResponse({count: notes.length, notes, vulnerabilities: 2,
      otherDiffNotes: [{path: mod + "/old.go", start: 3, end: 3, comment: "History only"}]});
    if (url === "api/notes" && opts?.method === "POST") {
      const request = JSON.parse(opts.body);
      if (request.action === "delete") {
        notes = notes.filter(note => note.id !== request.id);
        return jsonResponse({ok: true});
      }
      const note = notes.find(n => n.id === request.id);
      note.resolved = request.action === "resolve";
      note.version += "-next";
      return jsonResponse(note);
    }
    throw new Error("unexpected fetch: " + url);
  });
  await flush();
  doc.getElementById("findings-tab").click();
  await flush();
  const content = () => doc.getElementById("notes-content");
  const count = () => doc.getElementById("view").querySelector(".review-heading .note-count").textContent;
  const comments = () => content().querySelector(".note-list").querySelectorAll(".comment").map(c => c.textContent);
  const scope = () => doc.getElementById("note-scope");
  const scopeButton = value => scope().querySelectorAll("button").find(b => b.value === value);
  const module = () => doc.getElementById("note-module");
  const clear = () => doc.getElementById("clear-note-module");
  const moduleNames = () => module().querySelectorAll("option").map(o => o.textContent);
  const chooseModule = name => {
    module().value = name;
    module().dispatchEvent({type: "change"});
  };
  assert.equal(count(), "3 open of 4 notes");
  const statusButton = text => content().querySelectorAll(".switch button").find(b => b.textContent === text);
  statusButton("Resolved").click();
  assert.equal(count(), "1 resolved of 4 notes");
  statusButton("All").click();
  assert.equal(count(), "4 notes");
  statusButton("Open").click();
  assert.equal(doc.getElementById("findings-count").textContent, "6");
  assert.deepEqual(scope().querySelectorAll("button").map(b => b.textContent), ["All files", "This file"]);
  assert.equal(scopeButton("all").getAttribute("aria-pressed"), "true");
  assert.equal(scopeButton("file").disabled, true);
  assert.equal(module().tagName, "SELECT");
  const group = module().closest(".module-filter");
  assert.equal(group.parentNode, scope().parentNode);
  assert.ok(group.contains(clear()));
  assert.equal(clear().getAttribute("aria-label"), "Clear module filter");
  assert.equal(clear().hidden, true);
  assert.deepEqual(moduleNames(), ["All modules", "example.org/dep (1)", mod + " (3)"]);
  const allModules = module().querySelector("option");
  assert.equal(allModules.value, "");
  assert.equal(allModules.disabled || allModules.hidden, false);
  chooseModule(mod);
  assert.equal(clear().hidden, false);
  assert.equal(scopeButton("all").getAttribute("aria-pressed"), "true");
  assert.deepEqual(comments(), ["Submodule note", "AI note"]);
  assert.equal(count(), "2 open of 4 notes");
  chooseModule("");
  assert.equal(clear().hidden, true);
  assert.equal(count(), "3 open of 4 notes");
  chooseModule(mod);
  authorButton(content(), "human").click();
  assert.equal(count(), "1 open of 4 notes");
  content().querySelector(".resolve-note").click();
  await flush();
  assert.equal(count(), "0 open of 4 notes");
  assert.equal(content().querySelector(".empty").textContent, "No open human-written notes in " + mod + ".");
  doc.getElementById("file-0").click();
  await flush();
  doc.getElementById("findings-tab").click();
  await flush();
  assert.equal(module().value, mod);
  assert.equal(scopeButton("file").disabled, false);
  scopeButton("file").click();
  assert.equal(module().value, mod);
  assert.equal(scopeButton("file").getAttribute("aria-pressed"), "true");
  const statusAll = content().querySelectorAll(".switch button").find(b => b.textContent === "All");
  statusAll.click();
  assert.equal(count(), "0 of 4 notes", "the current file and chosen module must both match");
  assert.deepEqual(comments(), []);
  assert.equal(content().querySelector(".empty").textContent, "This file is outside the selected module (" + mod + ").");
  clear().click();
  assert.equal(module().value, "");
  assert.equal(doc.activeElement, module());
  assert.equal(clear().hidden, true);
  assert.equal(scopeButton("file").getAttribute("aria-pressed"), "true");
  assert.equal(statusAll.getAttribute("aria-pressed"), "true");
  assert.equal(authorButton(content(), "human").getAttribute("aria-pressed"), "true");
  assert.deepEqual(comments(), ["Parent note"]);
  chooseModule(first.module);
  assert.equal(scopeButton("file").getAttribute("aria-pressed"), "true");
  const card = content().querySelector(".card");
  card.querySelector('[role="menuitem"]').click();
  card.querySelector(".danger").click();
  await flush();
  assert.equal(scopeButton("file").getAttribute("aria-pressed"), "true");
  assert.equal(module().value, "", "only reset the module after its last note is deleted");
  assert.equal(clear().hidden, true);
  assert.deepEqual(moduleNames(), ["All modules", mod + " (3)"]);
  assert.equal(count(), "0 of 3 notes");
});

test("Reported by lists reviews newest first and filters the file-and-line ordered Findings list", async () => {
  const run = randomUUID();
  const latest = randomUUID(), missingHistory = randomUUID();
  const notes = [
    {id:"laterfile", file:1, start:1, end:1, runID:run},
    {id:"laterline", file:0, start:9, end:9, runID:run},
    {id:"earlierline", file:0, start:2, end:2, runID:missingHistory},
  ].map(n => ({...n, comment:n.id}));
  const {doc} = createHarness(async url => {
    if (url === "api/review") return jsonResponse(baseReview);
    if (url === "api/ai-runs") return jsonResponse([
      {id:latest, provider:"codex", started:"2026-12-10T22:32:00Z"},
      {id:run, provider:"codex", started:"2026-12-10T19:02:00Z"},
    ]);
    if (isNotesRead(url)) return jsonResponse({count:notes.length, notes});
    throw new Error("unexpected fetch: " + url);
  });
  await flush();
  const controls = () => doc.querySelector(".note-controls");
  const select = () => controls().querySelector(".run-filter select");
  const comments = () => doc.querySelector(".note-list").querySelectorAll(".comment").map(el => el.textContent);
  assert.equal(controls().children.at(-1), select().parentNode);
  assert.match(select().parentNode.textContent, /^Reported by /);
  assert.equal(select().querySelector("option").textContent, "All");
  assert.deepEqual(select().querySelectorAll("option").map(o => o.value), ["", latest, run, missingHistory]);
  assert.equal(select().value, "");
  assert.doesNotMatch(controls().textContent, /Sort by|Newest first/);
  assert.deepEqual(comments(), ["earlierline", "laterline", "laterfile"]);
  select().value = run;
  select().dispatchEvent({type:"change"});
  await flush();
  assert.equal(select().value, run);
  assert.deepEqual(comments(), ["laterline", "laterfile"]);
  select().value = "";
  select().dispatchEvent({type:"change"});
  await flush();
  assert.deepEqual(comments(), ["earlierline", "laterline", "laterfile"]);
});

test("the last reviewer or review choice wins and preserves note status", async () => {
  const run = randomUUID();
  const notes = [
    {id: "human", resolved: true},
    {id: "other-ai", tool: "codex", runID: randomUUID(), resolved: true},
    {id: "run-ai", tool: "codex", runID: run, resolved: true},
    {id: "open-ai", tool: "codex", runID: run},
  ].map(n => ({...n, file: 0, start: 1, end: 1, comment: n.id}));
  const {doc, sandbox} = createHarness(async url => {
    if (url === "api/review") return jsonResponse(baseReview);
    if (url === "api/ai-runs") return jsonResponse([]);
    if (isNotesRead(url)) return jsonResponse({count: notes.length, notes});
    throw new Error("unexpected fetch: " + url);
  });
  const select = () => doc.querySelector(".run-filter select");
  const chooseRun = async id => {
    select().value = id;
    select().dispatchEvent({type: "change"});
    await flush();
  };
  const visible = () => doc.querySelector(".note-list").querySelectorAll(".comment").map(el => el.textContent).sort();
  const pressed = value => authorButton(doc, value).getAttribute("aria-pressed");
  await flush();
  assert.equal(pressed("all"), "true");
  doc.querySelectorAll(".note-controls button").find(b => b.value === "resolved").click();
  await chooseRun(run);
  assert.equal(pressed("all"), "true");
  assert.deepEqual(visible(), ["run-ai"]);
  authorButton(doc, "human").click();
  await flush();
  assert.equal(select().value, "");
  assert.equal(pagePath(sandbox.location), "/example.org/app/findings");
  assert.equal(pressed("human"), "true");
  assert.deepEqual(visible(), ["human"]);
  await chooseRun(run);
  assert.equal(pressed("ai"), "true");
  assert.deepEqual(visible(), ["run-ai"]);
  await chooseRun("");
  assert.equal(pressed("ai"), "true");
  assert.deepEqual(visible(), ["other-ai", "run-ai"]);
});

test("Known vulnerabilities precedes Review notes and uses the completed scan to choose its default", async () => {
  for (const [findings, unversioned, expectedOpen] of [
    [[], [], false], [[{id: "GO-2026-1234", level: "called"}], [], true], [[], ["example.org/local"], true]
  ]) {
    let finish;
    const {doc} = createHarness(async (url, opts) => {
      if (url === "api/review") return jsonResponse({...baseReview, vulnerabilities: true});
      if (isNotesRead(url, opts)) return jsonResponse({count: 2, notes: []});
      if (url === "api/vulnerabilities") return new Promise(resolve => { finish = resolve; });
      throw new Error("unexpected fetch: " + url);
    });
    await flush();
    const disclosure = doc.getElementById("known-vulnerabilities");
    const sections = doc.getElementById("view").querySelectorAll("#known-vulnerabilities, #notes-heading");
    assert.deepEqual(sections.map(el => el.id), ["known-vulnerabilities", "notes-heading"]);
    const badge = disclosure.querySelector(".vuln-count");
    const state = disclosure.querySelector(".vuln-state");
    assert.deepEqual(disclosure.querySelector("summary").querySelectorAll(".vuln-state, .vuln-count").map(el => el.className),
      ["vuln-count", "vuln-state"]);
    assert.equal(badge.hidden, true);
    assert.equal(state.textContent, "Scanning…");
    finish(jsonResponse({findings, unversioned}));
    await flush();
    assert.equal(badge.hidden, false);
    assert.equal(badge.textContent, String(findings.length));
    assert.equal(disclosure.open, expectedOpen);
    assert.equal(state.hidden, !unversioned.length);
    if (unversioned.length) assert.equal(state.textContent, "Partial scan");
    assert.equal(doc.getElementById("findings-count").textContent, String(2 + findings.length));
  }
});

test("vulnerability scan failure can be retried and respects the reader's disclosure choice", async () => {
  let tries = 0, finish;
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, vulnerabilities: true, capabilities: false});
    if (isNotesRead(url, opts)) return jsonResponse({count: 0, notes: []});
    if (url === "api/vulnerabilities") {
      if (++tries === 1) return jsonResponse({error: "database timed out"}, 504);
      return new Promise(resolve => { finish = resolve; });
    }
    throw new Error("unexpected fetch: " + url);
  });
  await flush();
  const disclosure = doc.getElementById("known-vulnerabilities");
  assert.equal(disclosure.open, true);
  assert.equal(disclosure.querySelector(".vuln-count").hidden, true);
  assert.equal(disclosure.querySelector(".vuln-state").textContent, "Scan failed");
  const retry = disclosure.querySelector("button");
  assert.equal(retry.textContent, "Try again");
  retry.click();
  await flush();
  assert.equal(disclosure.querySelector(".vuln-state").textContent, "Scanning…");
  disclosure.querySelector("summary").click();
  disclosure.open = true; // The fake DOM doesn't implement the summary click's default action.
  finish(jsonResponse({findings: []}));
  await flush();
  assert.equal(disclosure.open, true);
  assert.equal(disclosure.querySelector(".vuln-count").textContent, "0");
  doc.getElementById("modules-tab").click();
  await flush();
  doc.getElementById("findings-tab").click();
  await flush();
  assert.equal(doc.getElementById("known-vulnerabilities"), disclosure);
  assert.equal(disclosure.open, true);
  assert.equal(tries, 2);
});

test("module page reattaches to an all-modules run, filters project vulnerabilities and links to the version comparison", async () => {
  const dep = baseReview.files[0].module;
  const url = "https://deps.dev/go/example.org%2Fdep/v1.0.0/compare?v2=v1.1.0";
  let scanStarts = 0, canceled;
  const job = {id: randomUUID(), started:"2026-01-05T12:00:00Z", moduleCount:1, scope: "all", state: "running", total: 14, reviewed: 5, added: 2, skipped: 0, batches: 2, plannedBatches: 4};
  const {doc} = createHarness(async (path, opts) => {
    if (path === "api/review") return jsonResponse({...baseReview, capabilities: false, vulnerabilities: true, moduleComparisons: {[dep]: url}});
    if (isNotesRead(path, opts)) return jsonResponse({count: 0, notes: []});
    if (path === "api/vulnerabilities") {
      if (!opts?.method) return jsonResponse({error: "No scan available"}, 409);
      scanStarts++;
      return jsonResponse({findings: [
        {id: "GO-1", summary: "First advisory", module: dep, level: "called"},
        {id: "GO-2", summary: "Unrelated advisory", module: "elsewhere.org/other", level: "imported"}
      ]});
    }
    if (path === "api/ai-runs") return jsonResponse([job]);
    if (path.startsWith("api/ai-runs?id=")) return jsonResponse({job,modules:[{...job,target:dep}],events:[]});
    if (path === "api/ai-job/cancel") { canceled = JSON.parse(opts.body); return jsonResponse({}); }
    throw new Error("unexpected fetch: " + path);
  }, () => [], "/example.org/app/modules/" + dep, () => ({latest: job, module: {...job, total: 4, reviewed: 2}, modules: [{...job, target: dep, total: 4, reviewed: 2}]}));
  await flush();
  const view = doc.getElementById("view");
  assert.equal(view.querySelector("h1").textContent, dep);
  assert.equal(view.querySelector(".review-heading a").href, url);
  assert.match(doc.getElementById("job-message").textContent, /All changes.*5 of 14.*Batch 2\/4.*This module 2 of 4/);
  assert.equal(doc.getElementById("module-review").textContent, "View review status");
  const known = doc.getElementById("known-vulnerabilities");
  assert.equal(scanStarts, 0);
  assert.equal(known.querySelector(".vuln-state").textContent, "Not scanned");
  known.querySelector("button").click();
  await flush();
  assert.equal(scanStarts, 1);
  assert.equal(known.querySelector(".vuln-count").textContent, "1");
  assert.match(known.textContent, /First advisory/);
  assert.doesNotMatch(known.textContent, /Unrelated advisory/);
  doc.getElementById("cancel-job").click();
  await flush();
  assert.equal(view.querySelector("h1").textContent, "Agents");
  view.querySelector(".job-modules button").click();
  await flush();
  assert.deepEqual(canceled, {id: job.id, module: dep});
});

test("the model select lists only CLI models and submits the displayed selection", async () => {
  let lookups = 0, body;
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse(baseReview);
    if (isNotesRead(url, opts)) return jsonResponse({count: 0, notes: []});
    if (url === "api/ai-models?provider=codex") {
      lookups++;
      return jsonResponse([{id: "from-cli", name: "Account model"}]);
    }
    if (url === "api/ai-review") {
      body = JSON.parse(opts.body);
      return jsonResponse({});
    }
    throw new Error("unexpected fetch: " + url);
  });
  await flush();
  assert.equal(lookups, 0);
  doc.getElementById("modules-tab").click();
  await flush();
  const section = doc.getElementById("ai-review");
  assert.equal(lookups, 1);
  assert.doesNotMatch(section.textContent, /Review settings|CLI sign-in|timeout|KiB/);
  const field = section.querySelector('[aria-label="Model"]');
  assert.equal(field.tagName, "SELECT");
  assert.deepEqual(field.querySelectorAll("option").map(o => [o.value, o.textContent]), [["from-cli", "Account model"]]);
  assert.equal(field.value, "from-cli");
  section.querySelectorAll("button").find(b => b.textContent === "Review 1 change").click();
  await flush();
  assert.equal(body.model, "from-cli");
  assert.equal(body.scope, "all");
});

test("opening the picker preloads available providers for the first switch", async () => {
  const providers = [...baseReview.aiProviders, {id: "agent", name: "Cursor Agent"}];
  const lookups = [];
  const {doc} = createHarness(async url => {
    if (url === "api/review") return jsonResponse({...baseReview, aiProviders: providers});
    if (isNotesRead(url)) return jsonResponse({count: 0, notes: []});
    if (url.startsWith("api/ai-models?provider=")) {
      const id = url.split("=")[1];
      lookups.push(id);
      return jsonResponse([{id: id + "-model", name: id + " model"}]);
    }
    throw new Error("unexpected fetch: " + url);
  });
  await flush();
  assert.deepEqual(lookups, []);
  doc.getElementById("modules-tab").click();
  await flush();
  assert.deepEqual(lookups, ["codex", "agent"]);
  const section = doc.getElementById("ai-review");
  const select = section.querySelector('[aria-label="Provider"]');
  select.value = "agent";
  select.dispatchEvent({type: "change"});
  await Promise.resolve();
  assert.equal(section.querySelector('[aria-label="Model"]').value, "agent-model");
  assert.doesNotMatch(section.textContent, /Loading models/);
  assert.deepEqual(lookups, ["codex", "agent"]);
});

test("model discovery restores provider choices and permits a CLI default when discovery fails", async () => {
  const providers = [{id: "codex", name: "Codex"}, {id: "claude", name: "Claude Code"}];
  let finishCodex, finishClaude, claudeCalls = 0, codexCalls = 0;
  const submissions = [];
  const {doc, sandbox} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, aiProviders: providers});
    if (isNotesRead(url, opts)) return jsonResponse({count: 0, notes: []});
    if (url === "api/ai-models?provider=codex") {
      codexCalls++;
      return new Promise(resolve => { finishCodex = resolve; });
    }
    if (url === "api/ai-models?provider=claude") {
      if (++claudeCalls === 1) return new Promise(resolve => { finishClaude = resolve; });
      return jsonResponse([{id: "default", name: "Default (recommended)"}, {id: "suggested", name: "Suggested model"}]);
    }
    if (url === "api/ai-review") {
      submissions.push(JSON.parse(opts.body));
      return jsonResponse({error:"Review busy"},409);
    }
    throw new Error("unexpected fetch: " + url);
  });
  const stored = new Map([["vendorseal.ai.model.codex", "previous-custom-id"]]);
  sandbox.localStorage = {getItem: key => stored.get(key), setItem: (key, value) => stored.set(key, value)};
  await flush();
  doc.getElementById("modules-tab").click();
  await flush();
  const section = doc.getElementById("ai-review");
  const provider = section.querySelector('[aria-label="Provider"]'), field = section.querySelector('[aria-label="Model"]');
  const choices = () => field.querySelectorAll("option").map(o => o.value);
  const chooseProvider = id => { provider.value = id; provider.dispatchEvent({type: "change"}); };
  const chooseModel = id => { field.value = id; field.dispatchEvent({type: "change"}); };
  const run = section.querySelectorAll("button").find(b => b.textContent === "Review 1 change");
  assert.match(section.textContent, /Loading models from Codex…/);
  assert.equal(field.getAttribute("aria-busy"), "true");
  assert.equal(run.disabled, false, "reviews can use the provider default while models load");
  assert.equal(claudeCalls, 1, "the background lookup starts while Codex is still loading");
  chooseProvider("claude");
  finishClaude(jsonResponse({error: "catalog offline"}, 503));
  await flush();
  finishCodex(jsonResponse([{id: "codex-only", name: "Codex model"}]));
  await flush();
  assert.deepEqual(choices(), [], "a late response cannot replace the active catalog");
  assert.doesNotMatch(section.textContent, /Loading models/);
  assert.match(section.textContent, /Couldn’t load the model list/);
  assert.equal(run.disabled, false);
  run.click();
  await flush();
  section.querySelectorAll("button").find(b => b.textContent === "Retry").click();
  await flush();
  assert.deepEqual(choices(), ["default", "suggested"]);
  assert.equal(field.value, "default");
  chooseModel("suggested");
  chooseProvider("codex");
  await flush();
  assert.equal(field.value, "codex-only", "a stale preference falls back to the first CLI entry");
  assert.deepEqual(choices(), ["codex-only"]);
  run.click();
  await flush();
  chooseProvider("claude");
  await flush();
  assert.equal(field.value, "suggested");
  run.click();
  await flush();
  chooseModel("default");
  run.click();
  await flush();
  assert.deepEqual(submissions.map(s => [s.provider, s.model]), [["claude", undefined], ["codex", "codex-only"], ["claude", "suggested"], ["claude", "default"]]);
  assert.equal(claudeCalls, 2);
  assert.equal(codexCalls, 1);
});

test("Modules prices checkbox changes while collapsed and expands the same estimate", async () => {
  const prices = [];
  let planRequests = 0;
  let finishFirst;
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review?lines=1") return jsonResponse({...baseReview, moduleLines:{"example.org/dep":{fileLines:[3000]}, "example.org/other":{fileLines:[12]}}, aiProviders:[...baseReview.aiProviders,{id:"agent",name:"Cursor Agent"}], files:[
      ...baseReview.files, {id:2, module:"example.org/other", path:"example.org/other/new.go", status:"A"}
    ]});
    if (isNotesRead(url, opts)) return jsonResponse({count:0, notes:[]});
    if (url === "api/ai-models?provider=codex") return jsonResponse([{id:"first",name:"First"},{id:"second",name:"Second"}]);
    if (url === "api/ai-models?provider=agent") return jsonResponse([{id:"gpt-5.3-codex-xhigh",name:"Codex 5.3 Extra High"}]);
    if (url === "api/ai-plan") planRequests++;
    if (url === "api/ai-estimate") {
      const price = JSON.parse(opts.body);
      prices.push(price);
      const requests = price.promptTokens.length;
      if (!requests) return jsonResponse({inputTokens:0,outputTokensLow:0,outputTokensHigh:0,totalUSD:{low:0,high:0},basis:"Test assumption"});
      const result = {inputTokens:100*requests, outputTokensLow:500*requests, outputTokensHigh:2000*requests,
        rates:[{requests,inputTokens:100*requests,inputUSDPerMillion:1,outputUSDPerMillion:2,inputUSD:.01,outputUSD:{low:.01,high:.03}}],
        totalUSD:{low:4.08853,high:5.00353}, basis:"Test assumption", source:"https://models.dev/api.json", stale:true};
      if (price.model === "first") return new Promise(resolve => { finishFirst = () => resolve(jsonResponse({...result, totalUSD:null, reason:"Obsolete price"})); });
      if (price.provider === "agent") return jsonResponse({...result,totalUSD:null,referenceUSD:result.totalUSD,referenceModel:"openai/gpt-5.3-codex"});
      return jsonResponse(result);
    }
    throw new Error(url);
  }, undefined, "/example.org/app/modules");
  await flush();
  const disclosure = doc.querySelector(".review-cost");
  assert.equal(disclosure.open, false);
  assert.ok(prices.some(p => p.model === "first"), "prices load before opening the disclosure");
  const model = doc.querySelector('.review-toolbar [aria-label="Model"]');
  model.value = "second";
  model.dispatchEvent({type:"change"});
  await flush();
  finishFirst();
  await flush();
  const summary = disclosure.querySelector("summary");
  assert.match(summary.textContent, /≈ \$4\.09–\$5\.00 USD/);
  assert.match(disclosure.textContent, /1 eligible file · 1 excluded/);
  assert.doesNotMatch(disclosure.textContent, /Obsolete/);
  const check = doc.querySelectorAll(".module-table tbody input").find(el => el.getAttribute("aria-label") === "Select example.org/other");
  check.checked = false;
  check.dispatchEvent({type:"change"});
  await flush();
  assert.deepEqual(prices.at(-1).promptTokens, []);
  assert.match(summary.textContent, /≈ \$0\.00 USD/);
  assert.match(disclosure.textContent, /0 eligible files · 1 excluded/);
  const lookups = prices.length;
  check.checked = true;
  check.dispatchEvent({type:"change"});
  assert.match(summary.textContent, /≈ \$4\.09–\$5\.00 USD/);
  assert.equal(prices.length, lookups, "returning to a priced selection is synchronous");
  disclosure.open = true;
  disclosure.dispatchEvent({type:"toggle"});
  await flush();
  assert.equal(prices.length, lookups, "opening the breakdown reuses the visible estimate");
  assert.equal(disclosure.querySelector("button"), null);
  assert.match(disclosure.querySelector("tbody").textContent, /Input100/);
  assert.match(disclosure.textContent, /Stale cached rates/);
  const provider = doc.querySelector('.review-toolbar [aria-label="Provider"]');
  provider.value = "agent";
  provider.dispatchEvent({type:"change"});
  await flush();
  assert.equal(prices.at(-1).model, "gpt-5.3-codex-xhigh");
  assert.match(disclosure.querySelector("summary").textContent, /\$4\.09–\$5\.00 USD at model list price/);
  assert.match(disclosure.textContent, /Public API rates for openai\/gpt-5\.3-codex/);
  assert.equal(disclosure.querySelector("a").href, "https://models.dev/models/openai/gpt-5.3-codex/");
  disclosure.open = false;
  disclosure.dispatchEvent({type:"toggle"});
  await flush();
  assert.match(disclosure.querySelector("summary").textContent, /\$4\.09–\$5\.00 USD at model list price/);
  check.checked = false;
  check.dispatchEvent({type:"change"});
  await flush();
  assert.match(summary.textContent, /≈ \$0\.00 USD/);
  assert.equal(planRequests, 0, "estimating never requests file diffs");
});
