import {randomUUID} from "node:crypto";
import test from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import vm from "node:vm";
import {fileURLToPath} from "node:url";

const dir = path.dirname(fileURLToPath(import.meta.url));
const indexHTML = fs.readFileSync(path.join(dir, "index.html"), "utf8");
const moduleCache = new Map();

function loadModuleSource(name) {
  if (!moduleCache.has(name)) {
    const filePath = path.join(dir, name);
    const source = fs.readFileSync(filePath, "utf8");
    const exports = [];
    let body = source.replace(/^import\s*\{([^}]*)\}\s*from\s*"\.\/([^"]+)";[ \t]*\r?\n?/gm, (_, names, dep) => {
      const bindings = names.split(",").map(s => s.trim()).filter(Boolean).map(spec => {
        const [imported, local] = spec.split(/\s+as\s+/);
        return [imported.trim(), (local || imported).trim()];
      });
      const destructure = bindings.map(([imported, local]) => imported === local ? imported : `${imported}: ${local}`).join(", ");
      return `const {${destructure}} = __import(${JSON.stringify(dep)}, ${JSON.stringify(bindings.map(([i]) => i))});\n`;
    });
    body = body.replace(/^export\s+(async\s+function|function)\s+([A-Za-z_$][A-Za-z0-9_$]*)/gm, (_, kind, id) => {
      exports.push([id, id]);
      return `${kind} ${id}`;
    });
    body = body.replace(/^export\s+(const|let|var)\s+([A-Za-z_$][A-Za-z0-9_$]*)/gm, (_, kind, id) => {
      exports.push([id, id]);
      return `${kind} ${id}`;
    });
    body = body.replace(/^export\s*\{([^}]*)\};?[ \t]*$/gm, (_, names) => {
      for (const spec of names.split(",").map(s => s.trim()).filter(Boolean)) {
        const [local, exported] = spec.split(/\s+as\s+/);
        exports.push([local.trim(), (exported || local).trim()]);
      }
      return "";
    });
    if (/^\s*(?:import|export)\b/m.test(body)) {
      throw new Error("Unsupported ES module syntax in " + name);
    }
    const exportObj = exports.map(([local, exported]) => `${exported}: ${local}`).join(", ");
    const wrapped = `(function(__import) {"use strict";\n${body}\nreturn {${exportObj}};\n})`;
    moduleCache.set(name, {filePath, wrapped});
  }
  return moduleCache.get(name);
}

function evaluateModuleGraph(entry, sandbox) {
  const loaded = new Map();
  const loading = new Set();
  function resolve(name, requiredNames = []) {
    if (!loaded.has(name)) {
      if (loading.has(name)) throw new Error("Circular ES module import: " + name);
      loading.add(name);
      const {filePath, wrapped} = loadModuleSource(name);
      const factory = vm.runInContext(wrapped, sandbox, {filename: filePath});
      const exports = factory((dep, names) => resolve(dep, names));
      loading.delete(name);
      loaded.set(name, exports);
    }
    const mod = loaded.get(name);
    for (const sym of requiredNames) {
      if (!Object.hasOwn(mod, sym)) throw new Error(`${name} does not export ${sym}`);
    }
    return mod;
  }
  return resolve(entry);
}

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
    const styleProps = new Map();
    this.style = {
      setProperty(name, value) { styleProps.set(name, String(value)); },
      getPropertyValue(name) { return styleProps.get(name) ?? ""; },
      removeProperty(name) { styleProps.delete(name); }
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
    const target = this.popoverTargetElement;
    if (target?.open) target.hidePopover();
    else if (target) {
      target.dispatchEvent({type: "beforetoggle", newState: "open"});
      target.open = true;
    }
  }
  focus() { this.ownerDocument.activeElement = this; }
  select() { this.selectionStart = 0; this.selectionEnd = this.value.length; }
  scrollIntoView() { this.ownerDocument.scrolledElement = this; }
  getBoundingClientRect() { return {top: 0, bottom: 0, left: 0, right: 0, height: 0, width: 0}; }
  showModal() { this.open = true; }
  close() { this.open = false; }
  hidePopover() {
    if (this.open) this.dispatchEvent({type: "beforetoggle", newState: "closed"});
    this.open = false;
  }
  contains(node) {
    let cur = node;
    while (cur) {
      if (cur === this) return true;
      cur = cur.parentNode;
    }
    return false;
  }
  matches(selector) {
    if (selector === ":popover-open") return this.open;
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

function createHarness(fetchImpl, readFlags = () => [], initialURL = "/example.org/app/findings", readJob = () => ({}), readLines = () => ({}), readStale = () => ({})) {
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
    localStorage: {getItem: key => key === "vendorseal.access" ? JSON.stringify({project:"/example.org/app", token:"fixture-token", draftID:"fixture-run"}) : key.startsWith("vendorseal.ai.cliAck.") ? "1" : null},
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
      addEventListener(type, fn, opts) {
        if (opts?.signal?.aborted) return;
        if (!windowListeners.has(type)) windowListeners.set(type, []);
        windowListeners.get(type).push(fn);
        opts?.signal?.addEventListener("abort", () => {
          const list = windowListeners.get(type);
          if (!list) return;
          const idx = list.indexOf(fn);
          if (idx >= 0) list.splice(idx, 1);
        }, {once: true});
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
      if (url === "api/module-lines") return jsonResponse(await readLines(opts));
      if (url === "api/stale") return jsonResponse(await readStale(opts));
      if (/^api\/ai-job(?:\?|$)/.test(url)) return jsonResponse(await readJob(url));
      return fetchImpl(url, opts);
    },
    console
  };
  vm.createContext(sandbox);
  Object.assign(sandbox, evaluateModuleGraph("app.js", sandbox));
  return {doc, sandbox, intersect, resize: target => resizes.get(target).callback(), resizes};
}

function jsonResponse(body, status = 200, headers) {
  return {
    ok: status >= 200 && status < 300,
    status,
    headers: headers ? new Map(Object.entries(headers)) : undefined,
    async json() { return structuredClone(body); }
  };
}

test("the launch screen follows real stages and only saves a completed grant", async () => {
  const html = fs.readFileSync(path.join(dir, "open.html"), "utf8");
  const steps = [...html.matchAll(/<li data-stage="(.+?)">(.+?)<\/li>/g)].map(([,stage, text]) => {
    const item = new FakeNode("li", {});
    item.dataset.stage = stage;
    item.textContent = text;
    return item;
  });
  const status = {}, project = {}, list = {children:steps};
  const elements = {"launch-status": status, "launch-project": project, "launch-steps": list};
  for (const id of ["recovery", "retry", "hint", "command", "code", "copy", "details", "output"]) {
    elements["launch-" + id] = {};
  }
  let next, destination, saved, stage = "working", issue, copied;
  const paths = [];
  const location = {hash:"#ticket", replace(path) { destination = path; }};
  const env = {
    location, window: {addEventListener() {}}, crypto: {randomUUID},
    navigator: {clipboard: {writeText: async value => { copied = value; }}},
    history: {replaceState() { location.hash = ""; }},
    document: {getElementById: id => elements[id]},
    localStorage: {getItem() {}, setItem(key, value) { saved = JSON.parse(value); }},
    setTimeout(fn) { next = fn; },
    fetch: async (path, opts) => {
      paths.push(path);
      assert.equal(location.hash, "");
      assert.equal(opts.headers.Authorization, "Bearer ticket");
      const data = stage ? {stage, issue} : {token:"granted"};
      return jsonResponse({...data, project:"/example.org/my%20project"});
    }
  };
  const script = fs.readFileSync(path.join(dir, "open.js"), "utf8");
  vm.runInNewContext(script, {...env});
  await flush();
  assert.equal(project.textContent, "example.org/my project");
  assert.equal(list.hidden, false);
  assert.deepEqual(steps.map(s => s.className), ["done","done","",""]);
  assert.equal(steps[2].getAttribute("aria-current"), "step");
  assert.equal(saved, undefined);
  assert.equal(destination, undefined);
  stage = "compare";
  next();
  await flush();
  assert.equal(steps[3].getAttribute("aria-current"), "step");
  assert.equal(status.textContent, steps[3].textContent);
  stage = null;
  next();
  await flush();
  assert.equal(saved.token, "granted");
  assert.equal(destination, "/example.org/my%20project/modules");

  location.hash = "#ticket";
  next = destination = saved = undefined;
  stage = "base";
  issue = {title:"Could not read the base snapshot", details:"git failed", retry:"one"};
  vm.runInNewContext(script, {...env});
  await flush();
  assert.equal(steps[1].className, "failed");
  assert.match(status.textContent, /base snapshot/);
  assert.equal(elements["launch-details"].open, true);
  assert.equal(elements["launch-command"].hidden, true);
  assert.equal(next, undefined);
  stage = "working";
  issue = {title:"Missing checksums", hint:"Check go.sum", details:"go:\n\tmissing <entry>", command:"go mod tidy", retry:"two"};
  await elements["launch-retry"].onclick();
  assert.equal(paths.at(-1), "/_vendorseal/open?retry=one");
  assert.equal(elements["launch-details"].open, false);
  assert.equal(elements["launch-output"].textContent, issue.details);
  assert.equal(elements["launch-command"].hidden, false);
  await elements["launch-copy"].onclick();
  assert.equal(copied, "go mod tidy");
  assert.equal(next, undefined);
  assert.equal(saved, undefined);
  assert.equal(destination, undefined);
  stage = "locate";
  issue = undefined;
  elements["launch-retry"].onclick();
  await flush();
  assert.equal(elements["launch-recovery"].hidden, true);
  assert.equal(steps[0].getAttribute("aria-current"), "step");
  stage = null;
  next();
  await flush();
  assert.deepEqual(paths.slice(-2), ["/_vendorseal/open?retry=two", "/_vendorseal/open"]);
  assert.equal(saved.token, "granted");
  assert.equal(destination, "/example.org/my%20project/modules");

  // Range comparisons relabel the working step to target dependencies.
  location.hash = "#ticket";
  stage = "working";
  const rangeEnv = {
    ...env,
    fetch: async () => jsonResponse({stage, rangeMode: true, project: "/example.org/my%20project"})
  };
  vm.runInNewContext(script, rangeEnv);
  await flush();
  assert.equal(steps[2].textContent, "Preparing target dependencies");
});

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
    {id: "codex", name: "Codex", auth: "CLI sign-in"},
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
    if (url === "api/review") return jsonResponse({...baseReview, capabilities: false, files});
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

test("existing file links reopen under vendor without adding a history entry", async () => {
  const app = navigationHarness("/example.org/app/files/example.org/dep/file.go?view=full&line=working-1");
  await flush();
  assert.equal(pagePath(app.location), "/example.org/app/vendor/example.org/dep/file.go?view=full&line=working-1");
  assert.equal(app.selectedMode(), "Full file");
  assert.equal(app.history.length, 1);
});

test("direct file links decode paths, restore the requested view on reload, and keep the project path", async () => {
  const files = [{...baseReview.files[0], path: "example.org/dep/f # % ? 巴.go"}];
  const route = "/example.org/app/vendor/example.org/dep/f%20%23%20%25%20%3F%20%E5%B7%B4.go";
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
  const unchanged = navigationHarness("http://127.0.0.1:53601/example.org/app/vendor/example.org/dep/same.go?view=diff");
  await flush();
  assert.equal(unchanged.location.pathname, "/example.org/app/vendor/example.org/dep/same.go");
  assert.equal(pagePath(unchanged.location), "/example.org/app/vendor/example.org/dep/same.go?view=full");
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
  for (const hash of ["/example.org/app/vendor/example.org/dep/missing.go", "/example.org/app/modules/example.org/other", "/example.org/app/vendor/%ZZ"]) {
    const app = navigationHarness(hash);
    await flush();
    assert.equal(app.heading(), "Findings", hash);
    assert.equal(pagePath(app.location), "/example.org/app/findings", hash);
    assert.equal(app.history.length, 1, hash);
    assert.ok(app.get("warning").textContent, hash);
    assert.deepEqual(app.fileReads, [], hash);
  }
  const empty = navigationHarness("/example.org/app/vendor", []);
  await flush();
  assert.equal(pagePath(empty.location), "/example.org/app/vendor");
  assert.match(empty.get("view").textContent, /No dependency files/);
});

test("a link to a removed note keeps its file open and explains the missing target", async () => {
  const file = baseReview.files[0];
  const app = navigationHarness("/example.org/app/vendor/" + file.path + "?view=diff&note=gone");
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
    }, undefined, "/example.org/app/vendor/" + file.path + "?view=diff&note=" + note.id);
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
    assert.equal(pagePath(app.location), "/example.org/app/vendor/example.org/dep/same.go?view=full");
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
  assert.equal(pagePath(new URL(row.href)).split("?")[0], "/example.org/app/vendor/example.org/dep/file.go");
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
  assert.equal(pagePath(app.location), "/example.org/app/vendor/example.org/dep/file.go?view=diff");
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
  const fileURL = "/example.org/app/vendor/example.org/dep/file.go?view=diff";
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
  sandbox.location.visit("/example.org/app/vendor/" + files[0].path);
  await flush();
  assert.equal(typeof finishFirst, "function");
  sandbox.location.visit("/example.org/app/vendor/" + files[1].path + "?view=full");
  await flush();
  finishFirst(jsonResponse(detail));
  await flush();
  assert.equal(pagePath(sandbox.location), "/example.org/app/vendor/" + files[1].path + "?view=full");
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
  assert.equal(pagePath(app.location), "/example.org/app/vendor/" + baseReview.files[0].path + "?view=diff");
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

test("the shortcut guide toggles with ? and blocks review shortcuts while open", async () => {
  const {get} = navigationHarness("/example.org/app/findings");
  await flush();
  const guide = get("keyboard-shortcuts"), main = get("main");
  assert.equal(press(get("filter"), "?"), false);
  assert.equal(guide.open, false);
  main.focus();
  assert.equal(press(main, "?", {shiftKey: true}), true);
  assert.equal(guide.open, true);
  assert.equal(press(guide, "/"), false);
  press(guide, "?", {repeat: true});
  press(guide, "?", {ctrlKey: true});
  press(guide, "?", {isComposing: true});
  assert.equal(guide.open, true);
  assert.equal(press(guide, "?"), true);
  assert.equal(guide.open, false);
  press(main, "?", {repeat: true});
  assert.equal(guide.open, false);
});

test("the guide copies the launch link on request and offers manual copy if blocked", async () => {
  const requests = [], copied = [];
  const {doc, sandbox} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse(baseReview);
    if (isNotesRead(url, opts)) return jsonResponse({count: 0, notes: []});
    if (url === "api/launch-link") {
      requests.push(opts.method);
      return jsonResponse({path: "/_open#ticket"});
    }
    throw new Error("unexpected fetch: " + url);
  });
  sandbox.navigator = {clipboard: {writeText: async url => copied.push(url)}};
  await flush();
  const button = doc.getElementById("copy-launch-link"), result = doc.getElementById("launch-link-result");
  const guide = doc.getElementById("keyboard-shortcuts");
  doc.getElementById("help-button").click();
  assert.deepEqual(requests, []);
  button.click();
  button.click();
  await flush();
  assert.deepEqual(requests, ["POST"]);
  assert.deepEqual(copied, [sandbox.location.origin + "/_open#ticket"]);
  assert.equal(button.textContent, "Copied");
  assert.equal(result.textContent, "");
  assert.equal(result.querySelector("input"), null);

  sandbox.navigator.clipboard.writeText = async () => { throw new Error("denied"); };
  button.click();
  await flush();
  const input = result.querySelector("input");
  assert.equal(input.readOnly, true);
  assert.equal(doc.activeElement, input);
  assert.equal(input.value.slice(input.selectionStart, input.selectionEnd), copied[0]);
  guide.close();
  guide.dispatchEvent({type: "close"});
  assert.equal(button.textContent, "Copy launch link");
  assert.equal(result.querySelector("input"), null);

  doc.getElementById("help-button").click();
  sandbox.navigator.clipboard.writeText = async url => copied.push(url);
  button.click();
  guide.close();
  await flush();
  assert.equal(copied.length, 1);
  assert.equal(result.textContent, "");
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
  assert.equal(details.open, false);
  assert.equal(details.hidden, false);
  details.open = true;
  details.dispatchEvent({type: "toggle"});
  get("keyboard-shortcuts").close();
  get("help-button").click();
  assert.equal(details.open, true);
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

test("startup opens Findings and loads notes and vulnerabilities in parallel", async () => {
  const requests = [];
  let finishScan, finishNotes;
  const {doc} = createHarness(async (url, opts) => {
    requests.push([opts?.method || "GET", url]);
    if (url === "api/ai-runs") return jsonResponse([]);
    if (url === "api/review") return jsonResponse({...baseReview, vulnerabilities: true, warning: "Notebook warning"});
    if (url === "api/vulnerabilities") {
      assert.equal(opts.method, "POST");
      return new Promise(resolve => { finishScan = resolve; });
    }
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
  assert.match(doc.getElementById("view").textContent, /Checking the project/);
  const note = {id: "n", file: 0, start: 2, end: 2, comment: "Check retries."};
  finishNotes(jsonResponse({notes: [note], count: 1, open: 1, warning: "Notebook warning"}));
  await flush();
  assert.equal(doc.getElementById("findings-count").textContent, "1");
  assert.equal(doc.getElementById("notes-content").querySelector(".comment").textContent, note.comment);
  finishScan(jsonResponse({findings: []}));
  await flush();
  assert.deepEqual(requests, [
    ["GET", "api/review"], ["POST", "api/vulnerabilities"], ["GET", "api/ai-runs"], ["GET", "api/notes"]
  ]);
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

function press(target, key, options = {}) {
  const event = {type: "keydown", key, ...options};
  target.dispatchEvent(event);
  for (const handle of target.ownerDocument.listeners.get("keydown")) handle(event);
  return Boolean(event.defaultPrevented);
}

test("sidebar arrows explore modules in place and leave page scrolling alone", async () => {
  const app = navigationHarness("/example.org/app/findings");
  await flush();
  const {get} = app, doc = get("tree").ownerDocument;
  const mast = doc.createElement("header");
  mast.className = "mast";
  for (const key of ["ArrowUp", "ArrowDown"]) {
    assert.equal(press(get("main"), key), false);
  }
  const group = get("module-example.org/dep"), summary = group.querySelector("summary");
  // Desktop body and mast enter the sidebar immediately; mobile body leaves page scrolling alone.
  assert.equal(press(doc.body, "ArrowDown"), true);
  assert.ok(doc.activeElement === summary);
  doc.activeElement = mast;
  assert.equal(press(mast, "ArrowDown"), true);
  assert.ok(doc.activeElement === summary);
  doc.activeElement = doc.body;
  assert.equal(press(doc.body, "n"), false);
  const filter = get("filter");
  press(doc.body, "/");
  assert.equal(doc.activeElement, filter);
  press(filter, "ArrowDown");
  assert.equal(doc.activeElement, summary);
  press(summary, "ArrowLeft");
  assert.equal(group.open, false);
  assert.equal(press(summary, " "), true);
  assert.equal(group.open, true);
  assert.equal(app.heading(), "Findings");
  assert.equal(press(summary, " "), true);
  assert.equal(group.open, false);
  press(summary, "ArrowRight");
  assert.equal(group.open, true);
  assert.equal(doc.activeElement, summary);
  assert.equal(press(summary, "ArrowDown", {shiftKey: true}), false);
  assert.equal(press(summary, "ArrowRight", {shiftKey: true}), false);
  press(summary, "ArrowRight");
  assert.equal(doc.activeElement, get("file-0"));
  press(doc.activeElement, "ArrowLeft");
  assert.equal(doc.activeElement, summary);
  press(summary, "ArrowDown");
  assert.equal(doc.activeElement, get("file-0"));
  press(doc.activeElement, "ArrowRight");
  assert.equal(doc.activeElement, get("main"));
  assert.equal(press(get("main"), "ArrowLeft"), true);
  assert.equal(doc.activeElement, summary);
  assert.equal(app.heading(), "Findings");
  assert.equal(app.history.length, 1);
  filter.focus();
  filter.value = "missing";
  filter.dispatchEvent({type:"input"});
  assert.equal(get("file-0"), null);
  press(filter, "Escape");
  assert.equal(filter.value, "");
  assert.equal(doc.activeElement, filter);
  assert.ok(get("file-0"));
  press(filter, "Escape");
  assert.equal(doc.activeElement, get("main"));
});

test("two right arrows enter a collapsed module before its deferred toggle event", async () => {
  const first = baseReview.files[0];
  const other = {...first, id: 1, module: "other.org/lib", path: "other.org/lib/file.go"};
  const app = navigationHarness("/example.org/app/vendor/" + first.path, [first, other]);
  await flush();
  const summary = app.get("module-" + other.module).querySelector("summary");
  assert.equal(app.get("file-1"), null);
  summary.focus();
  press(summary, "ArrowRight");
  press(summary, "ArrowRight");
  assert.equal(summary.ownerDocument.activeElement.id, "file-1");
  assert.equal(app.heading(), first.path);
});

test("file navigation follows filtered module order through collapsed groups and preserves history", async () => {
  const first = baseReview.files[0];
  const files = [first, {...first, id:1, module:"other.org/lib", path:"other.org/lib/file.go"},
    {...first, id:2, path:"example.org/dep/next.go"}];
  const app = navigationHarness("/example.org/app/vendor/" + first.path, files);
  await flush();
  const {get} = app, main = get("main");
  assert.equal(get("previous-file").disabled, true);
  assert.equal(get("file-position").textContent, "1 of 3");
  press(main, "[");
  assert.equal(app.fileReads.length, 1);
  get("next-file").click();
  await flush();
  assert.equal(app.heading(), files[2].path);
  assert.equal(main.ownerDocument.activeElement, main);
  assert.equal(get("module-other.org/lib").open, false);
  press(main, "]", {shiftKey: true});
  await flush();
  assert.equal(app.heading(), files[1].path);
  assert.equal(get("module-other.org/lib").open, true);
  assert.equal(get("file-position").textContent, "3 of 3");
  assert.equal(get("next-file").disabled, true);
  press(main, "]");
  assert.equal(app.fileReads.length, 3);
  get("previous-file").dispatchEvent({type: "click", button: 0, detail: 0});
  await flush();
  assert.equal(app.heading(), files[2].path);
  assert.equal(main.ownerDocument.activeElement, get("previous-file"));
  get("previous-file").dispatchEvent({type: "click", button: 0, detail: 0});
  await flush();
  assert.equal(app.heading(), first.path);
  assert.equal(get("previous-file").disabled, true);
  assert.equal(main.ownerDocument.activeElement, main);
  get("help-button").click();
  press(get("keyboard-shortcuts"), "?");
  assert.equal(main.ownerDocument.activeElement, get("help-button"));
  press(get("help-button"), "]");
  await flush();
  assert.equal(app.heading(), files[2].path);
  app.history.back();
  await flush();
  assert.equal(app.heading(), first.path);
  app.history.forward();
  await flush();
  assert.equal(app.heading(), files[2].path);
  const filter = get("filter");
  filter.value = "file.go";
  filter.dispatchEvent({type:"input"});
  assert.equal(get("file-position").textContent, "2 files");
  press(main, "]");
  await flush();
  assert.equal(app.heading(), first.path);
  assert.equal(get("file-position").textContent, "1 of 2");
  press(main, "]");
  await flush();
  assert.equal(app.heading(), files[1].path);
  assert.equal(filter.value, "file.go");
  get("previous-file").click();
  await flush();
  assert.equal(app.heading(), first.path);
  filter.value = "no matches";
  filter.dispatchEvent({type:"input"});
  assert.ok(get("next-file").disabled && get("previous-file").disabled);
});

test("Full file stays selected across unchanged files, while Diff remains available on changed files", async () => {
  const files = [...baseReview.files, {...baseReview.files[0], id:2, path:"example.org/dep/last.go"}];
  const app = navigationHarness("/example.org/app/vendor/" + files[0].path, files);
  const main = app.get("main");
  await flush();
  assert.equal(app.get("file-position").textContent, "1 of 2");
  app.get("all").click();
  await flush();
  assert.equal(app.get("file-position").textContent, "1 of 3");
  press(main, "f");
  await flush();
  assert.equal(app.selectedMode(), "Full file");
  for (const key of ["]", "f", "]"]) {
    press(main, key);
    await flush();
    assert.equal(app.selectedMode(), "Full file");
  }
  assert.equal(app.heading(), files[2].path);
  for (const key of ["f", "[", "["]) {
    press(main, key);
    await flush();
  }
  assert.equal(app.heading(), files[0].path);
  assert.equal(app.selectedMode(), "Diff");
});

test("review shortcuts skip pending, reviewed, stale and filtered files and wrap only for u", async () => {
  const files = ["a.go","b.go","hidden.txt","d.go","e.go"].map((name,id) =>
    ({...baseReview.files[0], path:"example.org/dep/" + name, id, reviewed:id === 1}));
  let settle;
  const writes = [];
  const {doc, sandbox} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, files, capabilities:false});
    if (isNotesRead(url, opts)) return jsonResponse({notes:[], count:0});
    if (url.startsWith("api/file?id=")) return jsonResponse({notes:[], rows:[], source:["text"]});
    if (url === "api/reviewed") {
      const body = JSON.parse(opts.body);
      writes.push(body);
      if (body.file === 3) return jsonResponse({error:"file changed"}, 409);
      return new Promise(resolve => { settle = resolve; });
    }
    throw new Error(url);
  }, undefined, "/example.org/app/vendor/" + files[0].path);
  await flush();
  const get = id => doc.getElementById(id), main = get("main");
  get("filter").value = ".go";
  get("filter").dispatchEvent({type:"input"});
  for (const options of [{ctrlKey:true}, {altKey:true}, {metaKey:true}, {isComposing:true}, {repeat:true}]) {
    press(main, "r", options);
  }
  press(get("filter"), "r");
  press(get("file-1"), "r");
  assert.deepEqual(writes, []);
  press(main, "r");
  press(main, "u");
  await flush();
  assert.equal(get("view").querySelector("h1").textContent, files[3].path);
  press(main, "r");
  await flush();
  assert.ok(get("review-current").disabled);
  assert.match(get("review-current").closest("label").title, /File changed on disk/);
  assert.match(get("file-notice").textContent, /File changed on disk/);
  get("file-notice").textContent = "";
  press(main, "r");
  assert.match(get("file-notice").textContent, /File changed on disk/);
  press(main, "u");
  await flush();
  assert.equal(get("view").querySelector("h1").textContent, files[4].path);
  const timers = new Map();
  let nextTimer = 1;
  sandbox.setTimeout = fn => { const id = nextTimer++; timers.set(id, fn); return id; };
  sandbox.clearTimeout = id => timers.delete(id);
  press(main, "u");
  await flush();
  assert.match(get("file-notice").textContent, /No other unreviewed/);
  const firstNotice = [...timers.keys()][0];
  press(main, "u");
  await flush();
  assert.equal(timers.has(firstNotice), false);
  assert.equal(timers.size, 1);
  [...timers.values()][0]();
  assert.equal(get("file-notice").textContent, "");
  settle(jsonResponse({reviewed:true}));
  await flush();
  assert.equal(get("review-file-0").checked, true);
  press(main, "u");
  await flush();
  assert.equal(get("view").querySelector("h1").textContent, files[4].path);
  get("review-file-0").checked = false;
  get("review-file-0").dispatchEvent({type:"change"});
  settle(jsonResponse({reviewed:false}));
  await flush();
  press(main, "u");
  await flush();
  assert.equal(get("view").querySelector("h1").textContent, files[0].path);
  assert.deepEqual(writes, [{file:0, reviewed:true}, {file:3, reviewed:true}, {file:0, reviewed:false}]);
});

test("file shortcuts respect typing, open dialogs and unsaved notes", async () => {
  const first = baseReview.files[0];
  const app = navigationHarness("/example.org/app/vendor/" + first.path,
    [first, {...first, id:1, path:"example.org/dep/next.go"}]);
  await flush();
  const {get} = app;
  get("view").querySelector(".codegrid").dispatchEvent({type:"click", target:get("line-working-1")});
  await flush();
  const comment = get("note-comment");
  comment.value = "Keep this";
  comment.dispatchEvent({type:"input"});
  for (const key of ["]", "u", "f", "r"]) assert.equal(press(comment, key), false);
  for (const key of ["]", "u", "f"]) {
    press(get("main"), key);
    await flush();
    assert.ok(get("discard-draft").open);
    assert.equal(press(get("main"), "r"), false);
    get("keep-editing").click();
    await flush();
    assert.equal(get("note-comment"), comment);
    assert.equal(app.heading(), first.path);
    assert.equal(app.selectedMode(), "Diff");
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
  assert.equal(doc.getElementById("review-bar").hidden, true);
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
  assert.deepEqual(view.querySelectorAll(".review-heading button").map(b => b.textContent), ["Export review"]);
  doc.getElementById("notes-content").querySelector(".file-path").click();
  await flush();
  assert.equal(view.querySelector("h1").textContent, "modules.txt");
  assert.equal(doc.getElementById("module-vendor"), null);
  assert.equal(doc.getElementById("review-current"), null);
});

test("unavailable review marks hide progress and explain why review shortcuts are blocked", async () => {
  const {doc, resize, resizes} = createHarness(async url => {
    if (url === "api/review") return jsonResponse({...baseReview, checklistError: "Cannot read review marks.", capabilities: false});
    if (isNotesRead(url)) return jsonResponse({count: 0, notes: []});
    if (url === "api/file?id=0") return jsonResponse({source: ["work"], rows: [], notes: []});
    throw new Error("unexpected fetch: " + url);
  }, undefined, "/example.org/app/vendor/" + baseReview.files[0].path);
  await flush();
  assert.equal(doc.getElementById("review-progress").hidden, true);
  assert.equal(doc.getElementById("review-bar").hidden, true);
  assert.equal(doc.getElementById("review-current").disabled, true);
  assert.equal(doc.getElementById("review-current").closest("label").title, "Cannot read review marks.");
  for (const key of ["r", "u"]) {
    const notice = doc.getElementById("file-notice");
    notice.textContent = "";
    press(doc.getElementById("main"), key);
    assert.equal(notice.textContent, "Cannot read review marks.");
  }
  const toolbar = doc.getElementById("view").querySelector(".file-tools");
  const main = doc.getElementById("main");
  assert.ok(resizes.has(toolbar));
  toolbar.offsetHeight = 148;
  resize(toolbar);
  assert.equal(main.style.getPropertyValue("--file-header-height"), "148px");
  doc.getElementById("findings-tab").click();
  await flush();
  assert.equal(resizes.has(toolbar), false);
  assert.equal(main.style.getPropertyValue("--file-header-height"), "");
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
  const bar = get("review-bar");
  assert.equal(bar.hidden, false);
  assert.equal(bar.value, 1);
  assert.equal(bar.max, 2);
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
  assert.equal(bar.value, 0);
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
  assert.equal(bar.max, 3);
  get("filter").value = "added.go";
  get("filter").dispatchEvent({type: "input"});
  assert.match(get("review-progress").textContent, /1 of 3 files reviewed/i);
  assert.equal(bar.value, 1);
  assert.equal(bar.max, 3);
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
  assert.equal(get("review-bar").value, 3);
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
  assert.equal(get("review-bar").value, 0);
  const full = get("view").querySelectorAll("button").find(b => b.textContent === "Full file");
  full.click();
  await flush();
  settle(jsonResponse({error: "Disk full."}, 500));
  await flush();
  assert.equal(get("review-current").checked, false);
  assert.equal(get("review-file-0").checked, false);
  assert.match(get("review-error").textContent, /could not save review progress/i);
  assert.match(get("file-notice").textContent, /Disk full/);
  assert.equal(get("review-bar").value, 0);
  get("review-current").checked = true;
  get("review-current").dispatchEvent({type: "change"});
  settle(jsonResponse({reviewed: true}));
  await flush();
  assert.equal(get("review-current").checked, true);
  assert.equal(get("review-file-0").checked, true);
  assert.equal(get("review-error").hidden, true);
  assert.equal(get("file-notice").textContent, "");
  assert.equal(get("review-bar").value, 1);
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
  assert.equal(get("review-bar").value, 1);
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
  let release, signal, fileRequests = 0;
  const methods = [];
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, vulnerabilities: true});
    if (url === "api/notes" || url === "api/notes?summary=1") return jsonResponse({count: 0, open: 0, notes: []});
    if (url === "api/vulnerabilities") {
      assert.equal(opts.method, "POST");
      return jsonResponse({findings: []});
    }
    if (url.startsWith("api/capabilities?module=")) return jsonResponse({capabilities: []});
    if (url === "api/file?id=0") return jsonResponse({capabilityPackage: "dep", source: ["read()"], rows: [{new: 1, text: "+read()"}], notes: []});
    if (url === "api/capabilities?id=0&phase=working") {
      methods.push(opts?.method || "GET");
      if (++fileRequests === 1) {
        signal = opts.signal;
        return new Promise(resolve => { release = resolve; });
      }
      return jsonResponse({capabilities: []});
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
  doc.getElementById("findings-tab").click();
  await flush();
  doc.getElementById("file-0").click();
  await flush();
  assert.equal(fileRequests, 2);
  assert.deepEqual(methods, ["POST", "POST"]);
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
  assert.equal(section.querySelector("header").textContent, "Call sites for new package capabilities in this file");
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
  assert.equal(view.querySelector("#file-capabilities header").textContent, "Capability call sites in this file");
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
  model.click();
  const choice = section.querySelector(".model-option");
  assert.equal(choice.value, "gpt-5.4");
  choice.click();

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
    if (url === "api/ai-models?provider=codex") return jsonResponse([{id:"gpt-6.2-sol", name:"Sol"}]);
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
  const fileButtons = doc.getElementById("view").querySelectorAll(".file-actions button");
  fileButtons.find(b => b.textContent === "AI review").click();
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
  const outcomes = ["review recreated it", "delete landed last", "file changed on disk", "left the file", "changed model"];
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
    const model = section.querySelector(".model-toggle");
    const switched = outcome === "changed model";
    if (switched) {
      assert.equal(model.disabled, false);
      model.click();
      section.querySelector(".model-custom").click();
      const form = section.querySelector(".model-entry");
      form.querySelector("input").value = "other-model";
      form.dispatchEvent({type:"submit"});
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
    assert.equal(run.disabled, false);
    assert.equal(model.disabled, false);
    if (switched) assert.equal(model.value, "other-model");
    assert.ok(doc.activeElement === (switched ? model : run), "focus returns to an available review control");
    if (outcome === "file changed on disk") {
      assert.match(status.textContent, /1 new note.*changed on disk.*Reload the review.*saved notes/);
      assert.equal(doc.getElementById("note-another"), null);
      return;
    }
    assert.equal(Boolean(doc.getElementById("note-finding")), restored);
    assert.ok(doc.getElementById("note-another"));
    assert.doesNotMatch(status.textContent, /Refreshing|Reload/);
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
  assert.equal(section.tagName, "DETAILS");
  assert.equal(section.open, true);
  assert.equal(section.querySelector("summary h2").textContent, "Capslock findings");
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
  assert.equal(section.querySelector(".cap-result.gained").textContent, "1 new package capability · Partial scan");
  assert.equal(section.querySelector(".unchanged"), null);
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
    if (url.endsWith("&phase=working")) return jsonResponse({platform: "linux/arm64", capabilities: [{name: "FILES", type: "direct", count: 0}], comparisonPending: true,
      locationWarnings: [{package: baseReview.files[0].module, reason: "Source positions are ambiguous."}]});
    if (url.endsWith("&phase=comparison")) return new Promise(resolve => { compare = resolve; });
    throw new Error("unexpected fetch: " + url);
  });
  await flush();
  doc.getElementById("module-example.org/dep").querySelector("summary").click();
  await flush();
  const section = doc.getElementById("view").querySelector(".module-capabilities");
  const summary = section.querySelector("summary");
  assert.equal(summary.querySelector(".scan-scope"), null);
  assert.equal(summary.querySelector(".cap-result").textContent, "");
  const group = section.querySelector(".module-all details");
  group.open = true;
  assert.equal(section.querySelector(".switch"), null);
  section.open = false;
  compare(jsonResponse({newCapabilities: []}));
  await flush();
  assert.equal(section.open, false);
  assert.equal(section.querySelector(".switch"), null);
  assert.ok(group.isConnected && group.open && !group.parentNode.hidden);
  assert.equal(summary.querySelector(".unchanged").textContent, "No new package capabilities");
  assert.equal(section.querySelectorAll("details.coverage").length, 1);
  assert.match(section.querySelector("details.coverage").textContent, /Call sites unavailable.*ambiguous/);
});

