"use strict";

const byId = id => document.getElementById(id);
const view = byId("view");
const statuses = {
  A: ["Added", "add"],
  D: ["Deleted", "del"],
  M: ["Modified", "mod"],
  "=": ["Unchanged", ""]
};
// Keep this document bound to the review it opened, even if a different tab
// authorizes a new listener on the same origin.
const access = (() => {
  try { return JSON.parse(localStorage.getItem("vendorseal.access")); } catch { return null; }
})();

function routeURL(route) {
  return access.project + routePath(route);
}

function currentRoutePath() {
  const {pathname, search} = window.location;
  if (!access || !pathname.startsWith(access.project + "/")) return null;
  return pathname.slice(access.project.length) + search;
}

let review, file, detail, draft;
let treeFiles, fileByPath;
let capabilities, vulnerabilities, vulnerabilityReport;
// Each page belongs to one immutable review. Entries are in-flight requests or resolved paths.
const capabilityChains = new Map();
let aiReview, preferredProvider, findingsNotes, agentsView, updateModuleToolbar;
let moduleName, moduleScan;
let fullFileCapabilitiesOpen = false;
const collapsedCapabilityFiles = new Set();
let fileScope = "changed", mode = "diff", panel = "findings", noteScope = "all";
let fileLinkView = "diff";
let noteModule = "", noteStatus = "open";
let noteAuthor = "all";
let loadNumber = 0;
let notesRequest = 0, noteCount, vulnerabilityCount;
const pendingNotes = new Map();
let fileNotesVersion = 0;
const pendingFlags = new Set();
let flagsVersion = 0;
const expanded = new Set();
const scopeModules = new Map(); // All files in the sidebar scope, including search-hidden files.

function element(tag, className, text) {
  const el = document.createElement(tag);
  if (className) el.className = className;
  if (text !== undefined) el.textContent = text;
  return el;
}

function button(text, className, action) {
  const el = element("button", className, text);
  el.type = "button";
  el.addEventListener("click", action);
  return el;
}

function plainClick(event) {
  return !event.defaultPrevented && (event.button ?? 0) === 0 &&
    !event.ctrlKey && !event.metaKey && !event.shiftKey && !event.altKey;
}

function onLinkClick(link, action) {
  link.addEventListener("click", event => {
    if (!plainClick(event)) return;
    // Use the ordinary document link while the catalog is loading.
    if (!review && link !== byId("skip-to-review")) return;
    event.preventDefault();
    action(event);
  });
}

function fileLink(f, className, text, target) {
  const link = element("a", className, text);
  link.setAttribute("href", routeURL(fileRoute(f, target)));
  if (!target && f.status !== "=") link.setAttribute("data-route-file", f.id);
  onLinkClick(link, () => openFile(f, target));
  return link;
}

function refreshFileLinks() {
  const view = changedFileView();
  if (fileLinkView === view) return;
  fileLinkView = view;
  for (const link of document.querySelectorAll("a[data-route-file]")) {
    link.setAttribute("href", routeURL(fileRoute(review.files[link.getAttribute("data-route-file")])));
  }
}

