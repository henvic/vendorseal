import {runIDPattern} from "./routes.js";
import {actions, routeURL, state} from "./state.js";

export const byId = id => document.getElementById(id);
export const view = byId("view");

export const statuses = {
  A: ["Added", "add"],
  D: ["Deleted", "del"],
  M: ["Modified", "mod"],
  "=": ["Unchanged", ""]
};

export function element(tag, className, text) {
  const el = document.createElement(tag);
  if (className) el.className = className;
  if (text !== undefined) el.textContent = text;
  return el;
}

export function button(text, className, action) {
  const el = element("button", className, text);
  el.type = "button";
  el.addEventListener("click", action);
  return el;
}

export function plainClick(event) {
  return !event.defaultPrevented && (event.button ?? 0) === 0 &&
    !event.ctrlKey && !event.metaKey && !event.shiftKey && !event.altKey;
}

export function onLinkClick(link, action) {
  link.addEventListener("click", event => {
    if (!plainClick(event)) return;
    // Use the ordinary document link while the catalog is loading.
    if (!state.session.review && link !== byId("skip-to-review")) return;
    event.preventDefault();
    action(event);
  });
}

export function switcher(label, choices, active, onChange) {
  const group = element("div", "switch");
  group.setAttribute("role", "group");
  group.setAttribute("aria-label", label);
  for (const [value, text, disabled] of choices) {
    const control = button(text, "", () => onChange(value));
    control.value = value;
    control.setAttribute("aria-pressed", value === active);
    control.disabled = Boolean(disabled);
    group.append(control);
  }
  return group;
}

export function setPressed(group, active) {
  for (const control of group.querySelectorAll("button")) control.setAttribute("aria-pressed", control.value === active);
}

export function confirmDialog(dialogId, keepId, confirmId) {
  const dialog = byId(dialogId);
  return new Promise(resolve => {
    function finish(confirmed) {
      dialog.close();
      resolve(confirmed);
    }
    byId(keepId).onclick = () => finish(false);
    byId(confirmId).onclick = () => finish(true);
    dialog.oncancel = e => { e.preventDefault(); finish(false); };
    dialog.showModal();
  });
}

export function empty(title, message, action) {
  const box = element("div", "empty");
  box.append(element("h1", "", title));
  if (message) box.append(element("p", "", message));
  if (action) box.append(action);
  view.replaceChildren(box);
  view.setAttribute("aria-busy", "false");
}

export function problem(error, retry, target = view, label = "Try again") {
  const message = element("p", "problem", error.message);
  message.setAttribute("role", "alert");
  target.replaceChildren(message);
  if (retry) target.append(button(label, "", retry));
  target.setAttribute("aria-busy", "false");
}

export function numberOf(value, noun) {
  return value.toLocaleString() + " " + noun + (value === 1 ? "" : "s");
}

export function countLabel(n, noun) {
  return n.toLocaleString() + " " + noun + (n === 1 ? "" : "s");
}

export function tableHeader(labels) {
  const head = element("thead");
  const row = element("tr");
  for (const label of labels) {
    const th = element("th", "", label);
    th.setAttribute("scope", "col");
    row.append(th);
  }
  head.append(row);
  return head;
}

export function shortCommit(hash) {
  return hash ? hash.slice(0, 7) : "";
}

export function commitCode(hash, label = shortCommit(hash)) {
  const code = element("code", "", label);
  if (hash) code.title = hash;
  return code;
}

export function appendComparison(parent, url) {
  if (url?.startsWith("https://deps.dev/")) {
    const compare = element("a", "action", "Compare on Open Source Insights ↗");
    compare.href = url;
    compare.target = "_blank";
    compare.rel = "noopener noreferrer";
    compare.title = "Compare published module versions and their Capslock capabilities (opens in a new tab)";
    parent.append(compare);
  }
}

export function docsLink(subject, url) {
  if (!url.startsWith("https://pkg.go.dev/")) return document.createDocumentFragment();
  const link = element("a", "symbol-doc", "↗");
  link.href = url;
  link.target = "_blank";
  link.rel = "noopener noreferrer";
  link.title = "Documentation for " + subject + " on pkg.go.dev (opens in a new tab)";
  link.setAttribute("aria-label", link.title);
  return link;
}

// Keep existing nodes attached when their place in the list hasn't changed.
export function reconcileChildren(parent, children) {
  const retained = new Set(children);
  for (const child of Array.from(parent.children)) {
    if (!retained.has(child)) child.remove();
  }
  for (const [i, child] of children.entries()) {
    const current = parent.children[i];
    if (!current) parent.append(child);
    else if (child !== current) current.before(child);
  }
}

export const noteDate = new Intl.DateTimeFormat(undefined, {dateStyle: "medium", timeStyle: "short"});