test("the Capslock header counts distinct gains across packages and direct and transitive calls", async () => {
  const module = baseReview.files[0].module;
  const gains = [
    {name: "FILES", type: "direct", count: 2, packages: [module]},
    {name: "FILES", type: "transitive", count: 3, packages: [module + "/codec"]},
    {name: "NETWORK", type: "direct", count: 4, packages: [module, module + "/codec"]}
  ];
  const {doc} = createHarness(async url => {
    if (url === "api/review") return jsonResponse(baseReview);
    if (isNotesRead(url)) return jsonResponse({count: 0, notes: []});
    if (url.endsWith("&phase=working")) return jsonResponse({platform: "darwin/arm64", capabilities: gains, comparisonPending: true});
    if (url.endsWith("&phase=comparison")) return jsonResponse({newCapabilities: gains});
    throw new Error("unexpected fetch: " + url);
  });
  await flush();
  doc.getElementById("module-" + module).querySelector("summary").click();
  await flush();
  const section = doc.querySelector(".module-capabilities");
  assert.equal(section.querySelector(".gained").textContent, "2 new package capabilities");
  assert.equal(section.querySelector(".scan-scope"), null);
  assert.equal(section.querySelectorAll(".module-gains details").length, 3);
});

test("module Capslock header handles unavailable scans and comparison skips without gains", async () => {
  const module = baseReview.files[0].module;
  {
    const {doc} = createHarness(async url => {
      if (url === "api/review") return jsonResponse(baseReview);
      if (isNotesRead(url)) return jsonResponse({count: 0, notes: []});
      if (url.startsWith("api/capabilities?module=")) {
        return jsonResponse({capabilities: [], unavailable: "This module has no Go packages in the working vendor tree."});
      }
      throw new Error("unexpected fetch: " + url);
    }, undefined, "/example.org/app/modules/" + module);
    await flush();
    const section = doc.querySelector(".module-capabilities");
    assert.equal(section.querySelector(".cap-result").textContent, "Unavailable");
    assert.equal(section.querySelector(".gained"), null);
    assert.equal(section.querySelector(".unchanged"), null);
    assert.match(section.textContent, /no Go packages in the working vendor tree/);
  }
  {
    const {doc} = createHarness(async url => {
      if (url === "api/review") return jsonResponse(baseReview);
      if (isNotesRead(url)) return jsonResponse({count: 0, notes: []});
      if (url.endsWith("&phase=working")) return jsonResponse({capabilities: [], comparisonPending: true});
      if (url.endsWith("&phase=comparison")) {
        return jsonResponse({newCapabilities: [], comparisonSkipped: [{package: module, reason: "base build failed"}]});
      }
      throw new Error("unexpected fetch: " + url);
    }, undefined, "/example.org/app/modules/" + module);
    await flush();
    const section = doc.querySelector(".module-capabilities");
    assert.equal(section.querySelector(".cap-result").textContent, "Partial scan");
    assert.equal(section.querySelector(".gained"), null);
    assert.equal(section.querySelector(".unchanged"), null);
    assert.doesNotMatch(section.textContent, /No package capabilities reported/);
    assert.match(section.querySelector("details.coverage").textContent, /Base comparison unavailable.*base build failed/);
  }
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
  assert.equal(view.querySelector(".cap-result").textContent, "1 new package capability");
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
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, files});
    if (url === "api/reviewed" && opts?.method === "POST") return jsonResponse({reviewed: true});
    if (isNotesRead(url, opts)) return jsonResponse({count: 0, notes: []});
    throw new Error("unexpected fetch: " + url);
  }, undefined, "", undefined, () => Object.fromEntries(files.map(f => [f.module, {added: 3, deleted: 2}])));
  await flush();
  const view = doc.getElementById("view");
  assert.deepEqual(view.querySelectorAll("th").map(th => th.textContent), ["Module", "Version", "Dependency", "± Files", "Changes"]);
  const rows = () => view.querySelectorAll("tbody tr").map(row => row.querySelectorAll("td").map(td => td.textContent));
  assert.deepEqual(rows(), [
    ["example.org/gone", "v2 (removed)", "—", "0/1", "+3", "−2"], ["example.org/new", "v1 (new)", "—", "0/1", "+3", "−2"],
    ["example.org/update", "v3 → v4", "—", "0/1", "+3", "−2"]
  ]);
  // Marking a file reviewed in the sidebar updates the Modules progress cell live.
  const check = doc.getElementById("file-0").parentNode.querySelector(".review-check");
  check.checked = true;
  check.dispatchEvent({type: "change"});
  await flush();
  assert.equal(rows()[1][3], "1/1");
  assert.ok(view.querySelectorAll("tbody tr")[1].querySelector(".module-progress.done"));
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
    if (url === "api/review") return jsonResponse({...baseReview, files, moduleDependencies});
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
  sort("± Files");
  assert.deepEqual(order(), ["b", "a", "c"]);
  sort("± Files");
  assert.deepEqual(order(), ["a", "c", "b"]);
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
    if (url === "api/review") return jsonResponse({...baseReview, moduleDependencies, capabilities: false});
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
  assert.equal(view.querySelector(".requirement-source").textContent, "Indirect requirement · go.mod:12");
  assert.deepEqual(view.querySelectorAll(".import-chain li").map(li => li.textContent), ["example.org/tools/check", name + "/pkg"]);
  why.click();
  assert.equal(why.getAttribute("aria-expanded"), "false");
  assert.equal(view.querySelector(".import-evidence"), null);
  view.querySelector(".module-path").click();
  await flush();
  const trigger = view.querySelector(".review-heading .module-why");
  assert.equal(trigger.textContent, "Why this module?");
  assert.equal(view.querySelector(".import-evidence"), null);
  trigger.click();
  await flush();
  assert.equal(trigger.popoverTargetElement, view.querySelector(".import-popover"));
  assert.ok(trigger.popoverTargetElement.open);
  assert.equal(evidence(), inline);
  trigger.popoverTargetElement.querySelector(".close-imports").click();
  assert.equal(trigger.popoverTargetElement.open, false);
  assert.equal(requests, 1);
});

test("the module header loads the import path on demand and supports retry", async () => {
  const name = baseReview.files[0].module;
  const moduleDependencies = {[name]: {kind: "Unlisted"}};
  const moduleComparisons = {[name]: "https://deps.dev/go/example.org%2Fdep"};
  let requests = 0;
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, moduleDependencies, moduleComparisons, capabilities: false});
    if (isNotesRead(url)) return jsonResponse({count: 0, notes: []});
    if (url === "api/module-why?module=" + encodeURIComponent(name)) {
      assert.equal(opts.method, "POST");
      if (++requests === 1) return jsonResponse({error: "temporarily unavailable"}, 503);
      return jsonResponse({platform: "linux/amd64", packages: [name]});
    }
    throw new Error("unexpected fetch: " + url);
  }, undefined, "/example.org/app/modules/" + name);
  await flush();
  const header = doc.getElementById("view").querySelector(".review-heading");
  assert.deepEqual(header.querySelectorAll(".action").map(el => el.textContent),
    ["Review module changes", "Compare on Open Source Insights ↗", "Why this module?"]);
  const trigger = header.querySelector(".module-why");
  const panel = trigger.popoverTargetElement;
  const close = panel.querySelector(".close-imports");
  assert.equal(panel.popover, "auto");
  assert.equal(requests, 0);
  trigger.click();
  await flush();
  assert.match(panel.textContent, /temporarily unavailable/);
  // Shortcuts do not fire while focus is inside the popover dialog.
  close.focus();
  assert.equal(press(close, "?"), false);
  assert.equal(doc.getElementById("keyboard-shortcuts").open, false);
  assert.equal(press(close, "/"), false);
  assert.equal(doc.activeElement, close);
  assert.equal(press(close, "t"), false);
  assert.equal(doc.activeElement, close);
  // Retrying preserves focus inside the popover instead of dropping it when Retry is removed.
  const retry = panel.querySelector(".quiet");
  retry.focus();
  retry.click();
  assert.equal(doc.activeElement, close);
  await flush();
  assert.equal(panel.querySelector(".import-chain li").textContent, name);
  // Selecting text or moving between the trigger and the popover keeps it open.
  panel.dispatchEvent({type: "focusout", relatedTarget: null});
  assert.equal(panel.open, true);
  panel.dispatchEvent({type: "focusout", relatedTarget: trigger});
  assert.equal(panel.open, true);
  trigger.dispatchEvent({type: "focusout", relatedTarget: close});
  assert.equal(panel.open, true);
  panel.dispatchEvent({type: "focusout", relatedTarget: header.querySelector("#module-review")});
  assert.equal(panel.open, false);
  // Shift+Tab twice leaves via the trigger and should dismiss the popover too.
  trigger.click();
  panel.dispatchEvent({type: "focusout", relatedTarget: trigger});
  trigger.dispatchEvent({type: "focusout", relatedTarget: header.querySelector("a.action")});
  assert.equal(panel.open, false);
  assert.equal(panel.querySelectorAll(".import-chain").length, 1);
  assert.equal(requests, 2);
});

test("the import popover tracks viewport changes with and without CSS anchors while open", async () => {
  const name = baseReview.files[0].module;
  const moduleDependencies = {[name]: {kind: "Indirect"}};
  const {doc, sandbox} = createHarness(async url => {
    if (url === "api/review") return jsonResponse({...baseReview, moduleDependencies, capabilities: false});
    if (isNotesRead(url)) return jsonResponse({count: 0, notes: []});
    if (url.startsWith("api/module-why?")) return jsonResponse({packages: [name]});
    throw new Error("unexpected fetch: " + url);
  }, undefined, "/example.org/app/modules/" + name);
  await flush();
  const trigger = doc.querySelector(".module-why");
  const panel = trigger.popoverTargetElement;
  let rect = {top: 328, bottom: 356};
  trigger.getBoundingClientRect = () => rect;
  trigger.click();
  assert.equal(panel.classList.contains("above"), false);
  // Rotating to landscape leaves too little room below the button.
  sandbox.window.innerHeight = 384;
  rect = {top: 277, bottom: 305};
  sandbox.window.dispatchEvent("resize", {type: "resize"});
  assert.equal(panel.classList.contains("above"), true);
  trigger.click();
  sandbox.window.innerHeight = 800;
  sandbox.window.dispatchEvent("resize", {type: "resize"});
  assert.equal(panel.classList.contains("above"), true);
  // Fallback positioning without CSS anchor support clamps maxHeight, flips above, and tracks resize until closed.
  sandbox.CSS.supports = () => false;
  rect = {top: 100, bottom: 130, left: 900, right: 1050, width: 150, height: 30};
  trigger.click();
  await flush();
  assert.equal(panel.classList.contains("above"), false);
  assert.equal(panel.style.getPropertyValue("--right"), "150px");
  assert.equal(panel.style.top, "130px");
  assert.equal(panel.style.bottom, "auto");
  assert.equal(panel.style.maxHeight, "646px");
  rect = {top: 760, bottom: 790, left: 900, right: 1080, width: 180, height: 30};
  sandbox.window.dispatchEvent("resize", {type: "resize"});
  assert.equal(panel.classList.contains("above"), true);
  assert.equal(panel.style.getPropertyValue("--right"), "120px");
  assert.equal(panel.style.top, "auto");
  assert.equal(panel.style.bottom, "40px");
  assert.equal(panel.style.maxHeight, "736px");
  // Small viewport clamps maxHeight to at least 80px.
  sandbox.window.innerHeight = 100;
  rect = {top: 40, bottom: 70, left: 900, right: 1080, width: 180, height: 30};
  sandbox.window.dispatchEvent("resize", {type: "resize"});
  assert.equal(panel.style.maxHeight, "80px");
  trigger.click();
  assert.equal(panel.open, false);
  // Closing stops resize updates.
  rect = {top: 20, bottom: 50, left: 900, right: 950, width: 50, height: 30};
  sandbox.window.dispatchEvent("resize", {type: "resize"});
  assert.equal(panel.style.getPropertyValue("--right"), "120px");
});

test("a review can use a completed capability scan without rebuilding a preview", async () => {
  let finishScan, submission;
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse(baseReview);
    if (isNotesRead(url, opts)) return jsonResponse({count: 0, notes: []});
    if (url.startsWith("api/capabilities?module=")) return new Promise(resolve => { finishScan = resolve; });
    if (url === "api/ai-models?provider=codex") return jsonResponse([]);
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
  doc.getElementById("ai-review").querySelector(".ai-controls button.action").click();
  await flush();
  assert.equal(submission.capabilities, true);
});

test("Agents opens a saved finding in project context with optional run filtering", async () => {
  const id = randomUUID();
  const job = {id, provider:"codex", started:"2026-01-05T12:00:00Z", state:"complete", target:"example.org/dep", total:1, reviewed:1, skipped:0, added:1};
  const notes=[{id:"fromrun",runID:id,tool:"codex",file:0,start:1,end:1,comment:"Review result"},
    {id:"human",file:1,start:1,end:1,comment:"Human note"}];
  const {doc, sandbox} = createHarness(async url => {
    if(url==="api/review")return jsonResponse(baseReview);
    if(isNotesRead(url))return jsonResponse({count:2,notes});
    if(url==="api/ai-runs")return jsonResponse([job]);
    if(url.startsWith("api/ai-runs?id="))return jsonResponse({job,modules:[{target:job.target}],events:[
      {at:job.started,text:"Saved a finding in example.org/dep/main.go at 1.",note:"fromrun"},
      {at:job.started,text:"Reviewed 1 of 1 files."}
    ]});
    throw new Error("unexpected fetch: "+url);
  },undefined,"/example.org/app/agents/"+id);
  await flush();
  assert.equal(doc.querySelector(".run-activity").open, false);
  assert.equal(doc.querySelector(".stream-status").hidden, true);
  assert.equal(doc.querySelector(".ai-skips").hidden, true);
  assert.equal(doc.querySelector(".run-event-findings summary").textContent, "1 finding saved · 1 of 1 file reviewed");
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
    if (url === "api/review") return jsonResponse(baseReview);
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
  const findings = disclosure.querySelector("details.run-event-findings");
  assert.equal(findings.open, false);
  findings.open = true;
  const first = findings.querySelector("a");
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
  assert.equal(disclosure.querySelector(".run-event-findings"), findings);
  assert.equal(findings.open, true);
  const summaries = () => disclosure.querySelectorAll(".run-event-findings summary").map(el => el.textContent);
  assert.deepEqual(summaries(), ["2 findings saved · 2 of 3 files reviewed", "1 finding saved"]);
  assert.deepEqual(disclosure.querySelectorAll("a").map(a => a.textContent), ["internal/a.go:14–19", "internal/a.go:old 27–29", "b.go:2"]);
  assert.equal(disclosure.querySelectorAll("time").length, 3);
  assert.equal(first.title, module + "/sub/internal/a.go:14–19");
  disclosure.open = false;
  const midnight = new Date(2027, 0, 1).toISOString();
  const resumed = new Date(2027, 0, 4, 8).toISOString();
  events.push(
    {at:midnight, path:module + "/b.go", location:"3", note:"d"},
    {at:resumed, text:"Review continued."},
    {at:resumed, text:"Reviewed 3 of 3 files."}
  );
  await sandbox.refreshJobStatus();
  assert.equal(disclosure.open, false);
  const dayFormat = new Intl.DateTimeFormat(undefined, {dateStyle:"long"});
  assert.deepEqual(disclosure.querySelectorAll(".run-event-day").map(el => el.textContent),
    [at, midnight, resumed].map(value => dayFormat.format(new Date(value))));
  assert.deepEqual(summaries(), ["2 findings saved · 2 of 3 files reviewed", "1 finding saved", "1 finding saved"]);
  assert.match(disclosure.textContent, /Reviewed 3 of 3 files\./);
  assert.deepEqual(offsets, [0, 2, 5]);
});

test("Agents inlines conversation messages and live replies inside Activity stream", async () => {
  const id = randomUUID(), at = "2026-01-05T12:00:00Z";
  const job = {id, provider:"agy", auth:"CLI sign-in", target:"example.org/dep", started:at, state:"running", total:2, reviewed:0, skipped:0};
  const events = [
    {at, role:"request", message:"requestkey"},
    {at, text:"Starting agy review request."}
  ];
  const bodies = [];
  let latest = job;
  const {doc, sandbox} = createHarness(async url => {
    if (url === "api/review") return jsonResponse({...baseReview, aiProviders: [...baseReview.aiProviders, {id: "agy", name: "Antigravity", auth:"API key"}]});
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
  assert.equal(doc.querySelector(".run-conversation"), null);
  const activity = doc.querySelector(".run-activity");
  assert.equal(activity.open, false);
  assert.deepEqual(bodies, []);
  assert.equal(activity.querySelector(".conversation-draft"), null);
  // Paired request + activity text produces a single expandable row without duplicating the line.
  const messages = () => activity.querySelectorAll(".run-event-message:not(.live)");
  assert.equal(messages().length, 1);
  assert.equal(messages()[0].querySelector("summary").textContent, "Starting agy review request.");

  // Opening Activity stream enables live draft polling and renders the inline live row.
  activity.open = true;
  activity.dispatchEvent({type:"toggle"});
  await sandbox.refreshJobStatus();
  assert.equal(activity.querySelector(".conversation-draft").textContent, "Visible reply in progress");
  assert.equal(activity.querySelector(".run-event-message.live summary").textContent, "Antigravity is replying…");
  const input = messages()[0];
  input.open = true;
  input.dispatchEvent({type:"toggle"});
  await flush();
  assert.equal(input.querySelector("pre").textContent, "<button>message text</button>");
  assert.equal(input.querySelector("button"), null);

  // Paired response text + reply upgrades the response row in place; partial replies add their own row.
  events.push(
    {at, text:"Received agy response."},
    {at, role:"reply", message:"replykey"},
    {at, text:"Received agy response."}, // unrecorded reply stays plain text
    {at, role:"partial", message:"partialkey"}
  );
  Object.assign(job, {done:true, state:"failed", error:"Antigravity reported review status ERROR"});
  await sandbox.refreshJobStatus();
  await flush();
  assert.deepEqual(bodies, ["requestkey"], "messages stay collapsed until expanded");
  assert.equal(activity.querySelector(".conversation-draft"), null);
  assert.deepEqual(messages().map(m => m.querySelector("summary").textContent), [
    "Starting agy review request.",
    "Received agy response.",
    "Partial agy response."
  ]);
  const replyRow = messages()[1];
  replyRow.open = true;
  replyRow.dispatchEvent({type:"toggle"});
  await flush();
  assert.deepEqual(bodies, ["requestkey", "replykey"]);
  assert.equal(doc.querySelector(".agents-page").querySelector(".warning").textContent, "");
  assert.equal(doc.querySelector(".run-history .job-state").textContent, "Failed");
  assert.match(activity.textContent, /review status ERROR/);
  latest = {...job, id:randomUUID(), state:"running", done:false};
  await sandbox.refreshJobStatus();
  assert.equal(doc.querySelector(".continue-run").disabled, true);
  assert.deepEqual(bodies, ["requestkey", "replykey"]);
  latest = {...latest, state:"complete", done:true};
  Object.assign(job, {done:true, state:"interrupted", error:""});
  await sandbox.refreshJobStatus();
  assert.equal(doc.querySelector(".continue-run").hidden, false);
  assert.equal(doc.querySelector(".continue-run").disabled, false);
  assert.match(doc.querySelector(".run-detail .overview-summary").textContent, /Antigravity · via CLI/);
  assert.equal(doc.querySelector(".continue-run").textContent, "Continue run · via API key");
});

test("Agents explains when a Codex run has no saved model for API-key authentication", async () => {
  const id = randomUUID();
  const job = {id, provider:"codex", auth:"CLI sign-in", target:"example.org/dep", started:"2026-01-05T12:00:00Z",
    state:"failed", done:true, total:2, reviewed:0, skipped:0};
  const {doc, sandbox} = createHarness(async url => {
    if (url === "api/review") return jsonResponse({...baseReview,
      aiProviders:[{id:"codex", name:"Codex", auth:"API key", requiresModel:true}]});
    if (isNotesRead(url)) return jsonResponse({count:0, notes:[]});
    if (url === "api/ai-runs") return jsonResponse([job]);
    if (url.startsWith("api/ai-runs?id=")) return jsonResponse({job, events:[]});
    throw new Error(url);
  }, undefined, "/example.org/app/agents/" + id, () => ({latest:job}));
  await flush();
  const resume = doc.querySelector(".continue-run");
  assert.equal(resume.hidden, false);
  assert.equal(resume.disabled, true);
  const hint = doc.getElementById(resume.getAttribute("aria-describedby"));
  assert.equal(hint.hidden, false);
  assert.match(hint.textContent, /no saved model.*choose a model and start a new review/i);
  await sandbox.refreshJobStatus();
  assert.equal(resume.disabled, true);
  job.model = "saved-model";
  await sandbox.refreshJobStatus();
  assert.equal(resume.disabled, false);
  assert.equal(hint.hidden, true);
  assert.equal(resume.getAttribute("aria-describedby"), null);
});

test("Agents blocks continuation when the original provider is unavailable or missing", async () => {
  for (const [provider, reason] of [["claude", /not installed/i], ["retired", /original provider is unavailable/i]]) {
    const id = randomUUID();
    const job = {id, provider, model:"saved-model", target:"example.org/dep", started:"2026-01-05T12:00:00Z",
      state:"interrupted", done:true, total:2, reviewed:1, skipped:0};
    let attempts = 0;
    const {doc, sandbox} = createHarness(async url => {
      if (url === "api/review") return jsonResponse(baseReview);
      if (isNotesRead(url)) return jsonResponse({count:0, notes:[]});
      if (url === "api/ai-runs") return jsonResponse([job]);
      if (url.startsWith("api/ai-runs?id=")) return jsonResponse({job, events:[], retryModules:provider === "retired"});
      if (url === "api/ai-job/continue") {
        attempts++;
        return jsonResponse({error:"the original provider is unavailable"}, 409);
      }
      throw new Error(url);
    }, undefined, "/example.org/app/agents/" + id, () => ({latest:job}));
    await flush();
    await sandbox.refreshJobStatus();
    const resume = doc.querySelector(".continue-run");
    assert.equal(resume.hidden, false);
    assert.equal(resume.disabled, true);
    const hint = doc.getElementById(resume.getAttribute("aria-describedby"));
    assert.equal(hint.hidden, false);
    assert.match(hint.textContent, reason);
    resume.click();
    await flush();
    assert.equal(attempts, 0);
  }
});

test("Modules shows inventory totals while job status is pending", async () => {
  const name=baseReview.files[0].module;
  let finishJob, requests=0;
  const {doc}=createHarness(async url=>{
    if(url==="api/review")return jsonResponse(baseReview);
    if(isNotesRead(url))return jsonResponse({count:0,notes:[]});
    if(url.startsWith("api/ai-models?"))return jsonResponse([]);
    throw new Error(url);
  },undefined,"/example.org/app/modules",()=>new Promise(resolve=>{finishJob=resolve}),()=>{requests++;return {[name]:{added:10,deleted:1}}});
  await flush();
  assert.equal(doc.querySelector(".module-table .lines-added").textContent,"+10");
  assert.equal(doc.getElementById("ai-selection").textContent,"1 changed file in 1 module");
  const total = doc.getElementById("ai-selection").querySelector("strong");
  const launch=doc.querySelector(".review-toolbar .ai-controls button.action");
  assert.equal(launch.disabled,true);
  finishJob({});
  await flush();
  assert.equal(doc.getElementById("ai-selection").querySelector("strong"), total);
  assert.equal(launch.disabled,false);
  assert.equal(requests,1);
});

test("AI notes read as prose, with optional paragraphs and the run link in the header", async () => {
  const runID = randomUUID();
  const createdAt = "2026-12-19T14:15:00Z";
  const notes = [
    {comment: "Negative capacity now makes NewWeighted panic.", createdAt},
    {comment: "NewWeighted panics for negative capacities, which can interrupt startup.\n\nValidate the configured capacity before calling it."}
  ].map(({comment, createdAt}, i) => ({id: "prose" + i, file: 0, start: i+1, end: i+1, tool: "codex", runID, createdAt, comment}));
  const {doc} = createHarness(async url => {
    if (url === "api/review") return jsonResponse(baseReview);
    if (isNotesRead(url)) return jsonResponse({count: notes.length, notes});
    throw new Error("unexpected fetch: " + url);
  });
  await flush();
  const shortRun = "Run " + runID.slice(0, 8);
  const formatted = new Intl.DateTimeFormat(undefined, {dateStyle: "medium", timeStyle: "short"}).format(new Date(createdAt));
  for (const note of notes) {
    const card = doc.getElementById("finding-" + note.id);
    assert.equal(card.querySelector(".comment").textContent, note.comment);
    assert.equal(card.querySelector("details"), null);
    const link = card.querySelector("header .note-run");
    assert.equal(link.getAttribute("href"), "/example.org/app/agents/" + runID);
    assert.equal(link.title, "Open " + shortRun);
    assert.equal(card.querySelectorAll(".note-run").length, 1);
    if (note.createdAt) {
      const time = link.querySelector("time");
      assert.ok(time);
      assert.equal(time.getAttribute("datetime"), new Date(createdAt).toISOString());
      assert.equal(link.textContent, formatted);
      assert.equal(link.getAttribute("aria-label"), formatted + ", open " + shortRun);
    } else {
      assert.equal(link.querySelector("time"), null);
      assert.equal(link.textContent, shortRun);
    }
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
  let release, finishLines, lineRequests = 0;
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, files, capabilities: false});
    if (isNotesRead(url, opts)) return jsonResponse({count: 0, notes: []});
    if (url === "api/ai-models?provider=codex") return jsonResponse([]);
    if (url === "api/ai-review") {
      runs.push(JSON.parse(opts.body));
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
  assert.equal(doc.getElementById("ai-review").querySelector("h2").textContent, "Review with AI");
  const master = form.querySelector(".module-table thead input");
  const checks = () => form.querySelectorAll(".module-table tbody input");
  const button = form.querySelector(".ai-controls button.action");
  assert.equal(button.textContent, "Start review");
  assert.equal(doc.getElementById("ai-selection").textContent, "3 changed files in 3 modules");
  assert.equal(form.querySelector(".reanalyze").hidden, true);
  const scroll = form.querySelector(".module-scroll");
  assert.equal(scroll.tabIndex, 0);
  assert.ok(scroll.contains(form.querySelector(".module-table")));
  assert.ok(!scroll.contains(form.querySelector(".review-toolbar")));
  assert.ok(!scroll.contains(form.querySelector(".module-toolbar")));
  const filter = doc.getElementById("module-filter");
  const changes = () => form.querySelectorAll(".module-table tbody tr").map(row =>
    row.querySelectorAll("td").slice(-2).map(cell => cell.textContent));
  function toggle(check, value) {
    check.checked = value;
    check.dispatchEvent({type: "change"});
  }
  function search(query) {
    scroll.scrollTop = 500;
    filter.value = query;
    filter.dispatchEvent({type: "input"});
    assert.equal(scroll.scrollTop, 0);
  }
  assert.equal(master.checked, true);
  assert.equal(master.getAttribute("aria-label"), "Select visible modules for AI review");
  assert.ok(checks().every(c => c.checked));
  assert.equal(button.disabled, false);
  assert.deepEqual(form.querySelectorAll(".module-table th").map(th => th.textContent), ["Module", "Version", "Dependency", "± Files", "Changes"]);
  assert.deepEqual(changes()[0], ["—", "—"]);
  toggle(master, false);
  assert.ok(checks().every(c => !c.checked));
  assert.equal(button.disabled, true);
  assert.equal(button.textContent, "Start review");
  assert.equal(doc.getElementById("ai-selection").textContent, "Select modules to review.");
  toggle(checks()[1], true);
  assert.equal(master.indeterminate, true);
  search("third");
  assert.equal(master.getAttribute("aria-label"), "Select visible modules for AI review");
  assert.equal(form.querySelector(".selection-outside").textContent, "1 selected module outside this view.");
  assert.equal(master.indeterminate, false);
  assert.equal(master.checked, false);
  toggle(master, true);
  assert.equal(master.checked, true);
  assert.equal(doc.getElementById("ai-selection").textContent, "2 changed files in 2 modules");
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
  assert.deepEqual(form.querySelectorAll(".module-table tbody tr").map(tr => tr.classList.contains("ai-selected")), [false, true, true]);
  scroll.scrollTop = 320;
  form.querySelector(".module-table th .module-sort").click();
  assert.equal(scroll.scrollTop, 0);
  assert.equal(doc.getElementById("ai-selection").textContent, "2 changed files in 2 modules");
  assert.deepEqual(runs, []);
  button.click();
  button.click();
  doc.getElementById("findings-tab").click();
  await flush();
  release(jsonResponse({}));
  await flush();
  assert.deepEqual(runs, [{scope: "modules", modules: ["example.org/other", "example.org/third"], skipAnalyzed:true, provider: "codex", capabilities: false}]);
  assert.equal(lineRequests, 1);
  assert.equal(doc.getElementById("view").querySelector("h1").textContent, "Findings");
});

test("Modules launches only outstanding modules unless the user includes analyzed modules", async () => {
  const full = "example.org/done", partial = "example.org/partial";
  const files = [full, partial, partial].map((module, id) => ({module,id,status:"M",path:module+"/"+id+".go"}));
  files.push({id:3, module:full, path:full+"/same.go", status:"="});
  const launches = [];
  let analyzedModules = {[full]:true};
  const {doc, sandbox} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview,files,capabilities:false});
    if (url.startsWith("api/ai-models?")) return jsonResponse([{id:"first",name:"First"}]);
    if (isNotesRead(url, opts)) return jsonResponse({notes:[],count:0});
    if (url === "api/ai-review") {
      launches.push(JSON.parse(opts.body));
      return jsonResponse({error:"Test launch"},409);
    }
    throw new Error(url);
  }, undefined, "/example.org/app/modules", () => ({analyzedModules}));
  await flush();
  const launch = doc.querySelector(".review-toolbar .ai-controls button.action");
  const include = doc.querySelector(".include-analyzed input");
  const summary = doc.getElementById("ai-selection");
  const caption = doc.getElementById(include.getAttribute("aria-describedby"));
  assert.equal(launch.textContent,"Start review");
  assert.equal(summary.textContent,"2 changed files in 1 module");
  assert.equal(caption.textContent,"1 module already analyzed");
  assert.equal(doc.querySelector(".include-analyzed").textContent,"Include 1 file");
  assert.equal(doc.querySelector(".module-analyzed").textContent,"AI analyzed");
  launch.click();
  await flush();
  assert.deepEqual(launches[0],{scope:"module",module:partial,skipAnalyzed:true,capabilities:false,provider:"codex",model:"first"});
  analyzedModules = {[full]:true,[partial]:true};
  await sandbox.refreshJobStatus();
  assert.equal(launch.disabled,true);
  assert.equal(summary.textContent,"All selected modules have already been analyzed.");
  assert.equal(caption.textContent,"2 modules already analyzed");
  assert.equal(doc.querySelector(".include-analyzed").textContent,"Include 3 files");
  include.checked = true;
  include.dispatchEvent({type:"change"});
  await flush();
  assert.equal(launch.disabled,false);
  assert.equal(launch.textContent,"Start review");
  assert.equal(summary.textContent,"3 changed files in 2 modules");
  launch.click();
  await flush();
  assert.deepEqual(launches[1],{scope:"all",skipAnalyzed:false,capabilities:false,provider:"codex",model:"first"});
});

test("Modules requires an explicit opt-in when previous AI reviews cannot be checked", async () => {
  let coverageError = "Could not check previous AI reviews: disk error";
  let submission;
  const {doc, sandbox} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, capabilities:false});
    if (isNotesRead(url, opts)) return jsonResponse({notes:[], count:0});
    if (url.startsWith("api/ai-models?")) return jsonResponse([]);
    if (url === "api/ai-review") {
      submission = JSON.parse(opts.body);
      return jsonResponse({error:"Test launch"}, 409);
    }
    throw new Error(url);
  }, undefined, "/example.org/app/modules", () => ({coverageError}));
  await flush();
  const launch = doc.querySelector(".review-toolbar .ai-controls button.action");
  assert.equal(launch.disabled, true);
  assert.ok(doc.getElementById("ai-selection").textContent.includes(coverageError));
  assert.equal(doc.querySelector(".reanalyze").hidden, false);
  assert.equal(doc.querySelector(".include-analyzed").textContent, "Review all selected modules");
  const include = doc.querySelector(".include-analyzed input");
  const master = doc.querySelector(".module-table thead input");
  master.checked = false;
  master.dispatchEvent({type:"change"});
  assert.equal(doc.querySelector(".reanalyze").hidden, true);
  assert.equal(include.checked, false);
  master.checked = true;
  master.dispatchEvent({type:"change"});
  assert.equal(doc.querySelector(".reanalyze").hidden, false);
  include.checked = true;
  include.dispatchEvent({type:"change"});
  assert.equal(launch.disabled, false);
  launch.click();
  await flush();
  assert.equal(submission.skipAnalyzed, false);
  coverageError = "";
  await sandbox.refreshJobStatus();
  assert.equal(doc.getElementById("ai-selection").textContent, "1 changed file in 1 module");
  assert.equal(doc.querySelector(".reanalyze").hidden, true);
  assert.equal(include.checked, false);
});

test("Modules can select unchanged modules and retains selections across inventory scopes", async () => {
  const other = "example.org/unchanged";
  const files = [...baseReview.files, ...["a.go", "b.go"].map((name, i) => ({
    id: i + 2, module: other, path: other + "/" + name, status: "="
  }))];
  let submission;
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, files, capabilities: false});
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
  const selectionSummary = doc.getElementById("ai-selection");
  assert.equal(changed.textContent, "Changed 1");
  assert.equal(all.textContent, "All modules 2");
  assert.equal(changed.getAttribute("aria-pressed"), "true");
  all.click();
  assert.equal(all.getAttribute("aria-pressed"), "true");
  assert.equal(master.indeterminate, true);
  assert.deepEqual(form.querySelectorAll("tbody input").map(input => input.checked), [true, false]);
  master.checked = true;
  master.dispatchEvent({type: "change"});
  assert.equal(selectionSummary.querySelector("strong").textContent, "3 files");
  assert.equal(selectionSummary.textContent, "3 files in 2 modules · 1 changed, 2 unchanged");
  changed.click();
  assert.equal(form.querySelectorAll("tbody input").length, 1);
  master.checked = false;
  master.dispatchEvent({type: "change"});
  assert.equal(selectionSummary.textContent, "2 unchanged files in 1 module");
  form.querySelector(".ai-controls button.action").click();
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
  assert.equal(form.querySelector(".ai-controls button.action").textContent, "Start review");
  assert.equal(form.querySelector(".ai-controls button.action").disabled, false);
  form.querySelector(".ai-controls button.action").click();
  await flush();
  assert.equal(submission.scope, "module");
  assert.equal(submission.module, name);
});