function switcher(label, choices, active, onChange) {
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

function setPressed(group, active) {
  for (const control of group.querySelectorAll("button")) control.setAttribute("aria-pressed", control.value === active);
}

async function apiResponse(path, options) {
  if (!access?.token) throw new Error("Open the launch link printed by vendorseal web, then reload this tab.");
  const response = await fetch("/_vendorseal/api/" + path, {
    ...options, headers:{...options?.headers, Authorization:"Bearer " + access.token},
    credentials:"omit", mode:"same-origin", redirect:"error"
  });
  if (!response.ok) {
    const body = await response.json().catch(() => ({}));
    throw new Error(body.error || "Request failed (" + response.status + ").", {cause: response});
  }
  return response;
}

async function api(path, options) {
  return (await apiResponse(path, options)).json();
}

function updateFindingsCount() {
  const badge = byId("findings-count");
  const tab = byId("findings-tab");
  badge.hidden = noteCount === undefined;
  let description = "Findings count unavailable";
  if (!badge.hidden) {
    badge.textContent = (noteCount + (vulnerabilityCount ?? 0)).toLocaleString();
    description = noteCount.toLocaleString() + (noteCount === 1 ? " review note" : " review notes");
    if (vulnerabilityCount !== undefined) {
      description += " · " + vulnerabilityCount.toLocaleString() + (vulnerabilityCount === 1 ? " known vulnerability" : " known vulnerabilities");
    } else if (review.vulnerabilities) {
      description += " · No completed vulnerability scan yet";
    }
  }
  tab.title = description;
  tab.setAttribute("aria-description", description);
}

async function fetchNotes(summaryOnly = false) {
  const request = ++notesRequest;
  try {
    const data = await api(summaryOnly ? "notes?summary=1" : "notes");
    if (request === notesRequest) {
      noteCount = data.count;
      updateRedFlags(data.redFlags);
      vulnerabilityCount = data.vulnerabilities ?? vulnerabilityCount;
      updateFindingsCount();
    }
    return data;
  } catch (error) {
    if (request === notesRequest) {
      noteCount = undefined;
      updateFindingsCount();
    }
    if (!summaryOnly) throw error;
  }
}

function setWarning(text) {
  byId("warning").textContent = text;
  byId("warning").hidden = !text;
}

function selectPanel(value) {
  closeSourceWindow();
  if (panel === "findings") findingsNotes = null;
  // A review launched from Modules can use a completed module scan.
  if (value !== "module" && value !== "modules" && value !== "agents") moduleScan?.cancel();
  if (capabilities && (value !== "files" || capabilities.id !== file?.id)) {
    capabilities.cancel();
    if (capabilities.id !== file?.id) capabilities = null;
  }
  if (aiReview && (panel !== value ||
      (value === "files" && aiReview.fileID !== file?.id))) {
    aiReview.cancel();
    aiReview = null;
  }
  agentsView?.dispose();
  agentsView = null;
  updateModuleToolbar = null;
  refreshModuleFlags = null;
  panel = value;
  if (value === "modules") jobKnown = false;
  const pageScroll = value === "modules" || value === "agents";
  if (pageScroll || document.body.classList.contains("overview-page")) window.scrollTo(0, 0);
  document.body.classList.toggle("overview-page", pageScroll);
  byId("job-status").hidden = true;
  refreshJobStatus();
  const activeTab = ["files", "module"].includes(panel) ? "modules" : panel;
  for (const name of ["modules", "agents", "findings"]) {
    const id = name + "-tab";
    if (activeTab === name) byId(id).setAttribute("aria-current", "page");
    else byId(id).removeAttribute("aria-current");
  }
  setWarning("");
}

function mobileTree(open) {
  const returnFocus = !open && byId("file-browser").contains(document.activeElement) &&
    window.matchMedia("(max-width: 750px)").matches;
  byId("sidebar").classList.toggle("expanded", open);
  byId("tree-toggle").setAttribute("aria-expanded", open);
  byId("tree-toggle").textContent = open ? "Hide files" : "Show files";
  if (returnFocus) byId("tree-toggle").focus({preventScroll: true});
}

function matchesScope(f) {
  return fileScope === "all" || f.status !== "=";
}

function syncReviewMaster(input, total, reviewed, stale, pending) {
  input.disabled = Boolean(review.checklistError) || pending || total === stale;
  input.checked = reviewed > 0 && reviewed === total - stale;
  input.indeterminate = reviewed > 0 && !input.checked;
}

function updateReviewProgress() {
  let total = 0, reviewed = 0, stale = 0, pending = false;
  for (const [name, files] of scopeModules) {
    let marked = 0, unavailable = 0, saving = false;
    for (const f of files) {
      if (f.reviewed) marked++;
      if (f.reviewStale) unavailable++;
      if (f.reviewPending !== undefined) saving = true;
    }
    const local = byId("review-module-" + name);
    if (local) syncReviewMaster(local, files.length, marked, unavailable, saving);
    total += files.length;
    reviewed += marked;
    stale += unavailable;
    pending ||= saving;
  }
  syncReviewMaster(byId("review-scope"), total, reviewed, stale, pending);
  const progress = byId("review-progress");
  progress.hidden = Boolean(review.checklistError);
  const noun = total === 1 ? "file" : "files";
  progress.textContent = reviewed.toLocaleString() + " of " + total.toLocaleString() +
    (fileScope === "changed" ? " changed " : " ") + noun + " reviewed";
}

function checklistError(message) {
  const error = byId("review-error");
  error.textContent = message;
  error.hidden = !message;
}

function setReviewCheckbox(input, f) {
  input.checked = Boolean(f.reviewPending ?? f.reviewed);
  input.disabled = Boolean(review.checklistError || f.reviewStale);
  if (f.reviewPending !== undefined) input.setAttribute("aria-disabled", "true");
  else input.removeAttribute("aria-disabled");
  if (f.reviewStale) input.title = "File changed on disk. Reopen the review.";
}

function reviewDescription(f) {
  if (f.reviewStale || review.checklistError) return "Review status unavailable";
  if (f.reviewPending !== undefined) return "Saving review status";
  return f.reviewed ? "Reviewed" : "Unreviewed";
}

function syncReviewCheckboxes(f) {
  const sidebar = byId("review-file-" + f.id);
  if (sidebar) {
    setReviewCheckbox(sidebar, f);
    byId("file-" + f.id).setAttribute("aria-description", reviewDescription(f));
  }
  const current = byId("review-current");
  if (current && file?.id === f.id) setReviewCheckbox(current, f);
}

function staleReview(f) {
  f.reviewStale = true;
  f.reviewed = false;
  delete f.reviewPending;
  syncReviewCheckboxes(f);
  updateReviewProgress();
}

async function setReviewed(f, value) {
  if (review.checklistError || f.reviewStale || f.reviewPending !== undefined) return;
  f.reviewPending = value;
  updateReviewProgress();
  syncReviewCheckboxes(f);
  checklistError("");
  try {
    const saved = await api("reviewed", {
      method: "POST", headers: {"Content-Type": "application/json"},
      body: JSON.stringify({file: f.id, reviewed: value})
    });
    if (!f.reviewStale) f.reviewed = saved.reviewed;
  } catch (error) {
    if (error.cause?.status === 409) staleReview(f);
    checklistError("Could not save review progress for " + f.path + ". " + error.message);
  } finally {
    delete f.reviewPending;
    syncReviewCheckboxes(f);
    updateReviewProgress();
  }
}

async function setScopeReviewed(master, module) {
  if (master.disabled) return;
  const value = master.checked;
  const files = module === undefined ? treeFiles.filter(matchesScope) : scopeModules.get(module);
  const targets = files.filter(f => !f.reviewStale && Boolean(f.reviewed) !== value);
  if (!targets.length) return;
  if (module === undefined) {
    updateReviewProgress(); // Keep showing the saved state until confirmed.
    const query = byId("filter").value.trim().toLowerCase();
    const hidden = targets.filter(f => !f.path.toLowerCase().includes(query)).length;
    const changed = fileScope === "changed";
    byId("review-scope-title").textContent = "Mark " + numberOf(targets.length, changed ? "changed file" : "file") +
      " as " + (value ? "reviewed?" : "unreviewed?");
    byId("review-scope-description").textContent = (changed ? "Applies to changed files" : "Applies to all files") +
      " in this comparison." + (hidden ? " Includes " + numberOf(hidden, "file") + " hidden by the search." : "");
    byId("confirm-review-scope").textContent = value ? "Mark reviewed" : "Clear marks";
    if (!await confirmDialog("review-scope-dialog", "cancel-review-scope", "confirm-review-scope")) return;
  }
  for (const f of targets) {
    f.reviewPending = value;
    syncReviewCheckboxes(f);
  }
  updateReviewProgress();
  checklistError("");
  try {
    const result = await api("reviewed", {method:"POST", headers:{"Content-Type":"application/json"},
      body:JSON.stringify({files:targets.map(f => f.id), reviewed:value})});
    for (const id of result.saved || []) {
      const f = review.files[id];
      if (!f.reviewStale) f.reviewed = value;
    }
    for (const id of result.stale || []) {
      review.files[id].reviewStale = true;
      review.files[id].reviewed = false;
    }
    const warning = result.stale?.length ? "Some files changed on disk. Reopen the review to update their marks." : "";
    checklistError([result.error, warning].filter(Boolean).join(" "));
  } catch (error) {
    checklistError("Could not confirm the changes to review progress. " + error.message + " Reload to see saved marks.");
  } finally {
    for (const f of targets) {
      delete f.reviewPending;
      syncReviewCheckboxes(f);
    }
    updateReviewProgress();
  }
}

function reviewCheckbox(f, current = false) {
  const label = element("label", current ? "review-current" : "review-target");
  const input = element("input", "review-check");
  input.type = "checkbox";
  input.id = current ? "review-current" : "review-file-" + f.id;
  setReviewCheckbox(input, f);
  // Avoid moving focus while a save is pending.
  input.addEventListener("click", event => {
    if (f.reviewPending !== undefined) event.preventDefault();
  });
  input.addEventListener("change", () => setReviewed(f, input.checked));
  label.append(input);
  if (current) label.append("Reviewed");
  else {
    input.tabIndex = -1; // The filename handles both Enter and Space.
    input.setAttribute("aria-label", "Reviewed: " + f.path);
  }
  return label;
}

function flagLineKey(old, line) {
  return (old ? "old-" : "new-") + line;
}

function lineFlagAt(old, number) {
  if (!detail) return;
  // A location can have both source and diff anchors from separate sessions.
  if (!detail.flagsByLine) {
    detail.flagsByLine = new Map();
    for (const flag of detail.flags ?? []) {
      const key = flagLineKey(flag.old, flag.line);
      if (!detail.flagsByLine.has(key)) detail.flagsByLine.set(key, {});
      detail.flagsByLine.get(key)[flag.sourceID ? "source" : "diff"] = flag;
    }
  }
  const at = detail.flagsByLine.get(flagLineKey(old, number));
  return at?.[mode] ?? at?.diff ?? at?.source;
}

function lineFlagAnchor(old, number) {
  return lineFlagAt(old, number) ?? {file: file.id, old, line: number,
    ...(mode === "diff" ? {patchID: detail.patchID} : {sourceID: detail.sourceID})};
}

function sameFlag(a, b) {
  return a.file === b.file && Boolean(a.old) === Boolean(b.old) && a.line === b.line &&
    a.patchID === b.patchID && a.sourceID === b.sourceID;
}

function findingViewKey(item) {
  return item.file + "/" + (item.sourceID ? "source/" + item.sourceID : "diff/" + item.patchID);
}

function flagKey(flag) {
  return findingViewKey(flag) + "/" + flagLineKey(flag.old, flag.line);
}

function isFlagBusy(flag) {
  return pendingFlags.has(flagKey(flag));
}

async function setLineFlag(flag, flagged) {
  if (isFlagBusy(flag)) throw new Error("A change to this flag is still being saved.");
  const key = flagKey(flag);
  pendingFlags.add(key);
  try {
    if (panel === "files" && detail && file.id === flag.file) syncLineFlagControls(flag);
    const {file: id, old, line, patchID, sourceID} = flag;
    await api("flags", {method: "POST", headers: {"Content-Type": "application/json"},
      body: JSON.stringify({file: id, old: Boolean(old), line, patchID, sourceID, flagged})});
    flagsVersion++;
    if (detail && file?.id === id && (sourceID ? sourceID === detail.sourceID : patchID === detail.patchID)) {
      detail.flags = (detail.flags ?? []).filter(f => !sameFlag(f, flag));
      if (flagged) detail.flags.push(flag);
      delete detail.flagsByLine;
    }
  } finally {
    pendingFlags.delete(key);
    if (panel === "files" && detail && file.id === flag.file) syncLineFlagControls(flag);
  }
  await findingsNotes?.flagChanged(flag, flagged);
}

function renderTree() {
  const tree = byId("tree");
  byId("changed").setAttribute("aria-pressed", fileScope === "changed");
  byId("all").setAttribute("aria-pressed", fileScope === "all");
  if (!review) return;
  const query = byId("filter").value.trim().toLowerCase();
  if (tree.dataset.scope === fileScope && tree.dataset.query === query) {
    tree.querySelector('[aria-current="true"]')?.removeAttribute("aria-current");
    if (panel === "module") {
      byId("module-" + moduleName)?.querySelector("summary").setAttribute("aria-current", "true");
    } else if (panel === "files" && file) {
      const group = byId("module-" + file.module);
      if (group) group.open = true;
      byId("file-" + file.id)?.setAttribute("aria-current", "true");
    }
    return;
  }
  tree.dataset.scope = fileScope;
  tree.dataset.query = query;
  tree.replaceChildren();
  scopeModules.clear();
  for (const f of treeFiles) {
    if (!matchesScope(f)) continue;
    if (!scopeModules.has(f.module)) scopeModules.set(f.module, []);
    scopeModules.get(f.module).push(f);
  }
  for (const [name, scopedFiles] of scopeModules) {
    const files = query ? scopedFiles.filter(f => f.path.toLowerCase().includes(query)) : scopedFiles;
    if (!files.length) continue;
    const container = element("div", "module-tree-group");
    const label = element("label", "module-review-target");
    const check = element("input", "review-check");
    check.type = "checkbox";
    check.id = "review-module-" + name;
    check.setAttribute("aria-label", (fileScope === "changed" ? "All changed files in " : "All files in ") + name + " reviewed");
    check.addEventListener("change", () => setScopeReviewed(check, name));
    label.append(check);
    const group = element("details");
    group.id = "module-" + name;
    group.open = expanded.has(name) || Boolean(query);
    const heading = element("summary");
    const link = element("a", "module-link", name);
    link.setAttribute("href", routeURL({panel: "module", path: name}));
    link.tabIndex = -1; // The summary already provides the module's keyboard stop.
    const arrow = element("span", "module-disclosure");
    arrow.setAttribute("aria-hidden", "true");
    heading.append(arrow, link, element("small", "", files.length));
    if (panel === "module" && moduleName === name) heading.setAttribute("aria-current", "true");
    heading.addEventListener("click", event => {
      if (!plainClick(event)) return;
      // Make the first file reachable before the deferred details toggle event.
      if (!group.open) populate();
      if (arrow.contains(event.target)) return; // Let the native disclosure toggle.
      if (panel === "module" && moduleName === name) {
        // A link inside a summary has its own native action. Treat an ordinary
        // click on the current module name the same as clicking the disclosure.
        if (link.contains(event.target)) {
          event.preventDefault();
          group.open = !group.open;
        }
        return;
      }
      event.preventDefault();
      showModule(name, event.detail === 0);
    });
    group.append(heading);
    // Keep the current file reachable by keyboard and populate other modules on expansion.
    function populate() {
      if (group.children.length > 1) return;
      const list = document.createDocumentFragment();
      for (const f of files) {
        const row = fileLink(f, "file-row");
        row.id = "file-" + f.id;
        row.setAttribute("aria-description", reviewDescription(f));
        row.setAttribute("aria-keyshortcuts", "Space");
        row.addEventListener("keydown", event => {
          if (event.key !== " " || event.shiftKey || event.ctrlKey || event.altKey || event.metaKey ||
              event.isComposing || event.defaultPrevented) return;
          event.preventDefault();
          if (!event.repeat) setReviewed(f, !f.reviewed);
        });
        const label = f.path.startsWith(name + "/") ? f.path.slice(name.length + 1) : f.path;
        row.title = f.path + " (" + statuses[f.status][0] + ")";
        row.setAttribute("aria-label", row.title);
        row.setAttribute("aria-current", panel === "files" && file?.id === f.id);
        row.append(element("span", "path", label));
        if (f.status !== "=") row.append(element("span", "flag " + statuses[f.status][1], f.status));
        const entry = element("div", "file-entry");
        entry.append(reviewCheckbox(f), row);
        list.append(entry);
      }
      group.append(list);
    }
    if (group.open || file?.module === name) populate();
    group.addEventListener("toggle", () => {
      if (!group.isConnected) return;
      if (group.open) populate();
      if (!query) {
        if (group.open) expanded.add(name);
        else expanded.delete(name);
      }
    });
    container.append(label, group);
    tree.append(container);
  }
  updateReviewProgress();
  if (!tree.childElementCount) {
    tree.append(element("p", "tree-empty", query ? "No matching files." : "No files in this scope."));
  }
}

function focusTreeRow(row) {
  if (window.matchMedia("(max-width: 750px)").matches) mobileTree(true);
  row.focus({preventScroll: true});
  row.scrollIntoView({block: "nearest", inline: "nearest"});
}

function focusCurrentTreeRow() {
  const currentFile = panel === "module" ? null : file;
  const row = currentFile && byId("file-" + currentFile.id);
  if (row) {
    row.closest("details").open = true;
    focusTreeRow(row);
    return;
  }
  const group = byId("module-" + (currentFile?.module || moduleName));
  focusTreeRow(group?.querySelector("summary") || byId("tree").querySelector("summary") || byId("filter"));
}

function moveTreeFocus(event) {
  const rows = Array.from(byId("tree").querySelectorAll("summary, details[open] .file-row"));
  if (!rows.length) return;
  const down = event.key === "ArrowDown";
  const focus = document.activeElement;
  const moduleHeading = focus?.closest(".module-review-target")?.parentNode.querySelector("summary");
  let index = rows.indexOf(moduleHeading || focus?.closest(".file-entry")?.querySelector(".file-row") || focus);
  if (index < 0 && event.target !== byId("filter")) {
    index = rows.findIndex(row => row.getAttribute("aria-current") === "true");
  }
  if (index < 0) index = down ? 0 : rows.length - 1;
  else index = Math.max(0, Math.min(rows.length - 1, index + (down ? 1 : -1)));

  event.preventDefault();
  focusTreeRow(rows[index]);
}

function empty(title, message, action) {
  const box = element("div", "empty");
  box.append(element("h1", "", title));
  if (message) box.append(element("p", "", message));
  if (action) box.append(action);
  view.replaceChildren(box);
  view.setAttribute("aria-busy", "false");
}

function problem(error, retry, target = view) {
  const message = element("p", "problem", error.message);
  message.setAttribute("role", "alert");
  target.replaceChildren(message);
  if (retry) target.append(button("Try again", "", retry));
  target.setAttribute("aria-busy", "false");
}

function hasNoteText(comment) {
  // Match Go's strings.TrimSpace when checking whether a comment can be saved.
  return /\P{White_Space}/u.test(comment);
}

function dirtyDraft() {
  if (!draft) return false;
  if (!draft.original) return hasNoteText(draft.comment);
  return draft.comment !== draft.initialComment || draft.range !== draft.initialRange;
}

function confirmDialog(dialogId, keepId, confirmId) {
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

async function canLeave() {
  const draftDialog = byId("discard-draft");
  if (draftDialog.open || draft?.saving) return false;
  if (dirtyDraft()) {
    const discard = await confirmDialog("discard-draft", "keep-editing", "confirm-discard");
    if (!discard) {
      if (!document.activeElement?.matches(".editor input,.editor textarea")) {
        byId("note-comment")?.focus({preventScroll: true});
      }
      return false;
    }
  }
  if (draft) {
    byId("note-editor")?.remove();
    const original = draft.original && byId("note-" + draft.original.id);
    if (original) original.hidden = false;
    draft = null;
    view.querySelector(".codegrid")?.dispatchEvent(new Event("draftchange"));
  }
  return true;
}

function changedFileView() {
  return file && file.status !== "=" && mode === "source" ? "full" : "diff";
}

function fileRoute(f, target) {
  const route = {panel: "file", path: f.path, view: f.status === "=" ? "full" : changedFileView()};
  const coordinate = target?.flag || target?.coordinate;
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

// Keep the index of the displayed view so declining Back or Forward can
// return to its original entry without throwing away the forward history.
let displayedEntry, browserEntry, checkingHistory = false;

function recordRoute(route, index) {
  const path = routePath(route);
  if (index === undefined) {
    if (displayedEntry?.path === path) return;
    index = (displayedEntry?.index ?? -1) + 1;
    window.history.pushState({reviewIndex: index}, "", access.project + path);
  } else {
    window.history.replaceState({reviewIndex: index}, "", access.project + path);
  }
  // An anchored entry restores its target after the asynchronous file render.
  window.history.scrollRestoration = route.note || route.line ? "manual" : "auto";
  browserEntry = displayedEntry = {path, index};
}

function openRoute(route, index) {
  if (route?.panel === "modules") return showModules(index);
  if (route?.panel === "agents") return showAgents(route.run, index);
  if (route?.panel === "files") return showFiles(index);
  if (route?.panel === "module") {
    const members = treeFiles.filter(f => f.module === route.path);
    if (members.length) {
      if (!members.some(matchesScope)) fileScope = "all";
      const filter = byId("filter");
      const query = filter.value.trim().toLowerCase();
      if (query && !members.some(f => matchesScope(f) && f.path.toLowerCase().includes(query))) filter.value = "";
      return showModule(route.path, false, index);
    }
  }
  if (route?.panel === "file") {
    const f = fileByPath.get(route.path);
    if (f) {
      const destination = {...route, view: f.status === "=" || route.view === "full" ? "full" : "diff"};
      if (panel === "files" && file === f && detail) {
        setFileView(destination, index);
        setWarning([detail.warning, detail.flagWarning].filter(Boolean).join(" "));
        showFileTarget(destination);
        return;
      }
      return openFile(f, undefined, false, index, destination);
    }
  }
  return showFindings(index, route?.panel === "findings" ? "" : "This link does not match a page in this review.", route?.panel === "findings" ? route : undefined);
}

async function followHistory() {
  if (!displayedEntry) return; // Startup will read the current URL after the catalog arrives.
  const history = window.history;
  const path = currentRoutePath();
  let index = history.state?.reviewIndex;
  if (index === undefined) {
    // A browser history entry can predate our navigation state.
    index = browserEntry.index + 1;
    history.replaceState({reviewIndex: index}, "");
  }
  if (index === browserEntry.index && path === browserEntry.path) return;
  browserEntry = {index, path};
  if (checkingHistory) return;
  checkingHistory = true;
  try {
    while (browserEntry.index !== displayedEntry.index || browserEntry.path !== displayedEntry.path) {
      const entry = browserEntry;
      const route = parseRoute(entry.path);
      if (!await canLeave()) {
        if (browserEntry.index !== displayedEntry.index) history.go(displayedEntry.index - browserEntry.index);
        return;
      }
      // Recheck the destination if Back or Forward was used again during a dialog.
      if (entry === browserEntry) {
        openRoute(route, entry.index);
        return;
      }
    }
  } finally {
    checkingHistory = false;
  }
}

window.addEventListener("popstate", followHistory);

async function showFiles(index) {
  if (!review) return;
  if (file && matchesScope(file)) return openFile(file, undefined, false, index);
  const next = (moduleName && treeFiles.find(f => f.module === moduleName && matchesScope(f))) ||
    treeFiles.find(matchesScope);
  if (next) return showModule(next.module, false, index);
  if (index === undefined && !await canLeave()) return;
  const request = ++loadNumber;
  file = detail = null;
  recordRoute({panel: "files"}, index);
  refreshFileLinks();
  if (noteScope === "file") noteScope = "all";
  selectPanel("files");
  renderTree();
  if (treeFiles.length) {
    empty("No changed dependency files", "", button("Browse all files", "action", () => changeScope("all")));
  } else {
    empty("No dependency files", "The selected review contains no dependency files.");
  }
  try {
    const warning = (await api("review")).warning;
    if (request === loadNumber) setWarning(warning);
  } catch (error) {
    if (request === loadNumber) problem(error, () => showFiles());
  }
}

async function changeScope(scope) {
  if (scope === fileScope || !review) return;
  if (panel === "files" && scope === "changed" && file?.status === "=" && !await canLeave()) return;
  fileScope = scope;
  if ((panel === "files" && (!file || !matchesScope(file))) ||
      (panel === "module" && !treeFiles.some(f => f.module === moduleName && matchesScope(f)))) showFiles();
  else renderTree();
}

async function openFile(f, target, editing = false, index, destination = fileRoute(f, target)) {
  const reopening = panel === "files" && file?.id === f.id;
  if (reopening && target?.line && focusReportedLine(target.line)) {
    recordRoute({...fileRoute(f), line: target.line}, index);
    setWarning(detail.warning);
    return;
  }
  if (index === undefined && !await canLeave()) return;
  const previous = file;
  const scrollTop = byId("main").scrollTop;
  const pageTop = window.scrollY;
  const request = ++loadNumber;
  const coordinate = target?.flag || target?.coordinate;
  mode = destination.view === "full" ? "source" : "diff";
  file = f;
  detail = null;
  recordRoute(destination, index);
  refreshFileLinks();
  selectPanel("files");
  const reviewing = aiReview;
  if (!matchesScope(f)) fileScope = "all";
  if (!f.path.toLowerCase().includes(byId("filter").value.trim().toLowerCase())) byId("filter").value = "";
  expanded.add(f.module);
  mobileTree(false);
  renderTree();
  view.setAttribute("aria-busy", "true");
  view.replaceChildren(element("p", "empty", "Opening " + f.path + "…"));
  try {
    let data, version, flagVersion, wasReviewing;
    do {
      version = fileNotesVersion;
      flagVersion = flagsVersion;
      wasReviewing = reviewing?.isRunning();
      data = await api("file?id=" + f.id);
      if (request !== loadNumber) return;
      // The response can contain notes read just before a write finished.
    } while (version !== fileNotesVersion || flagVersion !== flagsVersion || (wasReviewing && !reviewing.isRunning()));
    detail = data;
    setWarning([data.warning, data.flagWarning].filter(Boolean).join(" "));
    if (target?.line && target.preferDiff && mode === "diff" && !data.rows.some(row => row.new === target.line)) {
      mode = "source";
      destination = {...destination, view: "full"};
      recordRoute(destination, displayedEntry.index);
      refreshFileLinks();
    }
    // Keep expanded entries when jumping to a call site in the open file.
    if (data.capabilityPackage) {
      capabilities ??= fileCapabilities(f);
      capabilities.load(data.capabilityReport);
      data.capabilityReport = capabilities.report ?? data.capabilityReport;
    }
    view.setAttribute("aria-busy", "false");
    renderFile();
    if (coordinate && target.flag && !detail.flags?.some(item => sameFlag(item, coordinate))) {
      recordRoute(fileRoute(f), displayedEntry.index);
      setWarning(detail.flagWarning || "This flag is no longer available for this comparison.");
    } else if (coordinate && (coordinate.sourceID ? coordinate.sourceID !== data.sourceID : coordinate.patchID !== data.patchID)) {
      recordRoute(fileRoute(f), displayedEntry.index);
      setWarning("The file has changed. Reopen Findings to refresh this location.");
    } else if (target?.line) {
      if (!focusReportedLine(target.line)) setWarning("The reported line is outside this working file.");
    } else if (destination.note || destination.line) {
      const gutter = showFileTarget(destination, editing);
      if (gutter && editing && target?.flag) await addDraft(gutter, gutter, null, target.flag);
    } else if (reopening) {
      byId("main").scrollTop = scrollTop;
      window.scrollTo(window.scrollX, pageTop);
    } else {
      byId("main").scrollTop = 0;
      if (previous && window.matchMedia("(max-width: 750px)").matches) byId("main").scrollIntoView({block: "start"});
    }
  } catch (error) {
    if (request !== loadNumber) return;
    if (error.cause?.status === 409 && !f.generatedManifest) staleReview(f);
    problem(error, () => openFile(f, target, editing, undefined, destination));
  }
}

function showFileTarget(route, editing = false) {
  if (route.note) {
    showFileNote(route.note, editing);
  } else if (route.line) {
    ensureSourceLine(route.line);
    const gutter = byId(gutterID(route.old, route.line));
    if (!gutter) {
      setWarning("This line is outside the current view.");
      return;
    }
    gutter.focus({preventScroll: true});
    gutter.scrollIntoView({block: "center"});
    return gutter;
  }
}

function showFileNote(id, editing = false) {
  const n = detail.notes.find(note => note.id === id);
  if (!n) {
    setWarning("This note was removed. Open Findings to refresh the list.");
    return;
  }
  ensureSourceLine(mode === "source" && n.old && n.otherStart ? n.otherStart : n.start);
  const anchor = byId("note-" + n.id);
  if (!anchor) {
    setWarning(mode === "source" ? "This note starts outside the full file." :
      "This note starts outside the diff. Edit its range to place it on a displayed line.");
  }
  if (editing) editNote(n);
  else if (anchor) {
    anchor.tabIndex = -1;
    anchor.focus({preventScroll: true});
    anchor.scrollIntoView({block: "center"});
  }
}

function locationOf(n, dash = "-") {
  const span = (start, end) => start === end ? String(start) : start + dash + end;
  const first = span(n.start, n.end);
  if (!n.otherStart) return (n.old ? "old " : "") + first;
  return (n.old ? "old " : "new ") + first + " → " +
    (n.old ? "new " : "old ") + span(n.otherStart, n.otherEnd);
}

function locationLabel(n, historical = false) {
  if (n.otherStart) return (historical ? "Original " : "") + locationOf(n, "–");
  const side = historical ? (n.old ? "Original base" : "Original working-tree") : (n.old ? "Base" : "");
  const label = side ? side + " line" : "Line";
  return n.start === n.end ? label + " " + n.start : label + "s " + n.start + "–" + n.end;
}

// Keep a plain hyphen in searchable and copied text. CSS draws the en dash.
function rangeText(label) {
  const [first, ...rest] = label.split("–");
  if (!rest.length) return first;
  const text = element("span", "", first);
  for (const part of rest) text.append(element("span", "range-dash", "-"), part);
  return text;
}

function gutterID(old, number) {
  return "line-" + (old ? "base-" : "working-") + number;
}

function focusReportedLine(number) {
  ensureSourceLine(number);
  const row = byId(gutterID(false, number))?.closest(".line");
  if (!row) return false;
  const previous = byId("reported-line");
  if (previous) {
    previous.id = "";
    previous.removeAttribute("tabindex");
  }
  row.id = "reported-line";
  row.tabIndex = -1;
  row.focus({preventScroll: true});
  row.scrollIntoView({block: "center"});
  return true;
}

function focusLine(old, number) {
  ensureSourceLine(number);
  (byId(gutterID(old, number)) || view.querySelector('.switch button[aria-pressed="true"]'))?.focus({preventScroll: true});
}

function rowFlagTarget(mark) {
  const old = Number(mark.dataset.base), current = Number(mark.dataset.working);
  // One marker per displayed row. A context row may also have a flag on its base number.
  return (current && lineFlagAt(false, current)) || (old && lineFlagAt(true, old)) ||
    lineFlagAnchor(!current, current || old);
}

function updateRowFlag(mark) {
  const target = rowFlagTarget(mark);
  const flagged = Boolean(lineFlagAt(target.old, target.line));
  const where = (target.old ? "base" : "working") + " line " + target.line;
  mark.setAttribute("aria-label", "Flag " + where + " for follow-up");
  mark.setAttribute("aria-pressed", flagged);
  mark.disabled = Boolean(detail.flagWarning);
  mark.setAttribute("aria-disabled", mark.disabled || isFlagBusy(target));
  mark.title = flagged ? "Remove flag from " + where : "Flag " + where + " for follow-up";
}

function rowFlag(old, current) {
  const mark = button("", "line-flag flag-pennant", async () => {
    const target = rowFlagTarget(mark);
    if (mark.disabled || isFlagBusy(target)) return;
    try {
      await setLineFlag(target, !lineFlagAt(target.old, target.line));
    } catch (error) {
      if (panel === "files" && file?.id === target.file) setWarning(error.message);
    }
  });
  mark.tabIndex = -1; // The same action is available from the line number's editor.
  mark.dataset.base = old || "";
  mark.dataset.working = current || "";
  updateRowFlag(mark);
  return mark;
}

function syncLineFlagControls(flag) {
  if (!detail || panel !== "files" || (flag && flag.file !== file.id)) return;
  if (flag) {
    const mark = byId(gutterID(flag.old, flag.line))?.closest(".line").querySelector(".line-flag");
    if (mark) updateRowFlag(mark);
  } else {
    for (const mark of view.querySelectorAll(".line-flag")) updateRowFlag(mark);
  }
  byId("note-editor")?.dispatchEvent(new Event("flagchange"));
}

const draftRangeHint = "Select another line number to extend the range.";

function selectedRange(first, last) {
  if (!first || !last || first.dataset.hunk !== last.dataset.hunk) return null;
  const old = first.dataset.side === "base";
  const a = Number(first.value), b = Number(last.value);
  if (first.dataset.side === last.dataset.side) return {old, start: Math.min(a, b), end: Math.max(a, b)};

  // The sides have independent line numbers. Order mixed endpoints by diff row
  // and collect the lines on each side, including both numbers on context rows.
  const i = Number(first.closest(".line").dataset.diffIndex), j = Number(last.closest(".line").dataset.diffIndex);
  if (i > j) return selectedRange(last, first);
  if (i === j) return {old: false, start: detail.rows[i].new, end: detail.rows[i].new};
  const range = {old, start: a, end: a, otherStart: 0, otherEnd: b};
  for (let k = i; k <= j; k++) {
    const row = detail.rows[k];
    const own = old ? row.old : row.new;
    if (own) range.end = own;
    if (!range.otherStart) range.otherStart = old ? row.new : row.old;
  }
  return range;
}

function draftSelection(text) {
  const parts = text.trim().split(/\s*(?:→|->)\s*/);
  const spans = parts.map(part => /^(?:(old|new)\s+)?(\d+)(?:\s*[-–]\s*(\d+))?$/.exec(part));
  if (spans.length > 2 || spans.some(m => !m)) return null;
  const [a, b] = spans;
  const old = a[1] === "old" || (!a[1] && file.status === "D");
  const start = Number(a[2]), end = Number(a[3] || a[2]);
  if (!b) return {old, start, end};
  if (mode !== "diff" || !a[1] || !b[1] || a[1] === b[1]) return null;
  const otherStart = Number(b[2]), otherEnd = Number(b[3] || b[2]);
  const range = selectedRange(byId(gutterID(old, start)), byId(gutterID(!old, otherEnd)));
  return range?.old === old && range.start === start && range.end === end &&
    range.otherStart === otherStart && range.otherEnd === otherEnd ? range : null;
}

async function addDraft(first, last = first, original = null, fromFlag = null) {
  const extending = draft && !draft.original && !original && (first === last || dirtyDraft());
  if (extending) {
    if (draft.saving) return;
    if (first.dataset.hunk !== draft.anchor.dataset.hunk) {
      byId("range-hint").textContent = "Choose an end line in the same hunk.";
      return;
    }
    if (first === last) first = draft.anchor;
  } else if (!await canLeave()) return;
  const selection = original || selectedRange(first, last);
  if (!selection) return;
  const {old, start} = selection;
  ensureSourceLine(start);
  const range = locationOf(selection);
  if (extending) Object.assign(draft, {anchor: first, old, start, range});
  else {
    const comment = original?.rawComment || "";
    draft = {original, old, anchor: first, start, range, comment, initialRange: range, initialComment: comment, fromFlag};
    if (!original && !selection.otherStart && selection.start === selection.end) draft.flag = lineFlagAt(old, start);
  }
  const grid = view.querySelector(".codegrid");
  const form = extending ? byId("note-editor") : editor();
  if (extending) {
    byId("note-range").value = range;
    form.dispatchEvent(new Event("flagchange"));
    const hint = byId("range-hint");
    if (hint.textContent !== draftRangeHint) hint.textContent = draftRangeHint;
  }
  const note = original && byId("note-" + original.id);
  const row = byId(gutterID(old, start))?.closest(".line");
  if (note) {
    note.before(form);
    note.hidden = true;
  } else if (row) row.before(form);
  else grid.prepend(form);
  grid.dispatchEvent(new Event("draftchange"));
  const field = byId("note-comment");
  field.focus({preventScroll: true});
  field.scrollIntoView({block: "nearest"});
}

function editNote(n) {
  if ((n.sourceID && mode === "diff") || (n.otherStart && mode === "source")) return openFile(file, n, true);
  addDraft(null, null, n);
}

function fitComment() {
  const comment = byId("note-comment");
  if (!comment) return;
  const style = getComputedStyle(comment);
  comment.rows = 1;
  const padding = parseFloat(style.paddingTop) + parseFloat(style.paddingBottom);
  comment.rows = Math.ceil((comment.scrollHeight - padding) / parseFloat(style.lineHeight));
}

function writeNote(action, n, range, comment) {
  const {patchID, sourceID} = n ?? (mode === "source" ? {sourceID: detail.sourceID} : {patchID: detail.patchID});
  return api("notes", {
    method: "POST",
    headers: {"Content-Type": "application/json"},
    body: JSON.stringify({action, file: n?.file ?? file.id, patchID, sourceID, id: n?.id, version: n?.version, range, comment})
  });
}

function removeAnnotation(n, focus) {
  detail.notes = detail.notes.filter(note => note.id !== n.id);
  byId("note-" + n.id)?.remove();
  byId("outside-note-" + n.id)?.closest("li").remove();
  renderAnnotations(view.querySelector(".codegrid"));
  if (focus && document.activeElement === document.body) {
    if (mode === "source" && n.old && n.otherStart) focusLine(false, n.otherStart);
    else focusLine(n.old, n.start);
  }
}

function disableNoteActions(actions, disabled) {
  for (const control of actions?.querySelectorAll("button") ?? []) control.disabled = disabled;
}

async function changeSavedNote(action, n) {
  const id = "note-actions-" + n.id;
  disableNoteActions(byId(id), true);
  const write = writeNote(action, n);
  pendingNotes.set(n.id, write);
  try {
    const updated = await write;
    if (panel === "files" && file?.id === n.file) fileNotesVersion++;
    return updated;
  } finally {
    pendingNotes.delete(n.id);
    // A mode or filter change may have replaced the original buttons.
    disableNoteActions(byId(id), false);
  }
}

function noteActions(n, onEdit, onStatusChange) {
  const actions = element("span", "note-actions");
  actions.id = "note-actions-" + n.id;
  actions.setAttribute("role", "group");
  const location = locationLabel(n).toLowerCase();
  actions.setAttribute("aria-label", "Note actions for " + location);
  function showError(error, request) {
    const current = byId(actions.id);
    if (current) {
      const message = element("span", "problem", error.message);
      message.setAttribute("role", "alert");
      (current.querySelector(".delete-prompt") ?? current).append(message);
    } else if (request === loadNumber) setWarning(error.message);
  }
  const toggle = button(n.resolved ? "Reopen" : "Resolve", "resolve-note", async () => {
    if (pendingNotes.has(n.id)) return;
    const request = loadNumber;
    actions.querySelector(".problem")?.remove();
    try {
      const updated = await changeSavedNote(n.resolved ? "reopen" : "resolve", n);
      if (n.redFlag) fetchNotes(true);
      const status = {resolved: Boolean(updated.resolved), version: updated.version};
      const focus = request === loadNumber && (document.activeElement === document.body || actions.contains(document.activeElement));
      if (panel === "files" && file?.id === n.file) {
        updateAnnotationStatus(n.id, status, focus);
      } else if (panel === "findings") {
        if (request === loadNumber) {
          Object.assign(n, status);
          onStatusChange(focus);
        } else findingsNotes?.loadNotes();
      }
    } catch (error) {
      showError(error, request);
    } finally {
      if (toggle.isConnected && document.activeElement === document.body) toggle.focus({preventScroll: true});
    }
  });
  const edit = button("Edit", "", onEdit);
  const more = element("button", "more-actions", "⋯");
  more.type = "button";
  more.title = "More actions";
  more.setAttribute("aria-label", "More actions for " + location);
  more.setAttribute("aria-haspopup", "menu");
  const menu = element("span", "note-menu");
  menu.popover = "auto";
  menu.setAttribute("role", "menu");
  menu.setAttribute("aria-label", "Note actions");
  more.popoverTargetElement = menu;
  const controls = [toggle, edit, more, menu];
  const remove = button("Delete note…", "", () => {
    menu.hidePopover();
    const prompt = element("span", "delete-prompt");
    prompt.setAttribute("role", "group");
    prompt.setAttribute("aria-label", "Delete note on " + location);
    const cancel = button("Cancel", "", () => {
      actions.replaceChildren(...controls);
      more.focus({preventScroll: true});
    });
    const accept = button("Delete note", "danger", async () => {
      if (pendingNotes.has(n.id)) return;
      const request = loadNumber;
      accept.textContent = "Deleting…";
      prompt.querySelector(".problem")?.remove();
      try {
        await changeSavedNote("delete", n);
      } catch (error) {
        accept.textContent = "Delete note";
        showError(error, request);
        return;
      }
      if (aiReview?.fileID === n.file) aiReview.noteDeleted(n.id);
      if (panel === "findings") {
        await findingsNotes?.loadNotes();
        if (request === loadNumber && document.activeElement === document.body) byId("notes-heading").focus({preventScroll: true});
      } else {
        fetchNotes(true);
        if (panel === "files" && file?.id === n.file && detail) removeAnnotation(n, request === loadNumber);
      }
    });
    prompt.append(element("span", "", "Delete this note?"), cancel, accept);
    prompt.addEventListener("keydown", e => {
      if (e.key === "Escape") { e.preventDefault(); cancel.click(); }
    });
    actions.replaceChildren(prompt);
    cancel.focus({preventScroll: true});
  });
  remove.setAttribute("role", "menuitem");
  remove.autofocus = true;
  menu.append(remove);
  more.addEventListener("keydown", e => {
    if (e.key === "ArrowDown" || e.key === "ArrowUp") {
      e.preventDefault();
      more.click();
    }
  });
  menu.addEventListener("keydown", e => {
    if (e.key === "Tab") {
      menu.hidePopover();
      more.focus({preventScroll: true});
    } else if (["ArrowDown", "ArrowUp", "Home", "End"].includes(e.key)) {
      e.preventDefault();
      remove.focus();
    }
  });
  if (!CSS.supports("position-area", "bottom span-left")) {
    menu.addEventListener("beforetoggle", e => {
      if (e.newState !== "open") return;
      const rect = more.getBoundingClientRect();
      menu.style.right = (document.documentElement.clientWidth - rect.right) + "px";
      const above = rect.bottom > window.innerHeight / 2;
      menu.style.top = above ? "auto" : rect.bottom + "px";
      menu.style.bottom = above ? (window.innerHeight - rect.top) + "px" : "auto";
    });
  }
  actions.append(...controls);
  if (pendingNotes.has(n.id)) disableNoteActions(actions, true);
  return actions;
}

function editor() {
  const active = draft;
  const form = element("form", "editor");
  form.id = "note-editor";
  const rangeLabel = element("label", "", "Line or range");
  const range = element("input");
  range.id = "note-range";
  range.value = active.range;
  range.required = true;
  range.placeholder = "14-18";
  range.addEventListener("input", () => {
    active.range = range.value;
    updateSubmit();
  });
  rangeLabel.append(range);
  const location = element("div", "editor-range");
  location.append(rangeLabel);
  if (!active.original) {
    const hint = element("small", "range-hint", draftRangeHint);
    hint.id = "range-hint";
    hint.setAttribute("role", "status");
    range.setAttribute("aria-describedby", hint.id);
    location.append(hint);
  }
  const commentLabel = element("label", "", active.original ? "Edit note" : "Add note");
  commentLabel.htmlFor = "note-comment";
  if (active.original?.tool) commentLabel.append(" ", toolLabel(active.original));
  const comment = element("textarea");
  comment.id = "note-comment";
  comment.value = active.comment;
  comment.addEventListener("input", () => {
    active.comment = comment.value;
    updateSubmit();
  });
  if (!CSS.supports("field-sizing", "content")) {
    requestAnimationFrame(fitComment);
    comment.addEventListener("input", fitComment);
  }
  const actions = element("footer");
  const submit = element("button", "save");
  submit.type = "submit";
  const cancel = button("Cancel", "quiet", async () => {
    if (!await canLeave()) return;
    focusLine(active.old, active.start);
  });
  actions.append(submit, cancel);
  function selectedFlag() {
    const r = draftSelection(range.value);
    if (!r || r.otherStart || r.start !== r.end || r.start < 1) return null;
    if (mode === "source" ? r.old !== (file.status === "D") || r.start > detail.source.length :
        !byId(gutterID(r.old, r.start))) return null;
    return lineFlagAnchor(r.old, r.start);
  }
  function updateSubmit() {
    const hasText = hasNoteText(comment.value);
    const target = !hasText && !active.original && !file.generatedManifest && !detail.flagWarning ? selectedFlag() : null;
    const label = target ? (lineFlagAt(target.old, target.line) ? "Remove flag" : "Flag line") : "Save note";
    submit.textContent = label;
    submit.title = label + " (Ctrl or Command + Enter)";
    submit.disabled = Boolean(active.saving || (target ? isFlagBusy(target) : !hasText));
    comment.required = !target;
    return target;
  }
  function busy(value) {
    active.saving = cancel.disabled = range.disabled = comment.disabled = value;
    updateSubmit();
  }
  function failed(error) {
    busy(false);
    const message = element("p", "problem", error.message);
    message.setAttribute("role", "alert");
    form.prepend(message);
    comment.focus();
  }
  form.addEventListener("flagchange", updateSubmit);
  updateSubmit();
  form.append(location, commentLabel);
  if (active.original && active.initialComment.replaceAll("\r\n", "\n") !== active.original.comment) {
    const preview = element("details", "escaped-comment");
    const hint = element("summary", "", "This note contains characters escaped in the review. Show their positions.");
    hint.id = "note-escaped-hint";
    comment.setAttribute("aria-describedby", hint.id);
    preview.append(hint, element("p", "comment", active.original.comment));
    form.append(preview);
  }
  form.append(comment, actions);
  form.addEventListener("keydown", e => {
    if (e.key === "Escape") { e.preventDefault(); cancel.click(); }
    if (e.key === "Enter" && (e.ctrlKey || e.metaKey)) { e.preventDefault(); form.requestSubmit(); }
  });
  form.addEventListener("submit", async e => {
    e.preventDefault();
    const target = updateSubmit();
    if (submit.disabled) return;
    busy(true);
    form.querySelector(".problem")?.remove();
    const current = file;
    try {
      if (target) {
        await setLineFlag(target, !lineFlagAt(target.old, target.line));
        busy(false);
        if (await canLeave()) focusLine(target.old, target.line);
        return;
      }
      await writeNote(active.original ? "edit" : "add", active.original, range.value, comment.value);
    } catch (error) {
      failed(error);
      return;
    }
    let warning;
    let remove = active.fromFlag;
    if (!remove && active.flag) {
      const r = draftSelection(range.value);
      const f = active.flag;
      if (r && (Boolean(f.old) === r.old ? r.start <= f.line && f.line <= r.end :
          r.otherStart <= f.line && f.line <= r.otherEnd)) remove = f;
    }
    if (remove) {
      try {
        await setLineFlag(remove, false);
      } catch (error) {
        warning = "Note saved. Could not clear its follow-up flag. " + error.message;
      }
    }
    if (!active.original) fetchNotes(true);
    draft = null;
    const route = parseRoute(displayedEntry.path);
    const destination = route.note && route.note === active.original?.id ? route : fileRoute(current);
    await openFile(current, undefined, false, displayedEntry.index, destination);
    if (warning && panel === "files" && file?.id === current.id) setWarning(warning);
  });
  return form;
}

function updateAnnotationStatus(id, status, focus) {
  const note = detail?.notes.find(n => n.id === id);
  if (!note) return;
  Object.assign(note, status);
  const outside = byId("outside-note-" + id);
  if (outside) outside.closest("li").querySelector(".note-badges").replaceChildren(noteBadges(note));
  const current = byId("note-" + id);
  if (!current) return;
  const updated = annotation(note);
  updated.hidden = current.hidden;
  current.replaceWith(updated);
  if (focus && !updated.hidden) updated.querySelector(".resolve-note").focus({preventScroll: true});
}

function annotation(n) {
  const box = element("article", "annotation");
  box.id = "note-" + n.id;
  box.append(noteBody(n, rangeText(locationLabel(n)), noteActions(n, () => editNote(n))));
  return box;
}

function noteBody(n, location, actions) {
  const box = element("div", n.tool ? "note-body tool-note" : "note-body");
  const label = element("strong", "", "Note · ");
  label.append(location);
  const head = element("header");
  head.append(label, noteBadges(n), actions);
  box.append(head, element("p", "comment", noteText(n)));
  return box;
}

function noteText(n) {
  // Earlier reviews stored supporting details separately from the editable comment.
  if (!n.tool) return n.comment;
  const explanation = [n.comment, n.evidence].filter(Boolean).join(" ");
  return [explanation, n.check].filter(Boolean).join("\n\n");
}

function noteRunLink(id) {
  const link = runLink(runName(id), {panel: "agents", run: id});
  link.className = "note-run";
  return link;
}

function redFlagLabel(text) {
  const label = element("span", "red-flag");
  const icon = element("span", "flag-pennant");
  icon.setAttribute("aria-hidden", "true");
  label.append(icon, text);
  label.title = "AI found evidence of malicious behavior or severe security impact. Verify the finding before acting.";
  return label;
}

function toolLabel(n) {
  const provider = review.aiProviders.find(p => p.id === n.tool);
  const label = [provider?.name || n.tool, n.model, n.edited && "(edited)"].filter(Boolean).join(" ");
  return element("span", "tool-label", label);
}

function noteBadges(n) {
  const badges = document.createDocumentFragment();
  if (n.tool) {
    if (n.redFlag) badges.append(redFlagLabel("Red flag"));
    badges.append(toolLabel(n));
  }
  if (runIDPattern.test(n.runID)) badges.append(noteRunLink(n.runID));
  if (n.resolved) badges.append(element("span", "note-status", "Resolved"));
  return badges;
}

function bindLineSelection(grid) {
  let highlighted = [];
  function highlight(range) {
    for (const g of highlighted) g.classList.remove("selected-line");
    highlighted = [];
    if (!range) return;
    function mark(g) {
      g.classList.add("selected-line");
      highlighted.push(g);
    }
    function markSide(old, start, end) {
      if (!(start >= 1 && end >= start)) return;
      const first = byId(gutterID(old, start));
      if (start === end) {
        if (first) mark(first);
      } else if (mode === "source") {
        if (old !== (file.status === "D") || end > detail.source.length) return;
        // A range can span thousands of lines whose gutters are offscreen.
        for (const g of grid.querySelectorAll("button.gutter")) {
          if (start <= g.value && g.value <= end) mark(g);
        }
      } else if (first && first.dataset.hunk === byId(gutterID(old, end))?.dataset.hunk) {
        for (let i = start; i <= end; i++) mark(byId(gutterID(old, i)));
      }
    }
    markSide(range.old, range.start, range.end);
    if (range.otherStart) markSide(!range.old, range.otherStart, range.otherEnd);
  }
  function highlightDraft() {
    highlight(draft && draftSelection(draft.range));
  }
  grid.addEventListener("draftchange", highlightDraft);
  grid.addEventListener("input", e => {
    if (e.target.id === "note-range") highlightDraft();
  });

  let drag, suppressClick = false;
  function endpoint(e) {
    const target = document.elementFromPoint(e.clientX, e.clientY);
    const row = target?.closest(".line");
    if (!row || !grid.contains(row) || row.querySelector("button.gutter")?.dataset.hunk !== drag.first.dataset.hunk) return null;
    const side = 'button[data-side="' + drag.first.dataset.side + '"]';
    return target.closest("button.gutter") || row.querySelector(side) || row.querySelector("button.gutter");
  }
  grid.addEventListener("pointerdown", e => {
    const first = e.target.closest("button.gutter");
    if (!first || !e.isPrimary || e.button !== 0) return;
    suppressClick = false;
    if (e.pointerType === "touch") return; // Keep native scrolling; two taps select a range.
    drag = {id: e.pointerId, first, last: first};
    first.classList.add("selecting-range");
    first.setPointerCapture(e.pointerId);
  });
  grid.addEventListener("pointermove", e => {
    if (drag?.id !== e.pointerId) return;
    const last = endpoint(e);
    if (last === drag.last) return;
    drag.last = last;
    highlight(selectedRange(drag.first, last));
  });
  grid.addEventListener("pointerup", e => {
    if (drag?.id !== e.pointerId) return;
    const first = drag.first, last = endpoint(e);
    first.classList.remove("selecting-range");
    drag = null;
    suppressClick = last !== first;
    highlightDraft();
    if (last && last !== first) addDraft(first, last);
  });
  grid.addEventListener("lostpointercapture", e => {
    if (drag?.id !== e.pointerId) return;
    drag.first.classList.remove("selecting-range");
    drag = null;
    highlightDraft();
  });
  grid.addEventListener("click", e => {
    const g = e.target.closest("button.gutter");
    if (g && (!suppressClick || !e.detail)) addDraft(g);
    suppressClick = false;
  });
}

function appendComparison(parent, url) {
  if (url?.startsWith("https://deps.dev/")) {
    const compare = element("a", "action", "Compare on Open Source Insights ↗");
    compare.href = url;
    compare.target = "_blank";
    compare.rel = "noopener noreferrer";
    compare.title = "Compare published module versions and their Capslock capabilities (opens in a new tab)";
    parent.append(compare);
  }
}

async function showModule(name, fromKeyboard = false, index) {
  if (index === undefined && !await canLeave()) return;
  recordRoute({panel: "module", path: name}, index);
  ++loadNumber;
  if (moduleName !== name) {
    moduleScan?.cancel();
    moduleScan = null;
    moduleName = name;
  }
  selectPanel("module");
  const group = byId("module-" + name);
  const open = !fromKeyboard || !group?.open;
  if (open) expanded.add(name);
  else expanded.delete(name);
  if (group) group.open = open;
  if (!fromKeyboard) mobileTree(false);
  renderTree();
  byId("main").scrollTop = 0;
  const module = reviewModules().find(m => m.name === name);
  const launch = button(module?.changed ? "Review module changes" : "Review module", "action", () => activeJob(lastJob) ? showAgents(lastJob.id) : showModules(undefined,name));
  launch.id = "module-review";
  launch.dataset.label = launch.textContent;
  launch.hidden = !module;
  const header = element("div", "review-heading");
  header.append(element("h1", "heading", name), launch);
  appendComparison(header, review.moduleComparisons?.[name]);
  moduleDetails(name, header);
  if (review.vulnerabilities) {
    const vulnerabilities = vulnerabilityPanel(name);
    view.append(vulnerabilities.section);
    vulnerabilities.load();
  }
  view.setAttribute("aria-busy", "false");
  if (!review.capabilities) {
    view.append(element("p", "empty", "Install Capslock and restart vendorseal web to see this module’s capabilities."));
    return;
  }
  moduleScan ??= scanPanel(null, "Capslock", "capabilities?module=" + encodeURIComponent(name),
    "Analyzing capabilities…",
    (data, files, results, compared) => renderModuleCapabilities(name, data, files, results, compared), name);
  moduleScan.section.classList.add("module-capabilities");
  view.append(moduleScan.section);
  moduleScan.load();
}

function renderModuleCapabilities(module, data, files, results, compared) {
  const gains = data.newCapabilities || [];
  if (!compared) {
    const allList = element("div", "module-all");
    for (const item of data.capabilities || []) allList.append(capabilityEntry(item, files, {module, scope: "all"}));
    results.append(allList);
  }
  if (gains.length) {
    const allList = results.querySelector(".module-all");
    const newList = element("div", "module-gains");
    for (const item of gains) newList.append(capabilityEntry(item, files, {module, scope: "new"}));
    // Keep an open working group (and keyboard focus) when the comparison arrives.
    newList.hidden = compared;
    allList.hidden = !compared;
    const toggle = switcher("Module capabilities", [["new", "New capabilities"], ["all", "Capabilities"]],
      compared ? "all" : "new", next => {
        newList.hidden = next !== "new";
        allList.hidden = next !== "all";
        setPressed(toggle, next);
      });
    results.prepend(toggle, newList);
  }
  for (const [label, packages] of [
    ["Packages skipped", compared ? null : data.skipped],
    ["Packages analyzed", compared ? null : data.analyzed],
    ["Call sites unavailable", compared ? null : data.locationWarnings],
    ["Base comparison unavailable", data.comparisonSkipped]
  ]) {
    if (!packages?.length) continue;
    const coverage = element("details", "coverage");
    coverage.append(element("summary", "", label + " (" + packages.length + ")"));
    const list = element("ul");
    for (const item of packages) {
      const row = element("li");
      if (typeof item === "string") row.append(element("code", "", item));
      else row.append(element("code", "", item.package), element("span", "", item.reason));
      list.append(row);
    }
    coverage.append(list);
    results.append(coverage);
  }
  if (data.unavailable) return data.unavailable;
  if (data.comparisonPending) return "Comparing with base…";
  return gains.length || data.skipped?.length || data.comparisonSkipped?.length ? "" : "Capslock found no new package capabilities.";
}

function scanPanel(heading, tool, endpoint, loading, render, subject = heading.textContent, onStatus) {
  const section = element("section", "package-scan");
  section.setAttribute("aria-label", tool + " results for " + subject);
  const header = element("header");
  const snapshots = panel === "module" ? "" : tool === "Capslock" ? (review.base || "HEAD") + " → Working tree" : "Working tree";
  const scopeText = platform => [tool, snapshots, platform, "cgo disabled"].filter(Boolean).join(" · ");
  const scope = element("span", "", scopeText("host platform"));
  if (heading) header.append(heading);
  header.append(scope);
  const status = element("p");
  status.setAttribute("role", "status");
  const results = element("div");
  section.append(header, status, results);

  let request, working, files, loaded = false;
  async function load(report, retry = false) {
    if (loaded || (request && !request.signal.aborted)) return;
    const retryComparison = retry && Boolean(working);
    request = new AbortController();
    const {signal} = request;
    status.textContent = working ? "Comparing with base…" : loading;
    onStatus?.("Scanning…");
    try {
      if (!working) {
        const first = tool === "Capslock" ? endpoint + "&phase=working" : endpoint;
        const data = report ?? await api(first, {signal, method: "POST"});
        if (signal.aborted) return;
        if (data.platform) scope.textContent = scopeText(data.platform);
        files = new Map(review.files.filter(f => f.status !== "D").map(f => [f.path, f]));
        results.replaceChildren();
        status.textContent = render(data, files, results, false);
        if (data.comparisonPending) working = data;
      }
      if (working) {
        const comparison = await api(endpoint + "&phase=comparison", {signal, method: retryComparison ? "POST" : "GET"});
        if (signal.aborted) return;
        const data = {...working, ...comparison, comparisonPending: false};
        status.textContent = render(data, files, results, true);
        working = null;
      }
      loaded = true;
    } catch (error) {
      if (signal.aborted) return;
      onStatus?.("Scan failed", true);
      status.replaceChildren(error.message, " ", button("Try again", "action", () => {
        status.tabIndex = -1;
        status.focus({preventScroll: true});
        load(undefined, true);
      }));
    } finally {
      if (request?.signal === signal) request = null;
    }
  }
  return {section, results, load, cancel: () => request?.abort()};
}

function fileCapabilities(f) {
  const heading = element("h2");
  const notice = element("p", "coverage");
  let report;
  const scan = scanPanel(heading, "Capslock", "capabilities?id=" + f.id, "Analyzing working-tree capabilities…", (data, files, results, compared) => {
    report = data;
    if (panel === "files" && file?.id === f.id && detail) {
      preserveVisibleCodePosition();
      detail.capabilityReport = data;
      aiReview?.updateProvider?.();
      if (!compared || mode === "diff") markCapabilityLines(view.querySelector(".codegrid"), data);
    }
    if (!compared) {
      for (const item of data.capabilities || []) {
        const entry = capabilityEntry(item, files);
        entry.dataset.capability = item.name;
        results.append(entry);
      }
    }
    const gains = new Set(data.gained);
    for (const entry of results.children) entry.classList.toggle("full-file-only", !gains.has(entry.dataset.capability));
    setMode(mode);
    return data.comparisonPending ? "Comparing with base…" : "";
  });
  const {section} = scan;
  section.id = "file-capabilities";
  section.hidden = true;
  section.append(notice);
  const toggle = button("", "action", () => {
    if (mode === "source") fullFileCapabilitiesOpen = !fullFileCapabilitiesOpen;
    else if (collapsedCapabilityFiles.has(f.id)) collapsedCapabilityFiles.delete(f.id);
    else collapsedCapabilityFiles.add(f.id);
    setMode(mode);
  });
  toggle.hidden = true;
  scan.results.id = "file-capability-groups";
  toggle.setAttribute("aria-controls", scan.results.id);
  function setMode(value) {
    const diff = value === "diff";
    heading.textContent = diff ? "Call sites for new package capabilities in this file" : "Capability call sites in this file";
    section.setAttribute("aria-label", heading.textContent);
    section.classList.toggle("diff", diff);
    toggle.textContent = diff ? "New capabilities" : "Capabilities";
    toggle.title = diff ? "Show call sites for capabilities this package gained since the base revision" : "Show capability call sites in this file";
    toggle.hidden = !section.querySelector(diff ? "details:not(.full-file-only)" : "details");
    const open = diff ? !collapsedCapabilityFiles.has(f.id) : fullFileCapabilitiesOpen;
    scan.results.hidden = toggle.hidden || !open;
    notice.textContent = [report?.unavailable, report?.locationWarning,
      diff && report?.comparisonUnavailable && "Base comparison unavailable. " + report.comparisonUnavailable].filter(Boolean).join(" ");
    notice.hidden = !notice.textContent;
    section.hidden = notice.hidden && Boolean(report) && !report.comparisonPending && scan.results.hidden;
    toggle.setAttribute("aria-expanded", !scan.results.hidden);
  }
  return {id: f.id, section, toggle, setMode, load: scan.load, cancel: scan.cancel, get report() { return report; }};
}

// Capability results can expand the panel above a note after the initial jump.
// Compensate only for movement the browser's own scroll anchoring leaves behind.
function preserveVisibleCodePosition() {
  const anchor = document.activeElement;
  if (!anchor?.matches(".annotation, .gutter, #reported-line") || !view.contains(anchor)) return;
  const main = byId("main");
  const mobile = window.matchMedia("(max-width: 750px)").matches;
  const scroller = mobile ? document.scrollingElement : main;
  const viewport = mobile ? {top: 0, bottom: window.innerHeight} : main.getBoundingClientRect();
  const before = anchor.getBoundingClientRect();
  if (before.bottom <= viewport.top || before.top >= viewport.bottom) return;
  // The scan status text is updated just after the report renderer returns.
  queueMicrotask(() => {
    if (!anchor.isConnected || document.activeElement !== anchor) return;
    const shift = anchor.getBoundingClientRect().top - before.top;
    if (Math.abs(shift) >= 1) scroller.scrollTop += shift;
  });
}

function renderVulnerabilities(data, files, results, module) {
  vulnerabilityCount = data.findings.length;
  updateFindingsCount();
  if (module) {
    const release = review.files.find(f => f.module === module && f.newVersion)?.newVersion;
    const owner = release?.split(" => ")[1]?.split(" ")[0] || module;
    data = {...data, findings: data.findings.filter(f => f.module === owner || f.module === module),
      unversioned: data.unversioned?.filter(name => name === module || name === owner)};
  }
  if (data.unversioned?.length) {
    results.append(element("p", "coverage", "govulncheck could not match advisories by version for " + data.unversioned.join(", ") + "."));
  }
  for (const item of data.findings) results.append(vulnerabilityEntry(item, files));
  if (data.findings.length) return "";
  return data.unversioned?.length ? "No known vulnerabilities found in the versioned modules checked." :
    module ? "No known vulnerabilities reported for this module." : "No known vulnerabilities found in the project scan.";
}

function vulnerabilityPanel(module) {
  const section = element("details");
  section.id = "known-vulnerabilities";
  const summary = element("summary");
  const heading = element("h2", "findings-heading", "Known vulnerabilities via govulncheck");
  const result = element("span", "vuln-result");
  result.setAttribute("role", "status");
  const state = element("span", "vuln-state");
  const count = element("span", "vuln-count");
  result.append(count, state);
  heading.append(result);
  summary.append(heading);
  let userToggled = false;
  summary.addEventListener("click", () => { userToggled = true; });
  function setStatus(message, open = false, total) {
    state.textContent = message;
    state.hidden = !message;
    count.hidden = total === undefined;
    count.textContent = total?.toLocaleString() ?? "";
    if (!userToggled) {
      if (!open && section.open && section.contains(document.activeElement)) summary.focus({preventScroll: true});
      section.open = open;
    }
  }
  const scan = scanPanel(element("h3", "", review.project), "govulncheck", "vulnerabilities",
    "Checking the project against the configured Go vulnerability database…", (data, files, results) => {
      vulnerabilityReport = data;
      const message = renderVulnerabilities(data, files, results, module);
      const partial = Boolean(results.querySelector(".coverage"));
      const total = [...results.children].filter(el => el.tagName === "DETAILS").length;
      setStatus(partial ? "Partial scan" : "", partial || total > 0, total);
      return message;
    }, review.project, setStatus);
  section.append(summary, scan.section);
  if (!module) return {section, load: scan.load};
  const start = button("Scan project", "action", () => { start.remove(); scan.load(); });
  return {section, async load() {
    try {
      const report = vulnerabilityReport ?? await api("vulnerabilities");
      if (section.isConnected) scan.load(report);
    } catch (error) {
      if (!section.isConnected) return;
      setStatus(error.cause?.status === 409 ? "Not scanned" : "Scan unavailable");
      scan.results.append(start);
    }
  }};
}

function capabilityName(name) {
  const label = name.toLowerCase().replaceAll("_", " ");
  return label.charAt(0).toUpperCase() + label.slice(1);
}

function capabilityEntry(item, files, group) {
  const entry = element("details");
  const summary = element("summary", "", capabilityName(item.name));
  if (item.type) summary.append(element("small", "", item.type));
  if (group) summary.append(element("small", "", item.count + (item.count === 1 ? " call site" : " call sites")));
  entry.append(summary);
  entry.addEventListener("toggle", () => {
    if (!entry.open || entry.children.length > 1) return;
    if (item.packages?.length) entry.append(element("p", "", "Gained by " + item.packages.join(", ")));
    if (group && item.count) {
      const query = new URLSearchParams({module: group.module, name: item.name, type: item.type, scope: group.scope});
      const content = element("div");
      entry.append(content);
      async function load() {
        const status = element("p", "", "Loading call sites…");
        status.setAttribute("role", "status");
        content.replaceChildren(status);
        try {
          const sites = await api("capability-locations?" + query);
          content.replaceChildren(scanLocations(sites, files, {preferDiff: group.scope === "new"}));
        } catch (error) {
          problem(error, load, content);
        }
      }
      load();
    } else if (item.locations?.length) {
      entry.append(scanLocations(item.locations, files, {fileView: true}));
    } else {
      entry.append(element("p", "", "No source locations reported."));
    }
  });
  return entry;
}

function vulnerabilityEntry(item, files) {
  const entry = element("details");
  const levels = {called: "Reachable symbol", imported: "Imported package", required: "Module version match"};
  const summary = element("summary", "", item.summary || item.id);
  summary.append(element("small", "", levels[item.level]));
  entry.append(summary);
  const metadata = element("p", "finding-meta");
  const reference = element("a", "", item.id + " ↗");
  reference.href = "https://pkg.go.dev/vuln/" + encodeURIComponent(item.id);
  reference.target = "_blank";
  reference.rel = "noopener noreferrer";
  reference.title = "Open Go vulnerability advisory in a new tab";
  metadata.append(reference, element("code", "", [item.module, item.version].filter(Boolean).join(" ")),
    element("span", "", item.fixedVersion ? "Fixed in " + item.fixedVersion : "No fix listed"));
  entry.append(metadata);
  if (item.locations?.length) entry.append(scanLocations(item.locations, files));
  return entry;
}

function docsLink(subject, url) {
  if (!url.startsWith("https://pkg.go.dev/")) return document.createDocumentFragment();
  const link = element("a", "symbol-doc", "↗");
  link.href = url;
  link.target = "_blank";
  link.rel = "noopener noreferrer";
  link.title = "Documentation for " + subject + " on pkg.go.dev (opens in a new tab)";
  link.setAttribute("aria-label", link.title);
  return link;
}

function capabilitySymbol(step) {
  const symbol = element("span", "cap-symbol");
  symbol.append(element("code", "", step.function));
  if (step.docURL) symbol.append(" ", docsLink(step.function, step.docURL));
  return symbol;
}

function requestCapabilityChains(findings) {
  const ids = [...new Set(findings.map(f => f.loc.chainID).filter(id => id && !capabilityChains.has(id)))];
  if (!ids.length) return;
  const request = api("capability-chains", {
    method: "POST", headers: {"Content-Type": "application/json"}, body: JSON.stringify(ids)
  });
  for (const id of ids) {
    const pending = request.then(paths => {
      const via = paths[id];
      if (!Array.isArray(via)) throw new Error("Missing capability call path.");
      capabilityChains.set(id, via);
      return via;
    }).catch(error => {
      if (capabilityChains.get(id) === pending) capabilityChains.delete(id);
      throw error;
    });
    capabilityChains.set(id, pending);
  }
}

function showCapabilityEvidence(panel, findings) {
  requestCapabilityChains(findings);
  panel.replaceChildren();
  const pending = [];
  for (const {name, type, loc} of findings) {
    const item = element("div", "cap-evidence");
    item.append(element("strong", "", name), " ", element("small", "", type));
    const path = element("div", "cap-path");
    path.append(capabilitySymbol(loc));
    item.append(path);
    panel.append(item);
    const via = capabilityChains.get(loc.chainID);
    if (Array.isArray(via)) appendCapabilityChain(path, via);
    else if (via) pending.push(via.then(steps => appendCapabilityChain(path, steps)));
  }
  if (!pending.length) return;
  const status = element("span", "", "Loading call path…");
  status.setAttribute("role", "status");
  panel.append(status);
  // A later expansion owns different DOM nodes, even on this same row.
  Promise.all(pending).then(() => status.remove(), error => {
    status.replaceChildren(error.message, " ", button("Try again", "action", () => {
      panel.tabIndex = -1;
      panel.focus({preventScroll: true});
      showCapabilityEvidence(panel, findings);
    }));
  });
}

function appendCapabilityChain(path, via) {
  if (via.length <= 2) {
    for (const step of via) path.append(" → ", capabilitySymbol(step));
  } else {
    const middle = element("details", "cap-steps");
    const count = via.length - 1;
    middle.append(element("summary", "", count + " intermediate calls"));
    middle.addEventListener("toggle", () => {
      if (!middle.open || middle.childElementCount > 1) return;
      const list = element("ol");
      for (const step of via.slice(0, -1)) {
        const li = element("li");
        li.append(capabilitySymbol(step));
        list.append(li);
      }
      middle.append(list);
    });
    path.append(" → ", middle, " → ", capabilitySymbol(via.at(-1)));
  }
}

const capabilityLineIndexes = new WeakMap();

function capabilityLines(report) {
  const cached = capabilityLineIndexes.get(report);
  if (cached?.mode === mode && cached.path === file.path) return cached.byLine;
  for (const [id, steps] of Object.entries(report.directChains || {})) {
    capabilityChains.set(Number(id), steps);
  }
  const gains = new Set(report.gained);
  const byLine = new Map();
  for (const cap of report.capabilities || []) {
    if (mode === "diff" && !gains.has(cap.name)) continue;
    for (const loc of cap.locations) {
      if (loc.path !== file.path) continue;
      if (!byLine.has(loc.line)) byLine.set(loc.line, []);
      byLine.get(loc.line).push({name: capabilityName(cap.name), type: cap.type, loc});
    }
  }
  capabilityLineIndexes.set(report, {mode, path: file.path, byLine});
  return byLine;
}

function markCapabilityLines(grid, report) {
  if (!grid || !report) return;
  const byLine = capabilityLines(report);
  if (!byLine.size) return;
  for (const row of grid.querySelectorAll(".line")) {
    const items = byLine.get(Number(row.dataset.working));
    if (items && !row.classList.contains("cap-line")) markCapabilityLine(row, items);
  }
}

function markCapabilityLine(row, items) {
  row.classList.add("cap-line");
  const source = row.querySelector(".source-text") || row.querySelector(".code");
  const text = source.textContent;
  const names = [...new Set(items.map(item => item.name))];
  const label = names[0] + (names.length > 1 ? " +" + (names.length - 1) : "");
  const panel = element("div", "cap-detail");
  panel.id = "call-sites-" + row.dataset.working;
  panel.hidden = true;
  row.after(panel);
  let opener;
  function close() {
    opener?.setAttribute("aria-expanded", "false");
    row.classList.remove("cap-open");
    panel.hidden = true;
    opener = null;
  }
  function trigger(text, cls, findings) {
    const b = button(text, cls, () => {
      const same = opener === b;
      close();
      if (same) return;
      opener = b;
      b.setAttribute("aria-expanded", "true");
      row.classList.add("cap-open");
      showCapabilityEvidence(panel, findings);
      panel.hidden = false;
    });
    b.setAttribute("aria-label", text + " · Show capabilities: " + [...new Set(findings.map(f => f.name))].join(", "));
    b.setAttribute("aria-controls", panel.id);
    b.setAttribute("aria-expanded", "false");
    return b;
  }
  function escape(e) {
    if (e.key !== "Escape" || !opener) return;
    e.preventDefault();
    opener.focus({preventScroll: true});
    close();
  }
  row.addEventListener("keydown", escape);
  panel.addEventListener("keydown", escape);

  // Several capabilities or dynamic callees can share the same source span.
  const spans = new Map();
  for (const item of items) {
    const {start = 0, end} = item.loc;
    if (!(start >= 0 && end > start && end <= text.length)) continue;
    if (!spans.has(start)) spans.set(start, {end, findings: []});
    spans.get(start).findings.push(item);
  }
  if (spans.size) {
    const parts = [];
    let offset = 0;
    for (const [start, {end, findings}] of [...spans].sort(([a], [b]) => a - b)) {
      if (start < offset) continue;
      parts.push(text.slice(offset, start), trigger(text.slice(start, end), "cap-call", findings));
      offset = end;
    }
    source.replaceChildren(...parts, text.slice(offset));
  }
  const margin = element("span", "cap-margin");
  const actions = element("span", "cap-actions");
  actions.append(trigger(label, "cap-label", items));
  const loc = items[0].loc;
  if (loc.docURL && items.every(i => i.loc.docURL === loc.docURL)) actions.append(docsLink(loc.function, loc.docURL));
  margin.append(actions);
  row.append(margin);
}

function scanLocations(locations, files, {fileView = false, preferDiff = false} = {}) {
  const list = element("ul");
  let previous;
  for (const location of locations) {
    // File capabilities retain column-level sites for inline annotations. The
    // drawer links to lines, and the sites are sorted by path, line and symbol.
    if (fileView && previous?.line === location.line && previous.function === location.function) continue;
    previous = location;
    const li = element("li");
    const path = location.path + ":" + location.line;
    const label = fileView ? String(location.line) : path;
    const target = !location.project && files.get(location.path);
    if (target) {
      const jump = button(label, "quiet", () => openFile(target, {line: location.line, preferDiff}));
      jump.title = "Go to " + path;
      li.append(jump);
    } else li.append(element("span", "", label));
    if (location.function) {
      const symbol = element("code", "", location.function);
      if (location.docURL) symbol.append("\u00a0", docsLink(location.function, location.docURL));
      li.append(symbol);
    }
    list.append(li);
  }
  return list;
}

let jobTimer, jobRequest = 0, lastJob, jobKnown = false;
function activeJob(job) {
  return job?.state === "running" || job?.state === "canceling";
}

async function refreshJobStatus() {
  const request = ++jobRequest;
  clearTimeout(jobTimer);
  const showBanner = panel === "files" || panel === "module";
  const module = panel === "module" ? moduleName : panel === "files" ? file?.module : "";
  try {
    const data = await api("ai-job" + (panel === "modules" ? "?coverage=1" : module ? "?" + new URLSearchParams({module}) : ""));
    if (request !== jobRequest) return;
    const job = data.latest;
    const previous = lastJob;
    lastJob = job;
    jobKnown = true;
    if (panel === "modules" && !activeJob(job)) {
      analyzedModules = new Set(Object.keys(data.analyzedModules || {}));
      coverageError = data.coverageError || "";
    }
    updateModuleToolbar?.();
    byId("agents-state").hidden = !activeJob(job);
    await agentsView?.update(data);
    if (request !== jobRequest) return;
    aiReview?.updateProvider?.();
    if (job?.added && (previous?.id !== job.id || previous.added !== job.added)) {
      if (panel === "findings") findingsNotes?.loadNotes();
      else {
        fetchNotes(true);
        if (panel === "files" && detail && aiReview?.jobID !== job.id && data.module?.id === job.id) {
          refreshBackgroundFileNotes(file, detail);
        }
      }
    }
    const here = data.module;
    const moduleAction = panel === "module" && byId("module-review");
    if (moduleAction) {
      const included = activeJob(job) && here?.id === job.id;
      moduleAction.textContent = included ? "View review status" : moduleAction.dataset.label;
      moduleAction.disabled = activeJob(job) && !included;
      moduleAction.title = moduleAction.disabled ? "Another review is running" : "";
    }
    const current = activeJob(job) ? job : module ? here : job;
    const banner = byId("job-status");
    banner.hidden = !showBanner || !current?.id || (aiReview?.jobID === current.id && aiReview.isRunning() && !aiReview.section.hidden);
    if (!banner.hidden) {
      const scope = current === here ? module : current.scope === "all" ? "All changes" : current.target || "Selected modules";
      const states = {running: "Reviewing", canceling: "Canceling review", queued: "Queued", complete: "Review complete", failed: "Review failed", canceled: "Review canceled", finished: "Review finished", interrupted: "Review interrupted", "not started": "Not started"};
      const progress = current.reviewed + " of " + current.total + " files reviewed";
      let text = states[current.state] + " · " + scope + " · " + progress + " · " + current.added + (current.added === 1 ? " new note" : " new notes");
      if (current.state === "running" && current.batches) {
        text += " · Batch " + current.batches + (current.plannedBatches ? "/" + current.plannedBatches : "");
      }
      if (current.skipped) text += " · " + current.skipped + " skipped";
      if (activeJob(current) && ["all", "modules"].includes(current.scope) && here?.id === current.id) {
        text += " · This module " + here.reviewed + " of " + here.total + " (" + here.state + ")";
      }
      if (current.state === "failed") text += " · " + current.error;
      if (byId("job-message").textContent !== text) byId("job-message").textContent = text;
      const notes = byId("job-notes");
      notes.hidden = !current.added;
      notes.onclick = () => openRoute({panel:"findings"});
      const stop = byId("cancel-job");
      stop.hidden = !activeJob(current);
      stop.disabled = current.state === "canceling";
      stop.textContent = current.scope === "file" ? "Cancel review" : "View in Agents";
      stop.onclick = () => current.scope === "file" ? cancelReviewJob(current.id) : showAgents(current.id);
    }
  } catch (error) {
    if (request === jobRequest && agentsView) agentsView.statusError(error);
    else if (request === jobRequest && showBanner && activeJob(lastJob)) {
      byId("job-status").hidden = false;
      byId("job-message").textContent = "Reconnecting to review status…";
    }
  } finally {
    if (request === jobRequest && !document.hidden) jobTimer = setTimeout(refreshJobStatus, activeJob(lastJob) ? 1000 : 10000);
  }
}

async function cancelReviewJob(id, module) {
  if (!id) return;
  try {
    await api("ai-job/cancel", {method: "POST", headers: {"Content-Type": "application/json"}, body: JSON.stringify({id, module})});
  } catch (error) { setWarning(error.message); }
  await refreshJobStatus();
}

function preference(key, value) {
  try {
    if (value !== undefined) localStorage.setItem("vendorseal.ai." + key, value);
    return localStorage.getItem("vendorseal.ai." + key);
  } catch { return ""; }
}

// Share each provider's CLI lookup across review forms in this tab.
const modelCatalogs = new Map();
let modelPrefetchStarted = false;
function modelsForProvider(id) {
  if (!modelCatalogs.has(id)) {
    const request = api("ai-models?" + new URLSearchParams({provider: id})).then(models => {
      if (!models?.length) throw new Error("Empty model list");
      return models;
    }).catch(error => {
      modelCatalogs.delete(id);
      throw error;
    });
    modelCatalogs.set(id, request);
  }
  return modelCatalogs.get(id);
}

function aiProviderFields(updateProvider) {
  const label = element("label", "", "Provider");
  const select = element("select");
  select.setAttribute("aria-label", "Provider");
  for (const p of review.aiProviders) {
    const option = element("option", "", p.name + (p.unavailable ? " (unavailable)" : ""));
    option.value = p.id;
    select.append(option);
  }
  const initial = review.aiProviders.find(p => p.id === (preferredProvider || preference("provider")) && !p.unavailable) ||
    review.aiProviders.find(p => !p.unavailable);
  if (initial) select.value = initial.id;
  label.append(select);
  const modelLabel = element("label", "", "Model");
  const model = element("select");
  model.setAttribute("aria-label", "Model");
  const modelStatus = element("span", "model-status", initial ? "Provider default" : "Unavailable");
  model.hidden = true;
  modelLabel.append(model, modelStatus);
  const controls = element("div", "ai-controls");
  const feedback = element("p");
  feedback.setAttribute("aria-live", "polite");
  controls.append(label, modelLabel);
  let catalogProvider;
  async function discover() {
    const provider = review.aiProviders.find(p => p.id === select.value && !p.unavailable);
    if (!provider || catalogProvider === provider) return;
    catalogProvider = provider;
    model.setAttribute("aria-busy", "true");
    feedback.textContent = "Loading models from " + provider.name + "…";
    try {
      const request = modelsForProvider(provider.id);
      if (!modelPrefetchStarted) {
        modelPrefetchStarted = true;
        const others = review.aiProviders.filter(p => p.id !== provider.id && !p.unavailable);
        // Failed background lookups are retried when that provider is selected.
        void Promise.allSettled(others.map(p => modelsForProvider(p.id)));
      }
      const models = await request;
      if (catalogProvider !== provider) return;
      if (model.disabled) {
        // A file review already started with the CLI default. Apply this
        // cached catalog once the form is ready for its next review.
        catalogProvider = null;
        model.setAttribute("aria-busy", "false");
        feedback.textContent = "";
        return;
      }
      const selected = preference("model." + provider.id);
      model.replaceChildren(...models.map(m => {
        const option = element("option", "", m.name);
        option.value = m.id;
        return option;
      }));
      model.value = models.some(m => m.id === selected) ? selected : models[0].id;
      model.hidden = false;
      modelStatus.hidden = true;
      feedback.textContent = "";
      updateProvider();
    } catch (error) {
      if (catalogProvider === provider) {
        const message = error.message.includes("authentication failed") ? "Sign in to " + provider.name + " to see its models." : "Couldn’t load the model list.";
        feedback.replaceChildren(message + " ", button("Retry", "quiet", () => { catalogProvider = null; discover(); }));
      }
    } finally {
      if (catalogProvider === provider) model.setAttribute("aria-busy", "false");
    }
  }
  model.addEventListener("change", () => {
    preference("model." + select.value, model.value);
    updateProvider();
  });
  select.addEventListener("change", () => {
    preferredProvider = preference("provider", select.value) || select.value;
    catalogProvider = null;
    model.replaceChildren();
    model.value = "";
    model.hidden = true;
    modelStatus.hidden = false;
    modelStatus.textContent = review.aiProviders.some(p => p.id === select.value && !p.unavailable) ? "Provider default" : "Unavailable";
    model.setAttribute("aria-busy", "false");
    feedback.textContent = "";
    discover();
    updateProvider();
  });
  return {controls, feedback, select, model, initial, discover};
}

async function refreshBackgroundFileNotes(f, opened) {
  try {
    let saved, version;
    do {
      version = fileNotesVersion;
      await Promise.allSettled([...pendingNotes.values()]);
      saved = await api("file?id=" + f.id + "&notes=1");
      if (panel !== "files" || detail !== opened || file !== f || saved.patchID !== opened.patchID) return;
    } while (version !== fileNotesVersion || pendingNotes.size);
    const notes = new Map(opened.notes.map(n => [n.id, n]));
    for (const n of saved.notes) if (n.tool && !notes.has(n.id)) notes.set(n.id, n);
    if (notes.size !== opened.notes.length) {
      opened.notes = [...notes.values()];
      renderAnnotations(view.querySelector(".codegrid"));
    }
  } catch (error) {
    if (panel === "files" && detail === opened) setWarning(error.message);
  }
}

async function mergeFileFindings(f, patchID, result, priorNotes, signal) {
  const isCurrent = () => panel === "files" && file?.id === f.id && detail?.patchID === patchID && !signal.aborted;
  if (!isCurrent()) return;
  const current = new Set(detail.notes.map(n => n.id));
  const conflicts = result.added ? result.notes.filter(n => n.tool &&
    (pendingNotes.has(n.id) || (priorNotes.has(n.id) && !current.has(n.id)))) : [];
  let notes = result.notes;
  if (conflicts.length) {
    // An AI finding can be recreated with its original ID. The two HTTP
    // responses can arrive in either order. Revalidate this file after both writes.
    await Promise.allSettled(conflicts.map(n => pendingNotes.get(n.id)));
    let version, saved;
    do {
      if (!isCurrent()) return;
      version = fileNotesVersion;
      saved = await api("file?id=" + f.id + "&notes=1", {signal});
    } while (version !== fileNotesVersion);
    if (!isCurrent()) return;
    notes = saved.notes;
    if (saved.warning) setWarning(saved.warning);
  }
  const merged = new Map(notes.map(n => [n.id, n]));
  if (!conflicts.length) {
    for (const id of priorNotes) if (!current.has(id)) merged.delete(id);
  }
  // Keep live note actions and the draft in place as new findings arrive.
  for (const n of detail.notes) merged.set(n.id, n);
  if (merged.size > detail.notes.length) {
    detail.notes = [...merged.values()];
    renderAnnotations(view.querySelector(".codegrid"));
  }
}

function fileAIReview(f) {
  const section = element("section", "ai-review");
  section.id = "ai-review";
  section.setAttribute("aria-label", "AI security review for " + f.path);
  section.hidden = true;
  const toggle = button("AI review", "action", () => {
    section.hidden = !section.hidden;
    toggle.setAttribute("aria-expanded", String(!section.hidden));
    refreshJobStatus();
    if (!section.hidden) {
      (reviewing ? stop : run.disabled ? select : run).focus();
      discover();
    }
  });
  toggle.title = "Review changes in " + f.path;
  toggle.setAttribute("aria-controls", section.id);
  toggle.setAttribute("aria-expanded", "false");
  const {controls, feedback, select, model, discover} = aiProviderFields(updateProvider);

  const info = element("p");
  info.id = "ai-disclosure";
  const status = element("p");
  status.setAttribute("role", "status");
  let reviewing, refreshing, priorNotes, jobID;
  function hasCapabilities() {
    const report = detail?.capabilityReport;
    return Boolean(report?.gained?.length && !report.comparisonPending && !report.unavailable && !report.comparisonUnavailable);
  }

  function updateProvider() {
    const p = review.aiProviders.find(p => p.id === select.value);
    run.disabled = activeJob(lastJob) || !p || Boolean(p.unavailable) || Boolean(reviewing || refreshing);
    info.textContent = p ? p.unavailable || "" : "No AI provider is available.";
  }

  const stop = button("Cancel review", "", () => { if (!stop.hidden) cancelReviewJob(jobID); });
  stop.hidden = true;
  const run = button("Run review", "action", async () => {
    if (run.disabled || !detail) return;
    const provider = review.aiProviders.find(p => p.id === select.value);
    const selectedModel = model.value;
    preferredProvider = provider.id;
    jobID = crypto.randomUUID();
    reviewing = new AbortController();
    const {signal} = reviewing;
    const patchID = detail.patchID;
    priorNotes = new Set(detail.notes.map(n => n.id));
    select.disabled = model.disabled = run.disabled = run.hidden = true;
    stop.hidden = false;
    stop.focus();
    const reviewer = selectedModel ? provider.name + " · " + selectedModel : provider.name;
    status.textContent = reviewer + " · Reviewing diff…";
    try {
      const result = await api("ai-review", {
        method: "POST",
        headers: {"Content-Type": "application/json", "X-Vendorseal-Job": jobID},
        keepalive: true,
        body: JSON.stringify({
          file: f.id,
          patchID,
          provider: provider.id,
          model: selectedModel || undefined,
          capabilities: hasCapabilities()
        })
      });
      signal.throwIfAborted();
      // The response confirms the provider finished and its findings were saved.
      // Navigation may abandon the local refresh without canceling a review.
      refreshing = reviewing;
      reviewing = null;
      select.disabled = model.disabled = run.hidden = false;
      fetchNotes(true);
      const attribution = result.model ? provider.name + " · " + result.model : reviewer;
      const summary = result.findings === 0 ? "No findings reported." :
        result.added.toLocaleString() + (result.added === 1 ? " new note" : " new notes") +
        (result.findings > result.added ? " (" + result.findings.toLocaleString() + " findings including existing notes)" : "") + ".";
      const completed = "Review complete · " + attribution + " · " + summary;
      status.textContent = completed + " Refreshing saved notes…";
      if (document.activeElement === stop) {
        status.tabIndex = -1;
        status.focus({preventScroll: true});
      }
      stop.hidden = true;
      try {
        await mergeFileFindings(f, patchID, result, priorNotes, signal);
        if (!signal.aborted) status.textContent = completed;
      } catch (error) {
        if (!signal.aborted) status.textContent = completed + (error.cause?.status === 409
          ? " This file changed on disk. Reopen the review to see its saved notes."
          : " Reopen this file to refresh its saved notes.");
      }
    } catch (error) {
      status.textContent = signal.aborted || error.message === "context canceled" ? "Review canceled." : error.message;
    } finally {
      refreshJobStatus();
      reviewing = refreshing = null;
      priorNotes = null;
      select.disabled = model.disabled = run.hidden = false;
      updateProvider();
      if (section.isConnected && !section.hidden) discover();
      stop.hidden = true;
      if (section.isConnected && !section.hidden && (document.activeElement === stop || document.activeElement === status || document.activeElement === document.body)) {
        (run.disabled ? select : run).focus({preventScroll: true});
      }
    }
  });
  run.setAttribute("aria-describedby", "ai-disclosure");
  updateProvider();
  controls.append(run, stop);
  section.append(controls, info, feedback, status);
  return {
    fileID: f.id, toggle, section,
    get jobID() { return jobID; },
    isRunning: () => Boolean(reviewing),
    updateProvider,
    noteDeleted(id) { priorNotes?.add(id); },
    cancel() { reviewing?.abort(); refreshing?.abort(); }
  };
}

// Human notes take precedence where both authors cover the same code row.
function sharedNoteOrigin(a, b) {
  return a === "human" || b === "human" ? "human" : a || b;
}

// Diff rows and source rows visit each side in ascending line order.
// Advance through note starts so even ranges spanning omitted hunks cost
// at most one visit per note, independent of the stored line numbers.
function markedRows(notes) {
  notes.sort((a, b) => a.start - b.start);
  let next = 0, humanEnd = 0, toolEnd = 0;
  return line => {
    if (!line) return "";
    while (next < notes.length && notes[next].start <= line) {
      const n = notes[next++];
      if (n.tool) toolEnd = Math.max(toolEnd, n.end);
      else humanEnd = Math.max(humanEnd, n.end);
    }
    if (line <= humanEnd) return "human";
    return line <= toolEnd ? "tool" : "";
  };
}

function showOutsideNotes(grid, notes) {
  let group = byId("outside-diff-notes");
  if (!notes.length) {
    group?.remove();
    return;
  }
  if (!group) {
    group = element("details", "outside-diff-notes");
    group.id = "outside-diff-notes";
    group.append(element("summary"), element("ul"));
    grid.closest(".codebox").before(group);
  }
  const [summary, list] = group.children;
  summary.textContent = notes.length.toLocaleString() + (notes.length === 1 ? " note starts" : " notes start") + " outside this diff";
  // Keep the focused link when another note is added or deleted.
  let next;
  for (let i = notes.length - 1; i >= 0; i--) {
    const n = notes[i];
    let jump = byId("outside-note-" + n.id);
    if (!jump) {
      jump = button("", "quiet", async () => {
        if (!await canLeave() || !jump.isConnected) return;
        setFileView(fileRoute(file, n));
        showFileNote(n.id);
      });
      jump.append("Open ", rangeText(locationLabel(n).toLowerCase()), " in Full file");
      jump.id = "outside-note-" + n.id;
      const item = element("li");
      const badges = element("span", "note-badges");
      badges.append(noteBadges(n));
      item.append(jump, badges, element("span", "comment", noteText(n)));
      if (next) next.before(item);
      else list.append(item);
    }
    next = jump.closest("li");
  }
}

// Keep code, expanded call chains, active note actions, and the draft in place
// when findings arrive. Notes sharing a row follow the notebook's stable order.
function renderAnnotations(grid) {
  if (!grid) return;
  let notes = detail.notes;
  if (mode === "diff") {
    const outside = [];
    notes = notes.filter(n => {
      if (!n.sourceID || byId(gutterID(n.old, n.start))) return true;
      outside.push(n);
      return false;
    });
    showOutsideNotes(grid, outside);
  }
  if (!notes.length) {
    for (const row of grid.querySelectorAll(".line.marked")) row.classList.remove("marked", "tool-range");
    return;
  }
  const startsByLine = new Map();
  const baseRanges = [], workingRanges = [];
  notes.forEach((n, order) => {
    (n.old ? baseRanges : workingRanges).push(n);
    if (n.otherStart) (n.old ? workingRanges : baseRanges).push({start: n.otherStart, end: n.otherEnd, tool: n.tool});
    const key = mode === "source" && n.old && n.otherStart ? "w:" + n.otherStart :
      (n.old ? "b:" : "w:") + n.start;
    let bucket = startsByLine.get(key);
    if (!bucket) {
      bucket = [];
      startsByLine.set(key, bucket);
    }
    bucket.push({order, note: n});
  });
  const baseMarked = markedRows(baseRanges), workingMarked = markedRows(workingRanges);
  const form = byId("note-editor");
  for (const row of grid.querySelectorAll(".line")) {
    const first = Number(row.children[0].textContent);
    const old = mode === "diff" || file.status === "D" ? first : 0;
    const current = mode === "diff" ? Number(row.children[1].textContent) : file.status === "D" ? 0 : first;
    const origin = sharedNoteOrigin(baseMarked(old), workingMarked(current));
    row.classList.toggle("marked", Boolean(origin));
    row.classList.toggle("tool-range", origin === "tool");
    const base = old && startsByLine.get("b:" + old);
    const work = current && startsByLine.get("w:" + current);
    if (!base && !work) continue;
    const starts = base && work ? base.concat(work).sort((a, b) => a.order - b.order) : base || work;
    let before = draft && !draft.original && draft.start === (draft.old ? old : current) ? form : row;
    for (let i = starts.length - 1; i >= 0; i--) {
      const n = starts[i].note;
      let box = byId("note-" + n.id);
      if (!box) {
        box = annotation(n);
        before.before(box);
      }
      before = draft?.original?.id === n.id ? form : box;
    }
  }
}

let sourceWindow;

function closeSourceWindow() {
  sourceWindow?.disconnect();
  sourceWindow = null;
}

function ensureSourceLine(number) {
  sourceWindow?.ensure(number);
}

// Keep offscreen source searchable and selectable with one text node per chunk.
// Only the chunks around the viewport need individual note gutters and call sites.
function renderSourceChunks(grid, source, makeRow) {
  const chunkSize = 128;
  const chunks = [];
  const visible = new Set(), mounted = new Set();
  let selectionDeferred = false;

  function mount(i) {
    if (mounted.has(i)) return;
    mounted.add(i);
    const {block, start, end} = chunks[i];
    const rows = document.createDocumentFragment();
    for (let n = start; n < end; n++) rows.append(makeRow(source[n], n + 1));
    block.replaceChildren(rows);
    if (grid.isConnected) {
      renderAnnotations(block);
      markCapabilityLines(block, detail.capabilityReport);
      if (draft) grid.dispatchEvent(new Event("draftchange"));
    }
  }

  function update() {
    if (!grid.isConnected) return;
    // Include a neighbor on each side so scrolling and tabbing across a chunk
    // boundary work in both the desktop pane and the mobile document scroller.
    const needed = new Set(visible);
    for (const i of visible) {
      if (i > 0) needed.add(i - 1);
      if (i + 1 < chunks.length) needed.add(i + 1);
    }
    const selection = window.getSelection?.();
    const selected = block => selection && !selection.isCollapsed &&
      (block.contains(selection.anchorNode) || block.contains(selection.focusNode));
    selectionDeferred = false;
    const leaving = [];
    for (const i of mounted) {
      if (needed.has(i)) continue;
      const {block, placeholder} = chunks[i];
      if (selected(block)) {
        selectionDeferred = true;
        continue;
      }
      if (block.contains(document.activeElement) ||
          block.querySelector(".editor,.cap-open,.selecting-range,#reported-line,.note-actions button:disabled")) continue;
      // Measure before changing the DOM. Notes and wrapped capability labels
      // can make a chunk taller than its source lines alone.
      leaving.push({i, block, placeholder, height: block.getBoundingClientRect?.().height});
    }
    for (const {i, block, placeholder, height} of leaving) {
      if (height) placeholder.style.height = height + "px";
      block.replaceChildren(placeholder);
      mounted.delete(i);
    }
    for (const i of needed) {
      if (mounted.has(i)) continue;
      if (selected(chunks[i].block)) selectionDeferred = true;
      else mount(i);
    }
  }

  const observer = new IntersectionObserver(entries => {
    for (const {target, isIntersecting} of entries) {
      const i = (Number(target.dataset.firstLine) - 1) / chunkSize;
      if (isIntersecting) visible.add(i);
      else visible.delete(i);
    }
    update();
  });
  const fragment = document.createDocumentFragment();
  for (let start = 0; start < source.length; start += chunkSize) {
    const end = Math.min(start + chunkSize, source.length);
    const block = element("div", "source-chunk");
    block.dataset.firstLine = start + 1;
    const placeholder = element("div", "source-placeholder", source.slice(start, end).join("\n"));
    placeholder.style.setProperty("--chunk-lines", end - start);
    block.append(placeholder);
    fragment.append(block);
    chunks.push({block, start, end, placeholder});
    observer.observe(block);
  }
  grid.append(fragment);
  mount(0);
  return {
    ensure(number) {
      if (Number.isInteger(number) && number >= 1 && number <= source.length) {
        mount(Math.floor((number - 1) / chunkSize));
      }
    },
    selectionChanged() { if (selectionDeferred) update(); },
    disconnect() { observer.disconnect(); }
  };
}

document.addEventListener("selectionchange", () => sourceWindow?.selectionChanged());

function fileVersions(f) {
  return f.oldVersion && f.newVersion && f.oldVersion !== f.newVersion ?
    f.oldVersion + " → " + f.newVersion : f.newVersion || f.oldVersion;
}

function setFileView(destination, index) {
  const next = destination.view === "full" ? "source" : "diff";
  const changed = mode !== next;
  mode = next;
  recordRoute(destination, index);
  if (changed) {
    refreshFileLinks();
    renderFile();
  }
}

function renderFile() {
  closeSourceWindow();
  const heading = element("h1", "heading");
  const slash = file.path.lastIndexOf("/") + 1;
  heading.append(element("span", "dir", file.path.slice(0, slash)), file.path.slice(slash));
  const [label, cls] = statuses[file.status];
  const metadata = element("div", "metadata");
  metadata.append(element("span", "status " + cls, label));
  const versions = fileVersions(file);
  if (versions) metadata.append(element("span", "", versions));
  if (!file.generatedManifest) metadata.append(reviewCheckbox(file, true));
  const bar = element("div", "controls");
  bar.append(switcher("File view", [["diff", "Diff", file.status === "="], ["source", "Full file"]], mode, async next => {
    if (next === mode || !await canLeave()) return;
    setFileView({...fileRoute(file), view: next === "source" ? "full" : "diff"});
  }));
  const actions = element("div", "file-actions");
  if (file.status !== "=" && !detail.binary) {
    if (aiReview?.fileID !== file.id) aiReview = fileAIReview(file);
    else aiReview.updateProvider();
    actions.append(aiReview.toggle);
  }
  if (capabilities) {
    capabilities.setMode(mode);
    actions.append(capabilities.toggle);
  }
  appendComparison(actions, detail.compareURL);
  if (actions.childElementCount) bar.append(actions);
  view.replaceChildren(heading, metadata, bar);
  if (aiReview?.fileID === file.id) view.append(aiReview.section);
  if (capabilities) view.append(capabilities.section);
  if (mode === "source" && (detail.binary || detail.source.length === 0)) {
    view.append(element("p", "empty", detail.binary ? "Binary file." : "Empty file."));
    return;
  }
  const box = element("div", "codebox");
  box.tabIndex = 0;
  box.setAttribute("role", "region");
  box.setAttribute("aria-label", mode === "diff" ? "File diff" : "File contents");
  const grid = element("div", "codegrid");
  if (!file.generatedManifest && !detail.binary) grid.classList.add("with-line-flags");
  const fragment = document.createDocumentFragment();
  let largestLine = 0;
  const sourceOld = file.status === "D";
  let hunk = 0;
  function gutter(number, old, primary) {
    if (!number) return element("span", "gutter");
    const g = element("button", primary ? "gutter primary-gutter" : "gutter", number);
    g.type = "button";
    g.value = number;
    g.dataset.side = old ? "base" : "working";
    g.dataset.hunk = hunk;
    g.id = gutterID(old, number);
    const action = file.generatedManifest || detail.flagWarning ? "Add note" : "Add note or flag for follow-up";
    g.title = action + " on " + (old ? "base " : "") + "line " + number;
    g.setAttribute("aria-label", g.title);
    g.title += " · Drag to select a range";
    return g;
  }
  function line(text, old, current) {
    largestLine = Math.max(largestLine, old, current);
    const row = element("div", "line");
    if (current && capabilities) row.dataset.working = current;
    if (mode === "diff") {
      if (old && !current) row.classList.add("del");
      else if (current && !old) row.classList.add("add");
      else if (!current && !old) row.classList.add(text.startsWith("@@") ? "hunk" : "meta");
      row.append(gutter(old, true, !current), gutter(current, false, true));
    } else {
      const number = old || current;
      row.append(gutter(number, sourceOld, true));
    }
    if (!file.generatedManifest && !detail.binary && (old || current)) {
      // Number gutters stay first for annotation layout. CSS places the marker to their left.
      row.append(rowFlag(old, current));
    }
    const code = element("span", "code");
    if (mode === "diff" && (old || current)) {
      // The patch marker is selectable, and source tab stops start after it.
      code.append(text[0], element("span", "source-text", text.slice(1)));
    } else {
      code.textContent = text;
    }
    row.append(code);
    return row;
  }
  if (mode === "source") {
    const sourceRow = (text, n) => line(text, sourceOld ? n : 0, sourceOld ? 0 : n);
    largestLine = detail.source.length;
    if (largestLine >= 2000 && typeof IntersectionObserver !== "undefined") {
      sourceWindow = renderSourceChunks(grid, detail.source, sourceRow);
    } else {
      detail.source.forEach((text, i) => fragment.append(sourceRow(text, i + 1)));
    }
  } else {
    for (const [i, r] of detail.rows.entries()) {
      if (!r.old && !r.new && (r.text.startsWith("--- ") || r.text.startsWith("+++ "))) continue;
      if (!r.old && !r.new && r.text.startsWith("@@")) hunk++;
      const row = line(r.text, r.old, r.new);
      row.dataset.diffIndex = i;
      fragment.append(row);
    }
  }
  grid.append(fragment);
  if (!grid.children.length) grid.append(element("p", "empty", "No text changes."));
  grid.style.setProperty("--number-width", String(largestLine).length + "ch");
  box.append(grid);
  view.append(box);
  renderAnnotations(grid);
  markCapabilityLines(grid, detail.capabilityReport);
  bindLineSelection(grid);
}

async function showFindings(index, linkWarning = "", route = {panel:"findings"}) {
  if (!review || (index === undefined && !await canLeave())) return;
  if (route.redFlags) {
    noteModule = route.redFlags;
    noteScope = "all";
    noteStatus = "open";
    noteAuthor = "ai";
  } else if (route.filtered && !route.note) {
    if (noteAuthor === "human") noteAuthor = "ai";
  } else if (route.run) {
    noteModule = "";
    noteScope = noteStatus = "all";
    noteAuthor = "all";
  }
  recordRoute(route, index);
  ++loadNumber;
  selectPanel("findings");
  setWarning([linkWarning, review.warning].filter(Boolean).join(" "));
  mobileTree(false);
  renderTree();
  const pageHeader = element("div", "review-heading");
  pageHeader.append(element("h1", "heading", "Findings"));
  view.replaceChildren(pageHeader);
  if (review.vulnerabilities && !route.filtered && !route.redFlags) {
    vulnerabilities ??= vulnerabilityPanel();
    view.append(vulnerabilities.section);
    vulnerabilities.load();
  }
  const header = element("div", "review-heading findings-heading");
  const heading = element("h2", "", "Review notes");
  heading.id = "notes-heading";
  heading.tabIndex = -1;
  const count = element("span", "note-count");
  count.id = "note-count";
  count.setAttribute("role", "status");
  const content = element("div");
  content.id = "notes-content";
  const flagCount = element("span", "note-count");
  flagCount.id = "flag-count";
  flagCount.hidden = true;
  flagCount.setAttribute("role", "status");
  header.append(heading, count, flagCount);
  const section = element("section");
  section.setAttribute("aria-labelledby", heading.id);
  section.append(header, content);
  view.append(section);
  view.setAttribute("aria-busy", "false");
  byId("main").scrollTop = 0;
  findingsNotes = reviewNotesPanel(content, count, flagCount, linkWarning, route);
  findingsNotes.loadNotes();
  findingsNotes.loadFlags();
}

function reviewNotesPanel(content, count, flagCount, linkWarning, route) {
  let notes, flags = treeFiles.length ? undefined : [];
  let focusFinding = Boolean(route.run), missingFinding = false;
  const contextLine = element("p","run-context");
  const runFilter = element("label","note-filter run-filter","Reported by ");
  runFilter.hidden=true;
  const runSelect = element("select");
  runFilter.append(runSelect);
  runSelect.addEventListener("change", () => openRoute(runSelect.value ?
    {panel:"findings",run:runSelect.value,filtered:true} : {panel:"findings"}));
  let flagRequest;
  let cards, flagRows, stream, emptyFileHeading;
  const groups = new Map();
  const list = element("div", "note-list finding-diff");
  const results = element("div", "note-results");
  const notesMessage = element("div");
  const flagsMessage = element("div");
  const modules = noteModuleFilter(changeFilters, route.redFlags);
  const history = element("div");
  results.append(notesMessage, flagsMessage, list, history);
  const bar = noteControls(modules.group, changeFilters, () => {
    if ((route.filtered || route.redFlags) && noteAuthor === "human") {
      openRoute({panel:"findings"});
      return;
    }
    changeFilters();
    renderHistory();
  });
  bar.append(runFilter);
  content.append(contextLine,bar,results);

  function resetRows() {
    cards = new WeakMap();
    flagRows = new WeakMap();
    stream = findingStream(itemRow);
  }
  resetRows();

  function changeFilters() {
    resetRows();
    redraw();
  }

  function itemRow(item, inline = false) {
    if (item.line !== undefined) {
      if (!flagRows.has(item)) flagRows.set(item, flagRow(item));
      return flagRows.get(item);
    }
    if (!cards.has(item)) cards.set(item, noteCard(item, focus => noteStatusChanged(item, focus), inline));
    return cards.get(item);
  }

  function redraw() {
    const active = document.activeElement;
    const hadFocus = list.contains(active);
    const focusedRow = hadFocus && active.closest(".finding-code");
    const visibleNotes = (notes ?? []).filter(n => (!route.redFlags || n.redFlag) && (!route.filtered || n.runID === route.run) && matchesNoteScope(review.files[n.file]) &&
      (noteStatus === "all" || Boolean(n.resolved) === (noteStatus === "resolved")) && matchesAuthor(n));
    const visibleFlags = route.filtered || noteAuthor === "ai" || noteStatus === "resolved" ? [] : (flags ?? []).filter(f => matchesNoteScope(review.files[f.file]));
    if (notes) {
      const total = countLabel(notes.length, "note");
      const status = noteStatus === "all" ? "" : " " + noteStatus;
      const filtered = route.filtered || status || noteAuthor !== "all" || noteScope === "file" || noteModule;
      count.textContent = filtered && notes.length ? visibleNotes.length.toLocaleString() + status + " of " + total : total;
    }
    flagCount.hidden = !flags?.length;
    if (!flagCount.hidden) {
      const total = countLabel(flags.length, "flag");
      flagCount.textContent = visibleFlags.length === flags.length ? total : visibleFlags.length.toLocaleString() + " of " + total;
    }

    const items = [...visibleFlags, ...visibleNotes].sort(compareFindings);
    const children = [];
    if (noteScope === "file" && file && !items.length) children.push(emptyFileHeading ??= noteFileHeading(file));
    const byFile = new Map();
    for (const item of items) {
      if (!byFile.has(item.file)) byFile.set(item.file, []);
      byFile.get(item.file).push(item);
    }
    for (const [id, members] of byFile) {
      if (!groups.has(id)) groups.set(id, findingFileGroup(review.files[id]));
      const group = groups.get(id);
      const flags = members.filter(item => item.line !== undefined).length;
      const notes = members.length - flags;
      group.count.textContent = [notes && countLabel(notes, "note"), flags && countLabel(flags, "flag")].filter(Boolean).join(" · ");
      const rows = [group.header];
      stream(rows, members);
      reconcileChildren(group.section, rows);
      children.push(group.section);
    }
    for (const id of groups.keys()) if (!byFile.has(id)) groups.delete(id);
    if (notes && !items.length) children.push(route.redFlags ? element("p", "empty", "No red flags match these filters.") : emptyNoteList(notes));
    reconcileChildren(list, children);
    if (hadFocus && (document.activeElement === document.body || !active.isConnected && document.activeElement === active)) {
      let next = active.isConnected ? active : null;
      if (!next && active.matches(".dismiss-flag, .write-flag")) next = byId(active.id);
      if (!next && focusedRow && active.matches(".excerpt-old, .excerpt-new")) {
        // A newly arrived flag can replace the focused link for this same side.
        const side = active.classList.contains("excerpt-old") ? ".excerpt-old" : ".excerpt-new";
        next = byId(focusedRow.id)?.querySelector("a" + side);
      }
      next?.focus({preventScroll: true});
    }
  }

  function noteStatusChanged(n, focus) {
    if (!list.isConnected || !notes?.includes(n)) {
      findingsNotes?.loadNotes();
      return;
    }
    const current = byId("note-actions-" + n.id)?.closest(".card");
    const position = Array.from(list.querySelectorAll(".card")).indexOf(current);
    cards.delete(n);
    redraw();
    if (focus && position >= 0) {
      const remaining = list.querySelectorAll(".card");
      const next = remaining[Math.min(position, remaining.length - 1)];
      const action = next?.querySelector(".resolve-note");
      (action || byId("notes-heading")).focus({preventScroll: true});
    }
  }

  let runByID = new Map(), earlierNotes = [];
  api("ai-runs").then(data => {
    if (!content.isConnected || !Array.isArray(data)) return;
    runByID = new Map(data.map(r => [r.id,r]));
    updateRunFilter(earlierNotes);
  }).catch(() => { /* Notes still identify their originating run when history is unavailable. */ });

  function updateRunFilter(earlier) {
    // The history API returns newest first. Append any note-only origins after it.
    const origins = new Map();
    for (const id of runByID.keys()) origins.set(id, 0);
    for (const n of [...(notes || []),...earlier]) {
      if (n.runID && runIDPattern.test(n.runID)) origins.set(n.runID,(origins.get(n.runID) || 0)+1);
    }
    if (route.run && !origins.has(route.run)) origins.set(route.run,0);
    const every = element("option","","All");
    every.value = "";
    runSelect.replaceChildren(every);
    for (const [id,total] of origins) {
      const run=runByID.get(id);
      const label=run ? [runName(id),run.provider,noteDate.format(new Date(run.started))].join(" · ") : runName(id);
      const option=element("option","",label+" · "+numberOf(total,"finding"));
      option.value=id;
      runSelect.append(option);
    }
    runSelect.value=route.filtered ? route.run : "";
    runFilter.hidden=!origins.size;
    contextLine.replaceChildren();
    if (route.redFlags) contextLine.append(redFlagLabel("Red flags only"), " · ", runLink("Clear filter", {panel: "findings"}));
    if(route.run) {
      contextLine.append(runLink(runName(route.run),{panel:"agents",run:route.run}), " · "+numberOf(origins.get(route.run),"finding")+" in this project view. ",
        route.filtered ? runLink("Clear filter",{panel:"findings"}) :
        runLink("Show only this run",{panel:"findings",run:route.run,filtered:true}));
      if (missingFinding) contextLine.append(" This finding is no longer available.");
    }
  }

  function renderHistory() {
    const open = history.querySelector("details")?.open;
    history.replaceChildren();
    const other = route.redFlags ? [] : earlierNotes.filter(n => matchesAuthor(n) && (!route.filtered || n.runID === route.run));
    if (other.length) {
      const group = otherDiffNotes(other);
      group.open = Boolean(open);
      history.append(group);
    }
    return other;
  }

  async function loadNotes() {
    const loading = element("p", "empty", "Opening notes…");
    notesMessage.replaceChildren(loading);
    results.setAttribute("aria-busy", "true");
    try {
      const data = await fetchNotes();
      if (!loading.isConnected) return;
      setWarning([linkWarning, data.warning].filter(Boolean).join(" "));
      if (notes) {
        cards = new WeakMap();
        stream = findingStream(itemRow);
      }
      notes = data.notes;
      modules.update(notes, flags);
      redraw();
      earlierNotes = data.otherDiffNotes || [];
      updateRunFilter(earlierNotes);
      const other = renderHistory();
      if (focusFinding) {
        focusFinding = false;
        const matching = [...notes, ...other].filter(n => n.runID === route.run);
        matching.sort((a,b) => (a.createdAt || "").localeCompare(b.createdAt || ""));
        const id = route.note || matching[0]?.id;
        if (id && other.some(n=>n.id===id)) {
          const disclosure=history.querySelector("details");
          if(disclosure) { disclosure.open=true; disclosure.dispatchEvent(new Event("toggle")); }
        }
        const target = id && byId("finding-"+id);
        if (target) {target.focus({preventScroll:true}); target.scrollIntoView({block:"nearest"});}
        else if (route.note) { missingFinding = true; updateRunFilter(earlierNotes); }
      }
      notesMessage.replaceChildren();
      results.setAttribute("aria-busy", "false");
    } catch (error) {
      if (loading.isConnected) {
        problem(error, loadNotes, notesMessage);
        results.setAttribute("aria-busy", "false");
      }
    }
  }

  async function loadFlags() {
    if (!treeFiles.length) return;
    const request = flagRequest = {};
    try {
      const data = await api("flags");
      if (!list.isConnected || request !== flagRequest) return;
      flags = data.flags ?? [];
      flagsMessage.replaceChildren();
      if (data.warning) flagsMessage.append(element("p", "warning", data.warning));
      modules.update(notes, flags);
      redraw();
    } catch (error) {
      if (list.isConnected && request === flagRequest) {
        problem(new Error("Could not load follow-up flags. " + error.message), loadFlags, flagsMessage);
      }
    } finally {
      if (request === flagRequest) flagRequest = undefined;
    }
  }

  function flagChanged(flag, flagged) {
    if (flags && !flagged) {
      flags = flags.filter(f => !sameFlag(f, flag));
      modules.update(notes, flags);
      redraw();
    }
    // A read already in flight can contain the state before this write.
    if (!flags || flagged || flagRequest) return loadFlags();
  }

  return {loadNotes, loadFlags, flagChanged};
}

// Incoming flags can update a file while a note menu is open.
// Keep existing nodes attached when their place in the list hasn't changed.
function reconcileChildren(parent, children) {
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

function countLabel(n, noun) {
  return n.toLocaleString() + " " + noun + (n === 1 ? "" : "s");
}

function findingFileGroup(f) {
  const section = element("section", "finding-file");
  const header = element("header", "finding-file-head");
  const heading = noteFileHeading(f);
  heading.id = "finding-file-" + f.id;
  section.setAttribute("aria-labelledby", heading.id);
  const meta = element("div", "finding-file-meta");
  const version = fileVersions(f);
  if (version) meta.append(element("span", "finding-file-version", version));
  const count = element("span", "finding-file-count");
  meta.append(count);
  header.append(heading, meta);
  return {section, header, count};
}

// A patch position belongs to exactly one physical diff row, including a
// context line with both numbers. Full-file positions live in a separate view.
function findingBlocks(members) {
  const views = new Map(), blocks = [];
  const deleted = review.files[members[0].file].status === "D";
  for (const item of members) {
    const view = findingViewKey(item);
    const source = Boolean(item.sourceID);
    const flag = item.line !== undefined;
    const lines = flag ? [item.row] : item.excerpt?.lines;
    if (!lines?.[0]?.position) {
      // A saved note can lack source evidence. Keep its actions available.
      blocks.push({view, source, start: item.line ?? item.start, item});
      continue;
    }
    if (!views.has(view)) views.set(view, {source, rows: new Map()});
    const {rows} = views.get(view);
    const origin = flag ? "" : item.tool ? "tool" : "human";
    for (const line of lines) {
      const row = rows.get(line.position);
      if (!row) {
        rows.set(line.position, {line, end: line.position, notes: [], flags: [], anchor: item, origin});
      } else if (!flag) {
        row.line = line; // A flag preview can clip the text of the same line.
        row.origin = sharedNoteOrigin(row.origin, origin);
      }
    }
    const first = rows.get(lines[0].position);
    first.end = Math.max(first.end, lines.at(-1).position);
    if (flag) first.flags.push(item);
    else first.notes.push(item);
  }
  // Keep overlapping selections together. A removed row sorts at its
  // insertion point in the working tree, even when the gutter numbers differ.
  for (const [view, {source, rows}] of views) {
    let block;
    for (const row of [...rows.values()].sort((a, b) => a.line.position - b.line.position)) {
      const {line} = row;
      if (!block || line.position > block.end) {
        const start = deleted ? line.old : line.new || line.before || line.old;
        block = {view, source, start, end: row.end, rows: []};
        blocks.push(block);
      }
      block.end = Math.max(block.end, row.end);
      block.rows.push(row);
    }
  }
  return blocks.sort((a, b) => a.start - b.start || Number(a.source) - Number(b.source));
}

function findingStream(itemRow) {
  const rendered = new Map();

  function codeRow(view, {line, flags, anchor}) {
    const key = view + "/" + line.position;
    // On a shared context line, keep both sets of actions in gutter order.
    if (flags.length > 1) flags.sort((a, b) => Number(Boolean(b.old)) - Number(Boolean(a.old)));
    const cached = rendered.get(key);
    if (cached && cached.text === line.text && cached.flags.length === flags.length &&
        flags.every((flag, i) => flag === cached.flags[i])) return cached.node;
    const node = excerptRow(line, flags, anchor);
    node.id = "finding-row-" + key;
    node.classList.add("finding-code");
    if (flags.length) {
      const gutter = element("span", "finding-pennants");
      const actions = element("span", "finding-flag-actions");
      for (const flag of flags) {
        const {dismiss, write} = flagControls(flag, flags.length > 1);
        gutter.append(dismiss);
        actions.append(write);
      }
      node.prepend(gutter);
      node.append(actions);
    }
    rendered.set(key, {node, text: line.text, flags});
    return node;
  }

  return function appendFile(children, members) {
    let previousView, previous;
    for (const {view, rows, item} of findingBlocks(members)) {
      if (item) {
        children.push(itemRow(item));
        previous = undefined;
        continue;
      }
      for (const row of rows) {
        const line = row.line;
        if (previous && previousView === view && (previous.hunk !== line.hunk || previous.position + 1 < line.position)) {
          const gap = element("div", "finding-gap");
          gap.setAttribute("role", "separator");
          gap.setAttribute("aria-label", previous.hunk !== line.hunk ? "Next diff hunk" : "Lines omitted");
          children.push(gap);
        }
        for (const n of row.notes) children.push(itemRow(n, true));
        const node = codeRow(view, row);
        node.classList.toggle("tool-range", row.origin === "tool");
        children.push(node);
        previousView = view;
        previous = line;
      }
    }
  };
}

function compareFindings(a, b) {
  // Flags precede notes at the same line. Stable sorting preserves the API's
  // ordering of note ranges with the same start.
  return a.file - b.file || (a.line ?? a.start) - (b.line ?? b.start) ||
    Number(b.line !== undefined) - Number(a.line !== undefined) ||
    (a.line !== undefined && b.line !== undefined ? Number(Boolean(b.old)) - Number(Boolean(a.old)) : 0);
}

function flagControls(flag, showSide = false) {
  const f = review.files[flag.file];
  const key = flagKey(flag);
  const errorID = "flag-error-" + key;
  const viewName = flag.sourceID ? "Full file" : "Diff";
  const where = (flag.old ? "base" : "working") + " line " + flag.line + " in " + f.path + " (" + viewName + ")";
  const writeLabel = showSide ? (flag.old ? "Write base note" : "Write working note") : "Write note";
  const write = button(writeLabel, "action write-flag", () => openFile(f, {flag}, true));
  write.id = "write-flag-" + key;
  write.setAttribute("aria-label", writeLabel + " on " + where);
  const dismiss = button("", "dismiss-flag", async () => {
    const owner = findingsNotes;
    const list = dismiss.closest(".note-list");
    const index = Array.from(list.querySelectorAll(".dismiss-flag")).indexOf(dismiss);
    byId(errorID)?.remove();
    write.disabled = dismiss.disabled = true;
    try {
      await setLineFlag(flag, false);
    } catch (error) {
      write.disabled = dismiss.disabled = false;
      const current = byId(dismiss.id);
      const message = "Could not dismiss flag. " + error.message;
      if (!current) {
        if (owner === findingsNotes) setWarning(message);
        return;
      }
      current.disabled = byId(write.id).disabled = false;
      byId(errorID)?.remove();
      const errorText = element("span", "problem", message);
      errorText.id = errorID;
      errorText.setAttribute("role", "alert");
      current.closest(".follow-up-flag, .finding-code").append(errorText);
      if (document.activeElement === document.body) current.focus({preventScroll: true});
      return;
    }
    if (owner === findingsNotes && (document.activeElement === document.body || document.activeElement === dismiss)) {
      const buttons = list.querySelectorAll(".dismiss-flag");
      (buttons[Math.min(index, buttons.length - 1)] || byId("notes-heading")).focus({preventScroll: true});
    }
  });
  dismiss.id = "dismiss-flag-" + key;
  dismiss.append(element("span", "flag-pennant"));
  if (showSide) dismiss.append(element("small", "flag-side", flag.old ? "B" : "W"));
  write.disabled = dismiss.disabled = isFlagBusy(flag);
  dismiss.title = "Dismiss flag on " + where;
  dismiss.setAttribute("aria-label", dismiss.title);
  return {dismiss, write};
}

function flagRow(flag) {
  const row = element("article", "follow-up-flag");
  const {dismiss, write} = flagControls(flag);
  const actions = element("div", "note-actions");
  const anchor = element("div", "flag-location");
  const location = (flag.old ? "Base line " : "Line ") + flag.line;
  anchor.append(dismiss, flagJump(flag, location));
  const excerpt = element("div", "flag-excerpt");
  if (flag.context) excerpt.append(element("code", "flag-context", flag.context));
  excerpt.append(flag.excerpt ? element("code", "", flag.excerpt) : element("span", "blank-line", "Blank line"));
  actions.append(write);
  row.append(anchor, excerpt, actions);
  return row;
}

function flagJump(flag, text) {
  const f = review.files[flag.file];
  const jump = fileLink(f, "flag-jump", text, {flag});
  const where = (flag.old ? "Base line " : "Working line ") + flag.line;
  jump.setAttribute("aria-label", where + " in " + f.path);
  jump.title = where + " · Open flagged line in " + (flag.sourceID ? "Full file" : "Diff");
  return jump;
}

function matchesNoteScope(target) {
  return target && (noteScope !== "file" || target.id === file?.id) && (!noteModule || target.module === noteModule);
}

function noteFileHeading(f) {
  const heading = element("h3");
  const link = fileLink(f, "file-path", f.path);
  const slash = f.path.lastIndexOf("/") + 1;
  if (slash) link.replaceChildren(element("span", "dir", f.path.slice(0, slash)), element("wbr"), f.path.slice(slash));
  heading.append(link);
  if (f.docURL) heading.append(" ", docsLink(f.path, f.docURL));
  return heading;
}

function noteModuleFilter(redraw, linkedModule) {
  const group = element("div", "module-filter");
  group.setAttribute("role", "group");
  group.setAttribute("aria-label", "Module filter");
  const picker = element("label", "module-picker");
  const caption = element("span", "module-name");
  caption.setAttribute("aria-hidden", "true");
  const select = element("select");
  select.id = "note-module";
  select.setAttribute("aria-label", "Filter notes and flags by module");
  const all = element("option", "", "All modules");
  all.value = "";
  select.addEventListener("change", () => {
    setModule(select.value);
    redraw();
  });
  const clear = button("×", "clear-module", () => {
    setModule("");
    select.focus({preventScroll: true});
    redraw();
  });
  clear.id = "clear-note-module";
  clear.title = "Clear module filter";
  clear.setAttribute("aria-label", clear.title);
  picker.append(caption, select);
  group.append(picker, clear);

  function setModule(name) {
    noteModule = name;
    select.value = name;
    caption.textContent = name || all.textContent;
    select.title = name || select.getAttribute("aria-label");
    clear.hidden = !name;
    group.classList.toggle("active", Boolean(name));
  }
  function update(notes, flags) {
    const modules = new Map();
    for (const [items, kind] of [[notes, "notes"], [flags, "flags"]]) {
      for (const item of items ?? []) {
        const name = review.files[item.file]?.module;
        if (!name) continue;
        if (!modules.has(name)) modules.set(name, {notes: 0, flags: 0});
        modules.get(name)[kind]++;
      }
    }
    // Either response can arrive first. Keep the selection until both lists are known.
    if (noteModule && !modules.has(noteModule) && (!notes || !flags || linkedModule === noteModule)) modules.set(noteModule, {notes: 0, flags: 0});
    select.replaceChildren(all);
    for (const name of [...modules.keys()].sort()) {
      const {notes, flags} = modules.get(name);
      let label = name;
      if (flags) {
        const noteCount = notes ? notes.toLocaleString() + (notes === 1 ? " note, " : " notes, ") : "";
        label += " (" + noteCount + flags.toLocaleString() + (flags === 1 ? " flag)" : " flags)");
      } else if (notes) {
        label += " (" + notes.toLocaleString() + ")";
      }
      const option = element("option", "", label);
      option.value = name;
      select.append(option);
    }
    select.disabled = !modules.size;
    setModule(modules.has(noteModule) ? noteModule : "");
  }
  update();
  return {group, update};
}

function noteControls(modules, redraw, changeAuthor) {
  const bar = element("div", "controls note-controls");
  if (!file) noteScope = "all";
  const scope = switcher("Note scope", [["all", "All files"], ["file", "This file", !file]], noteScope, next => {
    if (next === noteScope) return;
    noteScope = next;
    setPressed(scope, next);
    redraw();
  });
  scope.id = "note-scope";
  bar.append(scope, modules);
  const status = switcher("Note status", [["open", "Open"], ["resolved", "Resolved"], ["all", "All"]], noteStatus, next => {
    if (next === noteStatus) return;
    noteStatus = next;
    setPressed(status, next);
    redraw();
  });
  bar.append(status);
  const label = element("div", "note-filter", "Reviewer");
  const author = switcher("Reviewer", [["all", "All"], ["human", "Human"], ["ai", "AI"]], noteAuthor, next => {
    if (next === noteAuthor) return;
    noteAuthor = next;
    setPressed(author, next);
    changeAuthor();
  });
  label.append(author);
  bar.append(label);
  return bar;
}

const noteDate = new Intl.DateTimeFormat(undefined, {dateStyle: "medium", timeStyle: "short"});

function excerptRow(line, flags, anchor) {
  const row = element("div", "excerpt-row " + line.kind);
  function gutter(base) {
    const number = base ? line.old : line.new;
    const flag = flags?.find(f => Boolean(f.old) === base);
    let cell;
    if (flag) cell = flagJump(flag, number);
    else if (anchor && number) {
      const file = review.files[anchor.file];
      const coordinate = {line: number, old: base, patchID: anchor.patchID, sourceID: anchor.sourceID};
      cell = fileLink(file, "finding-jump", number, {coordinate});
      cell.title = (base ? "Base line " : "Working line ") + number + " in " + file.path;
      cell.setAttribute("aria-label", cell.title);
    } else {
      cell = element("span", "", number || "");
      cell.setAttribute("aria-hidden", "true");
      if (number) cell.title = (base ? "Base line " : "Working line ") + number;
    }
    cell.classList.add(base ? "excerpt-old" : "excerpt-new");
    return cell;
  }
  const old = gutter(true), work = gutter(false);
  const mark = element("span", "excerpt-mark");
  if (line.kind === "add" || line.kind === "del") {
    mark.textContent = line.kind === "add" ? "+" : "−";
    mark.title = line.kind === "add" ? "Added" : "Removed";
  }
  const label = [mark.title, line.old && "Base line " + line.old, line.new && "Working line " + line.new].filter(Boolean).join(", ");
  row.setAttribute("role", "group");
  row.setAttribute("aria-label", label);
  mark.setAttribute("aria-hidden", "true");
  row.append(old, work, mark, line.text.trim() ? element("code", "", line.text) : element("span", "blank-line", "Blank line"));
  return row;
}

function noteCard(n, onStatusChange, inline) {
  const target = review.files[n.file];
  const card = element("article", "card note-thread");
  card.id="finding-"+n.id;
  card.tabIndex=-1;
  const actions = noteActions(n, () => openFile(target, n, true), onStatusChange);
  const jump = fileLink(target, "jump", "", n);
  jump.append(rangeText(locationLabel(n)));
  jump.title = n.sourceID ? "Open note in full file" : "Open note in diff";
  card.append(noteBody(n, jump, actions));
  if (!inline && n.excerpt) {
    const excerpt = element("div", "note-excerpt");
    for (const line of n.excerpt.lines) excerpt.append(excerptRow(line));
    card.append(excerpt);
  }
  return card;
}

function matchesAuthor(n) {
  return noteAuthor === "all" || noteAuthor === (n.tool ? "ai" : "human");
}

function emptyNoteList(notes) {
  const status = noteStatus === "all" ? "" : noteStatus + " ";
  const kind = ({all: "notes", human: "human-written notes", ai: "AI-generated notes"})[noteAuthor];
  const scope = noteScope === "file" ? "on this file" : noteModule ? "in " + noteModule : "in this review";
  const hint = !notes.length && noteScope === "all" && noteStatus === "open" && noteAuthor === "all" && treeFiles.length ?
    " To add one, open a text file and select a line number." : "";
  const message = noteScope === "file" && noteModule && file.module !== noteModule ?
    "This file is outside the selected module (" + noteModule + ")." :
    "No " + status + kind + " " + scope + "." + hint;
  return element("p", "empty", message);
}

function otherDiffNotes(notes) {
  const group = element("details", "other-diff-notes");
  const hasSource = notes.some(n => n.sourceID);
  const title = hasSource ? "Notes from earlier reviews" : "Notes from other diffs";
  group.append(element("summary", "", title + " (" + notes.length.toLocaleString() + ")"));
  const list = element("div", "note-list finding-diff");
  group.append(list);
  group.addEventListener("toggle", () => {
    if (!group.open || list.childElementCount) return;
    let path;
    for (const n of notes) {
      if (path !== n.path) list.append(element("h3", "", n.path));
      path = n.path;
      const card = element("article", "card");
      if(n.id){card.id="finding-"+n.id;card.tabIndex=-1;}
      const head = element("header");
      if (hasSource) head.append(n.sourceID ? "Earlier file contents · " : "Other diff · ");
      const state = n.resolved ? "Resolved" : "Open";
      head.append(rangeText(locationLabel(n, true)), " · ", state, " · ", n.tool ? toolLabel(n) : "Human-written");
      if (n.tool && n.redFlag) head.append(redFlagLabel("Red flag"));
      if (runIDPattern.test(n.runID)) head.append(noteRunLink(n.runID));
      card.append(head, element("p", "comment", noteText(n)));
      list.append(card);
    }
  });
  return group;
}

byId("changed").addEventListener("click", () => changeScope("changed"));
byId("all").addEventListener("click", () => changeScope("all"));
byId("filter").addEventListener("input", renderTree);
byId("review-scope").addEventListener("change", event => setScopeReviewed(event.currentTarget));
if (!CSS.supports("field-sizing", "content")) window.addEventListener("resize", fitComment);
byId("tree-toggle").addEventListener("click", e => mobileTree(e.currentTarget.getAttribute("aria-expanded") !== "true"));
onLinkClick(byId("skip-to-review"), () => byId("main").focus());
onLinkClick(byId("modules-tab"), () => { if (panel !== "modules") showModules(); });
onLinkClick(byId("agents-tab"), () => { if (panel !== "agents") showAgents(); });
onLinkClick(byId("findings-tab"), () => { if (panel !== "findings" || displayedEntry?.path !== "/findings") showFindings(); });
const helpButton = byId("help-button");
function showShortcuts(opener) {
  // The dialog returns focus to this element on Close or Escape.
  (opener && opener !== document.body ? opener : helpButton).focus({preventScroll: true});
  byId("keyboard-shortcuts").showModal();
}
helpButton.addEventListener("click", () => showShortcuts(helpButton));

byId("create-launch-link").addEventListener("click", async event => {
  const trigger = event.currentTarget, result = byId("launch-link-result");
  trigger.disabled = true;
  try {
    const {path} = await api("launch-link", {method:"POST"});
    const link = element("input");
    link.readOnly = true;
    link.value = window.location.origin + path;
    link.setAttribute("aria-label", "Launch link");
    result.replaceChildren("Valid until the server stops. ", link);
    link.focus();
    link.select();
  } catch (error) {
    result.textContent = error.message;
  } finally { trigger.disabled = false; }
});
byId("keyboard-shortcuts").addEventListener("close", () => byId("launch-link-result").replaceChildren());

function showBuildDetails(build) {
  if (!build) return;
  byId("build-version").textContent = "vendorseal " + build.version;
  byId("build-go-version").textContent = build.goVersion;
  byId("build-platform").textContent = build.platform;
  byId("build-revision-row").hidden = !build.revision && !build.modified;
  byId("build-revision").textContent = (build.revision || "Unknown") + (build.modified ? " · modified" : "");
  byId("build-details").hidden = false;
}

byId("check-updates").addEventListener("click", async event => {
  const check = event.currentTarget;
  if (check.getAttribute("aria-disabled") === "true") return;
  const status = byId("update-status"), link = byId("github-releases");
  check.setAttribute("aria-disabled", "true");
  check.textContent = "Checking…";
  status.textContent = "Checking GitHub Releases…";
  link.hidden = true;
  try {
    const result = await api("updates", {method: "POST"});
    switch (result.status) {
    case "available": status.textContent = result.version + " is available."; break;
    case "current": status.textContent = "You’re on the latest release."; break;
    case "latest": status.textContent = "Latest published release: " + result.version + "."; break;
    case "none": status.textContent = "No public release found on GitHub."; break;
    default: throw new Error("Unrecognized update status.");
    }
    link.hidden = result.status !== "available" && result.status !== "latest";
    check.textContent = "Check again";
  } catch (error) {
    status.textContent = error.message;
    check.textContent = "Try again";
  } finally {
    check.removeAttribute("aria-disabled");
  }
});

document.addEventListener("keydown", e => {
  if (e.defaultPrevented || e.isComposing || e.ctrlKey || e.altKey || e.metaKey || document.querySelector("dialog[open]") ||
      e.target.isContentEditable) return;
  if (e.target === byId("filter") && e.key === "ArrowDown" && !e.shiftKey) {
    moveTreeFocus(e);
    return;
  }
  if (e.target.closest?.("input,textarea,select") && !e.target.classList?.contains("review-check")) return;
  if (e.key === "?") {
    e.preventDefault();
    showShortcuts(document.activeElement);
  } else if (e.key === "/") {
    e.preventDefault();
    if (window.matchMedia("(max-width: 750px)").matches) mobileTree(true);
    byId("filter").focus();
  } else if (e.key === "n") {
    e.preventDefault();
    if (panel === "findings") showModules();
    else if (panel === "agents") showFindings();
    else showAgents();
  } else if (e.key === "t") {
    e.preventDefault();
    focusCurrentTreeRow();
  } else if ((e.key === "<" || (e.key === "ArrowLeft" && !e.shiftKey)) && e.target.matches?.("#tree summary")) {
    e.preventDefault();
    e.target.closest("details").open = false;
  } else if (e.key === "ArrowRight" && !e.shiftKey && byId("sidebar").contains(e.target)) {
    e.preventDefault();
    byId("main").focus({preventScroll: true});
    mobileTree(false);
  } else if (!e.shiftKey && (e.key === "ArrowUp" || e.key === "ArrowDown") &&
      (e.target.closest?.("#sidebar, .mast") || (e.target === document.body && !window.matchMedia("(max-width: 750px)").matches))) {
    moveTreeFocus(e);
  }
});
window.addEventListener("beforeunload", e => {
  if (dirtyDraft()) {
    e.preventDefault();
    e.returnValue = "";
  }
});
window.addEventListener("pagehide", () => aiReview?.cancel());
document.addEventListener("visibilitychange", () => {
  if (review && !document.hidden) { fetchNotes(true); refreshJobStatus(); }
});

async function init() {
  try {
    if (!access?.token || !currentRoutePath()) {
      problem(new Error("Open the launch link printed by vendorseal web, then reload this tab."));
      return;
    }
    for (const panel of ["modules", "agents", "findings"]) byId(panel + "-tab").setAttribute("href", routeURL({panel}));
    const openingPanel = parseRoute(currentRoutePath())?.panel;
    review = await api(openingPanel === "modules" || openingPanel === "agents" ? "review?lines=1" : "review");
    showBuildDetails(review.build);
    moduleCatalog = moduleLineRequest = selectedModules = undefined;
    moduleLineCounts = review.moduleLines && new Map(Object.entries(review.moduleLines));
    modulePathRequests.clear();
    // Keep generated manifests addressable by ID for saved findings.
    treeFiles = review.files.filter(f => !f.generatedManifest);
    // Startup can be retried after rendering the tree. Rebind its controls to the new catalog.
    delete byId("tree").dataset.scope;
    checklistError(review.checklistError || "");
    fileByPath = new Map(review.files.map(f => [f.path, f]));
    document.title = review.project + " · vendorseal";
    const project = byId("project");
    const [host, ...parts] = review.project.split("/");
    project.textContent = host;
    for (const part of parts) project.append("/", element("wbr"), part);
    byId("base").textContent = review.base || "HEAD";
    byId("comparison").hidden = false;
    byId("all-count").textContent = treeFiles.length;
    const changed = treeFiles.filter(f => f.status !== "=").length;
    byId("changed-count").textContent = changed;
    const first = treeFiles.find(matchesScope);
    if (first) expanded.add(first.module);
    const opening = openRoute(parseRoute(currentRoutePath()), window.history.state?.reviewIndex ?? 0);
    if (panel !== "findings") fetchNotes(true);
    await opening;
  } catch (error) {
    problem(error, error.cause?.status === 401 ? () => window.location.reload() : init);
  }
}
init();