export function runLink(text, route) {
  const link = element("a", "", text);
  link.setAttribute("href", routeURL(route));
  onLinkClick(link, () => actions.openRoute(route));
  return link;
}

export function runName(id) {
  return "Run " + id.slice(0, 8);
}

export function redFlagLabel(text) {
  const label = element("span", "red-flag");
  const icon = element("span", "flag-pennant");
  icon.setAttribute("aria-hidden", "true");
  label.append(icon, text);
  label.title = "AI found evidence of malicious behavior or severe security impact. Verify the finding before acting.";
  return label;
}

export function toolLabel(n) {
  const provider = state.session.review.aiProviders.find(p => p.id === n.tool);
  const label = [provider?.name || n.tool, n.model, n.edited && "(edited)"].filter(Boolean).join(" ");
  return element("span", "tool-label", label);
}

export function noteRunLink(n) {
  const link = runLink("", {panel: "agents", run: n.runID});
  link.className = "note-run";
  const label = runName(n.runID);
  link.title = "Open " + label;
  const at = n.createdAt ? new Date(n.createdAt) : null;
  if (at && !Number.isNaN(at.getTime())) {
    const formatted = noteDate.format(at);
    const time = element("time", "", formatted);
    time.setAttribute("datetime", at.toISOString());
    link.setAttribute("aria-label", formatted + ", open " + label);
    link.append(time);
  } else {
    link.textContent = label;
  }
  return link;
}

export function noteBadges(n) {
  const badges = document.createDocumentFragment();
  if (n.tool) {
    if (n.redFlag) badges.append(redFlagLabel("Red flag"));
    badges.append(toolLabel(n));
  }
  if (runIDPattern.test(n.runID)) badges.append(noteRunLink(n));
  if (n.resolved) badges.append(element("span", "note-status", "Resolved"));
  return badges;
}

export function noteText(n) {
  // Earlier reviews stored supporting details separately from the editable comment.
  if (!n.tool) return n.comment;
  const explanation = [n.comment, n.evidence].filter(Boolean).join(" ");
  return [explanation, n.check].filter(Boolean).join("\n\n");
}

export function locationOf(n, dash = "-") {
  const span = (start, end) => start === end ? String(start) : start + dash + end;
  const first = span(n.start, n.end);
  if (!n.otherStart) return (n.old ? "old " : "") + first;
  return (n.old ? "old " : "new ") + first + " → " +
    (n.old ? "new " : "old ") + span(n.otherStart, n.otherEnd);
}

export function locationLabel(n, historical = false) {
  if (n.otherStart) return (historical ? "Original " : "") + locationOf(n, "–");
  const side = historical ? (n.old ? "Original base" : "Original working-tree") : (n.old ? "Base" : "");
  const label = side ? side + " line" : "Line";
  return n.start === n.end ? label + " " + n.start : label + "s " + n.start + "–" + n.end;
}

// Keep a plain hyphen in searchable and copied text. CSS draws the en dash.
export function rangeText(label) {
  const [first, ...rest] = label.split("–");
  if (!rest.length) return first;
  const text = element("span", "", first);
  for (const part of rest) text.append(element("span", "range-dash", "-"), part);
  return text;
}

export function fileVersions(f) {
  return f.oldVersion && f.newVersion && f.oldVersion !== f.newVersion ?
    f.oldVersion + " → " + f.newVersion : f.newVersion || f.oldVersion;
}

export function fileRoute(f, target) {
  const route = {panel: "file", path: f.path, view: f.status === "=" ? "full" : state.nav.fileLinkView};
  const coordinate = target?.coordinate;
  if (coordinate) {
    route.view = coordinate.sourceID ? "full" : "diff";
    route.line = coordinate.line;
    route.old = Boolean(coordinate.old);
  } else if (target?.id) {
    route.view = target.sourceID || f.status === "=" ? "full" : "diff";
    route.note = target.id;
  } else if (target?.line) {
    route.view = target.preferDiff && f.status !== "=" ? "diff" : "full";
    route.line = target.line;
  }
  return route;
}

export function fileLink(f, className, text, target) {
  const link = element("a", className, text);
  link.setAttribute("href", routeURL(fileRoute(f, target)));
  if (!target && f.status !== "=") link.setAttribute("data-route-file", f.id);
  onLinkClick(link, () => actions.openFile(f, target, false, undefined, fileRoute(f, target), "", className === "file-row"));
  return link;
}

export function refreshFileLinks() {
  // Unchanged files require Full file without changing the last choice for diffs.
  if (!state.file.current || state.file.current.status === "=") return;
  const nextView = state.nav.mode === "source" ? "full" : "diff";
  if (state.nav.fileLinkView === nextView) return;
  state.nav.fileLinkView = nextView;
  for (const link of document.querySelectorAll("a[data-route-file]")) {
    link.setAttribute("href", routeURL(fileRoute(state.session.review.files[link.getAttribute("data-route-file")])));
  }
}