test("Modules opens the full inventory when the project has no changed modules", async () => {
  const files = [{...baseReview.files[1], id: 0}];
  const {doc} = createHarness(async url => {
    if (url === "api/review") return jsonResponse({...baseReview, files, capabilities: false});
    if (isNotesRead(url)) return jsonResponse({count: 0, notes: []});
    if (url.startsWith("api/ai-models?")) return jsonResponse([]);
    throw new Error("unexpected fetch: " + url);
  }, undefined, "/example.org/app/modules");
  await flush();
  const form = () => doc.getElementById("view");
  assert.equal(form().querySelector('.switch [aria-pressed="true"]').textContent, "All modules 1");
  assert.equal(form().querySelector("tbody input").checked, false);
  assert.equal(form().querySelector(".ai-controls button.action").disabled, true);
  doc.getElementById("all").click();
  doc.getElementById("module-" + files[0].module).querySelector("summary").click();
  await flush();
  const launch = doc.getElementById("module-review");
  assert.equal(launch.textContent, "Review module");
  assert.equal(launch.hidden, false);
  launch.click();
  await flush();
  assert.equal(form().querySelector("tbody input").checked, true);
  assert.equal(doc.getElementById("ai-selection").textContent, "1 unchanged file in 1 module");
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
    }, undefined, "/example.org/app/vendor/" + file.path + "?view=full");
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

test("Findings groups visible notes under their own file and counts them", async () => {
  const lines = ["prepare()", "check()", "finish()"].map((text, i) =>
    ({position: i + 1, hunk: 1, new: i + 1, kind: "add", text}));
  const notes = lines.map((row, i) => ({
    id: "n" + i, file: i === 2 ? 1 : 0, patchID: i === 2 ? "p1" : "p0", start: row.new, end: row.new,
    comment: "Review " + row.text, tool: i === 0 ? "" : "codex", createdAt: "2026-12-0" + (i + 1) + "T12:00:00Z",
    excerpt: {lines: [row]}
  }));
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, capabilities: false});
    if (isNotesRead(url, opts)) return jsonResponse({count: notes.length, notes});
    throw new Error("unexpected fetch: " + url);
  });
  await flush();
  const list = doc.getElementById("notes-content").querySelector(".note-list");
  const groups = () => list.querySelectorAll("section.finding-file");
  function checkGroup(group, file, selectedNotes, expectedLines) {
    const heads = group.querySelectorAll("header.finding-file-head");
    assert.equal(heads.length, 1);
    assert.equal(heads[0].querySelector("h3").textContent, baseReview.files[file].path);
    const counts = heads[0].querySelector(".finding-file-count").textContent;
    assert.equal(Number(counts.match(/(\d+) notes?\b/)?.[1] || 0), selectedNotes.length, counts);
    assert.deepEqual(group.querySelectorAll(".comment").map(c => c.textContent), selectedNotes.map(n => n.comment));
    assert.deepEqual(group.querySelectorAll(".finding-code code").map(c => c.textContent), expectedLines.map(l => l.text));
  }
  assert.equal(groups().length, 2);
  assert.deepEqual(groups().map(group => group.querySelector(".finding-file-version").textContent),
    ["v1.0.0 → v1.1.0", "v1.1.0"]);
  checkGroup(groups()[0], 0, notes.slice(0, 2), lines.slice(0, 2));
  checkGroup(groups()[1], 1, [notes[2]], [lines[2]]);
  const firstGroup = groups()[0];
  authorButton(doc.getElementById("notes-content"), "human").click();
  assert.equal(groups().length, 1, "remove the section once its last visible note disappears");
  assert.ok(groups()[0] === firstGroup, "the other visible file retains its section");
  checkGroup(groups()[0], 0, [notes[0]], [lines[0]]);
});

test("Default order interleaves full-file ranges and diff notes at their file locations", async () => {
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
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse(baseReview);
    if (isNotesRead(url, opts)) return jsonResponse({count: notes.length, notes});
    throw new Error("unexpected fetch: " + url);
  });
  await flush();
  const group = doc.querySelector(".finding-file");
  assert.doesNotMatch(group.textContent, /Full file|Diff/);
  assert.deepEqual(group.querySelectorAll(".comment").map(el => el.textContent), ["range", "shifted", "removed", "added", "end"]);
  assert.deepEqual(group.querySelectorAll(".finding-code code").map(el => el.textContent),
    [...range.map(line => line.text), shifted.text, removed.text, added.text, "source 120"]);
});

test("Findings shares diff rows across overlapping comments and labels each line by side", async () => {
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
  const resolutions = [];
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, capabilities: false});
    if (isNotesRead(url, opts)) return jsonResponse({count: notes.length, notes});
    if (url === "api/notes" && opts?.method === "POST") {
      const {id, action} = JSON.parse(opts.body);
      resolutions.push([id, action]);
      return jsonResponse({resolved: true, version: "v2"});
    }
    throw new Error("unexpected fetch: " + url);
  });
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
  const deletedRow = rows().find(r => code(r) === removed.text);
  const entries = deletedRow.parentNode.children;
  assert.equal(entries[entries.indexOf(deletedRow) - 1].querySelector(".comment").textContent, "Check both deleted lines.");
  assert.match(deletedRow.getAttribute("aria-label"), /Removed, Base line 38/);
  assert.match(rows().find(r => code(r) === later.text).getAttribute("aria-label"), /Added, Working line 87/);
  assert.equal(deletedRow.querySelector("a.finding-jump.excerpt-old").textContent, "38");
  assert.equal(deletedRow.querySelector(".excerpt-new").textContent, "");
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

test("Findings displays complete overlapping ranges", async () => {
  const lines = Array.from({length: 120}, (_, i) =>
    ({position: i + 1, hunk: 1, new: i + 20, kind: "add", text: "value" + i}));
  const location = {file: 0, patchID: "diff", version: "v1"};
  const long = {...location, id: "range", tool: "codex", start: 20, end: 139, comment: "Check the range.", excerpt: {lines}};
  const sameRange = {...long, id: "another-range", comment: "Second note on the range."};
  const single = {...location, id: "single", start: 24, end: 24, comment: "Check this one.", excerpt: {lines: [lines[4]]}};
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, capabilities: false});
    if (isNotesRead(url, opts)) return jsonResponse({count: 3, notes: [long, sameRange, single]});
    throw new Error("unexpected fetch: " + url);
  });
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
    if (url === "api/notes?summary=1") return jsonResponse({count: notes.length, open: notes.filter(n => !n.resolved).length, vulnerabilities: 2});
    if (url === "api/file?id=0") return jsonResponse({patchID: "diff", sourceID: "contents", source: ["a"],
      rows: [{new: 1, text: "+a"}], notes: notes.filter(note => !note.file)});
    if (url === "api/notes" && !opts?.method) return jsonResponse({count: notes.length, open: notes.filter(n => !n.resolved).length, notes, vulnerabilities: 2,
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
  assert.equal(doc.getElementById("findings-count").textContent, "5");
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
  assert.equal(doc.getElementById("findings-count").textContent, "4");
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
      if (isNotesRead(url, opts)) return jsonResponse({count: 2, open: 2, notes: []});
      if (url === "api/vulnerabilities") {
        assert.equal(opts.method, "POST");
        return new Promise(resolve => { finish = resolve; });
      }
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
    assert.equal(disclosure.open, false);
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
    if (isNotesRead(url, opts)) return jsonResponse({count: 0, open: 0, notes: []});
    if (url === "api/vulnerabilities") {
      assert.equal(opts.method, "POST");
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
  doc.getElementById("modules-tab").click();
  await flush();
  doc.getElementById("findings-tab").click();
  await flush();
  assert.equal(tries, 1, "revisiting Findings keeps the failed state without retrying automatically");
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
  const job = {id: randomUUID(), started:"2026-01-05T12:00:00Z", moduleCount:1, scope: "all", state: "running", total: 14, reviewed: 5, added: 2, skipped: 0, batches: 2};
  const {doc} = createHarness(async (path, opts) => {
    if (path === "api/review") return jsonResponse({...baseReview, capabilities: false, vulnerabilities: true, moduleComparisons: {[dep]: url}});
    if (isNotesRead(path, opts)) return jsonResponse({count: 0, notes: []});
    if (path === "api/vulnerabilities") {
      assert.equal(opts.method, "POST");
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
  assert.equal(view.querySelector(".module-why"), null, "no import path action without dependency metadata");
  assert.match(doc.getElementById("job-message").textContent, /All changes.*5 of 14.*Batch 2 · This module 2 of 4/);
  assert.equal(doc.getElementById("module-review").textContent, "View review status");
  const known = doc.getElementById("known-vulnerabilities");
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

test("a single unrecognized model is selectable and submitted with its exact ID", async () => {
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
  assert.doesNotMatch(section.textContent, /CLI sign-in/);
  assert.doesNotMatch(section.textContent, /Review settings|timeout|KiB/);
  const field = section.querySelector('[aria-label="Model"]');
  assert.equal(field.querySelector(".model-name").textContent, "Account model");
  assert.equal(field.querySelector(".model-source").textContent, "Codex");
  field.click();
  assert.ok(section.querySelector(".model-search"));
  assert.equal(section.querySelector(".model-tag"), null);
  section.querySelector(".model-option").click();
  assert.equal(field.value, "from-cli");
  section.querySelector(".ai-controls button.action").click();
  await flush();
  assert.equal(body.model, "from-cli");
  assert.equal(body.scope, "all");
});

test("the shortlist picks one stable account model per tier independently of catalog order", async () => {
  const {sandbox} = createHarness(async url => {
    if (url === "api/review") return jsonResponse(baseReview);
    if (isNotesRead(url)) return jsonResponse({count: 0, notes: []});
    throw new Error(url);
  });
  await flush();
  for (const [provider, recommended, quality, others] of [
    ["codex", "gpt-6.2-sol", "gpt-6.3-astra", ["gpt-6.1-sol", "gpt-6.2-astra", "gpt-6-luna"]],
    ["codex", "gpt-5.4-mini", "gpt-5.4", ["gpt-5.4-2026-03-05", "gpt-5.4-nano", "gpt-5.3-codex", "gpt-4.1"]],
    ["codex", "gpt-4.1-mini", "gpt-5.3-codex", ["gpt-4.1", "gpt-4o"]],
    ["claude", "sonnet", "opus", ["default", "haiku", "sonnet[1m]", "claude-sonnet-4-6", "claude-opus-4-6"]],
    ["claude", "claude-sonnet-4-6", "claude-opus-4-6", ["claude-sonnet-4-20250514", "claude-opus-4-6-20260301"]],
    ["claude", "claude-sonnet-5-0", "claude-opus-5-0", ["claude-sonnet-4-6", "claude-opus-4-6", "claude-sonnet-5-20260601"]],
    ["agy", "gemini-helium-high", "gemini-4-neon-xhigh", [
      "gemini-4-neon-high", "gemini-4-carbon-high", "gemini-4-hydrogen-high", "gemini-helium-xhigh",
      "gemini-helium-medium", "gemini-pro-orchestrator-neon", "claude-opus-5-5-high"
    ]],
    ["agy", "gemini-helium-high", "gemini-helium-xhigh", ["gemini-4-hydrogen-high", "gemini-4-hydrogen-xhigh"]],
    ["agy", "gemini-4-hydrogen-high", "gemini-4-carbon-high", ["gemini-4-hydrogen-low", "gemini-4-carbon-medium"]],
    ["agy", "gemini-helium", "gemini-4-neon", ["gemini-4-carbon", "gemini-4-hydrogen", "gemini-2.5-flash", "gemini-2.5-pro"]],
    ["agy", "gemini-2.5-flash", "gemini-2.5-pro", ["gemini-2.0-flash", "gemini-3-pro-preview", "gemini-2.5-flash-lite"]],
    ["agent", "composer-1", "opus-4.6", ["auto", "opus-4.6[effort=high]"]],
    ["agent", "composer-1", "claude-opus-4-6", ["opus-4.5", "claude-4.5-opus", "auto"]]
  ]) {
    const models = [...others, quality, recommended].map(id => ({id, name: "Account name"}));
    const picks = sandbox.modelShortlist(provider, models);
    assert.deepEqual([...picks].map(([m, tier]) => [m.id, tier]), [
      [recommended, "Recommended"], [quality, "Highest quality"]
    ]);
    assert.equal(models.at(-1).id, recommended, "keep the full catalog in provider order");
  }
  assert.equal(sandbox.modelShortlist("agy", [{id:"gemini-3-pro-preview"}]).size, 0);
  assert.equal(sandbox.modelShortlist("claude", [{id:"claude-sonnet-4-20250514"}]).size, 0);
  assert.equal(sandbox.modelShortlist("agent", [{id:"opus-4.6[effort=high]"}]).size, 0);
});

test("an unrecognized API catalog opens search and requires a choice without clearing a custom draft", async () => {
  let finish;
  const {doc} = createHarness(async url => {
    if (url === "api/review") return jsonResponse({...baseReview, aiProviders: [
      {id:"agy", name:"Google Antigravity", auth:"API key", requiresModel:true}
    ]});
    if (isNotesRead(url)) return jsonResponse({count:0, notes:[]});
    if (url === "api/ai-models?provider=agy") return new Promise(resolve => { finish = resolve; });
    throw new Error(url);
  }, undefined, "/example.org/app/modules");
  await flush();
  const field = doc.querySelector(".model-toggle"), menu = field.popoverTargetElement;
  const run = doc.querySelector(".ai-controls button.action");
  field.click();
  menu.querySelector(".model-custom").click();
  const draft = menu.querySelector("input");
  draft.value = "experimental";
  finish(jsonResponse([{id:"a", name:"First"}, {id:"b", name:"Second"}]));
  await flush();
  assert.equal(menu.querySelector("input"), draft);
  assert.equal(draft.value, "experimental");
  assert.equal(run.disabled, true);
  menu.querySelector(".model-back").click();
  assert.ok(menu.querySelector(".model-search"));
  assert.deepEqual(menu.querySelectorAll(".model-option").map(o => o.value), ["a", "b"]);
  assert.equal(menu.querySelector(".model-tag"), null);
  menu.querySelectorAll(".model-option")[1].click();
  assert.equal(field.value, "b");
  assert.equal(run.disabled, false);
});

const localProbes = [
  {id:"ollama", name:"Ollama", auth:"Local server", requiresModel:true, autoDiscover:true},
  {id:"lmstudio", name:"LM Studio", auth:"Local server", requiresModel:true, autoDiscover:true}
];

test("the picker lists every local model above Browse by provider and keeps identical IDs distinct", async () => {
  const pending = new Map(), requests = [];
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, aiProviders:[
      {id:"claude", name:"Claude Code", auth:"API key", requiresModel:true}, ...localProbes
    ]});
    if (isNotesRead(url, opts)) return jsonResponse({count:0, notes:[]});
    if (url === "api/ai-models?provider=claude") return jsonResponse([{id:"sonnet", name:"Sonnet"}]);
    if (url.startsWith("api/ai-models?provider=")) {
      return new Promise(resolve => pending.set(url.split("=")[1], resolve));
    }
    if (url === "api/ai-review") {
      requests.push(JSON.parse(opts.body));
      return jsonResponse({error:"Review busy"}, 409);
    }
    throw new Error(url);
  }, undefined, "/example.org/app/modules");
  await flush();
  assert.equal(pending.size, 0);
  const field = doc.querySelector(".model-toggle"), menu = field.popoverTargetElement;
  assert.equal(field.value, "sonnet");
  field.click();
  await flush();
  assert.deepEqual([...pending.keys()].sort(), ["lmstudio", "ollama"]);
  const options = () => menu.querySelectorAll(".model-option");
  const models = ["qwen2.5-coder:7b", "qwen2.5-coder:14b"].map(id => ({id, name:id}));
  pending.get("lmstudio")(jsonResponse(models));
  await flush();
  assert.deepEqual(options().map(row => row.dataset.provider), ["claude", "lmstudio", "lmstudio"]);
  pending.get("ollama")(jsonResponse(models));
  await flush();
  const local = [
    ["ollama", "qwen2.5-coder:7b"], ["ollama", "qwen2.5-coder:14b"],
    ["lmstudio", "qwen2.5-coder:7b"], ["lmstudio", "qwen2.5-coder:14b"]
  ];
  const choices = () => options().map(row => [row.dataset.provider, row.value]);
  assert.deepEqual(choices(), [["claude", "sonnet"], ...local]);
  const buttons = menu.querySelectorAll("button");
  assert.ok(buttons.indexOf(options().at(-1)) < buttons.indexOf(menu.querySelector(".model-browse")));
  assert.equal(field.value, "sonnet");
  for (const [provider, model] of local) {
    options().find(row => row.dataset.provider === provider && row.value === model).click();
    doc.querySelector(".ai-controls button.action").click();
    await flush();
    field.click();
    assert.deepEqual(choices(), [["claude", "sonnet"], ...local]);
  }
  assert.deepEqual(requests.map(r => [r.provider, r.model]), local);
});

test("local-only discovery selects the reachable server in either completion order", async () => {
  for (const order of [["ollama","lmstudio"], ["lmstudio","ollama"]]) {
    for (const active of ["ollama","lmstudio"]) {
      const pending = new Map();
      const {doc} = createHarness(async (url, opts) => {
        if (url === "api/review") return jsonResponse({...baseReview, aiProviders:localProbes});
        if (isNotesRead(url, opts)) return jsonResponse({count:0, notes:[]});
        if (url.startsWith("api/ai-models?provider=")) {
          return new Promise(resolve => pending.set(url.split("=")[1], resolve));
        }
        throw new Error(url);
      }, undefined, "/example.org/app/modules");
      await flush();
      assert.equal(pending.size, 2);
      for (const id of order) {
        pending.get(id)(id === active ? jsonResponse([{id:"model", name:"Model"}]) : jsonResponse({error:"offline"}, 500));
        await flush();
      }
      const field = doc.querySelector(".model-toggle");
      assert.equal(field.value, "model");
      assert.equal(field.querySelector(".model-source").textContent, localProbes.find(p => p.id === active).name);
      assert.equal(doc.querySelector(".model-feedback").textContent, "");
      assert.equal(doc.querySelector(".ai-controls button.action").disabled, false);
    }
  }
});

test("local discovery can retry when a server starts after the picker opens", async () => {
  let started = false;
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, aiProviders:localProbes});
    if (isNotesRead(url, opts)) return jsonResponse({count:0, notes:[]});
    if (url === "api/ai-models?provider=lmstudio" && started) return jsonResponse([{id:"org/model", name:"Model"}]);
    if (url.startsWith("api/ai-models?provider=")) return jsonResponse([]);
    throw new Error(url);
  }, undefined, "/example.org/app/modules");
  await flush();
  const run = doc.querySelector(".ai-controls button.action");
  assert.equal(run.disabled, true);
  assert.match(doc.querySelector(".model-feedback").textContent, /Ollama or LM Studio/);
  started = true;
  doc.querySelector(".model-feedback button").click();
  await flush();
  assert.equal(doc.querySelector(".model-toggle").value, "org/model");
  assert.equal(run.disabled, false);
});

test("local reviews retry catalog discovery and send the selected model without a CLI prompt", async () => {
  const provider = {id:"local", name:"Local", auth:"Local server", requiresModel:true};
  const models = ["org/model:7b", "llama3.2:latest"].map(id => ({id, name:id}));
  const requests = [], stored = new Map([["vendorseal.ai.provider", "codex"]]);
  let lookups = 0;
  const {doc, sandbox} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, aiProviders:[provider]});
    if (isNotesRead(url, opts)) return jsonResponse({count:0, notes:[]});
    if (url === "api/ai-models?provider=local") {
      if (++lookups === 1) return jsonResponse({error:"Check VENDORSEAL_LOCAL_URL"}, 500);
      return jsonResponse(models);
    }
    if (url === "api/ai-review") {
      requests.push(JSON.parse(opts.body));
      return jsonResponse({error:"Review busy"}, 409);
    }
    throw new Error(url);
  }, undefined, "/example.org/app/modules");
  sandbox.localStorage = {getItem: key => stored.get(key), setItem: (key, value) => stored.set(key, value)};
  await flush();
  const field = doc.querySelector(".model-toggle"), run = doc.querySelector(".ai-controls button.action");
  assert.equal(run.disabled, true);
  assert.match(doc.querySelector(".model-feedback").textContent, /VENDORSEAL_LOCAL_URL/);
  doc.querySelector(".model-feedback button").click();
  await flush();
  assert.equal(lookups, 2);
  assert.equal(run.disabled, true);
  field.click();
  const options = field.popoverTargetElement.querySelectorAll(".model-option");
  assert.deepEqual(options.map(row => row.value), models.map(m => m.id));
  options[1].click();
  assert.equal(field.querySelector(".model-source").textContent, "Local");
  assert.equal(stored.get("vendorseal.ai.model.local.api"), "llama3.2:latest");
  assert.equal(run.disabled, false);
  run.click();
  await flush();
  assert.deepEqual(requests.map(r => [r.provider, r.model]), [["local", "llama3.2:latest"]]);
});

test("the model picker keeps a local option visible alongside cloud recommendations", async () => {
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, aiProviders:[
      {id:"claude", name:"Claude Code", auth:"API key", requiresModel:true},
      {id:"local", name:"Local", auth:"Local server", requiresModel:true}
    ]});
    if (isNotesRead(url, opts)) return jsonResponse({count:0, notes:[]});
    if (url === "api/ai-models?provider=claude") return jsonResponse([{id:"sonnet", name:"Sonnet"}]);
    if (url === "api/ai-models?provider=local") return jsonResponse([{id:"org/model:7b", name:"org/model:7b"}]);
    throw new Error(url);
  }, undefined, "/example.org/app/modules");
  await flush();
  const field = doc.querySelector(".model-toggle");
  field.click();
  await flush();
  const options = field.popoverTargetElement.querySelectorAll(".model-option");
  assert.deepEqual(options.map(row => row.dataset.provider), ["claude", "local"]);
  options[1].click();
  assert.equal(field.value, "org/model:7b");
});

test("reopening the picker with an offline local probe opens search directly and keeps provider navigation working", async () => {
  let pendingLMStudio;
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, aiProviders:localProbes});
    if (isNotesRead(url, opts)) return jsonResponse({count:0, notes:[]});
    if (url === "api/ai-models?provider=ollama") return jsonResponse([
      {id:"coder:7b", name:"coder:7b"}, {id:"llama3.2:latest", name:"llama3.2:latest"}
    ]);
    if (url === "api/ai-models?provider=lmstudio") {
      return new Promise(resolve => { pendingLMStudio = resolve; });
    }
    throw new Error(url);
  }, undefined, "/example.org/app/modules");
  await flush();
  pendingLMStudio(jsonResponse([]));
  await flush();

  const field = doc.querySelector(".model-toggle"), menu = field.popoverTargetElement;
  field.click();
  // Opening should go straight into Ollama's searchable catalog without flashing shortlist.
  const search = menu.querySelector(".model-search input");
  assert.ok(search);
  assert.equal(menu.querySelector(".model-back"), null);
  assert.equal(menu.querySelector(".model-heading"), null);
  pendingLMStudio(jsonResponse([]));
  await flush();
  // Completing the background retry must not recreate the search box.
  assert.equal(menu.querySelector(".model-search input"), search);

  // Browsing to the offline LM Studio probe must show its panel header and Back button.
  menu.querySelector(".model-browse").click();
  const lmRow = menu.querySelectorAll(".model-provider").find(row => row.value === "lmstudio");
  assert.equal(lmRow.disabled, false);
  lmRow.click();
  const back = menu.querySelector(".model-back");
  assert.ok(back);
  assert.equal(back.textContent, "LM Studio");
  assert.equal(menu.querySelector(".model-browse"), null);
  // Escape returns to Browse by provider instead of dismissing the popover.
  menu.dispatchEvent({type:"keydown", key:"Escape", target:menu.querySelector(".model-search input"), preventDefault() {}});
  assert.equal(menu.querySelector(".model-back")?.textContent, "Browse by provider");
});

test("invalid VENDORSEAL_LOCAL_URL and non-offline local probe errors are surfaced, and aria-busy tracks probing", async () => {
  const pending = new Map();
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, aiProviders:[
      {id:"local", name:"Local", auth:"Local server", requiresModel:true, unavailable:"VENDORSEAL_LOCAL_URL must use localhost or a loopback IP address"},
      ...localProbes
    ]});
    if (isNotesRead(url, opts)) return jsonResponse({count:0, notes:[]});
    if (url.startsWith("api/ai-models?provider=")) {
      return new Promise(resolve => pending.set(url.split("=")[1], resolve));
    }
    throw new Error(url);
  }, undefined, "/example.org/app/modules");
  await flush();
  const field = doc.querySelector(".model-toggle"), feedback = doc.querySelector(".model-feedback");
  assert.equal(field.getAttribute("aria-busy"), "true");
  // Resolve ollama first; lmstudio is still probing so aria-busy must remain true.
  pending.get("ollama")(jsonResponse([]));
  await flush();
  assert.equal(feedback.textContent, "Looking for local models…");
  assert.equal(field.getAttribute("aria-busy"), "true");
  pending.get("lmstudio")(jsonResponse([]));
  await flush();
  assert.equal(field.getAttribute("aria-busy"), "false");
  assert.match(feedback.textContent, /VENDORSEAL_LOCAL_URL must use localhost/);

  // A concrete server error from a probe must not be masked by the generic offline hint.
  const {doc: doc2} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, aiProviders:localProbes});
    if (isNotesRead(url, opts)) return jsonResponse({count:0, notes:[]});
    if (url === "api/ai-models?provider=ollama") return jsonResponse({error:"local model server returned HTTP 500"}, 500);
    if (url === "api/ai-models?provider=lmstudio") return jsonResponse([]);
    throw new Error(url);
  }, undefined, "/example.org/app/modules");
  await flush();
  assert.match(doc2.querySelector(".model-feedback").textContent, /HTTP 500/);
});

test("reopening the picker retries an offline VENDORSEAL_LOCAL_URL server alongside a cloud provider", async () => {
  let started = false;
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, aiProviders:[
      {id:"claude", name:"Claude Code", auth:"API key", requiresModel:true},
      {id:"local", name:"Local", auth:"Local server", requiresModel:true}
    ]});
    if (isNotesRead(url, opts)) return jsonResponse({count:0, notes:[]});
    if (url === "api/ai-models?provider=claude") return jsonResponse([{id:"sonnet", name:"Sonnet"}]);
    if (url === "api/ai-models?provider=local") {
      return started ? jsonResponse([{id:"qwen:7b", name:"qwen:7b"}]) : jsonResponse({error:"offline"}, 500);
    }
    throw new Error(url);
  }, undefined, "/example.org/app/modules");
  await flush();
  const field = doc.querySelector(".model-toggle"), menu = field.popoverTargetElement;
  field.click();
  await flush();
  assert.deepEqual(menu.querySelectorAll(".model-option").map(row => row.dataset.provider), ["claude"]);
  menu.hidePopover();
  started = true;
  field.click();
  await flush();
  assert.deepEqual(menu.querySelectorAll(".model-option").map(row => row.dataset.provider), ["claude", "local"]);
});

test("reopening the picker refreshes local model catalogs while deduplicating concurrent requests", async () => {
  let ollamaModels = [{id:"llama3.2:latest", name:"llama3.2:latest"}];
  let ollamaCalls = 0, pendingRefresh;
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, aiProviders:localProbes});
    if (isNotesRead(url, opts)) return jsonResponse({count:0, notes:[]});
    if (url === "api/ai-models?provider=lmstudio") return jsonResponse([]);
    if (url === "api/ai-models?provider=ollama") {
      ollamaCalls++;
      if (ollamaCalls === 2) return new Promise(resolve => { pendingRefresh = resolve; });
      return jsonResponse(ollamaModels);
    }
    throw new Error(url);
  }, undefined, "/example.org/app/modules");
  await flush();
  const field = doc.querySelector(".model-toggle"), menu = field.popoverTargetElement;
  assert.equal(field.value, "llama3.2:latest");
  assert.equal(ollamaCalls, 1);

  // Reopen after installing a new model; closing and reopening while the refresh
  // is still in flight shares the same request without issuing a third fetch.
  ollamaModels = [
    {id:"llama3.2:latest", name:"llama3.2:latest"},
    {id:"qwen2.5-coder:7b", name:"qwen2.5-coder:7b"}
  ];
  field.click();
  assert.equal(ollamaCalls, 2);
  // Existing models remain visible immediately without a loading flash.
  assert.deepEqual(menu.querySelectorAll(".model-option").map(row => row.value), ["llama3.2:latest"]);
  menu.hidePopover();
  field.click();
  assert.equal(ollamaCalls, 2);
  pendingRefresh(jsonResponse(ollamaModels));
  await flush();
  assert.deepEqual(menu.querySelectorAll(".model-option").map(row => row.value), ["llama3.2:latest", "qwen2.5-coder:7b"]);
  menu.hidePopover();

  // Removing all models clears the stale catalog on the next picker open.
  ollamaModels = [];
  field.click();
  await flush();
  assert.equal(ollamaCalls, 3);
  assert.equal(menu.querySelectorAll(".model-option").length, 0);
  assert.match(doc.querySelector(".model-feedback").textContent, /No local chat models found/);
});

test("Browse by provider Back returns to choices if a local probe comes online while direct catalog is open", async () => {
  let pendingLMStudio, lmCalls = 0;
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, aiProviders:localProbes});
    if (isNotesRead(url, opts)) return jsonResponse({count:0, notes:[]});
    if (url === "api/ai-models?provider=ollama") return jsonResponse([{id:"llama3.2:latest", name:"llama3.2:latest"}]);
    if (url === "api/ai-models?provider=lmstudio") {
      lmCalls++;
      if (lmCalls === 1) return jsonResponse([]);
      return new Promise(resolve => { pendingLMStudio = resolve; });
    }
    throw new Error(url);
  }, undefined, "/example.org/app/modules");
  await flush();
  const field = doc.querySelector(".model-toggle"), menu = field.popoverTargetElement;
  field.click();
  // Direct catalog opens for Ollama while LM Studio re-probes in the background.
  assert.ok(menu.querySelector(".model-search input"));
  assert.ok(menu.querySelector(".model-browse"));
  // LM Studio comes online while the picker is open.
  pendingLMStudio(jsonResponse([{id:"qwen:7b", name:"qwen:7b"}]));
  await flush();
  menu.querySelector(".model-browse").click();
  assert.equal(menu.querySelector(".model-back")?.textContent, "Browse by provider");
  // Clicking Back returns to showChoices rather than entering a nested Ollama panel.
  menu.querySelector(".model-back").click();
  assert.equal(menu.querySelector(".model-back"), null);
  assert.ok(menu.querySelector(".model-browse"));
  assert.deepEqual(menu.querySelectorAll(".model-option").map(row => row.dataset.provider), ["ollama", "lmstudio"]);
});

test("first open with VENDORSEAL_LOCAL_URL does not steal focus when unprobed local servers fail", async () => {
  const pending = new Map();
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, aiProviders:[
      {id:"local", name:"Local", auth:"Local server", requiresModel:true},
      ...localProbes
    ]});
    if (isNotesRead(url, opts)) return jsonResponse({count:0, notes:[]});
    if (url === "api/ai-models?provider=local") return jsonResponse([
      {id:"m1", name:"m1"}, {id:"m2", name:"m2"}
    ]);
    if (url.startsWith("api/ai-models?provider=")) {
      return new Promise(resolve => pending.set(url.split("=")[1], resolve));
    }
    throw new Error(url);
  }, undefined, "/example.org/app/modules");
  await flush();
  const field = doc.querySelector(".model-toggle"), menu = field.popoverTargetElement;
  field.click();
  assert.deepEqual(menu.querySelectorAll(".model-option").map(row => row.value), ["m1", "m2"]);
  pending.get("ollama")(jsonResponse([]));
  pending.get("lmstudio")(jsonResponse([]));
  await flush();
  // Menu stays on the choices list instead of jumping to search mid-interaction.
  assert.equal(menu.querySelector(".model-search input"), null);
  assert.deepEqual(menu.querySelectorAll(".model-option").map(row => row.value), ["m1", "m2"]);
  // Subsequent opens immediately enter direct catalog search.
  menu.hidePopover();
  field.click();
  assert.ok(menu.querySelector(".model-search input"));
});

test("open direct catalog switches live when Ollama goes offline and LM Studio becomes available", async () => {
  for (const order of [["ollama", "lmstudio"], ["lmstudio", "ollama"]]) {
    let phase = 0;
    const pending = new Map();
    const {doc} = createHarness(async (url, opts) => {
      if (url === "api/review") return jsonResponse({...baseReview, aiProviders:localProbes});
      if (isNotesRead(url, opts)) return jsonResponse({count:0, notes:[]});
      if (url.startsWith("api/ai-models?provider=")) {
        const id = url.split("=")[1];
        if (phase === 0) {
          return id === "ollama" ? jsonResponse([{id:"llama3.2:latest", name:"llama3.2:latest"}]) : jsonResponse([]);
        }
        return new Promise(resolve => pending.set(id, resolve));
      }
      throw new Error(url);
    }, undefined, "/example.org/app/modules");
    await flush();
    const field = doc.querySelector(".model-toggle"), menu = field.popoverTargetElement;
    assert.equal(field.value, "llama3.2:latest");
    phase = 1;
    field.click();
    // Opens directly into Ollama's searchable catalog while both probes refresh.
    assert.ok(menu.querySelector(".model-search input"));
    assert.deepEqual(menu.querySelectorAll(".model-option").map(row => row.value), ["llama3.2:latest"]);
    for (const id of order) {
      pending.get(id)(id === "lmstudio" ? jsonResponse([{id:"qwen:7b", name:"qwen:7b"}]) : jsonResponse([]));
      await flush();
    }
    assert.equal(field.value, "qwen:7b");
    assert.equal(field.querySelector(".model-source").textContent, "LM Studio");
    assert.deepEqual(menu.querySelectorAll(".model-option").map(row => row.value), ["qwen:7b"]);
    assert.equal(menu.querySelector(".model-status")?.textContent || "", "");
    assert.ok(!menu.textContent.includes("No models found"));
  }
});

test("background catalog refresh preserves scroll position while search input resets it", async () => {
  let pendingRefresh, calls = 0;
  const models = Array.from({length: 20}, (_, i) => ({id:`model-${i}`, name:`Model ${i}`}));
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, aiProviders:localProbes});
    if (isNotesRead(url, opts)) return jsonResponse({count:0, notes:[]});
    if (url === "api/ai-models?provider=lmstudio") return jsonResponse([]);
    if (url === "api/ai-models?provider=ollama") {
      calls++;
      if (calls === 1) return jsonResponse(models);
      return new Promise(resolve => { pendingRefresh = resolve; });
    }
    throw new Error(url);
  }, undefined, "/example.org/app/modules");
  await flush();
  const field = doc.querySelector(".model-toggle"), menu = field.popoverTargetElement;
  field.click();
  const list = menu.querySelector(".model-results");
  const search = menu.querySelector(".model-search input");
  list.scrollTop = 120;
  pendingRefresh(jsonResponse(models));
  await flush();
  assert.equal(list.scrollTop, 120);
  search.value = "model-1";
  search.dispatchEvent({type:"input"});
  assert.equal(list.scrollTop, 0);
});

test("open direct catalog reveals newly discovered local server models while preserving active search", async () => {
  for (const action of ["no search", "clear search", "browse and go back"]) {
    let pendingOllama, ollamaCalls = 0;
    const {doc} = createHarness(async (url, opts) => {
      if (url === "api/review") return jsonResponse({...baseReview, aiProviders:localProbes});
      if (isNotesRead(url, opts)) return jsonResponse({count:0, notes:[]});
      if (url === "api/ai-models?provider=lmstudio") return jsonResponse([{id:"lms-model", name:"lms-model"}]);
      if (url === "api/ai-models?provider=ollama") {
        if (++ollamaCalls === 1) return jsonResponse([]);
        return new Promise(resolve => { pendingOllama = resolve; });
      }
      throw new Error(url);
    }, undefined, "/example.org/app/modules");
    await flush();
    const field = doc.querySelector(".model-toggle"), menu = field.popoverTargetElement;
    assert.equal(field.value, "lms-model");
    field.click();
    const search = menu.querySelector(".model-search input");
    assert.ok(search);
    assert.ok(menu.contains(doc.activeElement));
    if (action !== "no search") {
      search.value = "lms";
      search.dispatchEvent({type:"input"});
    }

    pendingOllama(jsonResponse([{id:"qwen2.5-coder:14b", name:"qwen2.5-coder:14b"}]));
    await flush();
    if (action !== "no search") {
      assert.equal(menu.querySelector(".model-search input"), search);
      assert.equal(search.value, "lms");
      assert.equal(doc.activeElement, search);
      if (action === "clear search") {
        search.value = "";
        search.dispatchEvent({type:"input"});
      } else {
        menu.querySelector(".model-browse").click();
        menu.querySelector(".model-back").click();
      }
    }

    const options = menu.querySelectorAll(".model-option");
    assert.deepEqual(options.map(row => [row.dataset.provider, row.value]), [
      ["ollama", "qwen2.5-coder:14b"], ["lmstudio", "lms-model"]
    ], action);
    const buttons = menu.querySelectorAll("button");
    assert.ok(buttons.indexOf(options.at(-1)) < buttons.indexOf(menu.querySelector(".model-browse")));
    assert.ok(menu.contains(doc.activeElement));
    assert.equal(field.value, "lms-model");
  }
});

test("the shortlist opens a searchable catalog and preserves a non-shortlisted selection", async () => {
  const models = [
    {id: "claude-opus-4-6", name: "Opus"},
    {id: "other/choice:v2", name: "Account model"},
    {id: "claude-sonnet-4-6", name: "Sonnet"}
  ];
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, aiProviders: [
      {id: "claude", name: "Claude Code", auth: "API key", requiresModel: true}
    ]});
    if (isNotesRead(url, opts)) return jsonResponse({count: 0, notes: []});
    if (url === "api/ai-models?provider=claude") return jsonResponse(models);
    throw new Error(url);
  }, undefined, "/example.org/app/modules");
  await flush();
  const field = doc.querySelector(".model-toggle"), menu = field.popoverTargetElement;
  assert.equal(field.value, "claude-sonnet-4-6");
  assert.equal(field.querySelector(".model-tag").textContent, "API key");
  field.dispatchEvent({type:"keydown", key:"ArrowDown"});
  const options = () => menu.querySelectorAll(".model-option");
  assert.deepEqual(options().map(item => item.value), ["claude-sonnet-4-6", "claude-opus-4-6"]);
  assert.deepEqual(menu.querySelectorAll(".model-heading").map(h => h.textContent), ["Recommended", "Highest quality"]);
  assert.equal(options()[0].getAttribute("aria-pressed"), "true");
  menu.dispatchEvent({type:"keydown", key:"ArrowDown", target: options()[0]});
  assert.equal(doc.activeElement, options()[1]);
  menu.querySelector(".model-browse").click();
  assert.equal(menu.querySelector(".model-detail").textContent, "3 models · via API key");
  menu.querySelector(".model-provider").click();
  const search = menu.querySelector("input");
  assert.equal(doc.activeElement, search);
  assert.deepEqual(options().map(item => item.value), models.map(m => m.id));
  for (const query of ["ACCOUNT", "Choice:V2", "no-model"]) {
    search.value = query;
    search.dispatchEvent({type: "input"});
    assert.deepEqual(options().map(item => item.value), query === "no-model" ? [] : ["other/choice:v2"]);
  }
  menu.querySelector(".model-custom").click();
  assert.equal(menu.querySelector("input").value, "no-model");
  menu.querySelector(".model-back").click();
  assert.equal(menu.querySelector("input").value, "no-model");
  const restored = menu.querySelector("input");
  restored.value = "Account";
  restored.dispatchEvent({type:"input"});
  restored.dispatchEvent({type:"keydown", key:"Enter"});
  assert.equal(menu.open, false);
  assert.equal(doc.activeElement, field);
  assert.equal(field.value, "other/choice:v2");
  assert.equal(field.querySelector(".model-name").textContent, "Account model");
  field.click();
  assert.deepEqual(options().map(item => item.value), ["other/choice:v2", "claude-sonnet-4-6", "claude-opus-4-6"]);
  assert.equal(options()[0].getAttribute("aria-pressed"), "true");
  menu.querySelector(".model-browse").click();
  menu.querySelector(".model-provider").click();
  menu.dispatchEvent({type:"keydown", key:"Escape"});
  assert.equal(doc.activeElement, menu.querySelector(".model-provider"));
  menu.dispatchEvent({type:"keydown", key:"Escape"});
  assert.equal(doc.activeElement, menu.querySelector(".model-browse"));
  menu.dispatchEvent({type:"keydown", key:"Escape"});
  assert.equal(menu.open, false);
  assert.equal(doc.activeElement, field);
});

test("a custom ID works before discovery, survives retries and is shared by module and file reviews", async () => {
  const requests = [], stored = new Map();
  let finish, lookups = 0;
  const {doc, sandbox} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, capabilities:false, aiProviders:[
      {id:"codex", name:"Codex", auth:"API key", requiresModel:true}
    ]});
    if (isNotesRead(url, opts)) return jsonResponse({count:0, notes:[]});
    if (url === "api/file?id=0") return jsonResponse({patchID:"p1", rows:[{new:1,text:"+package dep"}], source:["package dep"], notes:[]});
    if (url === "api/ai-models?provider=codex") {
      if (++lookups === 1) return new Promise(resolve => { finish = resolve; });
      return jsonResponse([{id:"gpt-5.4-mini", name:"GPT-5.4 mini"}]);
    }
    if (url === "api/ai-review") {
      requests.push(JSON.parse(opts.body));
      return jsonResponse({error:"Review busy"},409);
    }
    throw new Error(url);
  }, undefined, "/example.org/app/modules");
  sandbox.localStorage = {getItem: key => stored.get(key), setItem: (key, value) => stored.set(key, value)};
  await flush();
  const field = doc.querySelector(".model-toggle");
  const launch = doc.querySelector(".ai-controls button.action");
  assert.equal(launch.disabled, true);
  field.click();
  doc.querySelector(".model-custom").click();
  const form = doc.querySelector(".model-entry"), input = form.querySelector("input");
  const enter = value => {
    input.value = value;
    input.dispatchEvent({type:"input"});
    form.dispatchEvent({type:"submit"});
  };
  for (const bad of ["", "--flag", "a b", "a".repeat(129), "<b>"]) {
    enter(bad);
    assert.equal(form.querySelector("button").disabled, true);
    assert.equal(launch.disabled, true);
  }
  const id = "team/model:v1[effort=high]";
  enter("  " + id + "  ");
  assert.equal(launch.disabled, false);
  assert.equal(field.value, id);
  finish(jsonResponse({error:"catalog offline"},503));
  await flush();
  assert.equal(field.value, id);
  launch.click();
  await flush();
  doc.querySelector(".model-feedback button").click();
  await flush();
  assert.equal(lookups, 2);
  assert.equal(field.value, id);
  assert.equal(field.querySelector(".model-name").textContent, id);
  assert.equal(stored.get("vendorseal.ai.model.codex.api"), "custom " + id);
  doc.getElementById("file-0").click();
  await flush();
  doc.querySelector(".file-actions button").click();
  await flush();
  assert.equal(doc.querySelector(".model-toggle").value, id);
  doc.querySelector(".ai-controls button.action").click();
  await flush();
  assert.deepEqual(requests.map(r => [r.scope, r.file, r.model]), [["all", undefined, id], [undefined, 0, id]]);
  assert.equal(lookups, 2);
});

test("the model picker combines available tools on first open and distinguishes identical model IDs", async () => {
  const providers = [
    {id:"claude", name:"Claude Code", auth:"CLI sign-in"},
    {id:"agent", name:"Cursor Agent", auth:"API key"},
    {id:"agy", name:"Google Antigravity", unavailable:"not installed"}
  ];
  const lookups = [], submissions = [], stored = new Map([["vendorseal.ai.cliAck.claude", "1"]]);
  const {doc, sandbox} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, aiProviders:providers});
    if (isNotesRead(url)) return jsonResponse({count:0, notes:[]});
    if (url.startsWith("api/ai-models?provider=")) {
      const id = url.split("=")[1];
      lookups.push(id);
      return jsonResponse([
        id === "agent" ? {id:"composer-1", name:"Composer"} : {id:"sonnet", name:"Sonnet"},
        {id:"claude-opus-4-6", name:"Claude Opus 4.6"}
      ]);
    }
    if (url === "api/ai-review") {
      submissions.push(JSON.parse(opts.body));
      return jsonResponse({error:"Review busy"},409);
    }
    throw new Error(url);
  });
  sandbox.localStorage = {getItem: key => stored.get(key), setItem: (key, value) => stored.set(key, value)};
  await flush();
  assert.deepEqual(lookups, []);
  doc.getElementById("modules-tab").click();
  await flush();
  assert.deepEqual(lookups, ["claude"]);
  const section = doc.getElementById("ai-review");
  const field = section.querySelector(".model-toggle"), menu = field.popoverTargetElement;
  assert.equal(section.querySelector("select"), null);
  field.click();
  const options = () => menu.querySelectorAll(".model-option");
  options()[0].focus();
  await flush();
  assert.deepEqual(lookups, ["claude", "agent"]);
  assert.deepEqual(options().map(row => [row.dataset.provider, row.value]), [
    ["claude", "sonnet"], ["agent", "composer-1"], ["claude", "claude-opus-4-6"], ["agent", "claude-opus-4-6"]
  ]);
  assert.equal(doc.activeElement, options()[0]);
  assert.equal(options()[1].querySelector(".model-tag").textContent, "API key");
  const run = section.querySelector(".ai-controls button.action");
  for (const index of [3, 2]) {
    const next = options()[index];
    next.click();
    assert.equal(field.value, "claude-opus-4-6");
    assert.equal(stored.get("vendorseal.ai.provider"), next.dataset.provider);
    assert.equal(field.querySelector(".model-source").textContent, next.querySelector(".model-source").textContent);
    run.click();
    await flush();
    field.click();
    assert.equal(options().filter(o => o.getAttribute("aria-pressed") === "true").length, 1);
    assert.equal(options()[index].getAttribute("aria-pressed"), "true");
  }
  menu.querySelector(".model-browse").click();
  assert.deepEqual(menu.querySelectorAll(".model-detail").map(d => d.textContent),
    ["2 models · via CLI", "2 models · via API key", "not installed"]);
  menu.querySelectorAll(".model-provider")[1].click();
  menu.querySelector(".model-custom").click();
  assert.equal(menu.querySelector("select").value, "agent");
  menu.querySelector(".model-back").click();
  menu.querySelector(".model-back").click();
  menu.querySelector(".model-back").click();
  assert.equal(stored.get("vendorseal.ai.provider"), "claude");
  assert.equal(field.querySelector(".model-source").textContent, "Claude Code");
  menu.querySelector(".model-custom").click();
  const select = menu.querySelector("select");
  assert.equal(select.value, "claude");
  assert.deepEqual(select.querySelectorAll("option").map(o => o.textContent), ["Claude Code · via CLI", "Cursor Agent · via API key"]);
  select.value = "agent";
  select.dispatchEvent({type:"change"});
  assert.match(menu.querySelector("#model-hint").textContent, /Cursor Agent/);
  menu.querySelector("input").value = "custom/id:1";
  menu.querySelector("form").dispatchEvent({type:"submit"});
  run.click();
  await flush();
  assert.deepEqual(submissions.map(s => [s.provider, s.model]), [
    ["agent", "claude-opus-4-6"], ["claude", "claude-opus-4-6"], ["agent", "custom/id:1"]
  ]);
  field.click();
  menu.querySelector(".model-custom").click();
  const tool = menu.querySelector("select"), entry = menu.querySelector("input");
  assert.equal(entry.value, "custom/id:1");
  tool.value = "claude";
  tool.dispatchEvent({type:"change"});
  assert.equal(entry.value, "", "a saved custom ID belongs to one provider");
  tool.value = "agent";
  tool.dispatchEvent({type:"change"});
  assert.equal(entry.value, "custom/id:1");
  assert.deepEqual(lookups, ["claude", "agent"]);
});

test("no installed provider leaves review disabled and explains the missing tools", async () => {
  const {doc} = createHarness(async url => {
    if (url === "api/review") return jsonResponse({...baseReview, aiProviders:[baseReview.aiProviders[1]]});
    if (isNotesRead(url)) return jsonResponse({count:0, notes:[]});
    throw new Error(url);
  }, undefined, "/example.org/app/modules");
  await flush();
  assert.equal(doc.querySelector(".model-toggle").disabled, true);
  assert.equal(doc.querySelector(".ai-controls button.action").disabled, true);
  assert.match(doc.querySelector(".model-feedback").textContent, /No AI provider is available.*not installed/);
});

test("model discovery resolving during a file review clears loading feedback and applies after completion", async () => {
  let finishModels, finishReview;
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, capabilities:false});
    if (isNotesRead(url, opts)) return jsonResponse({count:0, notes:[]});
    if (url === "api/file?id=0") return jsonResponse({patchID:"p1", rows:[{new:1,text:"+package dep"}], source:["package dep"], notes:[]});
    if (url === "api/ai-models?provider=codex") return new Promise(resolve => { finishModels = resolve; });
    if (url === "api/ai-review") return new Promise(resolve => { finishReview = resolve; });
    throw new Error(url);
  });
  await flush();
  doc.getElementById("file-0").click();
  await flush();
  doc.querySelector(".file-actions button").click();
  await flush();
  const section = doc.getElementById("ai-review");
  const field = section.querySelector(".model-toggle");
  const feedback = doc.getElementById("ai-disclosure");
  const run = section.querySelector(".ai-controls button.action");
  assert.equal(field.getAttribute("aria-busy"), "true");
  assert.match(feedback.textContent, /Loading models from Codex/);
  run.click();
  assert.equal(field.disabled, true);
  finishModels(jsonResponse([{id:"gpt-5.4-mini", name:"GPT-5.4 mini"}]));
  await flush();
  assert.equal(field.getAttribute("aria-busy"), "false");
  assert.equal(feedback.textContent, "");
  assert.equal(field.value, "");
  finishReview(jsonResponse({findings:0, added:0, notes:[]}));
  await flush();
  assert.equal(field.disabled, false);
  assert.equal(field.value, "gpt-5.4-mini");
});

test("saved model preferences migrate legacy entries into separate .cli and .api keys without race overwrites", async () => {
  // Compatible legacy API-key preference migrates without silently switching to Recommended.
  const migrated = new Map([["vendorseal.ai.model.codex", "gpt-6.3-astra"]]);
  const upgrade = createHarness(async url => {
    if (url === "api/review") return jsonResponse({...baseReview, aiProviders:[
      {id:"codex", name:"Codex", auth:"API key", requiresModel:true}
    ]});
    if (isNotesRead(url)) return jsonResponse({count:0, notes:[]});
    if (url === "api/ai-models?provider=codex") return jsonResponse([
      {id:"gpt-6.2-sol", name:"GPT-6.2 Sol"},
      {id:"gpt-6.3-astra", name:"GPT-6.3 Astra"}
    ]);
    throw new Error(url);
  }, undefined, "/example.org/app/modules");
  upgrade.sandbox.localStorage = {getItem: key => migrated.get(key), setItem: (key, value) => migrated.set(key, value)};
  await flush();
  assert.equal(upgrade.doc.querySelector(".model-toggle").value, "gpt-6.3-astra");
  assert.equal(upgrade.doc.querySelector(".ai-controls button.action").disabled, false);
  assert.equal(migrated.get("vendorseal.ai.model.codex.api"), "gpt-6.3-astra");
  assert.equal(migrated.get("vendorseal.ai.model.codex"), "gpt-6.3-astra");

  // New CLI selections write to .cli only so switching to API-key mode never inherits or blocks on them.
  const isolated = new Map();
  const cliSession = createHarness(async url => {
    if (url === "api/review") return jsonResponse({...baseReview, aiProviders:[
      {id:"codex", name:"Codex", auth:"CLI sign-in"}
    ]});
    if (isNotesRead(url)) return jsonResponse({count:0, notes:[]});
    if (url === "api/ai-models?provider=codex") return jsonResponse([
      {id:"gpt-6.2-sol", name:"GPT-6.2 Sol"},
      {id:"gpt-6.3-astra", name:"GPT-6.3 Astra"}
    ]);
    throw new Error(url);
  }, undefined, "/example.org/app/modules");
  cliSession.sandbox.localStorage = {getItem: key => isolated.get(key), setItem: (key, value) => isolated.set(key, value)};
  await flush();
  const cliField = cliSession.doc.querySelector(".model-toggle");
  cliField.click();
  cliField.popoverTargetElement.querySelectorAll(".model-option")[1].click();
  assert.equal(isolated.get("vendorseal.ai.model.codex.cli"), "gpt-6.3-astra");
  assert.equal(isolated.has("vendorseal.ai.model.codex"), false);

  const apiSession = createHarness(async url => {
    if (url === "api/review") return jsonResponse({...baseReview, aiProviders:[
      {id:"codex", name:"Codex", auth:"API key", requiresModel:true}
    ]});
    if (isNotesRead(url)) return jsonResponse({count:0, notes:[]});
    if (url === "api/ai-models?provider=codex") return jsonResponse([
      {id:"gpt-6.2-sol", name:"GPT-6.2 Sol"}
    ]);
    throw new Error(url);
  }, undefined, "/example.org/app/modules");
  apiSession.sandbox.localStorage = {getItem: key => isolated.get(key), setItem: (key, value) => isolated.set(key, value)};
  await flush();
  assert.equal(apiSession.doc.querySelector(".model-toggle").value, "gpt-6.2-sol");
  assert.equal(apiSession.doc.querySelector(".ai-controls button.action").disabled, false);

  // Unlisted legacy preference prompts for explicit selection instead of silently failing or downgrading.
  const stored = new Map([["vendorseal.ai.model.agy", "custom gemini-4-neon-xhigh"]]);
  const {doc, sandbox} = createHarness(async url => {
    if (url === "api/review") return jsonResponse({...baseReview, aiProviders:[
      {id:"agy", name:"Google Antigravity", auth:"API key", requiresModel:true}
    ]});
    if (isNotesRead(url)) return jsonResponse({count:0, notes:[]});
    if (url === "api/ai-models?provider=agy") return jsonResponse([
      {id:"gemini-2.5-flash", name:"Gemini 2.5 Flash"},
      {id:"gemini-2.5-pro", name:"Gemini 2.5 Pro"}
    ]);
    throw new Error(url);
  }, undefined, "/example.org/app/modules");
  sandbox.localStorage = {getItem: key => stored.get(key), setItem: (key, value) => stored.set(key, value)};
  await flush();
  const field = doc.querySelector(".model-toggle");
  assert.equal(field.value, "");
  assert.equal(doc.querySelector(".ai-controls button.action").disabled, true);
  assert.match(doc.querySelector(".model-feedback").textContent, /gemini-4-neon-xhigh.*isn’t listed/);
  field.click();
  field.popoverTargetElement.querySelectorAll(".model-option")[1].click();
  assert.equal(field.value, "gemini-2.5-pro");
  assert.equal(stored.get("vendorseal.ai.model.agy.api"), "gemini-2.5-pro");
  assert.equal(stored.get("vendorseal.ai.model.agy"), "custom gemini-4-neon-xhigh");

  // Legacy CLI Provider default ("") migrates for CLI sign-in and is ignored for API-key mode.
  const cliEmpty = new Map([["vendorseal.ai.model.codex", ""]]);
  const cliDefaultSession = createHarness(async url => {
    if (url === "api/review") return jsonResponse({...baseReview, aiProviders:[
      {id:"codex", name:"Codex", auth:"CLI sign-in"}
    ]});
    if (isNotesRead(url)) return jsonResponse({count:0, notes:[]});
    if (url === "api/ai-models?provider=codex") return jsonResponse([
      {id:"gpt-6.2-sol", name:"GPT-6.2 Sol"}
    ]);
    throw new Error(url);
  }, undefined, "/example.org/app/modules");
  cliDefaultSession.sandbox.localStorage = {getItem: key => cliEmpty.get(key), setItem: (key, value) => cliEmpty.set(key, value)};
  await flush();
  assert.equal(cliDefaultSession.doc.querySelector(".model-toggle").value, "");
  assert.equal(cliDefaultSession.doc.querySelector(".model-name").textContent, "Provider default");
  assert.equal(cliEmpty.get("vendorseal.ai.model.codex.cli"), "");

  const apiDefault = createHarness(async url => {
    if (url === "api/review") return jsonResponse({...baseReview, aiProviders:[
      {id:"codex", name:"Codex", auth:"API key", requiresModel:true}
    ]});
    if (isNotesRead(url)) return jsonResponse({count:0, notes:[]});
    if (url === "api/ai-models?provider=codex") return jsonResponse([
      {id:"gpt-6.2-sol", name:"GPT-6.2 Sol"},
      {id:"gpt-6.3-astra", name:"GPT-6.3 Astra"}
    ]);
    throw new Error(url);
  }, undefined, "/example.org/app/modules");
  apiDefault.sandbox.localStorage = {getItem: key => cliEmpty.get(key), setItem: (key, value) => cliEmpty.set(key, value)};
  await flush();
  assert.equal(apiDefault.doc.querySelector(".model-toggle").value, "gpt-6.2-sol");

  // A delayed Modules lookup cannot overwrite a newer selection made on a file view.
  let finishDelayed;
  const raceStore = new Map([["vendorseal.ai.model.codex", "gpt-6.3-astra"]]);
  const race = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, capabilities:false, aiProviders:[
      {id:"codex", name:"Codex", auth:"API key", requiresModel:true}
    ]});
    if (isNotesRead(url, opts)) return jsonResponse({count:0, notes:[]});
    if (url === "api/file?id=0") return jsonResponse({patchID:"p1", rows:[{new:1,text:"+package dep"}], source:["package dep"], notes:[]});
    if (url === "api/ai-models?provider=codex") return new Promise(resolve => { finishDelayed = resolve; });
    throw new Error(url);
  }, undefined, "/example.org/app/modules");
  race.sandbox.localStorage = {getItem: key => raceStore.get(key), setItem: (key, value) => raceStore.set(key, value)};
  await flush();
  race.doc.getElementById("file-0").click();
  await flush();
  race.doc.querySelector(".file-actions button").click();
  await flush();
  const fileToggle = race.doc.querySelector(".model-toggle"), fileMenu = fileToggle.popoverTargetElement;
  fileToggle.click();
  fileMenu.querySelector(".model-custom").click();
  fileMenu.querySelector("input").value = "custom-fast";
  fileMenu.querySelector("form").dispatchEvent({type:"submit"});
  assert.equal(raceStore.get("vendorseal.ai.model.codex.api"), "custom custom-fast");
  finishDelayed(jsonResponse([
    {id:"gpt-6.2-sol", name:"GPT-6.2 Sol"},
    {id:"gpt-6.3-astra", name:"GPT-6.3 Astra"}
  ]));
  await flush();
  assert.equal(raceStore.get("vendorseal.ai.model.codex.api"), "custom custom-fast");
  race.doc.getElementById("modules-tab").click();
  await flush();
  assert.equal(race.doc.querySelector(".model-toggle").value, "custom-fast");

  // Even on a still-connected form, rechecking storage prevents overwriting a cross-tab selection.
  let finishTab;
  const crossTabStore = new Map([["vendorseal.ai.model.codex", "gpt-6.3-astra"]]);
  const crossTab = createHarness(async url => {
    if (url === "api/review") return jsonResponse({...baseReview, aiProviders:[
      {id:"codex", name:"Codex", auth:"API key", requiresModel:true}
    ]});
    if (isNotesRead(url)) return jsonResponse({count:0, notes:[]});
    if (url === "api/ai-models?provider=codex") return new Promise(resolve => { finishTab = resolve; });
    throw new Error(url);
  }, undefined, "/example.org/app/modules");
  crossTab.sandbox.localStorage = {getItem: key => crossTabStore.get(key), setItem: (key, value) => crossTabStore.set(key, value)};
  await flush();
  crossTabStore.set("vendorseal.ai.model.codex.api", "custom from-other-tab");
  finishTab(jsonResponse([
    {id:"gpt-6.2-sol", name:"GPT-6.2 Sol"},
    {id:"gpt-6.3-astra", name:"GPT-6.3 Astra"}
  ]));
  await flush();
  assert.equal(crossTabStore.get("vendorseal.ai.model.codex.api"), "custom from-other-tab");
  assert.equal(crossTab.doc.querySelector(".model-toggle").value, "from-other-tab");
});

test("unchanged pickers refresh cross-tab model and provider selections without overriding explicit local choices", async () => {
  // Open a file, select another model in another tab, then open AI review and submit it.
  const submissions = [];
  const shared = new Map([["vendorseal.ai.cliAck.codex", "1"], ["vendorseal.ai.cliAck.claude", "1"]]);
  const fileTab = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, capabilities:false, aiProviders:[
      {id:"codex", name:"Codex", auth:"CLI sign-in"},
      {id:"claude", name:"Claude Code", auth:"CLI sign-in"}
    ]});
    if (isNotesRead(url, opts)) return jsonResponse({count:0, notes:[]});
    if (url === "api/file?id=0") return jsonResponse({patchID:"p1", rows:[{new:1,text:"+package dep"}], source:["package dep"], notes:[]});
    if (url === "api/ai-models?provider=codex") return jsonResponse([
      {id:"gpt-6.2-sol", name:"GPT-6.2 Sol"},
      {id:"gpt-6.3-astra", name:"GPT-6.3 Astra"}
    ]);
    if (url === "api/ai-models?provider=claude") return jsonResponse([
      {id:"sonnet", name:"Sonnet"},
      {id:"opus", name:"Opus"}
    ]);
    if (url === "api/ai-review") {
      submissions.push(JSON.parse(opts.body));
      return jsonResponse({findings:0, added:0, notes:[]});
    }
    throw new Error(url);
  });
  fileTab.sandbox.localStorage = {getItem: key => shared.get(key), setItem: (key, value) => shared.set(key, value)};
  await flush();
  fileTab.doc.getElementById("file-0").click();
  await flush();
  // Another tab chooses GPT-6.3-Astra before AI review is opened here.
  shared.set("vendorseal.ai.provider", "codex");
  shared.set("vendorseal.ai.model.codex.cli", "gpt-6.3-astra");
  const toggleAI = () => fileTab.doc.querySelector(".file-actions button").click();
  toggleAI();
  await flush();
  const toggle = fileTab.doc.querySelector(".model-toggle");
  assert.equal(toggle.value, "gpt-6.3-astra");
  fileTab.doc.querySelector(".ai-controls button.action").click();
  await flush();
  assert.deepEqual(submissions.at(-1), {file:0, patchID:"p1", provider:"codex", model:"gpt-6.3-astra", capabilities:false});

  // Closing and reopening AI review after another tab switches provider picks up the new provider and model.
  toggleAI();
  shared.set("vendorseal.ai.provider", "claude");
  shared.set("vendorseal.ai.model.claude.cli", "opus");
  toggleAI();
  await flush();
  assert.equal(toggle.value, "opus");
  assert.equal(toggle.querySelector(".model-source").textContent, "Claude Code");

  // Once the user explicitly chooses in this picker, cross-tab updates do not overwrite it.
  toggle.click();
  toggle.popoverTargetElement.querySelectorAll(".model-option").find(o => o.value === "sonnet").click();
  assert.equal(toggle.value, "sonnet");
  shared.set("vendorseal.ai.provider", "codex");
  shared.set("vendorseal.ai.model.claude.cli", "opus");
  toggleAI();
  toggleAI();
  await flush();
  assert.equal(toggle.value, "sonnet");
  assert.equal(toggle.querySelector(".model-source").textContent, "Claude Code");

  // An in-flight catalog lookup also refreshes a non-legacy stored preference changed in another tab.
  let finishInFlight;
  const inflightStore = new Map([["vendorseal.ai.model.codex.cli", "gpt-6.2-sol"]]);
  const inflight = createHarness(async url => {
    if (url === "api/review") return jsonResponse({...baseReview, aiProviders:[
      {id:"codex", name:"Codex", auth:"CLI sign-in"}
    ]});
    if (isNotesRead(url)) return jsonResponse({count:0, notes:[]});
    if (url === "api/ai-models?provider=codex") return new Promise(resolve => { finishInFlight = resolve; });
    throw new Error(url);
  }, undefined, "/example.org/app/modules");
  inflight.sandbox.localStorage = {getItem: key => inflightStore.get(key), setItem: (key, value) => inflightStore.set(key, value)};
  await flush();
  inflightStore.set("vendorseal.ai.model.codex.cli", "gpt-6.3-astra");
  finishInFlight(jsonResponse([
    {id:"gpt-6.2-sol", name:"GPT-6.2 Sol"},
    {id:"gpt-6.3-astra", name:"GPT-6.3 Astra"}
  ]));
  await flush();
  assert.equal(inflight.doc.querySelector(".model-toggle").value, "gpt-6.3-astra");

  // Failed discovery also refreshes a newer custom selection saved in another tab.
  let failLookup;
  const failedSubs = [];
  const failedStore = new Map([["vendorseal.ai.cliAck.codex", "1"]]);
  const failed = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, capabilities:false, aiProviders:[
      {id:"codex", name:"Codex", auth:"CLI sign-in"}
    ]});
    if (isNotesRead(url, opts)) return jsonResponse({count:0, notes:[]});
    if (url === "api/ai-models?provider=codex") return new Promise(resolve => { failLookup = resolve; });
    if (url === "api/ai-review") {
      failedSubs.push(JSON.parse(opts.body));
      return jsonResponse({});
    }
    throw new Error(url);
  }, undefined, "/example.org/app/modules");
  failed.sandbox.localStorage = {getItem: key => failedStore.get(key), setItem: (key, value) => failedStore.set(key, value)};
  await flush();
  failedStore.set("vendorseal.ai.model.codex.cli", "custom my-override");
  failLookup(jsonResponse({error:"catalog offline"}, 503));
  await flush();
  assert.equal(failed.doc.querySelector(".model-toggle").value, "my-override");
  failed.doc.querySelector(".ai-controls button.action").click();
  await flush();
  assert.equal(failedSubs.at(-1).model, "my-override");

  // Custom model ID resolves the current active provider if discovery switched providers while the menu was open.
  let finishSwitch;
  const switchStore = new Map();
  const switched = createHarness(async url => {
    if (url === "api/review") return jsonResponse({...baseReview, aiProviders:[
      {id:"codex", name:"Codex", auth:"CLI sign-in"},
      {id:"claude", name:"Claude Code", auth:"CLI sign-in"}
    ]});
    if (isNotesRead(url)) return jsonResponse({count:0, notes:[]});
    if (url === "api/ai-models?provider=codex") return new Promise(resolve => { finishSwitch = resolve; });
    if (url === "api/ai-models?provider=claude") return jsonResponse([{id:"opus", name:"Opus"}]);
    throw new Error(url);
  }, undefined, "/example.org/app/modules");
  switched.sandbox.localStorage = {getItem: key => switchStore.get(key), setItem: (key, value) => switchStore.set(key, value)};
  await flush();
  const swToggle = switched.doc.querySelector(".model-toggle"), swMenu = swToggle.popoverTargetElement;
  swToggle.click();
  await flush();
  switchStore.set("vendorseal.ai.provider", "claude");
  switchStore.set("vendorseal.ai.model.claude.cli", "opus");
  finishSwitch(jsonResponse([{id:"gpt-6.2-sol", name:"Sol"}]));
  await flush();
  assert.equal(swToggle.querySelector(".model-source").textContent, "Claude Code");
  swMenu.querySelector(".model-custom").click();
  assert.equal(swMenu.querySelector("select").value, "claude");

  // Open provider list and searchable catalog refresh checkmarks if discovery switches providers.
  for (const openCatalog of [false, true]) {
    let finishPending;
    const store = new Map();
    const h = createHarness(async url => {
      if (url === "api/review") return jsonResponse({...baseReview, aiProviders:[
        {id:"codex", name:"Codex", auth:"CLI sign-in"},
        {id:"claude", name:"Claude Code", auth:"CLI sign-in"}
      ]});
      if (isNotesRead(url)) return jsonResponse({count:0, notes:[]});
      if (url === "api/ai-models?provider=codex") return new Promise(resolve => { finishPending = resolve; });
      if (url === "api/ai-models?provider=claude") return jsonResponse([{id:"sonnet", name:"Sonnet"}, {id:"opus", name:"Opus"}]);
      throw new Error(url);
    }, undefined, "/example.org/app/modules");
    h.sandbox.localStorage = {getItem: key => store.get(key), setItem: (key, value) => store.set(key, value)};
    await flush();
    const btn = h.doc.querySelector(".model-toggle"), m = btn.popoverTargetElement;
    btn.click();
    await flush();
    m.querySelector(".model-browse").click();
    if (openCatalog) {
      m.querySelectorAll(".model-provider").find(o => o.value === "claude").click();
      assert.equal(m.querySelectorAll(".model-option").find(o => o.value === "opus").getAttribute("aria-pressed"), "false");
    } else {
      assert.equal(m.querySelectorAll(".model-provider").find(o => o.value === "codex").getAttribute("aria-current"), "true");
      assert.equal(m.querySelectorAll(".model-provider").find(o => o.value === "claude").getAttribute("aria-current"), "false");
    }
    store.set("vendorseal.ai.provider", "claude");
    store.set("vendorseal.ai.model.claude.cli", "opus");
    finishPending(jsonResponse([{id:"gpt-6.2-sol", name:"Sol"}]));
    await flush();
    if (openCatalog) {
      assert.equal(m.querySelectorAll(".model-option").find(o => o.value === "opus").getAttribute("aria-pressed"), "true");
      assert.equal(m.querySelectorAll(".model-option").find(o => o.value === "sonnet").getAttribute("aria-pressed"), "false");
    } else {
      assert.equal(m.querySelectorAll(".model-provider").find(o => o.value === "codex").getAttribute("aria-current"), "false");
      assert.equal(m.querySelectorAll(".model-provider").find(o => o.value === "claude").getAttribute("aria-current"), "true");
    }
  }
});

test("reviewSelection computes queued counts, scope text, and request payload without DOM", async () => {
  const {sandbox} = createHarness(async url => {
    if (url === "api/review") return jsonResponse(baseReview);
    if (isNotesRead(url)) return jsonResponse({count: 0, notes: []});
    throw new Error(url);
  }, undefined, "/example.org/app/modules");
  await flush();
  const modules = [
    {name: "example.org/a", changed: 2, files: 5},
    {name: "example.org/done", changed: 1, files: 4},
    {name: "example.org/same", changed: 0, files: 3}
  ];
  const changed = modules.slice(0, 2);
  const selected = new Set(["example.org/a", "example.org/done", "example.org/same"]);
  const analyzed = new Set(["example.org/done"]);

  const plain = value => JSON.parse(JSON.stringify(value));
  const skipped = plain(sandbox.reviewSelection(modules, changed, selected, analyzed, false, false));
  assert.deepEqual(skipped.queued, ["example.org/a", "example.org/same"]);
  assert.equal(skipped.changedFiles, 2);
  assert.equal(skipped.unchangedFiles, 3);
  assert.equal(skipped.coveredModules, 1);
  assert.equal(skipped.coveredFiles, 1);
  assert.equal(skipped.scope, "2 changed files and 3 unchanged files in 2 modules");
  assert.deepEqual(skipped.request, {
    scope: "modules",
    modules: ["example.org/a", "example.org/same"],
    includeUnchangedModules: true,
    skipAnalyzed: true
  });

  const allChanged = plain(sandbox.reviewSelection(modules, changed, new Set(["example.org/a", "example.org/done"]), analyzed, true, false));
  assert.deepEqual(allChanged.queued, ["example.org/a", "example.org/done"]);
  assert.equal(allChanged.scope, "3 changed files in 2 modules");
  assert.deepEqual(allChanged.request, {scope: "all", skipAnalyzed: false});

  const singleModule = plain(sandbox.reviewSelection(modules, changed, new Set(["example.org/a"]), analyzed, false, true));
  assert.deepEqual(singleModule.request, {scope: "module", module: "example.org/a", skipAnalyzed: true});

  const allAnalyzed = plain(sandbox.reviewSelection(modules, changed, new Set(["example.org/done"]), analyzed, false, false));
  assert.deepEqual(allAnalyzed.queued, []);
  assert.equal(allAnalyzed.scope, "All selected modules have already been analyzed.");
});

test("CLI confirmation counts only queued changed and unchanged files", async () => {
  const files = [
    ...baseReview.files,
    {id: 2, module: "example.org/done", path: "example.org/done/a.go", status: "M"},
    {id: 3, module: "example.org/same", path: "example.org/same/b.go", status: "="},
    {id: 4, module: "example.org/reviewed", path: "example.org/reviewed/c.go", status: "="},
    {id: 5, module: "example.org/reviewed", path: "example.org/reviewed/d.go", status: "="}
  ];
  const {doc, sandbox} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, files, capabilities: false});
    if (isNotesRead(url, opts)) return jsonResponse({count: 0, notes: []});
    if (url === "api/ai-models?provider=codex") return jsonResponse([{id: "gpt-6.2-sol", name: "Sol"}]);
    throw new Error(url);
  }, undefined, "/example.org/app/modules", () => ({analyzedModules: {"example.org/done": true, "example.org/reviewed": true}}));
  sandbox.localStorage = {getItem: () => null, setItem() {}};
  await flush();
  const view = doc.getElementById("view");
  view.querySelectorAll(".switch button")[1].click();
  const master = view.querySelector(".module-table thead input");
  master.checked = true;
  master.dispatchEvent({type: "change"});
  const launch = view.querySelector(".ai-controls button.action");
  const scope = doc.getElementById("cli-review-scope");
  const summary = doc.getElementById("ai-selection");
  assert.equal(summary.textContent, "2 files in 2 modules · 1 changed, 1 unchanged");
  assert.equal(doc.getElementById("reanalyze-label").textContent, "2 modules already analyzed");
  assert.equal(view.querySelector(".include-analyzed").textContent, "Include 3 files");
  launch.click();
  assert.equal(scope.textContent, "Sol · 1 changed file and 1 unchanged file in 2 modules");
  doc.getElementById("cancel-cli-review").click();
  await flush();
  const include = view.querySelector(".include-analyzed input");
  include.checked = true;
  include.dispatchEvent({type: "change"});
  assert.equal(summary.textContent, "5 files in 4 modules · 2 changed, 3 unchanged");
  launch.click();
  assert.equal(scope.textContent, "Sol · 2 changed files and 3 unchanged files in 4 modules");
  doc.getElementById("cancel-cli-review").click();
  await flush();
});

test("web UI shows a one-time CLI warning dialog before running via CLI and skips it for API keys", async () => {
  // Modules + Claude-specific warning + per-provider persistence + API-key skip.
  const submissions = [];
  const stored = new Map();
  const {doc, sandbox} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, capabilities:false, aiProviders:[
      {id:"codex", name:"Codex", auth:"CLI sign-in"},
      {id:"claude", name:"Claude Code", auth:"CLI sign-in"},
      {id:"agy", name:"Google Antigravity", auth:"API key", requiresModel:true}
    ]});
    if (isNotesRead(url, opts)) return jsonResponse({count:0, notes:[]});
    if (url === "api/file?id=0") return jsonResponse({patchID:"p1", rows:[{new:1,text:"+package dep"}], source:["package dep"], notes:[]});
    if (url === "api/ai-models?provider=codex") return jsonResponse([{id:"gpt-6.2-sol", name:"Sol"}]);
    if (url === "api/ai-models?provider=claude") return jsonResponse([{id:"sonnet", name:"Sonnet"}]);
    if (url === "api/ai-models?provider=agy") return jsonResponse([{id:"gemini-2.5-pro", name:"Gemini 2.5 Pro"}]);
    if (url === "api/ai-review") {
      submissions.push(JSON.parse(opts.body));
      return jsonResponse({findings:0, added:0, notes:[]});
    }
    throw new Error(url);
  }, undefined, "/example.org/app/modules");
  sandbox.localStorage = {getItem: key => stored.get(key), setItem: (key, value) => stored.set(key, value)};
  await flush();

  const dialog = doc.getElementById("cli-review-dialog");
  const title = doc.getElementById("cli-review-title");
  const scope = doc.getElementById("cli-review-scope");
  const desc = doc.getElementById("cli-review-description");
  const apiTip = doc.getElementById("cli-review-api");
  const terms = doc.getElementById("cli-review-terms");
  const cancelBtn = doc.getElementById("cancel-cli-review");
  const confirmBtn = doc.getElementById("confirm-cli-review");
  const launch = () => doc.querySelector(".ai-controls button.action");

  // First click on Codex via CLI opens provider-specific warning; Cancel aborts with zero requests.
  launch().click();
  assert.equal(dialog.open, true);
  assert.match(title.textContent, /Codex CLI/);
  assert.equal(scope.textContent, "Sol · 1 changed file in 1 module");
  assert.equal(scope.querySelector("strong").textContent, "Sol");
  assert.equal(desc.querySelectorAll("p").length, 2);
  assert.match(desc.textContent, /codex CLI.*OpenAI.*ChatGPT plan allowance or incur API charges/);
  assert.deepEqual(apiTip.querySelectorAll("code").map(c => c.textContent), ["CODEX_API_KEY", "OPENAI_API_KEY"]);
  assert.doesNotMatch(desc.textContent, /CLI sign-in/);
  const codexLink = terms.querySelector("a");
  assert.equal(codexLink?.href, "https://openai.com/policies/terms-of-use/");
  assert.equal(codexLink?.target, "_blank");
  assert.equal(codexLink?.rel, "noopener noreferrer");
  const cliBody = doc.getElementById("cli-review-body");
  assert.equal(cliBody.getAttribute("tabindex"), null, "non-scrolling dialog body stays out of focus order");
  cliBody.clientHeight = 200;
  cliBody.scrollHeight = 201;
  cliBody.scrollTop = 90;
  cancelBtn.click();
  await flush();
  assert.equal(dialog.open, false);
  assert.equal(cliBody.getAttribute("tabindex"), null);
  assert.equal(doc.activeElement, launch(), "canceling restores focus to the Modules review button");
  assert.equal(submissions.length, 0);
  assert.equal(stored.has("vendorseal.ai.cliAck.codex"), false);

  // On very short screens the whole dialog scrolls. Reopen at the warning, even after scrolling to Cancel.
  dialog.clientHeight = 142;
  dialog.scrollHeight = 425;
  dialog.scrollTop = 283;
  launch().click();
  assert.equal(doc.activeElement, title);
  assert.equal(dialog.scrollTop, 0);
  assert.equal(cliBody.getAttribute("tabindex"), null);
  cancelBtn.click();
  await flush();
  dialog.scrollHeight = dialog.clientHeight;

  // Confirming proceeds, ignores 1px subpixel overflow, enables keyboard scroll when genuinely overflowing, and clears tabindex on close.
  launch().click();
  assert.equal(dialog.open, true);
  assert.notEqual(doc.activeElement, title);
  assert.equal(cliBody.scrollTop, 0);
  assert.equal(cliBody.getAttribute("tabindex"), null, "1px rounding difference does not create a spurious Tab stop");
  cancelBtn.click();
  await flush();
  cliBody.scrollHeight = 260;
  launch().click();
  assert.equal(dialog.open, true);
  assert.equal(cliBody.getAttribute("tabindex"), "0", "overflowing dialog body becomes keyboard scrollable");
  confirmBtn.click();
  await flush();
  assert.equal(dialog.open, false);
  assert.equal(cliBody.getAttribute("tabindex"), null, "closing clears tabindex so later non-scrolling opens stay clean");
  assert.equal(stored.get("vendorseal.ai.cliAck.codex"), "1");
  assert.equal(submissions.length, 1);
  assert.equal(submissions[0].provider, "codex");

  // File AI review skips dialog for already-acknowledged Codex, but prompts for unacknowledged Claude with provider-specific risk and link.
  doc.getElementById("file-0").click();
  await flush();
  doc.querySelector(".file-actions button").click();
  await flush();
  const fileToggle = doc.querySelector(".model-toggle"), fileMenu = fileToggle.popoverTargetElement;
  fileToggle.click();
  await flush();
  fileMenu.querySelectorAll(".model-option").find(o => o.dataset.provider === "claude").click();
  launch().click();
  assert.equal(dialog.open, true);
  assert.match(title.textContent, /Claude Code CLI/);
  assert.equal(scope.textContent, "Sonnet · example.org/dep/file.go");
  assert.equal(desc.querySelectorAll("p").length, 2);
  assert.match(desc.textContent, /claude CLI.*Anthropic.*subscription credentials and OAuth tokens/);
  assert.deepEqual(apiTip.querySelectorAll("code").map(c => c.textContent), ["ANTHROPIC_API_KEY"]);
  const claudeLink = terms.querySelector("a");
  assert.equal(claudeLink?.href, "https://code.claude.com/docs/en/legal-and-compliance");
  assert.equal(claudeLink?.target, "_blank");
  assert.equal(claudeLink?.rel, "noopener noreferrer");
  assert.match(indexHTML, /<button[^>]*id="confirm-cli-review"[^>]*>Continue<\/button>/);
  assert.equal(fileToggle.disabled, true, "model selection freezes while awaiting confirmation");
  cancelBtn.click();
  await flush();
  assert.equal(fileToggle.disabled, false);
  assert.equal(doc.activeElement, launch(), "canceling restores focus to the file review button");
  assert.equal(submissions.length, 1);
  launch().click();
  confirmBtn.click();
  await flush();
  assert.equal(stored.get("vendorseal.ai.cliAck.claude"), "1");
  assert.equal(submissions.length, 2);
  assert.equal(submissions[1].provider, "claude");

  // API-key provider skips the CLI warning dialog completely.
  fileToggle.click();
  await flush();
  fileMenu.querySelectorAll(".model-option").find(o => o.dataset.provider === "agy").click();
  launch().click();
  assert.equal(dialog.open, false);
  await flush();
  assert.equal(submissions.length, 3);
  assert.equal(submissions[2].provider, "agy");

  // Antigravity and Cursor Agent also render provider-specific risks and Terms of Service links when running via CLI.
  for (const check of [
    {id:"agy", name:"Google Antigravity", model:"gemini-helium", risk:/Google.*Antigravity usage limits.*telemetry/, key:/GEMINI_API_KEY/, href:"https://antigravity.google/terms"},
    {id:"agent", name:"Cursor Agent", model:"composer-2", risk:/Cursor plan limits.*Privacy Mode/, key:/CURSOR_API_KEY.*still uses the CLI/, href:"https://cursor.com/terms-of-service"}
  ]) {
    const providerStore = new Map();
    const ph = createHarness(async (url, opts) => {
      if (url === "api/review") return jsonResponse({...baseReview, capabilities:false, aiProviders:[
        {id:check.id, name:check.name, auth:"CLI sign-in"}
      ]});
      if (isNotesRead(url, opts)) return jsonResponse({count:0, notes:[]});
      if (url === "api/ai-models?provider=" + check.id) return jsonResponse([{id:check.model, name:check.model}]);
      throw new Error(url);
    }, undefined, "/example.org/app/modules");
    ph.sandbox.localStorage = {getItem: key => providerStore.get(key), setItem: (key, value) => providerStore.set(key, value)};
    await flush();
    ph.doc.querySelector(".ai-controls button.action").click();
    assert.equal(ph.doc.getElementById("cli-review-dialog").open, true);
    assert.match(ph.doc.getElementById("cli-review-title").textContent, new RegExp(check.name + " CLI"));
    const pDesc = ph.doc.getElementById("cli-review-description");
    assert.equal(pDesc.querySelectorAll("p").length, 2);
    assert.match(pDesc.textContent, check.risk);
    assert.match(ph.doc.getElementById("cli-review-api").textContent, check.key);
    const link = ph.doc.getElementById("cli-review-terms").querySelector("a");
    assert.equal(link?.href, check.href);
    assert.equal(link?.target, "_blank");
    assert.equal(link?.rel, "noopener noreferrer");
    ph.doc.getElementById("cancel-cli-review").click();
    await flush();
  }

  // Agents Continue run also prompts once when resuming via CLI, and skips when resuming via API key.
  let continues = 0;
  const runID = "11111111-1111-4111-8111-111111111111";
  let canceledJob = {id:runID, provider:"claude", auth:"CLI sign-in", model:"claude-sonnet-4-6", target:"example.org/dep", state:"canceled", done:true, started:"2026-01-05T12:00:00Z", total:7, reviewed:4, skipped:1};
  const agentsStore = new Map();
  const agentsHarness = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, aiProviders:[
      {id:"claude", name:"Claude Code", auth:"CLI sign-in"}
    ]});
    if (isNotesRead(url, opts)) return jsonResponse({count:0, notes:[]});
    if (url === "api/ai-runs") return jsonResponse([canceledJob]);
    if (url.startsWith("api/ai-runs?id=")) return jsonResponse({job:canceledJob, resumeModel:"sonnet", modules:[], events:[]});
    if (url === "api/ai-job/continue") { continues++; return jsonResponse({}); }
    throw new Error(url);
  }, undefined, "/example.org/app/agents");
  agentsHarness.sandbox.localStorage = {getItem: key => agentsStore.get(key), setItem: (key, value) => agentsStore.set(key, value)};
  await flush();
  await agentsHarness.sandbox.refreshJobStatus();
  await flush();
  const resumeBtn = agentsHarness.doc.querySelector(".continue-run");
  const agentsDialog = agentsHarness.doc.getElementById("cli-review-dialog");
  resumeBtn.click();
  assert.equal(agentsDialog.open, true);
  assert.equal(agentsHarness.doc.getElementById("cli-review-scope").textContent, "sonnet · 2 files remaining");
  agentsHarness.doc.getElementById("cancel-cli-review").click();
  await flush();
  assert.equal(continues, 0);
  assert.equal(resumeBtn.disabled, false);
  assert.equal(agentsHarness.doc.activeElement, resumeBtn, "canceling restores focus to Continue run");

  // If the run changes while the dialog is open, Continue aborts without saving acknowledgment so the next click re-confirms.
  resumeBtn.click();
  assert.equal(agentsDialog.open, true);
  canceledJob = {...canceledJob, reviewed: 5};
  await agentsHarness.sandbox.refreshJobStatus();
  await flush();
  agentsHarness.doc.getElementById("confirm-cli-review").click();
  await flush();
  assert.equal(continues, 0);
  assert.equal(agentsStore.has("vendorseal.ai.cliAck.claude"), false, "stale confirmation does not persist CLI acknowledgment");
  assert.equal(agentsHarness.doc.activeElement, resumeBtn);
  resumeBtn.click();
  assert.equal(agentsDialog.open, true, "next click re-opens confirmation with the updated scope");
  assert.equal(agentsHarness.doc.getElementById("cli-review-scope").textContent, "sonnet · 1 file remaining");
  agentsHarness.doc.getElementById("confirm-cli-review").click();
  await flush();
  assert.equal(continues, 1);
  assert.equal(agentsStore.get("vendorseal.ai.cliAck.claude"), "1");

  // Reloading while the CLI confirmation dialog is open cancels it cleanly.
  agentsStore.clear();
  const reloadHarness = createHarness(async (url, opts) => {
    if (url === "api/review" || url === "api/reload") return jsonResponse({...baseReview, capabilities:false, aiProviders:[
      {id:"codex", name:"Codex", auth:"CLI sign-in"}
    ]});
    if (isNotesRead(url, opts)) return jsonResponse({count:0, notes:[]});
    if (url === "api/ai-models?provider=codex") return jsonResponse([{id:"gpt-6.2-sol", name:"Sol"}]);
    throw new Error(url);
  }, undefined, "/example.org/app/modules");
  reloadHarness.sandbox.localStorage = {getItem: key => agentsStore.get(key), setItem: (key, value) => agentsStore.set(key, value)};
  await flush();
  reloadHarness.doc.querySelector(".ai-controls button.action").click();
  assert.equal(reloadHarness.doc.getElementById("cli-review-dialog").open, true);
  reloadHarness.doc.getElementById("reload-button").click();
  await flush();
  assert.equal(reloadHarness.doc.getElementById("cli-review-dialog").open, false);

  // Delayed model discovery resolving while the CLI confirmation dialog is open cannot desync the displayed and submitted model.
  for (const fileView of [false, true]) {
    let finishCatalog;
    const reqs = [];
    const freezeStore = new Map();
    const h = createHarness(async (url, opts) => {
      if (url === "api/review") return jsonResponse({...baseReview, capabilities:false, aiProviders:[
        {id:"codex", name:"Codex", auth:"CLI sign-in"}
      ]});
      if (isNotesRead(url, opts)) return jsonResponse({count:0, notes:[]});
      if (url === "api/file?id=0") return jsonResponse({patchID:"p1", rows:[{new:1,text:"+package dep"}], source:["package dep"], notes:[]});
      if (url === "api/ai-models?provider=codex") return new Promise(resolve => { finishCatalog = resolve; });
      if (url === "api/ai-review") {
        reqs.push(JSON.parse(opts.body));
        return jsonResponse({findings:0, added:0, notes:[]});
      }
      throw new Error(url);
    }, undefined, fileView ? "/example.org/app/findings" : "/example.org/app/modules");
    h.sandbox.localStorage = {getItem: key => freezeStore.get(key), setItem: (key, value) => freezeStore.set(key, value)};
    await flush();
    if (fileView) {
      h.doc.getElementById("file-0").click();
      await flush();
      h.doc.querySelector(".file-actions button").click();
      await flush();
    }
    const toggle = h.doc.querySelector(".model-toggle");
    const runBtn = h.doc.querySelector(".ai-controls button.action");
    assert.equal(toggle.value, "");
    assert.equal(toggle.querySelector(".model-name").textContent, "Provider default");
    runBtn.click();
    assert.equal(h.doc.getElementById("cli-review-dialog").open, true);
    const confirmation = h.doc.getElementById("cli-review-scope");
    assert.equal(confirmation.querySelector("strong").textContent, "Provider default");
    assert.equal(toggle.disabled, true);
    finishCatalog(jsonResponse([{id:"gpt-6.2-sol", name:"Sol"}]));
    await flush();
    // Picker remains frozen on Provider default while the user decides.
    assert.equal(toggle.value, "");
    assert.equal(toggle.querySelector(".model-name").textContent, "Provider default");
    assert.equal(confirmation.querySelector("strong").textContent, "Provider default");
    // Confirming submits Provider default (matching what was displayed) rather than silently diverging.
    h.doc.getElementById("confirm-cli-review").click();
    await flush();
    assert.equal(reqs.length, 1);
    assert.equal(reqs[0].model, undefined);
    if (fileView) assert.equal(toggle.value, "gpt-6.2-sol", "cached catalog applies once the review finishes");

    // Canceling while frozen immediately unlocks and applies the cached catalog.
    let finishCancel;
    const cancelStore = new Map();
    const hc = createHarness(async (url, opts) => {
      if (url === "api/review") return jsonResponse({...baseReview, capabilities:false, aiProviders:[
        {id:"codex", name:"Codex", auth:"CLI sign-in"}
      ]});
      if (isNotesRead(url, opts)) return jsonResponse({count:0, notes:[]});
      if (url === "api/file?id=0") return jsonResponse({patchID:"p1", rows:[{new:1,text:"+package dep"}], source:["package dep"], notes:[]});
      if (url === "api/ai-models?provider=codex") return new Promise(resolve => { finishCancel = resolve; });
      throw new Error(url);
    }, undefined, fileView ? "/example.org/app/findings" : "/example.org/app/modules");
    hc.sandbox.localStorage = {getItem: key => cancelStore.get(key), setItem: (key, value) => cancelStore.set(key, value)};
    await flush();
    if (fileView) {
      hc.doc.getElementById("file-0").click();
      await flush();
      hc.doc.querySelector(".file-actions button").click();
      await flush();
    }
    const cToggle = hc.doc.querySelector(".model-toggle");
    hc.doc.querySelector(".ai-controls button.action").click();
    finishCancel(jsonResponse([{id:"gpt-6.2-sol", name:"Sol"}]));
    await flush();
    assert.equal(cToggle.value, "");
    hc.doc.getElementById("cancel-cli-review").click();
    await flush();
    assert.equal(cToggle.disabled, false);
    assert.equal(cToggle.value, "gpt-6.2-sol");
  }
});

test("unrecognized catalogs keep unavailable providers browsable, preserve search, and surface fallback options", async () => {
  // Single available provider with an unavailable sibling keeps Browse by provider reachable and preserves search.
  const single = createHarness(async url => {
    if (url === "api/review") return jsonResponse(baseReview);
    if (isNotesRead(url)) return jsonResponse({count:0, notes:[]});
    if (url === "api/ai-models?provider=codex") return jsonResponse([{id:"unlisted-a", name:"Unlisted A"}, {id:"unlisted-b", name:"Unlisted B"}]);
    throw new Error(url);
  }, undefined, "/example.org/app/modules");
  await flush();
  const singleField = single.doc.querySelector(".model-toggle"), singleMenu = singleField.popoverTargetElement;
  singleField.click();
  const search = singleMenu.querySelector(".model-search input");
  search.value = "unlisted-b";
  search.dispatchEvent({type:"input"});
  assert.deepEqual(singleMenu.querySelectorAll(".model-option").map(o => o.value), ["unlisted-b"]);
  singleMenu.querySelector(".model-browse").click();
  assert.match(singleMenu.querySelector(".model-provider:disabled").textContent, /not installed/);
  singleMenu.querySelector(".model-back").click();
  assert.equal(singleMenu.querySelector(".model-search input").value, "unlisted-b");
  assert.deepEqual(singleMenu.querySelectorAll(".model-option").map(o => o.value), ["unlisted-b"]);
  singleMenu.querySelector(".model-browse").click();
  singleMenu.querySelector(".model-provider:enabled").click();
  assert.equal(singleMenu.querySelector(".model-search input").value, "unlisted-b");
  assert.deepEqual(singleMenu.querySelectorAll(".model-option").map(o => o.value), ["unlisted-b"]);

  // Multiple available providers with zero shortlist matches still list available models on the landing view.
  const stored = new Map([["vendorseal.ai.model.codex", "custom bad id"]]);
  const multi = createHarness(async url => {
    if (url === "api/review") return jsonResponse({...baseReview, aiProviders:[
      {id:"codex", name:"Codex", auth:"CLI sign-in"},
      {id:"claude", name:"Claude Code", auth:"API key", requiresModel:true}
    ]});
    if (isNotesRead(url)) return jsonResponse({count:0, notes:[]});
    if (url === "api/ai-models?provider=codex") return jsonResponse([{id:"codex-alpha", name:"Codex Alpha"}, {id:"codex-beta", name:"Codex Beta"}]);
    if (url === "api/ai-models?provider=claude") return jsonResponse([{id:"claude-alpha", name:"Claude Alpha"}]);
    throw new Error(url);
  }, undefined, "/example.org/app/modules");
  multi.sandbox.localStorage = {getItem: key => stored.get(key), setItem: (key, value) => stored.set(key, value)};
  await flush();
  const field = multi.doc.querySelector(".model-toggle"), menu = field.popoverTargetElement;
  field.click();
  await flush();
  assert.deepEqual(menu.querySelectorAll(".model-heading").map(h => h.textContent), ["Available"]);
  assert.deepEqual(menu.querySelectorAll(".model-option").map(o => [o.dataset.provider, o.value]), [
    ["codex", "codex-alpha"], ["claude", "claude-alpha"]
  ]);
  // Custom form strips "custom ", clears autofilled values on switch, and restores them when switching back.
  menu.querySelector(".model-custom").click();
  const input = menu.querySelector("input"), select = menu.querySelector("select");
  assert.equal(input.value, "bad id");
  select.value = "claude";
  select.dispatchEvent({type:"change"});
  assert.equal(input.value, "");
  select.value = "codex";
  select.dispatchEvent({type:"change"});
  assert.equal(input.value, "bad id");
});

test("custom ID form tracks autofilled retired and pending models across provider switches", async () => {
  // Retired bare preference clears when switching away and restores when switching back.
  const retiredStore = new Map([["vendorseal.ai.model.codex.cli", "retired-model"]]);
  const retired = createHarness(async url => {
    if (url === "api/review") return jsonResponse({...baseReview, aiProviders:[
      {id:"codex", name:"Codex", auth:"CLI sign-in"},
      {id:"claude", name:"Claude Code", auth:"CLI sign-in"}
    ]});
    if (isNotesRead(url)) return jsonResponse({count:0, notes:[]});
    if (url === "api/ai-models?provider=codex") return jsonResponse([{id:"gpt-6.2-sol", name:"Sol"}]);
    if (url === "api/ai-models?provider=claude") return jsonResponse([{id:"sonnet", name:"Sonnet"}]);
    throw new Error(url);
  }, undefined, "/example.org/app/modules");
  retired.sandbox.localStorage = {getItem: key => retiredStore.get(key), setItem: (key, value) => retiredStore.set(key, value)};
  await flush();
  const rField = retired.doc.querySelector(".model-toggle"), rMenu = rField.popoverTargetElement;
  rField.click();
  await flush();
  rMenu.querySelector(".model-custom").click();
  const rInput = rMenu.querySelector("input"), rSelect = rMenu.querySelector("select");
  assert.equal(rInput.value, "retired-model");
  rSelect.value = "claude";
  rSelect.dispatchEvent({type:"change"});
  assert.equal(rInput.value, "");
  rSelect.value = "codex";
  rSelect.dispatchEvent({type:"change"});
  assert.equal(rInput.value, "retired-model");
  rInput.value = "typed-by-user";
  rInput.dispatchEvent({type:"input"});
  rSelect.value = "claude";
  rSelect.dispatchEvent({type:"change"});
  assert.equal(rInput.value, "typed-by-user", "user-edited input is preserved when switching providers");

  // Finishing discovery while the custom form is open does not leak an autofilled ID to another provider.
  let finishCodex;
  const pendingStore = new Map([["vendorseal.ai.model.codex.cli", "gpt-6.3-astra"]]);
  const pending = createHarness(async url => {
    if (url === "api/review") return jsonResponse({...baseReview, aiProviders:[
      {id:"codex", name:"Codex", auth:"CLI sign-in"},
      {id:"claude", name:"Claude Code", auth:"CLI sign-in"}
    ]});
    if (isNotesRead(url)) return jsonResponse({count:0, notes:[]});
    if (url === "api/ai-models?provider=codex") return new Promise(resolve => { finishCodex = resolve; });
    if (url === "api/ai-models?provider=claude") return jsonResponse([{id:"sonnet", name:"Sonnet"}]);
    throw new Error(url);
  }, undefined, "/example.org/app/modules");
  pending.sandbox.localStorage = {getItem: key => pendingStore.get(key), setItem: (key, value) => pendingStore.set(key, value)};
  await flush();
  const pField = pending.doc.querySelector(".model-toggle"), pMenu = pField.popoverTargetElement;
  pField.click();
  pMenu.querySelector(".model-custom").click();
  const pInput = pMenu.querySelector("input"), pSelect = pMenu.querySelector("select");
  assert.equal(pInput.value, "gpt-6.3-astra");
  finishCodex(jsonResponse([{id:"gpt-6.3-astra", name:"Astra"}]));
  await flush();
  assert.equal(pField.value, "gpt-6.3-astra");
  pSelect.value = "claude";
  pSelect.dispatchEvent({type:"change"});
  assert.equal(pInput.value, "", "clearing autofilled ID does not depend on discovery finishing");
  pSelect.value = "codex";
  pSelect.dispatchEvent({type:"change"});
  assert.equal(pInput.value, "gpt-6.3-astra");
});

test("Codex API-key reviews wait for a model on Modules and individual files", async () => {
  for (const file of [false, true]) {
    let attempts = 0, finish;
    const {doc} = createHarness(async (url, opts) => {
      if (url === "api/review") return jsonResponse({...baseReview, capabilities:false,
        aiProviders:[{id:"codex", name:"Codex", auth:"API key", requiresModel:true}]});
      if (isNotesRead(url, opts)) return jsonResponse({count:0, notes:[]});
      if (url === "api/file?id=0") return jsonResponse({patchID:"p1", rows:[{new:1,text:"+package dep"}], source:["package dep"], notes:[]});
      if (url === "api/ai-models?provider=codex") {
        if (++attempts === 1) return new Promise(resolve => { finish = resolve; });
        return jsonResponse([{id:"account-model", name:"Account model"}]);
      }
      throw new Error(url);
    });
    await flush();
    doc.getElementById(file ? "file-0" : "modules-tab").click();
    await flush();
    if (file) doc.querySelector(".file-actions button").click();
    const section = doc.getElementById("ai-review");
    const launch = section.querySelector(".ai-controls button.action");
    assert.equal(section.querySelector(".model-source .model-tag").textContent, "API key");
    assert.match(section.textContent, /Choose a model/);
    assert.equal(launch.disabled, true);
    finish(jsonResponse({error:"authentication failed"}, 503));
    await flush();
    assert.equal(launch.disabled, true);
    assert.match(section.textContent, /Check your API key/);
    section.querySelectorAll("button").find(b => b.textContent === "Retry").click();
    await flush();
    assert.equal(section.querySelector('[aria-label="Model"]').value, "account-model");
    assert.equal(launch.disabled, false);
  }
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
  const field = section.querySelector(".model-toggle"), menu = field.popoverTargetElement;
  const run = section.querySelector(".ai-controls button.action");
  const browse = id => {
    field.click();
    menu.querySelector(".model-browse").click();
    menu.querySelectorAll(".model-provider").find(o => o.value === id).click();
  };
  const choose = id => menu.querySelectorAll(".model-option").find(o => o.value === id).click();
  assert.match(section.textContent, /Loading models from Codex…/);
  assert.equal(field.getAttribute("aria-busy"), "true");
  assert.equal(run.disabled, true, "wait for the saved model instead of silently substituting the CLI default");
  assert.equal(claudeCalls, 0);
  browse("claude");
  assert.equal(claudeCalls, 1);
  assert.equal(run.disabled, true, "browsing a provider does not select it");
  finishClaude(jsonResponse({error:"catalog offline"},503));
  await flush();
  assert.match(menu.querySelector(".model-status").textContent, /Couldn’t load the model list/);
  finishCodex(jsonResponse([{id:"codex-only",name:"Codex model"}]));
  await flush();
  assert.match(section.querySelector(".model-feedback").textContent, /previous-custom-id.*isn’t listed/);
  assert.equal(run.disabled, true);
  assert.deepEqual(menu.querySelectorAll(".model-option").map(o => o.value), [""], "a late reply cannot replace the catalog being browsed");
  choose("");
  assert.equal(run.disabled, false);
  assert.equal(field.querySelector(".model-name").textContent, "Provider default");
  run.click();
  await flush();
  section.querySelector(".model-feedback button").click();
  await flush();
  assert.equal(field.value, "", "a successful retry keeps an explicitly selected CLI default");
  browse("claude");
  assert.deepEqual(menu.querySelectorAll(".model-option").map(o => o.value), ["default", "suggested"]);
  choose("suggested");
  run.click();
  await flush();
  browse("codex");
  choose("codex-only");
  run.click();
  await flush();
  assert.equal(stored.get("vendorseal.ai.model.codex.cli"), "codex-only");
  assert.equal(stored.get("vendorseal.ai.model.claude.cli"), "suggested");
  browse("claude");
  choose("default");
  run.click();
  await flush();
  assert.deepEqual(submissions.map(s => [s.provider, s.model]), [["claude", undefined], ["claude", "suggested"], ["codex", "codex-only"], ["claude", "default"]]);
  assert.equal(claudeCalls, 2);
  assert.equal(codexCalls, 1);
});

test("Findings badge counts open notes plus vulnerabilities and highlights open red flags", async () => {
  const name = baseReview.files[0].module;
  const flagged = {id: "rf", file: 0, patchID: "diff", version: "v1", tool: "codex", redFlag: true, start: 1, end: 1, comment: "Suspicious call"};
  const resolved = {id: "done", file: 0, patchID: "diff", version: "v1", start: 2, end: 2, comment: "Already checked", resolved: true};
  const notes = [flagged, resolved];
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, capabilities: false, vulnerabilities: true});
    if (url === "api/vulnerabilities") return jsonResponse({findings: [{id: "GO-2026-0001", level: "called"}]});
    if (url === "api/notes?summary=1" || (url === "api/notes" && !opts?.method)) {
      const open = notes.filter(n => !n.resolved).length;
      const redFlags = flagged.resolved ? {} : {[name]: 1};
      return jsonResponse({count: notes.length, open, notes, redFlags, vulnerabilities: 1});
    }
    if (url === "api/notes" && opts?.method === "POST") {
      const req = JSON.parse(opts.body);
      flagged.resolved = req.action === "resolve";
      flagged.version += "-next";
      return jsonResponse(flagged);
    }
    throw new Error("unexpected fetch: " + url);
  });
  await flush();
  const badge = doc.getElementById("findings-count");
  const tab = doc.getElementById("findings-tab");
  assert.equal(badge.textContent, "2"); // 1 open note + 1 vulnerability; resolved note excluded
  assert.equal(badge.classList.contains("has-red-flags"), true);
  assert.match(tab.title, /1 open review note \(1 red flag\) · 1 known vulnerability/);
  doc.getElementById("notes-content").querySelector(".resolve-note").click();
  await flush();
  assert.equal(badge.textContent, "1");
  assert.equal(badge.classList.contains("has-red-flags"), false);
  assert.match(tab.title, /0 open review notes · 1 known vulnerability/);
});

test("missing scanners offer copyable commands and reload discovers newly installed tools", async () => {
  let finishReload, installed = false, copied, selected;
  const {doc, sandbox} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, capabilities: installed, vulnerabilities: installed});
    if (isNotesRead(url, opts)) return jsonResponse({count: 0, notes: []});
    if (url.startsWith("api/ai-models?")) return jsonResponse([]);
    if (url === "api/reload" && opts.method === "POST") return new Promise(resolve => { finishReload = resolve; });
    if (url === "api/vulnerabilities" && installed) return jsonResponse({findings: []});
    throw new Error("unexpected fetch: " + url);
  }, undefined, "/example.org/app/modules");
  await flush();
  const view = doc.getElementById("view");
  const setup = view.querySelector(".scanner-setup");
  const toggle = setup.querySelector(".scanner-toggle");
  const panel = doc.getElementById(toggle.getAttribute("aria-controls"));
  assert.match(setup.textContent, /2 optional scans unavailable/);
  assert.equal(toggle.textContent, "Set up scanners");
  assert.equal(panel.hidden, true);
  assert.ok(view.querySelector(".module-table"));
  toggle.click();
  assert.equal(panel.hidden, false);
  assert.equal(toggle.getAttribute("aria-expanded"), "true");
  const commands = ["go install github.com/google/capslock/cmd/capslock@latest", "go install golang.org/x/vuln/cmd/govulncheck@latest"];
  const rows = panel.querySelectorAll(".scanner-install");
  assert.equal(rows.length, 2);
  sandbox.navigator = {clipboard: {writeText: async text => { copied = text; }}};
  const liveStatus = setup.querySelector('.sr-only[role="status"]');
  for (const [i, row] of rows.entries()) {
    assert.equal(row.querySelector("code").textContent, commands[i]);
    const copy = row.querySelector("button");
    copy.focus();
    copy.click();
    await flush();
    assert.equal(copied, commands[i]);
    assert.equal(copy.textContent, "Copied");
    assert.equal(copy.getAttribute("aria-live"), null);
    assert.equal(doc.activeElement, copy);
    assert.match(liveStatus.textContent, /command copied/);
  }
  // Clicking the same Copy button again clears and re-announces asynchronously,
  // and the reset timeout clears the live status without clobbering newer text.
  const origSetTimeout = sandbox.setTimeout, origClearTimeout = sandbox.clearTimeout;
  const timers = new Map();
  let nextTimer = 1;
  sandbox.setTimeout = (fn, ms) => { const id = nextTimer++; timers.set(id, {fn, ms}); return id; };
  sandbox.clearTimeout = id => timers.delete(id);
  const repeatCopy = rows[1].querySelector("button");
  repeatCopy.click();
  await flush();
  assert.equal(liveStatus.textContent, "");
  const announceTimer = [...timers.values()].find(t => t.ms === 0);
  assert.ok(announceTimer);
  announceTimer.fn();
  assert.equal(liveStatus.textContent, "govulncheck command copied.");
  const resetTimer = [...timers.values()].find(t => t.ms === 2200);
  assert.ok(resetTimer);
  resetTimer.fn();
  assert.equal(repeatCopy.textContent, "Copy");
  assert.equal(liveStatus.textContent, "");
  sandbox.setTimeout = origSetTimeout;
  sandbox.clearTimeout = origClearTimeout;
  sandbox.navigator.clipboard.writeText = async () => { throw new Error("clipboard denied"); };
  sandbox.window.getSelection = () => ({selectAllChildren(node) { selected = node; }});
  const retry = rows[0].querySelector("button");
  retry.focus();
  retry.click();
  await flush();
  assert.equal(selected, rows[0].querySelector("code"));
  assert.equal(retry.textContent, "Selected");
  assert.equal(retry.classList.contains("copied"), false);
  assert.equal(doc.activeElement, retry);
  assert.equal(liveStatus.textContent, "Command selected. Copy it manually.");
  setup.dispatchEvent({type: "keydown", key: "Escape", stopPropagation() {}});
  assert.equal(panel.hidden, true);
  assert.equal(doc.activeElement, toggle);
  toggle.click();
  const reload = doc.getElementById("scanner-reload");
  reload.click();
  await flush();
  assert.equal(reload.disabled, true);
  // Navigating while reload is still in flight keeps the newly rendered scanner-reload disabled.
  doc.getElementById("findings-tab").click();
  await flush();
  const findingsReload = doc.getElementById("scanner-reload");
  assert.equal(findingsReload.disabled, true);
  doc.getElementById("modules-tab").click();
  await flush();
  installed = true;
  finishReload(jsonResponse({ok: true}));
  await flush();
  assert.equal(view.querySelector(".scanner-setup"), null);
  assert.ok(view.querySelector(".module-table"));
});

test("scanner setup follows the view and omits explicitly skipped tools", async () => {
  for (const [skipCaps, skipVuln] of [[false, false], [true, false], [false, true], [true, true]]) {
    const {doc} = createHarness(async (url, opts) => {
      if (url === "api/review") return jsonResponse({...baseReview, capabilities: false,
        capabilitiesSkipped: skipCaps, vulnerabilitiesSkipped: skipVuln});
      if (isNotesRead(url, opts)) return jsonResponse({count: 0, notes: []});
      if (url.startsWith("api/ai-models?")) return jsonResponse([]);
      throw new Error("unexpected fetch: " + url);
    }, undefined, "/example.org/app/modules");
    await flush();
    const view = doc.getElementById("view");
    const tools = () => [...view.querySelectorAll(".scanner-caption strong")].map(el => el.textContent);
    const expected = [!skipCaps && "Capslock", !skipVuln && "govulncheck"].filter(Boolean);
    assert.deepEqual(tools(), expected);
    view.querySelector(".module-table tbody a").click();
    await flush();
    assert.deepEqual(tools(), expected);
    doc.getElementById("findings-tab").click();
    await flush();
    assert.deepEqual(tools(), skipVuln ? [] : ["govulncheck"]);
    assert.equal(view.textContent.includes("Known vulnerabilities not checked"), !skipVuln);
    assert.equal(doc.getElementById("findings-tab").title.includes("Known vulnerabilities not checked"), !skipVuln);
    assert.ok(doc.getElementById("notes-content"));
  }
});

test("an installed govulncheck with a database error offers retry without setup", async () => {
  let attempts = 0;
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, capabilities: false, vulnerabilities: true});
    if (isNotesRead(url, opts)) return jsonResponse({count: 0, notes: []});
    if (url === "api/vulnerabilities") {
      if (++attempts === 1) return jsonResponse({error: "database unreachable"}, 500);
      return jsonResponse({findings: []});
    }
    throw new Error("unexpected fetch: " + url);
  });
  await flush();
  const panel = doc.getElementById("known-vulnerabilities");
  assert.match(panel.textContent, /database unreachable/);
  assert.equal(doc.querySelector(".scanner-setup"), null);
  panel.querySelector("button").click();
  await flush();
  assert.equal(attempts, 2);
  assert.match(panel.textContent, /No known vulnerabilities/);
});

test("background govulncheck updates the Findings badge from Modules and skipped Capslock explains why", async () => {
  const dep = baseReview.files[0].module;
  let finishVuln, vulnRequests = 0;
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, capabilities: false, capabilitiesSkipped: true, vulnerabilities: true});
    if (isNotesRead(url, opts)) return jsonResponse({count: 0, open: 0, notes: []});
    if (url.startsWith("api/ai-models?")) return jsonResponse([]);
    if (url === "api/vulnerabilities") {
      vulnRequests++;
      assert.equal(opts?.method || "GET", "GET");
      return new Promise(resolve => { finishVuln = resolve; });
    }
    throw new Error("unexpected fetch: " + url);
  }, undefined, "/example.org/app/modules");
  await flush();
  assert.equal(doc.getElementById("findings-count").textContent, "0");
  finishVuln(jsonResponse({findings: [{id: "GO-2026-9999", module: dep, level: "called"}]}));
  await flush();
  assert.equal(doc.getElementById("findings-count").textContent, "1");
  doc.getElementById("findings-tab").click();
  await flush();
  assert.equal(vulnRequests, 1, "Findings reuses the completed background vulnerability report");
  assert.equal(doc.getElementById("known-vulnerabilities").querySelector(".vuln-count").textContent, "1");
  doc.getElementById("modules-tab").click();
  await flush();
  doc.getElementById("view").querySelector(".module-table tbody a").click();
  await flush();
  assert.match(doc.getElementById("view").textContent, /Capability analysis was skipped with -skip=capslock/);
  assert.equal(doc.querySelector(".scanner-setup"), null);
});

test("reload button refreshes the snapshot in-place, protects drafts, and surfaces errors", async () => {
  const dep = baseReview.files[0].module;
  const firstFiles = [
    {id: 0, module: dep, path: dep + "/removed.go", status: "A"},
    {id: 1, module: dep, path: dep + "/file.go", status: "M", oldVersion: "v1.0.0", newVersion: "v1.1.0"}
  ];
  const secondFiles = [
    {id: 0, module: dep, path: dep + "/file.go", status: "M", oldVersion: "v1.0.0", newVersion: "v1.2.0"},
    {id: 1, module: dep, path: dep + "/added.go", status: "A", newVersion: "v1.2.0"}
  ];
  let rev = 1, reloads = 0, failReload = false;
  const {doc, sandbox} = createHarness(async (url, opts) => {
    if (url === "api/reload") {
      assert.equal(opts.method, "POST");
      reloads++;
      if (failReload) return jsonResponse({error: "cancel the running AI review before reloading"}, 409);
      rev = 2;
      return jsonResponse({ok: true, revision: rev}, 200, {"X-Vendorseal-Revision": String(rev)});
    }
    if (url === "api/review") {
      return jsonResponse({...baseReview, capabilities: false, files: rev === 1 ? firstFiles : secondFiles}, 200, {"X-Vendorseal-Revision": String(rev)});
    }
    if (isNotesRead(url, opts)) return jsonResponse({count: 0, open: 0, notes: []}, 200, {"X-Vendorseal-Revision": String(rev)});
    if (url === "api/file?id=1" && rev === 1) {
      return jsonResponse({patchID: "p1", source: ["const V = 1"], rows: [{new: 1, text: "+const V = 1"}], notes: []}, 200, {"X-Vendorseal-Revision": "1"});
    }
    if (url === "api/file?id=0" && rev === 2) {
      return jsonResponse({patchID: "p2", source: ["const V = 2"], rows: [{new: 1, text: "+const V = 2"}], notes: []}, 200, {"X-Vendorseal-Revision": "2"});
    }
    throw new Error("unexpected fetch: " + url);
  }, undefined, "/example.org/app/vendor/" + dep + "/file.go?view=diff");
  await flush();
  assert.match(doc.getElementById("view").textContent, /\+const V = 1/);
  const historyBefore = sandbox.history.length;

  // An unsaved draft prompts for confirmation before reloading.
  doc.getElementById("view").querySelector(".codegrid").dispatchEvent({type: "click", target: doc.getElementById("line-working-1"), detail: 1});
  await flush();
  const comment = doc.getElementById("note-comment");
  comment.value = "unsaved note";
  comment.dispatchEvent({type: "input"});
  doc.getElementById("reload-button").click();
  await flush();
  assert.equal(doc.getElementById("discard-draft").open, true);
  doc.getElementById("keep-editing").click();
  await flush();
  assert.equal(reloads, 0);
  assert.equal(doc.getElementById("note-comment").value, "unsaved note");

  // Confirming discard triggers reload; a 409 error warns without losing the view.
  failReload = true;
  doc.getElementById("reload-button").click();
  await flush();
  doc.getElementById("confirm-discard").click();
  await flush();
  assert.equal(reloads, 1);
  assert.match(doc.getElementById("warning").textContent, /cancel the running AI review/i);
  assert.match(doc.getElementById("view").textContent, /\+const V = 1/);

  // Successful reload re-fetches the catalog, stays on file.go under its new ID, and keeps history length stable.
  failReload = false;
  doc.getElementById("reload-button").click();
  await flush();
  assert.equal(reloads, 2);
  assert.equal(doc.getElementById("warning").hidden, true);
  assert.match(doc.getElementById("view").textContent, /\+const V = 2/);
  assert.ok(doc.getElementById("file-1"), "newly added file appears in sidebar");
  assert.equal(sandbox.history.length, historyBefore);
});

test("stale 409 file error offers Reload comparison and another tab's revision header auto-syncs", async () => {
  const dep = baseReview.files[0].module;
  let rev = 1, stale = true;
  const {doc, sandbox} = createHarness(async (url, opts) => {
    if (url === "api/reload") {
      rev = 2;
      stale = false;
      return jsonResponse({ok: true, revision: rev}, 200, {"X-Vendorseal-Revision": String(rev)});
    }
    if (url === "api/review") return jsonResponse({...baseReview, capabilities: false}, 200, {"X-Vendorseal-Revision": String(rev)});
    if (isNotesRead(url, opts)) return jsonResponse({count: 0, open: 0, notes: []}, 200, {"X-Vendorseal-Revision": String(rev)});
    if (url === "api/file?id=0") {
      if (stale) return jsonResponse({error: "changed since opening the review; reload to refresh"}, 409, {"X-Vendorseal-Revision": "1"});
      return jsonResponse({patchID: "p" + rev, source: ["v" + rev], rows: [{new: 1, text: "+v" + rev}], notes: []}, 200, {"X-Vendorseal-Revision": String(rev)});
    }
    throw new Error("unexpected fetch: " + url);
  }, undefined, "/example.org/app/vendor/" + baseReview.files[0].path + "?view=diff");
  await flush();
  const reloadAction = doc.getElementById("view").querySelector("button");
  assert.equal(reloadAction.textContent, "Reload comparison");
  reloadAction.click();
  await flush();
  assert.match(doc.getElementById("view").textContent, /\+v2/);

  // Simulate another tab reloading the server to revision 3.
  rev = 3;
  await sandbox.fetchNotes(true);
  await flush();
  assert.match(doc.getElementById("view").textContent, /\+v3/);
});

test("sidebar, scanners, and Agents display revision range commits with full hashes on hover", async () => {
  const baseCommit = "a82dc71999999999999999999999999999999999";
  const targetCommit = "f4b912e888888888888888888888888888888888";

  // 1. Pull request merge-base range (A...B)
  const prReview = {
    ...baseReview,
    range: "main...feature/oauth",
    base: "main",
    target: "feature/oauth",
    mergeBase: true,
    baseCommit,
    targetCommit,
    workingSource: "Checked-in files",
    capabilities: true,
    vulnerabilities: true
  };
  const runJob = {
    id: "913bf04c-7332-4158-a7f3-a40e3da83c0a",
    scope: "all",
    provider: "codex",
    model: "gpt-test",
    state: "complete",
    done: true,
    total: 1,
    reviewed: 1,
    moduleCount: 1,
    analysisTarget: "linux/amd64",
    mixedTargets: true,
    auth: "API key",
    mixedAuth: true,
    started: "2026-12-20T10:00:00Z",
    ended: "2026-12-20T10:01:00Z",
    comparison: {
      range: "main...feature/oauth",
      base: "main",
      target: "feature/oauth",
      mergeBase: true,
      baseCommit,
      targetCommit
    }
  };
  const pr = createHarness(async url => {
    if (url === "api/review") return jsonResponse(prReview);
    if (isNotesRead(url)) return jsonResponse({count: 0, open: 0, notes: []});
    if (url === "api/vulnerabilities") return jsonResponse({platform: "darwin/arm64", findings: []});
    if (url === "api/file?id=0") return jsonResponse({patchID: "p1", capabilityPackage: "example.org/dep", source: ["package dep"], rows: [{new: 1, text: "+package dep"}], notes: []});
    if (url === "api/capabilities?id=0&phase=working") return jsonResponse({platform: "darwin/arm64", capabilities: []});
    if (url === "api/ai-runs") return jsonResponse([runJob]);
    if (url.startsWith("api/ai-runs?id=")) return jsonResponse({job: runJob, modules: [], events: []});
    throw new Error("unexpected fetch: " + url);
  }, undefined, "/example.org/app/findings");
  await flush();

  const comp = pr.doc.getElementById("comparison");
  assert.equal(comp.querySelector(".comparison-refs").textContent, "main...feature/oauth");
  assert.equal(comp.querySelector(".comparison-commits").textContent, "Merge base a82dc71 → f4b912e");
  const commitCodes = comp.querySelectorAll(".comparison-commits code");
  assert.equal(commitCodes[0].title, baseCommit);
  assert.equal(commitCodes[1].title, targetCommit);
  assert.equal(pr.doc.getElementById("reload-button").title, "Reload comparison from Git references");
  // Findings govulncheck header names the target ref rather than Working tree.
  assert.match(pr.doc.getElementById("view").textContent, /govulncheck · feature\/oauth/);

  // The range stays in the sidebar without repeating in the file header.
  pr.doc.getElementById("file-0").click();
  await flush();
  assert.equal(comp.querySelector(".comparison-refs").textContent, "main...feature/oauth");
  assert.equal(pr.doc.querySelector("#file-capabilities .scan-scope"), null);

  // Agents view renders the persisted run comparison commits with full hashes on hover.
  pr.doc.getElementById("agents-tab").click();
  await flush();
  assert.match(pr.doc.getElementById("view").textContent, /Mixed targets \(latest linux\/amd64\)/);
  assert.match(pr.doc.getElementById("view").textContent, /Mixed authentication \(latest via API key\)/);
  const runComp = pr.doc.getElementById("view").querySelector(".run-comparison");
  assert.equal(runComp.hidden, false);
  assert.equal(runComp.textContent, "Comparing main...feature/oauth (merge base a82dc71 → f4b912e)");
  const runCodes = runComp.querySelectorAll("code");
  assert.equal(runCodes[2].title, baseCommit);
  assert.equal(runCodes[3].title, targetCommit);

  // 2. Direct range (A..B)
  const direct = createHarness(async url => {
    if (url === "api/review") {
      return jsonResponse({
        ...baseReview,
        range: "main..feature/oauth",
        base: "main",
        target: "feature/oauth",
        baseCommit,
        targetCommit
      });
    }
    if (isNotesRead(url)) return jsonResponse({count: 0, open: 0, notes: []});
    throw new Error("unexpected fetch: " + url);
  }, undefined, "/example.org/app/findings");
  await flush();
  const directComp = direct.doc.getElementById("comparison");
  assert.equal(directComp.querySelector(".comparison-refs").textContent, "main → feature/oauth");
  assert.equal(directComp.querySelector(".comparison-commits").textContent, "a82dc71 → f4b912e");
  assert.equal(directComp.querySelectorAll(".comparison-commits code")[0].title, baseCommit);

  // 3. Working-tree mode preserves existing wording and hover hash on #base.
  const wt = createHarness(async url => {
    if (url === "api/review") return jsonResponse({...baseReview, base: "main", baseCommit});
    if (isNotesRead(url)) return jsonResponse({count: 0, open: 0, notes: []});
    throw new Error("unexpected fetch: " + url);
  }, undefined, "/example.org/app/findings");
  await flush();
  assert.equal(wt.doc.getElementById("comparison").textContent, "Comparing the working tree with main");
  assert.equal(wt.doc.getElementById("comparison").querySelector("#base").title, baseCommit);
  assert.equal(wt.doc.getElementById("reload-button").title, "Reload comparison from disk");
});

test("Export review keeps coverage visible when details are hidden and refreshes only pending scans", async () => {
  const calls = [];
  const initialScans = {
    govulncheck:"failed", capslock:"comparing", scanning:true,
    coverage:[
      [{text:"govulncheck failed"}],
      [{text:"Capslock still comparing against the base"}],
      [{text:"Analysis platform — linux/amd64, cgo disabled"}]
    ],
    coverageMarkdown:"- govulncheck failed\n- Capslock still comparing against the base\n- Analysis platform — linux/amd64, cgo disabled",
    choices:[
      {key:"vulns", label:"Known vulnerabilities", disabled:true, attention:true, count:"Failed"},
      {key:"caps", label:"Gained capabilities", disabled:false, count:"Comparing…"}
    ],
    sections:[]
  };
  const completedScans = {
    govulncheck:"failed", capslock:"complete", scanning:false,
    coverage:[
      [{text:"govulncheck failed"}],
      [{text:"Capslock completed · 1 module gained capabilities"}],
      [{text:"Analysis platform — linux/amd64, cgo disabled"}]
    ],
    coverageMarkdown:"- govulncheck failed\n- Capslock completed · 1 module gained capabilities\n- Analysis platform — linux/amd64, cgo disabled",
    choices:[
      {key:"vulns", label:"Known vulnerabilities", disabled:true, attention:true, count:"Failed"},
      {key:"caps", label:"Gained capabilities", disabled:false, count:"1 module"}
    ],
    sections:[{
      id:"caps", key:"caps", title:"Gained capabilities", count:1,
      columns:["Module", "Capabilities"], codeCols:[0], rows:[["example.org/dep", "NETWORK"]],
      markdown:"### Gained capabilities (1)\n\n| Module | Capabilities |\n| --- | --- |\n| `example.org/dep` | NETWORK |"
    }]
  };
  const data = {
    module:"example.org/dep",
    comparison:[
      {text:"Compared "}, {text:"main...feature", code:true}, {text:" (merge base "},
      {text:"1234567", code:true}, {text:" → "}, {text:"8765432", code:true},
      {text:") · Module "}, {text:"example.org/dep", code:true}
    ],
    comparisonMarkdown:"Compared `main...feature` (merge base `1234567` → `8765432`) · Module `example.org/dep`",
    coverage:[
      [{text:"2 of 3 changed files marked reviewed"}],
      [{text:"1 of 1 changed module fully analyzed by AI"}],
      [{text:"2 open review notes, including "}, {text:"1 red flag", strong:true}]
    ],
    coverageMarkdown:"- 2 of 3 changed files marked reviewed\n- 1 of 1 changed module fully analyzed by AI\n- 2 open review notes, including **1 red flag**",
    choices:[
      {key:"open", label:"Open notes", attention:true, count:"2 (1 red flag)"},
      initialScans.choices[0],
      initialScans.choices[1],
      {key:"changes", label:"Dependency changes", count:"1 module"},
      {key:"resolved", label:"Resolved notes", count:"1"}
    ],
    sections:[
      {
        id:"redFlags", key:"open", title:"Red flags", count:1,
        notes:[{location:"dep/a.go:old 3 → new 5", author:"Codex fixture", text:"Investigate"}],
        markdown:"### Red flags (1)\n\n`dep/a.go:old 3 → new 5` · Codex fixture\n\n> Investigate"
      },
      {
        id:"openNotes", key:"open", title:"Open review notes", count:1,
        notes:[{location:"dep/b.go:4", author:"Human", text:"One more"}],
        markdown:"### Open review notes (1)\n\n`dep/b.go:4` · Human\n\n> One more"
      },
      {
        id:"changes", key:"changes", title:"Dependency changes", count:1,
        columns:["Module", "Version", "Reviewed"], codeCols:[0], rows:[["example.org/dep", "v1 → v2", "2/3"]],
        markdown:"### Dependency changes (1)\n\n| Module | Version | Reviewed |\n| --- | --- | --- |\n| `example.org/dep` | v1 → v2 | 2/3 |"
      },
      {
        id:"resolved", key:"resolved", title:"Resolved notes", count:1, collapse:true,
        notes:[{location:"dep/c.go:5", author:"Human", text:"Already handled"}],
        markdown:"<details>\n<summary>Resolved notes (1)</summary>\n\n`dep/c.go:5` · Human\n\n> Already handled\n\n</details>"
      }
    ],
    scans:initialScans
  };
  const {doc, sandbox} = createHarness(async url => {
    if (url === "api/review") return jsonResponse({...baseReview, base:"main", target:"feature", mergeBase:true, baseCommit:"12345678", targetCommit:"87654321"});
    if (isNotesRead(url)) return jsonResponse({notes:[], count:0});
    if (url === "api/ai-runs") return jsonResponse([]);
    calls.push(url);
    if (url === "api/summary") return jsonResponse(data);
    if (url === "api/summary?scans=1") return jsonResponse(completedScans);
    throw new Error(url);
  });
  await flush();
  const get = id => doc.getElementById(id);
  assert.deepEqual(calls, []);
  let refresh;
  sandbox.setTimeout = fn => { refresh = fn; };
  doc.querySelector(".export-trigger").click();
  await flush();
  const raw = () => get("export-markdown").textContent;
  assert.ok(get("export-dialog").open);
  assert.equal(get("export-toggle").disabled, false);
  assert.match(get("export-open").parentNode.textContent, /^Open notes/);
  assert.equal(get("export-open-count").textContent, "2 (1 red flag)");
  assert.equal(get("export-vulns").disabled, true);
  assert.equal(get("export-vulns").checked, false);
  assert.equal(get("export-caps").disabled, false);
  assert.equal(get("copy-md").disabled, false);
  assert.equal(get("export-rendered").hidden, false);
  assert.equal(get("export-markdown").hidden, true);
  assert.match(raw(), /Compared `main\.\.\.feature` \(merge base `1234567` → `8765432`\) · Module `example\.org\/dep`/);
  assert.match(get("export-rendered").textContent, /Compared main\.\.\.feature \(merge base 1234567 → 8765432\) · Module example\.org\/dep/);
  assert.match(raw(), /2 of 3 changed files marked reviewed/);
  assert.match(raw(), /1 of 1 changed module fully analyzed by AI/);
  assert.match(raw(), /govulncheck failed/);
  assert.match(raw(), /Capslock still comparing/);
  assert.match(raw(), /old 3 → new 5.*Codex fixture/);
  assert.equal(raw().match(/Investigate/g).length, 1);
  assert.doesNotMatch(raw(), /Already handled/);
  const toggle = id => {
    const field = get("export-" + id);
    field.checked = !field.checked;
    field.onchange();
  };
  toggle("open");
  toggle("resolved");
  await refresh();
  assert.deepEqual(calls, ["api/summary", "api/summary?scans=1"]);
  assert.equal(get("export-status").textContent, "Preview updated with latest scan results.");
  assert.match(raw(), /2 open review notes, including \*\*1 red flag\*\*/);
  assert.doesNotMatch(raw(), /Investigate|One more/);
  assert.match(raw(), /Already handled/);
  assert.match(raw(), /<summary>Resolved notes \(1\)<\/summary>/);
  assert.match(raw(), /\| `example\.org\/dep` \| NETWORK \|/);
  assert.match(get("export-rendered").textContent, /NETWORK/);
  assert.equal(get("export-open").checked, false);
  sandbox.navigator = {clipboard:{writeText: async text => { assert.equal(text, raw()); }}};
  await get("copy-md").onclick();
  assert.equal(get("export-status").textContent, "Markdown copied.");
  get("export-dialog").close();
  get("export-dialog").onclose();
});

test("export disables empty sections and keeps pending scan choices through completion", async () => {
  const pendingScans = {
    govulncheck:"running", capslock:"comparing", scanning:true,
    coverage:[[{text:"govulncheck still running"}], [{text:"Capslock still comparing against the base"}]],
    coverageMarkdown:"- govulncheck still running\n- Capslock still comparing against the base",
    choices:[
      {key:"vulns", label:"Known vulnerabilities", disabled:false, count:"Scanning…"},
      {key:"caps", label:"Gained capabilities", disabled:false, count:"Comparing…"}
    ],
    sections:[]
  };
  const doneScans = {
    govulncheck:"complete", capslock:"complete", scanning:false,
    coverage:[[{text:"govulncheck completed with 1 vulnerability involving called symbols"}], [{text:"Capslock completed · no gained capabilities"}]],
    coverageMarkdown:"- govulncheck completed with 1 vulnerability involving called symbols\n- Capslock completed · no gained capabilities",
    choices:[
      {key:"vulns", label:"Known vulnerabilities", disabled:false, attention:true, count:"1"},
      {key:"caps", label:"Gained capabilities", disabled:true, count:"0 modules"}
    ],
    sections:[{
      id:"vulns", key:"vulns", title:"Known vulnerabilities", count:1,
      columns:["ID", "Reachability", "Dependency", "Fixed in", "Summary"], codeCols:[0, 2, 3],
      rows:[["GO-TEST", "called", "example.org/dep@v1.0.0", "—", "Example <img>"]],
      markdown:"### Known vulnerabilities (1)\n\n| ID | Reachability | Dependency | Fixed in | Summary |\n| --- | --- | --- | --- | --- |\n| `GO-TEST` | called | `example.org/dep@v1.0.0` | — | Example &lt;img&gt; |"
    }]
  };
  const summary = {
    comparison:[{text:"Working tree compared with "}, {text:"HEAD", code:true}],
    comparisonMarkdown:"Working tree compared with `HEAD`",
    coverage:[[{text:"No dependency files changed"}]],
    coverageMarkdown:"- No dependency files changed",
    choices:[
      {key:"open", label:"Open notes", disabled:true, count:"0"},
      pendingScans.choices[0],
      pendingScans.choices[1],
      {key:"changes", label:"Dependency changes", disabled:true, count:"0 modules"},
      {key:"resolved", label:"Resolved notes", disabled:true, count:"0"}
    ],
    sections:[],
    scans:pendingScans
  };
  const {doc, sandbox} = createHarness(async url => {
    if (url === "api/review") return jsonResponse(baseReview);
    if (url === "api/summary") return jsonResponse(summary);
    if (url === "api/summary?scans=1") return jsonResponse(doneScans);
    if (url === "api/ai-runs") return jsonResponse([]);
    if (isNotesRead(url)) return jsonResponse({notes:[], count:0});
    throw new Error(url);
  });
  await flush();
  let refresh;
  sandbox.setTimeout = fn => { refresh = fn; };
  doc.querySelector(".export-trigger").click();
  await flush();
  const get = key => doc.getElementById("export-" + key);
  for (const key of ["open", "changes", "resolved"]) {
    assert.ok(get(key).disabled);
    assert.equal(get(key).checked, false);
  }
  assert.ok(get("vulns").autofocus);
  assert.equal(get("vulns").disabled, false);
  assert.equal(get("caps").disabled, false);
  get("vulns").checked = false;
  get("vulns").onchange();
  await refresh();
  assert.ok(get("caps").disabled);
  assert.equal(get("caps").checked, false);
  assert.equal(get("vulns").disabled, false);
  assert.equal(get("vulns").checked, false);
  assert.match(get("markdown").textContent, /1 vulnerability involving called symbols/);
  assert.doesNotMatch(get("markdown").textContent, /GO-TEST/);
  // Re-enabling vulns renders safe textContent DOM (no injected <img>) and <wbr> before @.
  get("vulns").checked = true;
  get("vulns").onchange();
  assert.equal(get("rendered").querySelectorAll("img").length, 0);
  assert.equal(get("rendered").querySelectorAll("wbr").length, 1);
  assert.match(get("markdown").textContent, /GO-TEST/);
});

test("export renders collapsed and expanded sections safely without parsing HTML", async () => {
  const {doc, sandbox} = createHarness(async url => url === "api/review" ? jsonResponse(baseReview) : jsonResponse({notes:[], count:0}));
  await flush();
  const report = sandbox.exportReport({
    comparison:[{text:"Working tree compared with "}, {text:"HEAD", code:true}],
    comparisonMarkdown:"Working tree compared with `HEAD`",
    coverage:[[{text:"1 open review note"}]],
    coverageMarkdown:"- 1 open review note",
    sections:[
      {
        id:"redFlags", key:"open", title:"Red flags", count:1,
        notes:[{location:"dep/a.go:1", author:"Human", text:"Check <img src=x>"}],
        markdown:"### Red flags (1)\n\n`dep/a.go:1` · Human\n\n> Check &lt;img src=x&gt;"
      },
      {
        id:"changes", key:"changes", title:"Dependency changes", count:11, collapse:true,
        columns:["Module", "Version", "Reviewed"], codeCols:[0],
        rows:[["example.org/dep", "v1 → v2", "1/1"]],
        markdown:"<details>\n<summary>Dependency changes (11)</summary>\n\n| Module | Version | Reviewed |\n| --- | --- | --- |\n| `example.org/dep` | v1 → v2 | 1/1 |\n\n</details>"
      }
    ],
    scans:{coverage:[], coverageMarkdown:"", sections:[]}
  }, {open:true, changes:true});
  const box = doc.createElement("div");
  box.append(report.rendered);
  assert.deepEqual(box.querySelectorAll("h3").map(el => el.textContent), ["Review coverage", "Red flags (1)"]);
  assert.deepEqual(box.querySelectorAll("summary").map(el => el.textContent), ["Dependency changes (11)"]);
  assert.equal(box.querySelectorAll("details[open]").length, 0);
  assert.equal(box.querySelectorAll("img").length, 0);
  assert.match(report.markdown, /### Red flags \(1\)/);
  assert.match(report.markdown, /<summary>Dependency changes \(11\)<\/summary>/);
});

test("sidebar target switcher changes platform live, preserves scroll/filter, and rolls back on failure or draft cancel", async () => {
  const files = [baseReview.files[0], {...baseReview.files[1], status: "M", path: "example.org/dep/other.go"}];
  let active = "darwin/arm64";
  let revision = "1";
  let failSwitch = false;
  const targetPosts = [];
  const reviewFor = () => ({
    ...baseReview,
    files, capabilities: false,
    analysisTarget: active,
    hostTarget: "darwin/arm64",
    supportedTargets: ["darwin/arm64", "linux/amd64", "linux/arm64", "plan9/386"]
  });
  const headers = () => ({"X-Vendorseal-Revision": revision, "X-Vendorseal-Comparison": "1"});
  const {doc} = createHarness(async (url, options) => {
    if (url === "api/review") return jsonResponse(reviewFor(), 200, headers());
    if (url === "api/target") {
      assert.equal(options.method, "POST");
      const body = JSON.parse(options.body);
      targetPosts.push(body.target);
      if (failSwitch) return jsonResponse({error: "cancel the running AI review before changing the analysis target"}, 409, headers());
      active = body.target;
      revision = String(Number(revision) + 1);
      return jsonResponse({ok: true, revision: Number(revision), comparison: 1, target: active, warning: "Only this session."}, 200, headers());
    }
    if (url === "api/file?id=0") return jsonResponse({patchID: "p1", source: ["package dep"], rows: [{new: 1, text: "+package dep"}], notes: []}, 200, headers());
    if (isNotesRead(url)) return jsonResponse({notes: [], count: 0}, 200, headers());
    if (url === "api/ai-runs") return jsonResponse([], 200, headers());
    throw new Error(url);
  }, undefined, "/example.org/app/vendor/" + baseReview.files[0].path + "?view=diff");
  await flush();
  const wrap = doc.getElementById("analysis-target");
  const select = doc.getElementById("target-select");
  assert.equal(wrap.hidden, false);
  assert.equal(wrap.classList.contains("overridden"), false);
  assert.equal(select.value, "darwin/arm64");
  const labels = select.querySelectorAll("option").map(o => o.textContent);
  assert.deepEqual(labels, ["darwin/arm64 (host)", "linux/amd64", "linux/arm64", "plan9/386"]);
  const main = doc.getElementById("main");
  main.scrollTop = 320;
  doc.getElementById("filter").value = "other.go";
  doc.getElementById("filter").dispatchEvent({type: "input"});

  // Selecting a new target switches live without losing scroll or sidebar filter.
  select.value = "linux/amd64";
  select.dispatchEvent({type: "change"});
  await flush();
  assert.deepEqual(targetPosts, ["linux/amd64"]);
  assert.equal(select.value, "linux/amd64");
  assert.equal(wrap.classList.contains("overridden"), true);
  assert.equal(main.scrollTop, 320);
  assert.equal(doc.getElementById("filter").value, "other.go");
  assert.equal(doc.getElementById("target-warning").textContent, "Only this session.");
  assert.equal(doc.getElementById("target-warning").hidden, false);

  // Error from /api/target rolls back the select value and displays a warning.
  failSwitch = true;
  select.value = "plan9/386";
  select.dispatchEvent({type: "change"});
  await flush();
  assert.deepEqual(targetPosts, ["linux/amd64", "plan9/386"]);
  assert.equal(select.value, "linux/amd64");
  assert.equal(select.disabled, false);
  assert.equal(doc.getElementById("reload-button").disabled, false);
  assert.match(doc.getElementById("warning").textContent, /cancel the running AI review/);

  // Canceling with an unsaved draft aborts the switch and restores the select.
  failSwitch = false;
  doc.getElementById("view").querySelector(".codegrid").dispatchEvent({type: "click", target: doc.getElementById("line-working-1"), detail: 1});
  await flush();
  const comment = doc.getElementById("note-comment");
  comment.value = "unsaved note";
  comment.dispatchEvent({type: "input"});
  select.value = "darwin/arm64";
  select.dispatchEvent({type: "change"});
  await flush();
  assert.equal(doc.getElementById("discard-draft").open, true);
  doc.getElementById("keep-editing").click();
  await flush();
  assert.deepEqual(targetPosts, ["linux/amd64", "plan9/386"]);
  assert.equal(select.value, "linux/amd64");
});

test("cross-tab target switch defers during an active draft and syncs once canceled or saved", async () => {
  let active = "darwin/arm64";
  let revision = "1";
  const comparison = "1";
  let savedNotes = [];
  const headers = () => ({"X-Vendorseal-Revision": revision, "X-Vendorseal-Comparison": comparison});
  const reviewFor = () => ({
    ...baseReview,
    capabilities: false,
    analysisTarget: active,
    hostTarget: "darwin/arm64",
    supportedTargets: ["darwin/arm64", "linux/amd64", "windows/amd64"]
  });
  const {doc, sandbox} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse(reviewFor(), 200, headers());
    if (url === "api/file?id=0") {
      return jsonResponse({patchID: "p1", source: ["package dep"], rows: [{new: 1, text: "+package dep"}], notes: savedNotes}, 200, headers());
    }
    if (url === "api/notes" && opts?.method === "POST") {
      const note = {id: "n1", file: 0, start: 1, end: 1, comment: JSON.parse(opts.body).comment};
      savedNotes = [note];
      return jsonResponse({id: note.id, warning: ""}, 200, headers());
    }
    if (isNotesRead(url, opts)) return jsonResponse({notes: savedNotes, count: savedNotes.length, open: savedNotes.length}, 200, headers());
    throw new Error(url);
  }, undefined, "/example.org/app/vendor/" + baseReview.files[0].path + "?view=diff");
  await flush();
  assert.equal(doc.getElementById("target-select").value, "darwin/arm64");

  // Start drafting a note on line 1.
  doc.getElementById("view").querySelector(".codegrid").dispatchEvent({type: "click", target: doc.getElementById("line-working-1"), detail: 1});
  await flush();
  const comment = doc.getElementById("note-comment");
  comment.value = "work in progress";
  comment.dispatchEvent({type: "input"});

  // Another tab switches the analysis target to linux/amd64 (revision 2, same comparison).
  active = "linux/amd64";
  revision = "2";
  await sandbox.fetchNotes(true);
  await flush();
  assert.equal(doc.getElementById("target-select").value, "darwin/arm64", "sync waits for active draft");
  assert.equal(doc.getElementById("note-comment").value, "work in progress");
  assert.match(doc.getElementById("warning").textContent, /another tab/i);

  // Canceling and discarding the draft immediately syncs to linux/amd64.
  const cancelBtn = doc.getElementById("note-editor").querySelectorAll("button").find(b => b.textContent === "Cancel");
  cancelBtn.click();
  await flush();
  assert.equal(doc.getElementById("discard-draft").open, true);
  doc.getElementById("confirm-discard").click();
  await flush();
  assert.equal(doc.getElementById("target-select").value, "linux/amd64");
  assert.equal(doc.getElementById("warning").hidden, true);

  // Repeat with saving a note while another tab switches to windows/amd64 (revision 3).
  doc.getElementById("view").querySelector(".codegrid").dispatchEvent({type: "click", target: doc.getElementById("line-working-1"), detail: 1});
  await flush();
  const nextComment = doc.getElementById("note-comment");
  nextComment.value = "check platform branch";
  nextComment.dispatchEvent({type: "input"});
  active = "windows/amd64";
  revision = "3";
  await sandbox.fetchNotes(true);
  await flush();
  assert.equal(doc.getElementById("target-select").value, "linux/amd64");
  doc.getElementById("note-editor").dispatchEvent({type: "submit"});
  await flush();
  assert.equal(doc.getElementById("target-select").value, "windows/amd64");
  assert.equal(doc.getElementById("warning").hidden, true);
  assert.match(doc.getElementById("view").textContent, /check platform branch/);
});

async function targetFileHarness() {
  let revision = 1, active = "darwin/arm64";
  const files = structuredClone(baseReview.files), writes = [];
  const response = body => jsonResponse(body, 200, {
    "X-Vendorseal-Revision": String(revision), "X-Vendorseal-Comparison": "1"
  });
  let pause;
  const {doc, sandbox} = createHarness(async (url, opts) => {
    if (url === pause?.url) await pause.promise;
    if (url === "api/review") return response({
      ...baseReview, files, capabilities: false, analysisTarget: active,
      supportedTargets: ["darwin/arm64", "linux/amd64", "windows/amd64"]
    });
    if (url === "api/reviewed") {
      const body = JSON.parse(opts.body);
      writes.push(body);
      const saved = body.files ?? [body.file];
      for (const id of saved) files[id].reviewed = body.reviewed;
      return response({saved, reviewed: body.reviewed});
    }
    if (url === "api/target" || url === "api/reload") {
      if (url === "api/target") active = JSON.parse(opts.body).target;
      revision++;
      return response({target: active, revision, comparison: 1});
    }
    if (url === "api/file?id=0") return response({
      patchID: "p1", source: ["package dep"], rows: [{new: 1, text: "+package dep"}], notes: []
    });
    if (isNotesRead(url, opts)) return response({count: 0, notes: []});
    throw new Error(url);
  }, undefined, "/example.org/app/vendor/" + baseReview.files[0].path + "?view=diff");
  await flush();
  const get = id => doc.getElementById(id);
  return {
    get, writes, select: get("target-select"),
    pause(url) {
      let resume;
      const promise = new Promise(resolve => { resume = resolve; });
      pause = {url, promise};
      return resume;
    },
    async switchInOtherTab() {
      active = "linux/amd64";
      revision++;
      await sandbox.fetchNotes(true);
      await flush();
    },
    async clickLine() {
      get("view").querySelector(".codegrid").dispatchEvent({type: "click", target: get("line-working-1"), detail: 1});
      await flush();
    }
  };
}

test("target changes wait for pending file and module marks before reading progress", async () => {
  for (const bulk of [false, true]) {
    const {get, select, pause, switchInOtherTab, writes} = await targetFileHarness();
    const resume = pause("api/reviewed");
    if (bulk) {
      get("all").click();
      await flush();
      const master = get("review-module-" + baseReview.files[0].module);
      master.checked = true;
      master.dispatchEvent({type: "change"});
      await switchInOtherTab();
    } else {
      press(get("main"), "r");
      select.value = "linux/amd64";
      select.dispatchEvent({type: "change"});
      await flush();
    }
    assert.equal(select.disabled, true);
    resume();
    await flush();
    assert.deepEqual(writes, [bulk ? {files: [0, 1], reviewed: true} : {file: 0, reviewed: true}]);
    assert.equal(select.value, "linux/amd64");
    assert.equal(get("review-current").checked, true);
    assert.equal(get("review-scope").checked, true);
    assert.match(get("review-progress").textContent, bulk ? /2 of 2/ : /1 of 1/);
    press(get("main"), "r");
    await flush();
    assert.equal(get("review-current").checked, false);
  }
});

test("a refresh cancels bulk confirmation and blocks new marks until the catalog is ready", async () => {
  const {get, pause, writes, switchInOtherTab} = await targetFileHarness();
  const master = get("review-scope");
  master.checked = true;
  master.dispatchEvent({type: "change"});
  assert.equal(get("review-scope-dialog").open, true);
  const resume = pause("api/review");
  await switchInOtherTab();
  assert.equal(get("review-scope-dialog").open, false);
  for (const id of ["review-file-0", "review-module-" + baseReview.files[0].module]) {
    const input = get(id);
    input.checked = true;
    input.dispatchEvent({type: "change"});
    assert.equal(input.checked, false);
  }
  resume();
  await flush();
  assert.deepEqual(writes, []);
});

test("target changes and reloads block new drafts until the comparison is ready", async () => {
  for (const endpoint of ["api/target", "api/reload"]) {
    const {get, select, pause, clickLine} = await targetFileHarness();
    const resume = pause(endpoint);
    if (endpoint === "api/target") {
      select.value = "linux/amd64";
      select.dispatchEvent({type: "change"});
    } else get("reload-button").click();
    await flush();
    assert.equal(select.disabled, true);
    await clickLine();
    assert.ok(!get("note-editor"), "cannot open a draft during " + endpoint);
    assert.match(get("file-notice").textContent, /Review updating/);
    resume();
    await flush();
    assert.equal(select.disabled, false);
    await clickLine();
    assert.ok(get("note-editor"));
  }
});

test("cross-tab sync keeps the target selector locked through file loading", async () => {
  const {select, pause, switchInOtherTab} = await targetFileHarness();
  const resume = pause("api/file?id=0");
  await switchInOtherTab();
  assert.equal(select.disabled, true);
  assert.equal(select.value, "linux/amd64");
  select.value = "windows/amd64";
  select.dispatchEvent({type: "change"});
  resume();
  await flush();
  assert.equal(select.value, "linux/amd64");
  assert.equal(select.disabled, false);
});

test("discarding a draft via Full file applies the queued target and keeps the requested view", async () => {
  const {get, select, switchInOtherTab, clickLine} = await targetFileHarness();
  await clickLine();
  get("note-comment").value = "draft";
  get("note-comment").dispatchEvent({type: "input"});
  await switchInOtherTab();
  assert.equal(select.value, "darwin/arm64");
  get("view").querySelectorAll(".controls .switch button").find(b => b.textContent === "Full file").click();
  await flush();
  get("confirm-discard").click();
  await flush();
  assert.equal(select.value, "linux/amd64");
  assert.equal(get("view").querySelector('.controls .switch [aria-pressed="true"]').textContent, "Full file");
  assert.equal(get("warning").hidden, true);
});

test("target switch drops stale module line counts when another tab reloaded the comparison", async () => {
  let active = "darwin/arm64";
  let revision = "1";
  let comparison = "1";
  let addedLines = 10;
  let lineFetches = 0;
  const headers = () => ({"X-Vendorseal-Revision": revision, "X-Vendorseal-Comparison": comparison});
  const reviewFor = () => ({
    ...baseReview,
    capabilities: false,
    analysisTarget: active,
    hostTarget: "darwin/arm64",
    supportedTargets: ["darwin/arm64", "linux/amd64", "windows/amd64"]
  });
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse(reviewFor(), 200, headers());
    if (url === "api/ai-coverage") return jsonResponse({analyzed: []}, 200, headers());
    if (url === "api/ai-runs") return jsonResponse([], 200, headers());
    if (isNotesRead(url, opts)) return jsonResponse({notes: [], count: 0, open: 0}, 200, headers());
    if (url === "api/target") {
      const body = JSON.parse(opts.body);
      active = body.target;
      revision = String(Number(revision) + 1);
      return jsonResponse({ok: true, revision: Number(revision), comparison: Number(comparison), target: active}, 200, headers());
    }
    throw new Error(url);
  }, undefined, "/example.org/app/modules", undefined, () => {
    lineFetches++;
    return {"example.org/dep": {added: addedLines, deleted: 0}};
  });
  await flush();
  assert.equal(lineFetches, 1);
  assert.match(doc.getElementById("view").textContent, /\+10/);

  // Another tab reloads the comparison on the server (comparison 1 -> 2, +50 lines).
  comparison = "2";
  revision = "2";
  addedLines = 50;

  // Switching target in this tab sees comparison 2 != 1 and refetches line counts.
  const select = doc.getElementById("target-select");
  select.value = "linux/amd64";
  select.dispatchEvent({type: "change"});
  await flush();
  assert.equal(select.value, "linux/amd64");
  assert.equal(lineFetches, 2);
  assert.match(doc.getElementById("view").textContent, /\+50/);
  assert.doesNotMatch(doc.getElementById("view").textContent, /\+10/);

  // Switching target again on the same comparison (still 2) reuses cached line counts.
  select.value = "windows/amd64";
  select.dispatchEvent({type: "change"});
  await flush();
  assert.equal(select.value, "windows/amd64");
  assert.equal(lineFetches, 2);
  assert.match(doc.getElementById("view").textContent, /\+50/);
});

test("discarding a draft to edit another note flushes a queued cross-tab update", async () => {
  let active = "darwin/arm64", revision = 1;
  const note = {id: "n1", file: 0, start: 1, end: 1, comment: "Existing note", rawComment: "Existing note", version: 1};
  const headers = () => ({"X-Vendorseal-Revision": String(revision), "X-Vendorseal-Comparison": "1"});
  const {doc, sandbox} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({
      ...baseReview, capabilities: false, analysisTarget: active,
      hostTarget: "darwin/arm64", supportedTargets: ["darwin/arm64", "linux/amd64"]
    }, 200, headers());
    if (url === "api/file?id=0") return jsonResponse({
      patchID: "p1", source: ["package dep"], rows: [{new: 1, text: "+package dep"}], notes: [note]
    }, 200, headers());
    if (isNotesRead(url, opts)) return jsonResponse({count: 1, open: 1, notes: [note]}, 200, headers());
    throw new Error(url);
  }, undefined, "/example.org/app/vendor/" + baseReview.files[0].path + "?view=diff");
  await flush();

  doc.getElementById("view").querySelector(".codegrid").dispatchEvent({type: "click", target: doc.getElementById("line-working-1"), detail: 1});
  await flush();
  doc.getElementById("note-comment").value = "unsaved";
  doc.getElementById("note-comment").dispatchEvent({type: "input"});

  active = "linux/amd64";
  revision = 2;
  await sandbox.fetchNotes(true);
  await flush();
  assert.equal(doc.getElementById("target-select").value, "darwin/arm64");

  const editBtn = doc.getElementById("note-n1").querySelectorAll("button").find(b => b.textContent === "Edit");
  editBtn.click();
  await flush();
  assert.equal(doc.getElementById("discard-draft").open, true);
  doc.getElementById("confirm-discard").click();
  await flush();
  assert.equal(doc.getElementById("target-select").value, "linux/amd64");
  assert.equal(doc.getElementById("note-editor"), null);
  assert.equal(doc.getElementById("warning").hidden, true);
});

test("failed review refresh after target switch hides storage warning and recovers on retry", async () => {
  let active = "darwin/arm64", revision = 1, failure;
  const headers = () => ({"X-Vendorseal-Revision": String(revision), "X-Vendorseal-Comparison": "1"});
  const {doc, sandbox} = createHarness(async (url, opts) => {
    if (url === "api/review") {
      if (failure === "body") {
        failure = undefined;
        return {...jsonResponse({}, 200, headers()), async json() { throw new Error("Interrupted response"); }};
      }
      if (failure === "http") {
        failure = undefined;
        return jsonResponse({error: "temporary error"}, 500, headers());
      }
      return jsonResponse({
        ...baseReview, capabilities: false, analysisTarget: active,
        hostTarget: "darwin/arm64", supportedTargets: ["darwin/arm64", "linux/amd64"]
      }, 200, headers());
    }
    if (url === "api/target") {
      active = JSON.parse(opts.body).target;
      revision++;
      return jsonResponse({ok: true, revision, comparison: 1, target: active, warning: "Only this session."}, 200, headers());
    }
    if (url === "api/file?id=0") return jsonResponse({
      patchID: "p1", source: ["package dep"], rows: [{new: 1, text: "+package dep"}], notes: []
    }, 200, headers());
    if (isNotesRead(url, opts)) return jsonResponse({count: 0, open: 0, notes: []}, 200, headers());
    throw new Error(url);
  }, undefined, "/example.org/app/vendor/" + baseReview.files[0].path + "?view=diff");
  await flush();

  const select = doc.getElementById("target-select");
  for (const [mode, target] of [["http", "linux/amd64"], ["body", "darwin/arm64"]]) {
    failure = mode;
    select.value = target;
    select.dispatchEvent({type: "change"});
    await flush();
    assert.equal(doc.getElementById("target-warning").hidden, true);
    assert.ok(doc.getElementById("view").querySelector('[role="alert"]'));

    // Revision was not prematurely advanced, so a subsequent poll still syncs cleanly.
    await sandbox.fetchNotes(true);
    await flush();
    assert.equal(select.value, target);
    assert.ok(!doc.getElementById("view").querySelector('[role="alert"]'));
  }
});

test("failed capability scan is not re-triggered across file navigation until Try again", async () => {
  let posts = 0;
  const files = [
    {id: 0, path: "example.org/dep/file.go", module: "example.org/dep", status: "M"},
    {id: 1, path: "example.org/dep/other.go", module: "example.org/dep", status: "M"},
  ];
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, files, capabilities: true, vulnerabilities: false});
    if (url === "api/file?id=0" || url === "api/file?id=1") {
      return jsonResponse({patchID: "p", source: ["package dep"], rows: [{new: 1, text: "+package dep"}], notes: [], capabilityPackage: "example.org/dep"});
    }
    if (url.startsWith("api/capabilities?")) {
      posts++;
      if (posts === 1) return jsonResponse({error: "capslock failed"}, 500);
      return jsonResponse({platform: "linux/amd64", capabilities: []});
    }
    if (isNotesRead(url, opts)) return jsonResponse({count: 0, open: 0, notes: []});
    throw new Error(url);
  }, undefined, "/example.org/app/vendor/" + files[0].path);
  await flush();
  assert.equal(posts, 1);
  assert.match(doc.getElementById("file-capabilities").textContent, /capslock failed/);

  // Opening another file reuses the failure instead of firing a retry storm.
  doc.getElementById("file-1").click();
  await flush();
  assert.equal(posts, 1);
  assert.match(doc.getElementById("file-capabilities").textContent, /capslock failed/);

  // Explicit Try again sends POST and clears the cached failure.
  doc.getElementById("file-capabilities").querySelector("button.action").click();
  await flush();
  assert.equal(posts, 2);
});

test("redFlags Findings count stays accurate, module clear updates URL, and File view links to module", async () => {
  const notes = [
    {id: "rf", file: 0, start: 1, end: 1, comment: "Critical issue", tool: "codex", redFlag: true},
    {id: "plain", file: 0, start: 1, end: 1, comment: "Ordinary note", tool: "codex", redFlag: false},
  ];
  const {doc, sandbox} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, capabilities: false, vulnerabilities: false});
    if (url === "api/file?id=0") return jsonResponse({patchID: "p", source: ["package dep"], rows: [{new: 1, text: "+package dep"}], notes: []});
    if (isNotesRead(url, opts)) return jsonResponse({count: 2, open: 2, notes});
    if (url === "api/ai-runs") return jsonResponse([]);
    throw new Error(url);
  }, undefined, "/example.org/app/findings?redFlags=example.org/dep");
  await flush();
  assert.match(doc.getElementById("note-count").textContent, /1 open of 2 notes/);

  // Clearing the module dropdown under redFlags updates the URL to plain /findings.
  doc.getElementById("clear-note-module").click();
  await flush();
  assert.equal(pagePath(sandbox.location), "/example.org/app/findings");

  // File view includes a direct breadcrumb link to its module detail page.
  doc.getElementById("file-0").click();
  await flush();
  const modLink = doc.querySelector(".metadata .module-link");
  assert.ok(modLink);
  assert.equal(modLink.textContent, "example.org/dep");
  assert.equal(modLink.getAttribute("href"), "/example.org/app/modules/example.org/dep");
});

test("Modules shows unavailable provider message visibly and surfaces CLI sign-in errors", async () => {
  const providers = [
    {id: "codex", name: "Codex", auth: "CLI sign-in"},
    {id: "claude", name: "Claude Code", unavailable: "claude was not found on PATH"},
  ];
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, capabilities: false, vulnerabilities: false, aiProviders: providers});
    if (url === "api/ai-models?provider=codex") return jsonResponse({error: "codex: use a file-backed Codex login"}, 500);
    if (url === "api/ai-runs") return jsonResponse([]);
    if (url === "api/ai-job") return jsonResponse({latest: {}});
    if (url === "api/module-lines") return jsonResponse({});
    if (isNotesRead(url, opts)) return jsonResponse({count: 0, open: 0, notes: []});
    throw new Error(url);
  }, undefined, "/example.org/app/modules");
  await flush();
  assert.match(doc.querySelector("#ai-review .model-feedback").textContent, /file-backed Codex login/);

  doc.querySelector(".model-toggle").click();
  doc.querySelector(".model-browse").click();
  const unavailable = doc.querySelector(".model-provider:disabled");
  assert.match(unavailable.textContent, /claude was not found on PATH/);
  unavailable.click();
  assert.equal(doc.querySelector(".model-toggle .model-source").textContent, "Codex");
});

test("failed reload clears stale file state so keyboard shortcuts cannot mark old file IDs", async () => {
  let failReview = false, reviewedCalls = 0, comparisonHeader = "";
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") {
      if (failReview) return jsonResponse({error: "reload fetch failed"}, 500);
      return jsonResponse({...baseReview, capabilities: false, vulnerabilities: false}, 200, {
        "X-Vendorseal-Revision": "1", "X-Vendorseal-Comparison": "1"
      });
    }
    if (url === "api/file?id=0") {
      return jsonResponse({patchID: "p", source: ["package dep"], rows: [{new: 1, text: "+package dep"}], notes: []});
    }
    if (url === "api/reload") return jsonResponse({ok: true, revision: 2, comparison: 2});
    if (url === "api/reviewed") {
      reviewedCalls++;
      comparisonHeader = opts.headers["X-Vendorseal-Comparison"];
      return jsonResponse({reviewed: true});
    }
    if (isNotesRead(url, opts)) return jsonResponse({count: 0, open: 0, notes: []});
    throw new Error(url);
  }, undefined, "/example.org/app/vendor/" + baseReview.files[0].path);
  await flush();

  // Normal review mutation includes X-Vendorseal-Comparison.
  press(doc.body, "r");
  await flush();
  assert.equal(reviewedCalls, 1);
  assert.equal(comparisonHeader, "1");

  // Reload succeeds on server, but GET /api/review fails: stale file and tree are cleared.
  failReview = true;
  doc.getElementById("reload-button").click();
  await flush();
  assert.ok(doc.getElementById("view").querySelector('[role="alert"]'));
  assert.equal(doc.getElementById("tree").children.length, 0);

  // Pressing f and r must not resurrect the old file or submit a stale file ID.
  press(doc.body, "f");
  press(doc.body, "r");
  await flush();
  assert.equal(reviewedCalls, 1);
});

test("Findings clears Scan failed after a successful govulncheck retry on Module page", async () => {
  let vulnCalls = 0;
  const {doc, sandbox} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, capabilities: false, vulnerabilities: true});
    if (url === "api/vulnerabilities") {
      vulnCalls++;
      if (vulnCalls === 1) return jsonResponse({error: "offline"}, 500);
      return jsonResponse({platform: "linux/amd64", findings: []});
    }
    if (url === "api/ai-runs") return jsonResponse([]);
    if (url === "api/ai-job") return jsonResponse({latest: {}});
    if (isNotesRead(url, opts)) return jsonResponse({count: 0, open: 0, notes: []});
    throw new Error(url);
  }, undefined, "/example.org/app/findings");
  await flush();
  assert.match(doc.getElementById("known-vulnerabilities").textContent, /offline/);

  // Navigate to Module page and retry govulncheck there.
  await sandbox.showModule("example.org/dep");
  await flush();
  doc.getElementById("known-vulnerabilities").querySelector("button.action").click();
  await flush();
  assert.equal(vulnCalls, 2);

  // Returning to Findings renders the fresh shared vulnerability report instead of Scan failed.
  doc.getElementById("findings-tab").click();
  await flush();
  assert.match(doc.getElementById("known-vulnerabilities").textContent, /No known vulnerabilities/);
  assert.doesNotMatch(doc.getElementById("known-vulnerabilities").textContent, /offline/);
});

test("open.js rejects truncated HTTP 200 without corrupting localStorage or redirecting", async () => {
  const status = {textContent: "", className: "", hidden: false};
  const values = new Map([["vendorseal.access", JSON.stringify({project: "/old", token: "keep", draftID: "d"})]]);
  let destination = null;
  const location = {
    hash: "#ticket",
    replace(u) { destination = u; }
  };
  const env = {
    window: {addEventListener() {}},
    location,
    history: {replaceState() { location.hash = ""; }},
    document: {getElementById: () => status},
    crypto: {randomUUID},
    localStorage: {setItem: (k, v) => values.set(k, v), getItem: k => values.get(k)},
    fetch: async () => ({ok: true, status: 200, async json() { throw new SyntaxError("Unexpected end of JSON"); }})
  };
  vm.runInNewContext(fs.readFileSync(path.join(dir, "open.js"), "utf8"), env);
  await flush();
  assert.equal(destination, null);
  assert.equal(JSON.parse(values.get("vendorseal.access")).token, "keep");
  assert.match(status.textContent, /invalid response/);
});

test("navigating to Modules during an in-flight reload does not cache an empty module table", async () => {
  let reviewCalls = 0, releaseReview;
  const {doc, sandbox} = createHarness(async (url, opts) => {
    if (url === "api/review") {
      reviewCalls++;
      const payload = {...baseReview, capabilities: false, vulnerabilities: false};
      const hdrs = {"X-Vendorseal-Revision": String(reviewCalls), "X-Vendorseal-Comparison": String(reviewCalls)};
      if (reviewCalls === 2) {
        return new Promise(resolve => {
          releaseReview = () => resolve(jsonResponse(payload, 200, hdrs));
        });
      }
      return jsonResponse(payload, 200, hdrs);
    }
    if (url === "api/file?id=0") return jsonResponse({patchID: "p", source: ["package dep"], rows: [{new: 1, text: "+package dep"}], notes: []});
    if (url === "api/reload") return jsonResponse({ok: true, revision: 2, comparison: 2});
    if (url === "api/ai-runs") return jsonResponse([]);
    if (url === "api/ai-job" || url === "api/ai-job?coverage=1") return jsonResponse({latest: {}});
    if (url === "api/module-lines") return jsonResponse({"example.org/dep": {added: 1, deleted: 0}});
    if (isNotesRead(url, opts)) return jsonResponse({count: 0, open: 0, notes: []});
    throw new Error("unexpected fetch: " + url);
  }, undefined, "/example.org/app/vendor/" + baseReview.files[0].path);
  const store = new Map([["vendorseal.modules.fixture-run", JSON.stringify({selected: ["example.org/dep"], scope: "changed", filter: ""})]]);
  sandbox.sessionStorage = {
    getItem: key => store.get(key) ?? null,
    setItem: (key, val) => store.set(key, String(val))
  };
  await flush();

  doc.getElementById("reload-button").click();
  await flush();
  assert.ok(releaseReview, "reload paused on replacement api/review");

  // Click Modules while replacement catalog is still loading.
  doc.getElementById("modules-tab").click();
  await flush();
  assert.deepEqual(JSON.parse(store.get("vendorseal.modules.fixture-run")).selected, ["example.org/dep"]);

  releaseReview();
  await flush();

  doc.getElementById("modules-tab").click();
  await flush();
  assert.match(doc.getElementById("view").textContent, /example\.org\/dep/);
  assert.match(doc.getElementById("view").textContent, /1 changed module/);
});

test("Capslock retry on a file clears a cached failure on its Module page", async () => {
  let capCalls = 0;
  const {doc, sandbox} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, capabilities: true, vulnerabilities: false});
    if (url === "api/file?id=0") {
      return jsonResponse({patchID: "p", source: ["package dep"], rows: [{new: 1, text: "+package dep"}], notes: [], capabilityPackage: "example.org/dep"});
    }
    if (url.startsWith("api/capabilities?")) {
      capCalls++;
      if (capCalls === 1) return jsonResponse({error: "capslock failed"}, 500);
      return jsonResponse({platform: "linux/amd64", capabilities: []});
    }
    if (url === "api/ai-runs") return jsonResponse([]);
    if (url === "api/ai-job" || url.startsWith("api/ai-job?")) return jsonResponse({latest: {}});
    if (isNotesRead(url, opts)) return jsonResponse({count: 0, open: 0, notes: []});
    throw new Error("unexpected fetch: " + url);
  }, undefined, "/example.org/app/modules/example.org/dep");
  await flush();
  assert.equal(capCalls, 1);
  assert.match(doc.getElementById("view").textContent, /capslock failed/);
  assert.equal(doc.querySelector(".cap-result").textContent, "Scan failed");

  // Open the file, see the cached failure, and retry successfully there.
  doc.getElementById("file-0").click();
  await flush();
  assert.equal(capCalls, 1);
  doc.getElementById("file-capabilities").querySelector("button.action").click();
  await flush();
  assert.equal(capCalls, 2);

  // Returning to the Module page should reload capabilities instead of showing the stale error.
  await sandbox.showModule("example.org/dep");
  await flush();
  assert.equal(capCalls, 3);
  assert.doesNotMatch(doc.getElementById("view").textContent, /capslock failed/);
  assert.equal(doc.querySelector(".cap-result").textContent, "No new package capabilities");
  assert.match(doc.querySelector(".module-capabilities .package-scan p").textContent, /No package capabilities reported/);
});

test("409 comparison mismatch on POST /api/ai-review syncs cleanly without throwing or polling while review is null", async () => {
  for (const startPath of ["/example.org/app/modules", "/example.org/app/vendor/" + baseReview.files[0].path]) {
    let rev = "1", comp = "1", releaseReview, jobPollsAfterReset = 0, inReset = false;
    const hdrs = () => ({"X-Vendorseal-Revision": rev, "X-Vendorseal-Comparison": comp});
    const {doc} = createHarness(async (url, opts) => {
      if (url === "api/review") {
        const payload = {...baseReview, capabilities: false, vulnerabilities: false, aiProviders: [{id: "codex", name: "Codex", auth: "CLI sign-in"}]};
        if (rev === "2") {
          inReset = true;
          return new Promise(resolve => {
            releaseReview = () => {
              inReset = false;
              resolve(jsonResponse(payload, 200, hdrs()));
            };
          });
        }
        return jsonResponse(payload, 200, hdrs());
      }
      if (url === "api/file?id=0") return jsonResponse({patchID: "p", source: ["package dep"], rows: [{new: 1, text: "+package dep"}], notes: []}, 200, hdrs());
      if (url === "api/ai-models?provider=codex") return jsonResponse([{id: "gpt-5.4", name: "gpt-5.4"}], 200, hdrs());
      if (url === "api/ai-review") {
        rev = "2";
        comp = "2";
        return jsonResponse({error: "the review comparison changed; reload to continue"}, 409, hdrs());
      }
      if (isNotesRead(url, opts)) return jsonResponse({count: 0, open: 0, notes: []}, 200, hdrs());
      throw new Error("unexpected fetch: " + url);
    }, undefined, startPath, () => {
      if (inReset) jobPollsAfterReset++;
      return {latest: {}};
    }, () => ({"example.org/dep": {added: 1, deleted: 0}}));
    await flush();

    if (startPath.endsWith("/modules")) {
      doc.querySelector("#ai-review button.action").click();
    } else {
      doc.querySelector(".file-actions button").click();
      await flush();
      doc.querySelector("#ai-review button.action").click();
    }
    await flush();
    assert.ok(releaseReview, "409 triggered reload for " + startPath);
    assert.equal(jobPollsAfterReset, 0, "must not restart job polling while review is null");
    assert.match(doc.getElementById("view").textContent, /Reloading review/);
    releaseReview();
    await flush();
    assert.equal(doc.getElementById("view").querySelector('[role="alert"]'), null);
  }
});

test("cross-tab reload during Findings loadNotes, clicking #review-scope, and failed reload target-select state", async () => {
  let rev = "1", comp = "1", failReview = false, releaseNotes, releaseReview;
  const hdrs = () => ({"X-Vendorseal-Revision": rev, "X-Vendorseal-Comparison": comp});
  const note = {id: "n1", file: 0, start: 1, end: 1, comment: "Check", rawComment: "Check", version: 1};
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") {
      if (failReview) return jsonResponse({error: "reload failed"}, 500, hdrs());
      const payload = {...baseReview, capabilities: false, vulnerabilities: false, analysisTarget: "darwin/arm64", hostTarget: "darwin/arm64", supportedTargets: ["darwin/arm64", "linux/amd64"]};
      if (rev === "2") {
        return new Promise(resolve => { releaseReview = () => resolve(jsonResponse(payload, 200, hdrs())); });
      }
      return jsonResponse(payload, 200, hdrs());
    }
    if (url === "api/notes" && !opts?.method) {
      if (!releaseNotes) {
        return new Promise(resolve => {
          releaseNotes = () => {
            rev = "2";
            comp = "2";
            resolve(jsonResponse({count: 1, open: 1, notes: [note]}, 200, hdrs()));
          };
        });
      }
      return jsonResponse({count: 1, open: 1, notes: [note]}, 200, hdrs());
    }
    if (url === "api/notes?summary=1") return jsonResponse({count: 1, open: 1}, 200, hdrs());
    if (url === "api/reload") return jsonResponse({ok: true, revision: 3, comparison: 3});
    if (url === "api/ai-runs") return jsonResponse([], 200, hdrs());
    if (url === "api/ai-job" || url.startsWith("api/ai-job?")) return jsonResponse({latest: {}}, 200, hdrs());
    throw new Error("unexpected fetch: " + url);
  }, undefined, "/example.org/app/findings");
  await flush();

  // Notes response returns with a newer revision while Findings is loading.
  releaseNotes();
  await flush();
  assert.ok(releaseReview, "cross-tab sync paused on api/review");
  assert.equal(doc.getElementById("review-scope").disabled, true);
  // Toggling #review-scope while review is null must not throw.
  doc.getElementById("review-scope").checked = true;
  doc.getElementById("review-scope").dispatchEvent({type: "change"});
  assert.equal(doc.getElementById("view").querySelector('[role="alert"]'), null);

  releaseReview();
  await flush();

  // Failed reload leaves #target-select disabled and clears stale counts and checklist error.
  doc.getElementById("review-error").textContent = "stale error";
  doc.getElementById("review-error").hidden = false;
  failReview = true;
  doc.getElementById("reload-button").click();
  await flush();
  assert.equal(doc.getElementById("target-select").disabled, true);
  assert.equal(doc.getElementById("review-scope").disabled, true);
  assert.equal(doc.getElementById("findings-count").hidden, true);
  assert.equal(doc.getElementById("review-error").hidden, true);
});

test("two-phase Capslock comparison failure on a Module page clears after retrying on a File page", async () => {
  let compCalls = 0;
  const {doc, sandbox} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, capabilities: true, vulnerabilities: false});
    if (url === "api/file?id=0") {
      return jsonResponse({patchID: "p", source: ["package dep"], rows: [{new: 1, text: "+package dep"}], notes: [], capabilityPackage: "example.org/dep"});
    }
    if (url.endsWith("&phase=working")) {
      return jsonResponse({platform: "linux/amd64", capabilities: [], comparisonPending: true});
    }
    if (url.endsWith("&phase=comparison")) {
      compCalls++;
      if (opts.method === "GET" && compCalls === 1) return jsonResponse({error: "base comparison timed out"}, 504);
      return jsonResponse({newCapabilities: ["NETWORK"], gained: ["NETWORK"]});
    }
    if (url === "api/ai-runs") return jsonResponse([]);
    if (url === "api/ai-job" || url.startsWith("api/ai-job?")) return jsonResponse({latest: {}});
    if (isNotesRead(url, opts)) return jsonResponse({count: 0, open: 0, notes: []});
    throw new Error("unexpected fetch: " + url);
  }, undefined, "/example.org/app/modules/example.org/dep");
  await flush();
  assert.equal(compCalls, 1);
  assert.match(doc.getElementById("view").textContent, /base comparison timed out/);

  // Open file: reuses cached comparison failure until explicit Try again.
  doc.getElementById("file-0").click();
  await flush();
  assert.equal(compCalls, 1);
  assert.match(doc.getElementById("file-capabilities").textContent, /base comparison timed out/);

  // Explicit Try again sends POST phase=comparison and succeeds.
  doc.getElementById("file-capabilities").querySelector("button.action").click();
  await flush();
  assert.equal(compCalls, 2);

  // Returning to Module page fetches the completed comparison instead of staying stuck.
  await sandbox.showModule("example.org/dep");
  await flush();
  assert.equal(compCalls, 3);
  assert.doesNotMatch(doc.getElementById("view").textContent, /base comparison timed out/);
});

test("browser Back during a reload preserves history.state.reviewIndex", async () => {
  let reviewCalls = 0, releaseReview;
  const {doc, sandbox} = createHarness(async (url, opts) => {
    if (url === "api/review") {
      reviewCalls++;
      const payload = {...baseReview, capabilities: false, vulnerabilities: false};
      const hdrs = {"X-Vendorseal-Revision": String(reviewCalls), "X-Vendorseal-Comparison": String(reviewCalls)};
      if (reviewCalls === 2) {
        return new Promise(resolve => { releaseReview = () => resolve(jsonResponse(payload, 200, hdrs)); });
      }
      return jsonResponse(payload, 200, hdrs);
    }
    if (url === "api/file?id=0") return jsonResponse({patchID: "p", source: ["package dep"], rows: [{new: 1, text: "+package dep"}], notes: []});
    if (url === "api/reload") return jsonResponse({ok: true, revision: 2, comparison: 2});
    if (url === "api/ai-runs") return jsonResponse([]);
    if (url === "api/ai-job" || url.startsWith("api/ai-job?")) return jsonResponse({latest: {}});
    if (isNotesRead(url, opts)) return jsonResponse({count: 0, open: 0, notes: []});
    throw new Error("unexpected fetch: " + url);
  }, undefined, "/example.org/app/vendor/" + baseReview.files[0].path);
  await flush();
  assert.equal(sandbox.history.state.reviewIndex, 0);

  doc.getElementById("findings-tab").click();
  await flush();
  doc.getElementById("agents-tab").click();
  await flush();
  assert.equal(sandbox.history.state.reviewIndex, 2);

  doc.getElementById("reload-button").click();
  await flush();
  assert.ok(releaseReview);

  // Navigate Back twice to slot 0 while reload is in flight.
  sandbox.history.go(-2);
  await flush();
  assert.equal(sandbox.history.state.reviewIndex, 0);

  releaseReview();
  await flush();
  assert.equal(sandbox.history.state.reviewIndex, 0, "slot 0 must retain reviewIndex 0 instead of stale slot 2");
});

test("open.js does not duplicate the error prefix on non-JSON HTTP failures", async () => {
  const status = {textContent: "", className: "", hidden: false};
  const env = {
    window: {addEventListener() {}},
    location: {hash: "#ticket", replace() {}},
    history: {replaceState() {}},
    document: {getElementById: () => status},
    crypto: {randomUUID},
    localStorage: {setItem() {}, getItem: () => null},
    fetch: async () => ({ok: false, status: 503, async json() { throw new SyntaxError("not json"); }})
  };
  vm.runInNewContext(fs.readFileSync(path.join(dir, "open.js"), "utf8"), env);
  await flush();
  assert.equal(status.textContent, "Could not open this review. Unexpected server response (HTTP 503).");
});

test("cross-tab reload retries matching note writes directly, and keeps changed drafts open with Copy note", async () => {
  for (const scenario of ["same", "patchChanged", "removed", "invalidRange"]) {
    let rev = "1", comp = "1", patchID = "p-same", savedNotes = [], notePosts = 0;
    const hdrs = () => ({"X-Vendorseal-Revision": rev, "X-Vendorseal-Comparison": comp});
    let copied = "";
    const {doc, sandbox} = createHarness(async (url, opts) => {
      if (url === "api/review") {
        // On comparison 2, shift the file's numeric ID from 0 to 1 (or remove it) to verify path matching.
        const files = comp === "1"
          ? [baseReview.files[0]]
          : scenario === "removed"
            ? [{id: 0, path: "example.org/other/added.go", module: "example.org/other", status: "A"}]
            : [{id: 0, path: "example.org/other/added.go", module: "example.org/other", status: "A"}, {...baseReview.files[0], id: 1}];
        return jsonResponse({...baseReview, files, capabilities: false, vulnerabilities: false}, 200, hdrs());
      }
      if (url === "api/file?id=0" || url === "api/file?id=1") {
        return jsonResponse({patchID, sourceID: "s1", source: ["package dep"], rows: [{new: 1, text: "+package dep"}], notes: savedNotes}, 200, hdrs());
      }
      if (url === "api/notes" && opts?.method === "POST") {
        notePosts++;
        if (opts.headers["X-Vendorseal-Comparison"] !== comp) {
          return jsonResponse({error: "the review comparison changed; reload to continue"}, 409, hdrs());
        }
        const body = JSON.parse(opts.body);
        if (body.patchID !== patchID) {
          return jsonResponse({error: "this diff has changed; reload the review"}, 409, hdrs());
        }
        if (scenario === "invalidRange") {
          return jsonResponse({error: "line 99 is outside this diff"}, 422, hdrs());
        }
        const created = {id: "n1", version: "v1", file: body.file, patchID: body.patchID, start: 1, end: 1, comment: body.comment, rawComment: body.comment};
        savedNotes = [created];
        return jsonResponse(created, 200, hdrs());
      }
      if (isNotesRead(url, opts)) return jsonResponse({count: savedNotes.length, open: savedNotes.length, notes: savedNotes}, 200, hdrs());
      throw new Error("unexpected fetch: " + url);
    }, undefined, "/example.org/app/vendor/" + baseReview.files[0].path + "?view=diff");
    sandbox.navigator = {clipboard: {writeText: async text => { copied = text; }}};
    await flush();

    // Open draft and type comment.
    doc.getElementById("view").querySelector(".codegrid").dispatchEvent({type: "click", target: doc.getElementById("line-working-1"), detail: 1});
    await flush();
    doc.getElementById("note-comment").value = "Important security observation";
    doc.getElementById("note-comment").dispatchEvent({type: "input"});

    // Another tab reloads the comparison.
    rev = "2";
    comp = "2";
    if (scenario === "patchChanged") patchID = "p-different";
    await sandbox.fetchNotes(true);
    await flush();
    assert.match(doc.getElementById("warning").textContent, /Another tab reloaded the comparison/);

    // Submit the draft.
    doc.getElementById("note-editor").dispatchEvent({type: "submit"});
    await flush();
    await flush();

    if (scenario === "same") {
      assert.equal(savedNotes.length, 1, "unchanged file+patch must save directly under the new file ID");
      assert.equal(savedNotes[0].file, 1);
      assert.equal(savedNotes[0].comment, "Important security observation");
      assert.equal(doc.getElementById("note-editor"), null);
      assert.equal(doc.getElementById("warning").hidden, true);
    } else if (scenario === "invalidRange") {
      assert.equal(savedNotes.length, 0);
      assert.ok(doc.getElementById("note-editor"));
      assert.match(doc.getElementById("note-editor").textContent, /line 99 is outside this diff/);
      assert.equal(doc.getElementById("note-editor").querySelector(".copy-draft"), null);
    } else {
      assert.equal(savedNotes.length, 0);
      if (scenario === "removed") assert.equal(notePosts, 1, "removed file must not send a retry POST");
      assert.ok(doc.getElementById("note-editor"), "changed/removed file must keep the editor open");
      assert.equal(doc.getElementById("note-comment").value, "Important security observation");
      assert.match(doc.getElementById("note-editor").textContent, /The comparison changed in another tab\. Copy your note before reloading\./);
      const copyBtn = doc.getElementById("note-editor").querySelector(".copy-draft");
      assert.ok(copyBtn, "recovery alert must include a Copy note button");
      copyBtn.click();
      await flush();
      assert.equal(copied, "Important security observation");
      assert.equal(copyBtn.textContent, "Copied");
    }
  }
});

test("file-specific 409 Capslock error does not cache globally across unrelated modules", async () => {
  let modCalls = 0;
  const files = [
    {id: 0, path: "example.org/dep/a.go", module: "example.org/dep", status: "M"},
    {id: 1, path: "example.org/other/b.go", module: "example.org/other", status: "M"},
  ];
  const {doc, sandbox} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, files, capabilities: true, vulnerabilities: false});
    if (url === "api/file?id=0") {
      return jsonResponse({patchID: "p", source: ["package dep"], rows: [{new: 1, text: "+package dep"}], notes: [], capabilityPackage: "example.org/dep"});
    }
    if (url === "api/capabilities?id=0&phase=working") {
      return jsonResponse({error: "file changed on disk"}, 409);
    }
    if (url === "api/capabilities?module=example.org%2Fother&phase=working") {
      modCalls++;
      return jsonResponse({platform: "linux/amd64", capabilities: []});
    }
    if (isNotesRead(url, opts)) return jsonResponse({count: 0, open: 0, notes: []});
    throw new Error("unexpected fetch: " + url);
  }, undefined, "/example.org/app/vendor/" + files[0].path);
  await flush();
  assert.match(doc.getElementById("file-capabilities").textContent, /file changed on disk/);

  // Opening an unrelated module still requests and renders its valid capabilities.
  await sandbox.showModule("example.org/other");
  await flush();
  assert.equal(modCalls, 1);
  assert.doesNotMatch(doc.getElementById("view").textContent, /file changed on disk/);
});

test("context-preserving sidebar navigation keeps tree focus, supports tree shortcuts, and respects main/codebox scrolling", async () => {
  const files = [
    {id: 0, path: "example.org/dep/a.go", module: "example.org/dep", status: "M", reviewed: false},
    {id: 1, path: "example.org/dep/b.go", module: "example.org/dep", status: "M", reviewed: true},
    {id: 2, path: "other.org/lib/c.go", module: "other.org/lib", status: "M", reviewed: false},
  ];
  const writes = [];
  let mobile = false;
  const {doc, sandbox} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, files, capabilities: false, vulnerabilities: false});
    if (url.startsWith("api/file?id=")) {
      return jsonResponse({patchID: "p", source: ["package dep"], rows: [{new: 1, text: "+package dep"}], notes: []});
    }
    if (url === "api/reviewed") {
      const body = JSON.parse(opts.body);
      writes.push(body);
      return jsonResponse({reviewed: body.reviewed});
    }
    if (isNotesRead(url, opts)) return jsonResponse({count: 0, open: 0, notes: []});
    throw new Error("unexpected fetch: " + url);
  }, undefined, "/example.org/app/findings");
  sandbox.window.matchMedia = () => ({matches: mobile});
  await flush();
  const get = id => doc.getElementById(id);

  // Mobile body arrows leave page scrolling alone.
  mobile = true;
  assert.equal(press(doc.body, "ArrowDown"), false);
  mobile = false;

  // Opening a file from the sidebar keeps focus on that sidebar row on desktop.
  get("file-0").focus();
  get("file-0").click();
  await flush();
  assert.equal(get("view").querySelector("h1").textContent, files[0].path);
  assert.equal(doc.activeElement, get("file-0"));

  // f switches Diff/Full file from #tree without yanking focus to #main.
  assert.equal(press(get("file-0"), "f"), true);
  await flush();
  assert.equal(get("view").querySelector('.controls .switch [aria-pressed="true"]').textContent, "Full file");
  assert.equal(doc.activeElement, get("file-0"));
  assert.equal(press(get("file-0"), "f"), true);
  await flush();
  assert.equal(doc.activeElement, get("file-0"));

  // r toggles the open file when focused on its row, and ignores other rows.
  assert.equal(press(get("file-1"), "r"), false);
  assert.deepEqual(writes, []);
  assert.equal(press(get("file-0"), "r"), true);
  await flush();
  assert.deepEqual(writes, [{file: 0, reviewed: true}]);

  // u from #tree steps into a collapsed module, expands/populates it synchronously, and focuses the new row.
  assert.equal(get("module-other.org/lib").open, false);
  assert.equal(get("file-2"), null);
  assert.equal(press(get("file-0"), "u"), true);
  await flush();
  assert.equal(get("module-other.org/lib").open, true);
  assert.ok(doc.activeElement === get("file-2"));
  assert.equal(get("file-2").getAttribute("aria-current"), "true");
  assert.equal(get("view").querySelector("h1").textContent, files[2].path);

  // -> enters #main; <- inside .codebox leaves horizontal scrolling alone; <- on #main returns to #tree.
  assert.equal(press(get("file-2"), "ArrowRight"), true);
  assert.equal(doc.activeElement, get("main"));
  const codebox = get("view").querySelector(".codebox");
  codebox.focus();
  assert.equal(press(codebox, "ArrowLeft"), false);
  assert.equal(doc.activeElement, codebox);
  get("main").focus();
  assert.equal(press(get("main"), "ArrowLeft"), true);
  assert.equal(doc.activeElement, get("file-2"));

  // Stepping with [ from #main keeps focus in #main; opening from #tree on mobile moves focus to #main.
  get("main").focus();
  assert.equal(press(get("main"), "["), true);
  await flush();
  assert.equal(get("view").querySelector("h1").textContent, files[1].path);
  assert.equal(doc.activeElement, get("main"));

  mobile = true;
  get("file-0").focus();
  get("file-0").click();
  await flush();
  assert.equal(doc.activeElement, get("main"));
});

test("stale working-tree manifests show a dismissible banner and reload dot that self-heal and clear on reload", async () => {
  const files = [{id: 0, path: "example.org/dep/a.go", module: "example.org/dep", status: "M", reviewed: false}];
  let stale = {files: []};
  let staleCalls = 0, reloads = 0;
  let reviewRev = "1", reviewComp = "1";
  const {doc, sandbox} = createHarness(async (url, opts) => {
    if (url === "api/review") {
      return jsonResponse({...baseReview, files, capabilities: false, vulnerabilities: false}, 200, {
        "X-Vendorseal-Revision": reviewRev,
        "X-Vendorseal-Comparison": reviewComp,
      });
    }
    if (url === "api/reload") {
      assert.equal(opts.method, "POST");
      reloads++;
      reviewRev = "2";
      reviewComp = "2";
      stale = {files: []};
      return jsonResponse({ok: true, revision: 2, comparison: 2}, 200, {
        "X-Vendorseal-Revision": reviewRev,
        "X-Vendorseal-Comparison": reviewComp,
      });
    }
    if (isNotesRead(url, opts)) return jsonResponse({count: 0, open: 0, notes: []});
    throw new Error("unexpected fetch: " + url);
  }, undefined, "/example.org/app/modules", undefined, undefined, () => {
    staleCalls++;
    return stale;
  });
  await flush();
  const get = id => doc.getElementById(id);

  // Clean startup keeps banner and dot hidden.
  assert.equal(staleCalls, 1);
  assert.equal(get("stale-banner").hidden, true);
  assert.equal(get("reload-stale-dot").hidden, true);
  assert.equal(get("reload-button").classList.contains("is-stale"), false);

  // Returning to the tab triggers an immediate stale check and surfaces go.mod change.
  stale = {files: ["go.mod"]};
  for (const fn of doc.listeners.get("visibilitychange") || []) fn();
  await flush();
  assert.equal(staleCalls, 2);
  assert.equal(get("stale-banner").hidden, false);
  assert.equal(get("stale-message").textContent, "go.mod changed on disk since this review opened.");
  assert.equal(get("reload-stale-dot").hidden, false);
  assert.equal(get("reload-button").classList.contains("is-stale"), true);
  assert.equal(get("reload-button").title, "Reload comparison — go.mod changed on disk");
  assert.equal(get("reload-button").getAttribute("aria-label"), "Reload comparison (go.mod changed on disk)");

  // Dismissing hides the banner and moves focus to #main, while keeping the reload dot visible.
  get("stale-dismiss").click();
  assert.equal(get("stale-banner").hidden, true);
  assert.equal(get("reload-stale-dot").hidden, false);
  assert.ok(doc.activeElement === get("main"));

  // Re-checking with the same stale file keeps the banner dismissed.
  for (const fn of doc.listeners.get("visibilitychange") || []) fn();
  await flush();
  assert.equal(staleCalls, 3);
  assert.equal(get("stale-banner").hidden, true);
  assert.equal(get("reload-stale-dot").hidden, false);

  // Changing an additional file re-shows the banner with the updated list.
  stale = {files: ["go.mod", "go.sum"]};
  for (const fn of doc.listeners.get("visibilitychange") || []) fn();
  await flush();
  assert.equal(get("stale-banner").hidden, false);
  assert.equal(get("stale-message").textContent, "go.mod and go.sum changed on disk since this review opened.");

  // Formatting handles 3+ and 5+ changed manifests cleanly.
  stale = {files: ["go.work", "go.mod", "go.sum", "svc/go.mod", "vendor/modules.txt"]};
  for (const fn of doc.listeners.get("visibilitychange") || []) fn();
  await flush();
  assert.equal(get("stale-message").textContent, "go.work, go.mod, go.sum, and 2 other files changed on disk since this review opened.");

  // Reverting manifests on disk self-heals both banner and dot.
  stale = {files: []};
  for (const fn of doc.listeners.get("visibilitychange") || []) fn();
  await flush();
  assert.equal(get("stale-banner").hidden, true);
  assert.equal(get("reload-stale-dot").hidden, true);
  assert.equal(get("reload-button").classList.contains("is-stale"), false);

  // Immediate window focus within 2s throttle does not fire a redundant check.
  const callsBeforeFocus = staleCalls;
  sandbox.window.dispatchEvent("focus");
  await flush();
  assert.equal(staleCalls, callsBeforeFocus);

  // Clicking Reload comparison invokes POST /api/reload and clears stale state.
  stale = {files: ["go.mod", "vendor/modules.txt"]};
  for (const fn of doc.listeners.get("visibilitychange") || []) fn();
  await flush();
  assert.equal(get("stale-banner").hidden, false);
  get("stale-reload").click();
  await flush();
  assert.equal(reloads, 1);
  assert.equal(get("stale-banner").hidden, true);
  assert.equal(get("reload-stale-dot").hidden, true);
});

test("range reviews do not poll /api/stale and keep the stale indicator hidden", async () => {
  const files = [{id: 0, path: "example.org/dep/a.go", module: "example.org/dep", status: "M", reviewed: false}];
  let staleCalls = 0;
  const {doc, sandbox} = createHarness(async (url, opts) => {
    if (url === "api/review") {
      return jsonResponse({...baseReview, target: "feature", range: "main..feature", files, capabilities: false, vulnerabilities: false});
    }
    if (isNotesRead(url, opts)) return jsonResponse({count: 0, open: 0, notes: []});
    throw new Error("unexpected fetch: " + url);
  }, undefined, "/example.org/app/modules", undefined, undefined, () => {
    staleCalls++;
    return {files: ["go.mod"]};
  });
  await flush();
  for (const fn of doc.listeners.get("visibilitychange") || []) fn();
  sandbox.window.dispatchEvent("focus");
  await flush();
  assert.equal(staleCalls, 0);
  assert.equal(doc.getElementById("stale-banner").hidden, true);
  assert.equal(doc.getElementById("reload-stale-dot").hidden, true);
});

test("Modules wraps version pairs into independent chunks and groups module name metadata beside the checkbox", async () => {
  const files = [{
    id: 0, path: "golang.org/x/telemetry/a.go", module: "golang.org/x/telemetry", status: "M",
    oldVersion: "v0.0.0-20250417124945-06ef541f3fa3",
    newVersion: "v0.0.0-20260924152758-ed294f943157"
  }];
  const {doc} = createHarness(async (url, opts) => {
    if (url === "api/review") return jsonResponse({...baseReview, files, capabilities: false, vulnerabilities: false});
    if (isNotesRead(url, opts)) return jsonResponse({count: 0, open: 0, notes: []});
    throw new Error("unexpected fetch: " + url);
  }, undefined, "/example.org/app/modules");
  await flush();
  const ver = doc.querySelector(".module-table .module-version");
  assert.equal(ver.textContent, "v0.0.0-20250417124945-06ef541f3fa3 → v0.0.0-20260924152758-ed294f943157");
  assert.deepEqual(
    ver.querySelectorAll(".version-part").map(el => el.textContent),
    ["v0.0.0-20250417124945-06ef541f3fa3 →", "v0.0.0-20260924152758-ed294f943157"]
  );
  const select = doc.querySelector(".module-table .module-select");
  assert.equal(select.children.length, 2);
  assert.equal(select.children[0].tagName, "INPUT");
  assert.equal(select.children[1].className, "module-name-stack");
  assert.equal(select.children[1].querySelector(".module-path").textContent, "golang.org/x/telemetry");
});

test("cross-tab reload rejects full-file note retries when the displayed side changes", async () => {
  for (const scenario of ["unchangedToDeleted", "deletedToUnchanged", "unchangedToModified"]) {
    const startStatus = scenario === "deletedToUnchanged" ? "D" : "=";
    const nextStatus = scenario === "unchangedToDeleted" ? "D" : scenario === "deletedToUnchanged" ? "=" : "M";
    const startLineID = startStatus === "D" ? "line-base-1" : "line-working-1";
    let rev = "1", comp = "1", savedNotes = [], notePosts = 0, copied = "";
    const hdrs = () => ({"X-Vendorseal-Revision": rev, "X-Vendorseal-Comparison": comp});
    const path = "example.org/dep/file.go";
    const {doc, sandbox} = createHarness(async (url, opts) => {
      if (url === "api/review") {
        const fileEntry = comp === "1"
          ? {id: 0, path, module: "example.org/dep", status: startStatus}
          : {id: 1, path, module: "example.org/dep", status: nextStatus};
        const files = comp === "1"
          ? [fileEntry]
          : [{id: 0, path: "example.org/other/added.go", module: "example.org/other", status: "A"}, fileEntry];
        return jsonResponse({...baseReview, files, capabilities: false, vulnerabilities: false}, 200, hdrs());
      }
      if (url === "api/file?id=0" || url === "api/file?id=1") {
        const status = comp === "1" ? startStatus : nextStatus;
        const patchID = status === "=" ? "" : "p1";
        const rows = status === "=" ? [] : [status === "D" ? {old: 1, text: "-package dep"} : {new: 1, text: "+package dep"}];
        return jsonResponse({patchID, sourceID: "s-same", source: ["package dep"], rows, notes: savedNotes}, 200, hdrs());
      }
      if (url === "api/notes" && opts?.method === "POST") {
        notePosts++;
        if (opts.headers["X-Vendorseal-Comparison"] !== comp) {
          return jsonResponse({error: "the review comparison changed; reload to continue"}, 409, hdrs());
        }
        const body = JSON.parse(opts.body);
        const created = {id: "n1", version: "v1", file: body.file, sourceID: body.sourceID, old: nextStatus === "D", start: 1, end: 1, comment: body.comment, rawComment: body.comment};
        savedNotes = [created];
        return jsonResponse(created, 200, hdrs());
      }
      if (isNotesRead(url, opts)) return jsonResponse({count: savedNotes.length, open: savedNotes.length, notes: savedNotes}, 200, hdrs());
      throw new Error("unexpected fetch: " + url);
    }, undefined, "/example.org/app/vendor/" + path + "?view=full");
    sandbox.navigator = {clipboard: {writeText: async text => { copied = text; }}};
    await flush();

    doc.getElementById("view").querySelector(".codegrid").dispatchEvent({type: "click", target: doc.getElementById(startLineID), detail: 1});
    await flush();
    doc.getElementById("note-comment").value = "Full-file note";
    doc.getElementById("note-comment").dispatchEvent({type: "input"});

    rev = "2";
    comp = "2";
    await sandbox.fetchNotes(true);
    await flush();

    doc.getElementById("note-editor").dispatchEvent({type: "submit"});
    await flush();
    await flush();

    if (scenario === "unchangedToModified") {
      assert.equal(savedNotes.length, 1, "same working side with identical sourceID should save directly");
      assert.equal(savedNotes[0].file, 1);
      assert.equal(savedNotes[0].old, false);
      assert.equal(doc.getElementById("note-editor"), null);
    } else {
      assert.equal(savedNotes.length, 0, scenario + " must not silently save on the opposite side");
      assert.equal(notePosts, 1, scenario + " must reject before issuing a retry POST");
      assert.ok(doc.getElementById("note-editor"), scenario + " must keep the draft editor open");
      assert.equal(doc.getElementById("note-comment").value, "Full-file note");
      assert.match(doc.getElementById("note-editor").textContent, /The comparison changed in another tab\. Copy your note before reloading\./);
      const copyBtn = doc.getElementById("note-editor").querySelector(".copy-draft");
      assert.ok(copyBtn);
      copyBtn.click();
      await flush();
      assert.equal(copied, "Full-file note");
    }
  }
});

test("reloading a comparison aborts in-flight session background requests", async () => {
  const signals = {};
  let firstRound = true;
  const {doc} = createHarness(
    async (url, opts) => {
      if (url === "api/review") return jsonResponse({...baseReview, capabilities: false, vulnerabilities: true});
      if (url === "api/reload" && opts?.method === "POST") {
        firstRound = false;
        return jsonResponse({});
      }
      if (url === "api/notes?summary=1") {
        if (firstRound) {
          signals.notes = opts?.signal;
          return new Promise(() => {});
        }
        return jsonResponse({count: 0, open: 0});
      }
      if (url === "api/vulnerabilities") {
        if (firstRound) {
          signals.vulnerabilities = opts?.signal;
          return new Promise(() => {});
        }
        return jsonResponse({findings: []});
      }
      throw new Error("unexpected fetch: " + url);
    },
    undefined,
    "/example.org/app/modules",
    () => ({}),
    opts => {
      if (firstRound) {
        signals.lines = opts?.signal;
        return new Promise(() => {});
      }
      return {"example.org/dep": {added: 2, deleted: 1}};
    },
    opts => {
      if (firstRound) {
        signals.stale = opts?.signal;
        return new Promise(() => {});
      }
      return {files: []};
    }
  );
  await flush();

  for (const key of ["lines", "notes", "vulnerabilities", "stale"]) {
    assert.ok(signals[key], `expected AbortSignal on ${key}`);
    assert.equal(signals[key].aborted, false, `${key} signal should be active before reload`);
  }

  doc.getElementById("reload-button").click();
  await flush();

  for (const key of ["lines", "notes", "vulnerabilities", "stale"]) {
    assert.equal(signals[key].aborted, true, `${key} signal should abort on reload`);
  }
  assert.equal(doc.getElementById("warning").hidden, true);
  assert.match(doc.querySelector(".module-table").textContent, /\+2/);
});

test("reload drains pending note mutations before replacing the view and blocks concurrent note actions", async () => {
  let note = {id: "n1", version: "v1", file: 0, patchID: "p1", start: 1, end: 1, comment: "Check me", rawComment: "Check me", resolved: false};
  let note2 = {id: "n2", version: "v1", file: 0, patchID: "p1", start: 1, end: 1, comment: "Second note", rawComment: "Second note", resolved: false};
  let finishResolve;
  let reloadCalls = 0, noteWrites = 0;
  const {doc} = createHarness(
    async (url, opts) => {
      if (url === "api/review") return jsonResponse({...baseReview, capabilities: false, vulnerabilities: false});
      if (url === "api/reload" && opts?.method === "POST") {
        reloadCalls++;
        return jsonResponse({});
      }
      if (url === "api/file?id=0") return jsonResponse({patchID: "p1", sourceID: "s1", source: ["package dep"], rows: [{new: 1, text: "+package dep"}], notes: [{...note}, {...note2}]});
      if (isNotesRead(url, opts)) return jsonResponse({count: 2, open: (note.resolved ? 0 : 1) + (note2.resolved ? 0 : 1), notes: [{...note}, {...note2}]});
      if (url === "api/notes" && opts?.method === "POST") {
        noteWrites++;
        return new Promise(resolve => {
          finishResolve = () => {
            note = {...note, resolved: true, version: "v2"};
            resolve(jsonResponse({...note}));
          };
        });
      }
      throw new Error("unexpected fetch: " + url);
    },
    undefined,
    "/example.org/app/vendor/example.org/dep/file.go?view=diff"
  );
  await flush();

  // Start Resolve, then trigger Reload before the server commits.
  doc.querySelector("#note-n1 .resolve-note").click();
  await flush();
  doc.getElementById("reload-button").click();
  await flush();
  assert.equal(reloadCalls, 0, "reload must wait for pending note mutations before replacing the view");

  // New note mutations on other notes must be ignored while reload is draining.
  doc.querySelector("#note-n2 .resolve-note").click();
  doc.querySelector("#note-n2 .more-actions").click();
  doc.querySelector('#note-n2 [role="menuitem"]').click();
  assert.equal(doc.querySelector("#note-n2 .delete-prompt"), null, "delete prompt must not open during reload transition");
  await flush();
  assert.equal(noteWrites, 1, "no new note writes may start while reload is draining");

  // Once the pending Resolve commits, reload proceeds and renders the committed resolved state.
  finishResolve();
  await flush();
  assert.equal(reloadCalls, 1);
  assert.equal(doc.querySelector("#note-n1 .resolve-note").textContent, "Reopen");
});

test("delayed note failure and delete settle cleanly across reload without corrupting the new view", async () => {
  let note = {id: "n1", version: "v1", file: 0, patchID: "p1", start: 1, end: 1, comment: "Check me", rawComment: "Check me", resolved: false};
  let deleted = false;
  let failPendingResolve, finishPendingDelete;
  let reloadCalls = 0;
  const {doc} = createHarness(
    async (url, opts) => {
      if (url === "api/review") return jsonResponse({...baseReview, capabilities: false, vulnerabilities: false});
      if (url === "api/reload" && opts?.method === "POST") {
        reloadCalls++;
        return jsonResponse({});
      }
      const notes = deleted ? [] : [{...note}];
      if (url === "api/file?id=0") return jsonResponse({patchID: "p1", sourceID: "s1", source: ["package dep"], rows: [{new: 1, text: "+package dep"}], notes});
      if (isNotesRead(url, opts)) return jsonResponse({count: notes.length, open: notes.filter(n => !n.resolved).length, notes});
      if (url === "api/notes" && opts?.method === "POST") {
        const body = JSON.parse(opts.body);
        if (body.action === "resolve") {
          return new Promise((_, reject) => { failPendingResolve = () => reject(new Error("stale failure")); });
        }
        if (body.action === "delete") {
          return new Promise(resolve => {
            finishPendingDelete = () => {
              deleted = true;
              resolve(jsonResponse({ok: true}));
            };
          });
        }
      }
      throw new Error("unexpected fetch: " + url);
    },
    undefined,
    "/example.org/app/vendor/example.org/dep/file.go?view=diff"
  );
  await flush();

  // 1. Failing Resolve in flight when Reload is clicked: reload waits for it, then replaces view with no stale error.
  doc.querySelector("#note-n1 .resolve-note").click();
  await flush();
  doc.getElementById("reload-button").click();
  await flush();
  assert.equal(reloadCalls, 0);
  failPendingResolve();
  await flush();
  assert.equal(reloadCalls, 1);
  assert.equal(doc.querySelector("#note-actions-n1 .problem"), null, "drained failure must not render onto reloaded note actions");
  assert.equal(doc.getElementById("warning").hidden, true);
  assert.equal(doc.querySelector("#note-n1 .resolve-note").textContent, "Resolve");

  // 2. Delete in flight when Reload is clicked: reload waits for commit, then loads view without the deleted note.
  doc.querySelector("#note-n1 .more-actions").click();
  doc.querySelector('#note-n1 [role="menuitem"]').click();
  doc.querySelector("#note-n1 .delete-prompt .danger").click();
  await flush();
  doc.getElementById("reload-button").click();
  await flush();
  assert.equal(reloadCalls, 1);
  finishPendingDelete();
  await flush();
  assert.equal(reloadCalls, 2);
  assert.equal(doc.getElementById("note-n1"), null, "deleted note must stay removed after reload");
  assert.equal(doc.getElementById("warning").hidden, true);
});

test("failed reload after draining a pending note mutation keeps note controls enabled and reflects committed state", async () => {
  let note = {id: "n1", version: "v1", file: 0, patchID: "p1", start: 1, end: 1, comment: "Check me", rawComment: "Check me", resolved: false};
  let finishResolve;
  const {doc} = createHarness(
    async (url, opts) => {
      if (url === "api/review") return jsonResponse({...baseReview, capabilities: false, vulnerabilities: false});
      if (url === "api/reload" && opts?.method === "POST") return jsonResponse({error: "reload failed"}, 500);
      if (url === "api/file?id=0") return jsonResponse({patchID: "p1", sourceID: "s1", source: ["package dep"], rows: [{new: 1, text: "+package dep"}], notes: [{...note}]});
      if (isNotesRead(url, opts)) return jsonResponse({count: 1, open: note.resolved ? 0 : 1, notes: [{...note}]});
      if (url === "api/notes" && opts?.method === "POST") {
        const body = JSON.parse(opts.body);
        if (body.action === "resolve") {
          return new Promise(resolve => {
            finishResolve = () => {
              note = {...note, resolved: true, version: "v2"};
              resolve(jsonResponse({...note}));
            };
          });
        }
        if (body.action === "reopen") {
          note = {...note, resolved: false, version: "v3"};
          return jsonResponse({...note});
        }
      }
      throw new Error("unexpected fetch: " + url);
    },
    undefined,
    "/example.org/app/vendor/example.org/dep/file.go?view=diff"
  );
  await flush();

  doc.querySelector("#note-n1 .resolve-note").click();
  await flush();
  doc.getElementById("reload-button").click();
  await flush();
  finishResolve();
  await flush();

  const btn = doc.querySelector("#note-n1 .resolve-note");
  assert.equal(btn.textContent, "Reopen", "committed status must update even when subsequent reload fails");
  assert.equal(btn.disabled, false, "note controls must be re-enabled when reload fails");
  assert.equal(doc.getElementById("warning").hidden, false);

  // Confirm controls remain interactive after failed reload.
  btn.click();
  await flush();
  assert.equal(doc.querySelector("#note-n1 .resolve-note").textContent, "Resolve");
});

test("draft submit is ignored while a cross-tab reload is draining", async () => {
  let note = {id: "n1", version: "v1", file: 0, patchID: "p1", start: 1, end: 1, comment: "Check me", rawComment: "Check me", resolved: false};
  let rev = 1, finishResolve, noteWrites = 0, reviewReads = 0;
  const {doc} = createHarness(
    async (url, opts) => {
      const headers = {"X-Vendorseal-Revision": String(rev), "X-Vendorseal-Comparison": "c1"};
      if (url === "api/review") {
        reviewReads++;
        return jsonResponse({...baseReview, capabilities: false, vulnerabilities: false}, 200, headers);
      }
      if (url === "api/file?id=0") return jsonResponse({patchID: "p1", sourceID: "s1", source: ["package dep"], rows: [{new: 1, text: "+package dep"}], notes: [{...note}]}, 200, headers);
      if (isNotesRead(url, opts)) return jsonResponse({count: 1, open: 1, notes: [{...note}]}, 200, headers);
      if (url === "api/notes" && opts?.method === "POST") {
        noteWrites++;
        return new Promise(resolve => {
          finishResolve = () => {
            note = {...note, resolved: true, version: "v2"};
            resolve(jsonResponse({...note}, 200, headers));
          };
        });
      }
      throw new Error("unexpected fetch: " + url);
    },
    undefined,
    "/example.org/app/vendor/example.org/dep/file.go?view=diff"
  );
  await flush();

  // Start Resolve (pending note), open an unmodified new draft, then trigger a cross-tab sync via a newer revision header.
  doc.querySelector("#note-n1 .resolve-note").click();
  await flush();
  doc.getElementById("view").querySelector(".codegrid").dispatchEvent({type: "click", target: doc.getElementById("line-working-1")});
  await flush();
  rev = 2;
  for (const fn of doc.listeners.get("visibilitychange") || []) fn();
  await flush();
  assert.equal(reviewReads, 1, "cross-tab sync must wait for pending note mutations before reloading");

  // Type into the unmodified draft and attempt to submit while state.session.updating is true.
  const comment = doc.getElementById("note-comment");
  comment.value = "Draft during reload";
  comment.dispatchEvent({type: "input"});
  doc.getElementById("note-editor").dispatchEvent({type: "submit"});
  await flush();
  assert.equal(noteWrites, 1, "draft submit must not start a write while reload is draining");

  finishResolve();
  await flush();
  assert.equal(reviewReads, 2);
  assert.equal(noteWrites, 1);
});
