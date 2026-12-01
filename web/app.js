"use strict";

const byId = id => document.getElementById(id);
const view = byId("view");
const statuses = {
  A: ["Added", "add"],
  D: ["Deleted", "del"],
  M: ["Modified", "mod"],
  "=": ["Unchanged", ""]
};
let review, file, detail, draft;
let capabilities, vulnerabilities;
let aiReview, preferredProvider;
let moduleName, moduleScan;
let fullFileCapabilitiesOpen = false;
const collapsedCapabilityFiles = new Set();
let fileScope = "changed", mode = "diff", panel = "files", noteScope = "all";
let noteStatus = "open";
let humanNotesOnly = false;
let loadNumber = 0;
let notesRequest = 0, noteCount, vulnerabilityCount;
const expanded = new Set();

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

async function apiResponse(path, options) {
  const response = await fetch("api/" + path, options);
  if (!response.ok) {
    const body = await response.json().catch(() => ({}));
    throw new Error(body.error || "Request failed (" + response.status + ").");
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
  if (panel === "module" && value !== "module") moduleScan?.cancel();
  if (aiReview && (panel !== value || (value === "module" && aiReview.module !== moduleName))) {
    aiReview.cancel();
    aiReview = null;
  }
  panel = value;
  const activeTab = panel === "module" ? "files" : panel;
  for (const name of ["files", "findings"]) {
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
  const modules = new Map();
  for (const f of review.files) {
    if (!matchesScope(f) || !f.path.toLowerCase().includes(query)) continue;
    if (!modules.has(f.module)) modules.set(f.module, []);
    modules.get(f.module).push(f);
  }
  for (const [name, files] of modules) {
    const group = element("details");
    group.id = "module-" + name;
    group.open = expanded.has(name) || Boolean(query);
    const heading = element("summary", "", name);
    heading.append(element("small", "", files.length));
    if (panel === "module" && moduleName === name) heading.setAttribute("aria-current", "true");
    heading.addEventListener("click", event => {
      // Make the first file reachable before the deferred details toggle event.
      if (!group.open) populate();
      if (panel === "module" && moduleName === name) return;
      event.preventDefault();
      showModule(name, undefined, event.detail === 0);
    });
    group.append(heading);
    // Keep the current file reachable by keyboard and populate other modules on expansion.
    function populate() {
      if (group.children.length > 1) return;
      const list = document.createDocumentFragment();
      for (const f of files) {
        const row = button("", "file-row", () => openFile(f));
        row.id = "file-" + f.id;
        const label = f.path.startsWith(name + "/") ? f.path.slice(name.length + 1) : f.path;
        row.title = f.path + " (" + statuses[f.status][0] + ")";
        row.setAttribute("aria-label", row.title);
        row.setAttribute("aria-current", panel === "files" && file?.id === f.id);
        row.append(element("span", "path", label));
        if (f.status !== "=") row.append(element("span", "flag " + statuses[f.status][1], f.status));
        list.append(row);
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
    tree.append(group);
  }
  if (!modules.size) {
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
  const rows = Array.from(byId("tree").querySelectorAll("summary, details[open] > .file-row"));
  if (!rows.length) return;
  const down = event.key === "ArrowDown";
  let index = rows.indexOf(document.activeElement);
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

function dirtyDraft() {
  return draft && (draft.comment !== draft.initialComment || draft.range !== draft.initialRange);
}

async function canLeave() {
  const dialog = byId("discard-draft");
  if (dialog.open || draft?.saving) return false;
  if (dirtyDraft()) {
    const discard = await new Promise(resolve => {
      function finish(discard) {
        dialog.close();
        resolve(discard);
      }
      byId("keep-editing").onclick = () => finish(false);
      byId("confirm-discard").onclick = () => finish(true);
      dialog.oncancel = e => { e.preventDefault(); finish(false); };
      dialog.showModal();
    });
    if (!discard) {
      if (!document.activeElement?.matches(".editor input,.editor textarea")) {
        byId("note-comment")?.focus({preventScroll: true});
      }
      return false;
    }
  }
  draft = null;
  return true;
}

async function showFiles(initialWarning) {
  if (!review || !await canLeave()) return;
  if (file && matchesScope(file)) return openFile(file, undefined, false, false);
  const next = (moduleName && review.files.find(f => f.module === moduleName && matchesScope(f))) ||
    review.files.find(matchesScope);
  if (next) return showModule(next.module, initialWarning);
  const request = ++loadNumber;
  file = detail = null;
  noteScope = "all";
  selectPanel("files");
  renderTree();
  if (review.files.length) {
    empty("No dependency changes", "", button("Browse all files", "action", () => changeScope("all")));
  } else {
    empty("No dependency files", "The selected review contains no dependency files.");
  }
  try {
    const warning = initialWarning ?? (await api("review")).warning;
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
      (panel === "module" && !review.files.some(f => f.module === moduleName && matchesScope(f)))) showFiles();
  else renderTree();
}

async function openFile(f, target, editing = false, startScan = true) {
  if (!await canLeave()) return;
  const previous = file;
  const reopening = panel === "files" && previous?.id === f.id;
  const scrollTop = byId("main").scrollTop;
  const pageTop = window.scrollY;
  const request = ++loadNumber;
  file = f;
  detail = null;
  selectPanel("files");
  if (!matchesScope(f)) fileScope = "all";
  if (!f.path.toLowerCase().includes(byId("filter").value.trim().toLowerCase())) byId("filter").value = "";
  expanded.add(f.module);
  mobileTree(false);
  renderTree();
  view.setAttribute("aria-busy", "true");
  view.replaceChildren(element("p", "empty", "Opening " + f.path + "…"));
  try {
    const data = await api("file?id=" + f.id);
    if (request !== loadNumber) return;
    detail = data;
    setWarning(data.warning);
    if (target?.line || f.status === "=") mode = "source";
    else if (target || !previous || previous.status === "=") mode = "diff";
    // Keep expanded entries when jumping to a call site in the open file.
    if (capabilities?.id !== f.id) {
      capabilities?.cancel();
      capabilities = null;
    }
    if (data.capabilityPackage && (data.capabilityReport || startScan)) {
      capabilities ??= fileCapabilities(f);
      capabilities.load(data.capabilityReport);
    }
    view.setAttribute("aria-busy", "false");
    renderFile(target?.line);
    if (target?.line) {
      const row = byId("reported-line");
      if (row) {
        row.focus({preventScroll: true});
        row.scrollIntoView({block: "center"});
      } else setWarning("The reported line is outside this working file.");
    } else if (target) {
      const current = data.notes.find(n => n.id === target.id);
      if (current) {
        const anchor = byId("note-" + current.id);
        if (!anchor) setWarning("This note starts outside the diff. Edit its range to place it on a displayed line.");
        if (editing) editNote(current);
        else anchor?.scrollIntoView({block: "center"});
      } else {
        setWarning("This note was removed. Open Findings to refresh the list.");
      }
    } else if (reopening) {
      byId("main").scrollTop = scrollTop;
      window.scrollTo(window.scrollX, pageTop);
    } else {
      byId("main").scrollTop = 0;
      if (previous && window.matchMedia("(max-width: 750px)").matches) byId("main").scrollIntoView({block: "start"});
    }
  } catch (error) {
    if (request === loadNumber) problem(error, () => openFile(f, target, editing, startScan));
  }
}

function locationOf(n) {
  return (n.old ? "old " : "") + n.start + (n.end === n.start ? "" : "-" + n.end);
}

function locationLabel(n) {
  return (n.old ? "Base " : "") + (n.start === n.end ? "line " : "lines ") +
    n.start + (n.start === n.end ? "" : "–" + n.end);
}

function gutterID(old, number) {
  return "line-" + (old ? "base-" : "working-") + number;
}

function focusLine(old, number) {
  (byId(gutterID(old, number)) || view.querySelector('.switch button[aria-pressed="true"]'))?.focus({preventScroll: true});
}

async function addDraft(old, anchor, end = anchor, original = null) {
  const extending = draft && !draft.original && !original;
  if (extending) {
    if (draft.saving) return;
    const first = byId(gutterID(draft.old, draft.anchor));
    const next = byId(gutterID(old, anchor));
    if (old !== draft.old || !first || first.dataset.hunk !== next?.dataset.hunk) {
      byId("range-hint").textContent = "Choose an end line on the same side of this hunk.";
      return;
    }
    if (anchor === end) anchor = draft.anchor;
  } else if (!await canLeave()) return;
  const start = Math.min(anchor, end);
  const range = locationOf({old, start, end: Math.max(anchor, end)});
  if (extending) Object.assign(draft, {anchor, start, range});
  else {
    const comment = original?.rawComment || "";
    draft = {original, old, anchor, start, range, comment, initialRange: range, initialComment: comment};
  }
  renderFile();
  const field = byId("note-comment");
  field.focus({preventScroll: true});
  field.scrollIntoView({block: "nearest"});
}

function editNote(n) {
  addDraft(n.old, n.start, n.end, n);
}

function fitComment() {
  const comment = byId("note-comment");
  if (!comment) return;
  const style = getComputedStyle(comment);
  comment.rows = 1;
  const padding = parseFloat(style.paddingTop) + parseFloat(style.paddingBottom);
  comment.rows = Math.ceil((comment.scrollHeight - padding) / parseFloat(style.lineHeight));
}

function writeNote(action, patchID, n, range, comment) {
  return api("notes", {
    method: "POST",
    headers: {"Content-Type": "application/json"},
    body: JSON.stringify({action, file: n?.file ?? file.id, patchID, id: n?.id, version: n?.version, range, comment})
  });
}

function removeAnnotation(n) {
  detail.notes = detail.notes.filter(note => note.id !== n.id);
  byId("note-" + n.id)?.remove();
  for (const row of view.querySelectorAll(".line.marked")) {
    const marked = Array.from(row.querySelectorAll("button.gutter")).some(g => detail.notes.some(note =>
      note.old === (g.dataset.side === "base") && note.start <= g.value && g.value <= note.end));
    if (!marked) row.classList.remove("marked");
  }
  if (document.activeElement === document.body) focusLine(n.old, n.start);
}

function noteActions(n, onEdit, onStatusChange) {
  const actions = element("span", "note-actions");
  actions.setAttribute("role", "group");
  actions.setAttribute("aria-label", "Note actions for " + locationLabel(n));
  const toggle = button(n.resolved ? "Reopen" : "Resolve", "resolve-note", async () => {
    const request = loadNumber;
    toggle.disabled = edit.disabled = more.disabled = true;
    actions.querySelector(".problem")?.remove();
    try {
      const updated = await writeNote(n.resolved ? "reopen" : "resolve", n.patchID, n);
      n.resolved = Boolean(updated.resolved);
      n.version = updated.version;
      if (request === loadNumber) onStatusChange(document.activeElement === document.body || document.activeElement === toggle);
    } catch (error) {
      if (request !== loadNumber) return;
      if (actions.isConnected) {
        const message = element("span", "problem", error.message);
        message.setAttribute("role", "alert");
        actions.append(message);
      } else setWarning(error.message);
    } finally {
      toggle.disabled = edit.disabled = more.disabled = false;
      if (toggle.isConnected && document.activeElement === document.body) toggle.focus({preventScroll: true});
    }
  });
  const edit = button("Edit", "", onEdit);
  const more = element("button", "more-actions", "⋯");
  more.type = "button";
  more.title = "More actions";
  more.setAttribute("aria-label", "More actions for " + locationLabel(n));
  more.setAttribute("aria-haspopup", "menu");
  const menu = element("span", "note-menu");
  menu.popover = "auto";
  menu.setAttribute("role", "menu");
  menu.setAttribute("aria-label", "Note actions");
  more.popoverTargetElement = menu;
  const remove = button("Delete note…", "", () => {
    menu.hidePopover();
    const prompt = element("span", "delete-prompt");
    prompt.setAttribute("role", "group");
    prompt.setAttribute("aria-label", "Delete note on " + locationLabel(n));
    const cancel = button("Cancel", "", () => {
      actions.replaceChildren(toggle, edit, more, menu);
      more.focus({preventScroll: true});
    });
    const accept = button("Delete note", "danger", async () => {
      const request = loadNumber;
      cancel.disabled = accept.disabled = true;
      accept.textContent = "Deleting…";
      prompt.querySelector(".problem")?.remove();
      try {
        await writeNote("delete", n.patchID, n);
      } catch (error) {
        if (request !== loadNumber) return;
        cancel.disabled = accept.disabled = false;
        accept.textContent = "Delete note";
        if (prompt.isConnected) {
          const message = element("span", "problem", error.message);
          message.setAttribute("role", "alert");
          prompt.append(message);
        } else setWarning(error.message);
        return;
      }
      if (request === loadNumber && panel === "findings") {
        await loadNotes(byId("notes-content"));
        if (panel === "findings" && document.activeElement === document.body) byId("notes-heading").focus({preventScroll: true});
      } else {
        fetchNotes(true);
        if (request === loadNumber) removeAnnotation(n);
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
    } else if (e.key === "ArrowDown" || e.key === "ArrowUp") e.preventDefault();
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
  actions.append(toggle, edit, more, menu);
  return actions;
}

function editor() {
  const active = draft;
  const form = element("form", "editor");
  const rangeLabel = element("label", "", "Line or range");
  const range = element("input");
  range.value = active.range;
  range.required = true;
  range.placeholder = "14-18";
  range.addEventListener("input", () => { active.range = range.value; });
  rangeLabel.append(range);
  const location = element("div", "editor-range");
  location.append(rangeLabel);
  if (!active.original) {
    const hint = element("small", "range-hint", "Select another line number to extend the range.");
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
  comment.required = true;
  comment.addEventListener("input", () => { active.comment = comment.value; });
  if (!CSS.supports("field-sizing", "content")) {
    requestAnimationFrame(fitComment);
    comment.addEventListener("input", fitComment);
  }
  const actions = element("footer");
  const save = element("button", "save", "Save note");
  save.type = "submit";
  save.title = "Save note (Ctrl or Command + Enter)";
  const cancel = button("Cancel", "quiet", async () => {
    if (!await canLeave()) return;
    renderFile();
    focusLine(active.old, active.anchor);
  });
  actions.append(save, cancel);
  form.append(location, commentLabel, comment, actions);
  form.addEventListener("keydown", e => {
    if (e.key === "Escape") { e.preventDefault(); cancel.click(); }
    if (e.key === "Enter" && (e.ctrlKey || e.metaKey)) { e.preventDefault(); form.requestSubmit(); }
  });
  form.addEventListener("submit", async e => {
    e.preventDefault();
    if (active.saving) return;
    active.saving = true;
    save.disabled = cancel.disabled = range.disabled = comment.disabled = true;
    form.querySelector(".problem")?.remove();
    const current = file;
    try {
      await writeNote(active.original ? "edit" : "add", detail.patchID, active.original, range.value, comment.value);
      if (!active.original) fetchNotes(true);
      draft = null;
      await openFile(current);
    } catch (error) {
      active.saving = false;
      save.disabled = cancel.disabled = range.disabled = comment.disabled = false;
      const message = element("p", "problem", error.message);
      message.setAttribute("role", "alert");
      form.prepend(message);
      comment.focus();
    }
  });
  return form;
}

function annotation(n) {
  const box = element("article", n.tool ? "annotation tool-note" : "annotation");
  box.id = "note-" + n.id;
  const head = element("header");
  head.append(element("strong", "", "Note · " + locationLabel(n)));
  if (n.tool) head.append(toolLabel(n));
  if (n.resolved) head.append(element("span", "note-status", "Resolved"));
  head.append(noteActions(n, () => editNote(n), focus => {
    const current = byId(box.id);
    if (!current) return;
    const updated = annotation(n);
    current.replaceWith(updated);
    if (focus) updated.querySelector(".resolve-note").focus({preventScroll: true});
  }));
  box.append(head, element("p", "comment", n.comment));
  return box;
}

function toolLabel(n) {
  const provider = review.aiProviders.find(p => p.id === n.tool);
  const badge = element("span", "tool-label", (provider?.name || n.tool) + (n.edited ? " (edited)" : ""));
  if (n.model) badge.title = n.model;
  return badge;
}

function bindLineSelection(grid) {
  let highlighted = [];
  function highlight(first, last) {
    for (const g of highlighted) g.classList.remove("selected-line");
    highlighted = [];
    if (!first || !last || first.dataset.hunk !== last.dataset.hunk) return;
    const old = first.dataset.side === "base";
    const a = Number(first.value), b = Number(last.value);
    for (let i = Math.min(a, b); i <= Math.max(a, b); i++) {
      const g = byId(gutterID(old, i));
      g.classList.add("selected-line");
      highlighted.push(g);
    }
  }
  function highlightDraft() {
    const m = /^(old\s+)?(\d+)(?:\s*[-–]\s*(\d+))?$/.exec(draft?.range.trim() || "");
    const old = file.status === "D" || Boolean(m?.[1]);
    const start = Number(m?.[2]), end = Number(m?.[3] || m?.[2]);
    highlight(start <= end && byId(gutterID(old, start)), byId(gutterID(old, end)));
  }
  if (draft) {
    highlightDraft();
    grid.querySelector(".editor input")?.addEventListener("input", highlightDraft);
  }

  let drag, suppressClick = false;
  function endpoint(e) {
    const row = document.elementFromPoint(e.clientX, e.clientY)?.closest(".line");
    const g = row?.querySelector('button[data-side="' + drag.first.dataset.side + '"]');
    return g && grid.contains(g) && g.dataset.hunk === drag.first.dataset.hunk ? g : null;
  }
  grid.addEventListener("pointerdown", e => {
    const first = e.target.closest("button.gutter");
    if (!first || !e.isPrimary || e.button !== 0) return;
    suppressClick = false;
    if (e.pointerType === "touch") return; // Keep native scrolling; two taps select a range.
    drag = {id: e.pointerId, first, last: first};
    first.setPointerCapture(e.pointerId);
  });
  grid.addEventListener("pointermove", e => {
    if (drag?.id !== e.pointerId) return;
    const last = endpoint(e);
    if (last === drag.last) return;
    drag.last = last;
    highlight(drag.first, last);
  });
  grid.addEventListener("pointerup", e => {
    if (drag?.id !== e.pointerId) return;
    const first = drag.first, last = endpoint(e);
    drag = null;
    suppressClick = last !== first;
    highlightDraft();
    if (last && last !== first) addDraft(first.dataset.side === "base", Number(first.value), Number(last.value));
  });
  grid.addEventListener("lostpointercapture", e => {
    if (drag?.id !== e.pointerId) return;
    drag = null;
    highlightDraft();
  });
  grid.addEventListener("click", e => {
    const g = e.target.closest("button.gutter");
    if (g && (!suppressClick || !e.detail)) addDraft(g.dataset.side === "base", Number(g.value));
    suppressClick = false;
  });
}

async function showModule(name, warning, fromKeyboard = false) {
  if (!await canLeave()) return;
  ++loadNumber;
  if (moduleName !== name) {
    moduleScan?.cancel();
    moduleScan = null;
    moduleName = name;
  }
  selectPanel("module");
  if (warning) setWarning(warning);
  const group = byId("module-" + name);
  const open = !fromKeyboard || !group?.open;
  if (open) expanded.add(name);
  else expanded.delete(name);
  if (group) group.open = open;
  if (!fromKeyboard) mobileTree(false);
  renderTree();
  byId("main").scrollTop = 0;
  aiReview ??= scopeAIReview(name);
  const header = element("div", "review-heading");
  header.append(element("h1", "heading", name), aiReview.toggle);
  view.replaceChildren(header, aiReview.section);
  view.setAttribute("aria-busy", "false");
  if (!review.capabilities) {
    view.append(element("p", "empty", "Install Capslock and restart vendorseal web to see this module’s capabilities."));
    return;
  }
  moduleScan ??= scanPanel(null, "Capslock", "capabilities?module=" + encodeURIComponent(name),
    "Comparing base and working-tree capabilities across all modules…", renderModuleCapabilities, name);
  moduleScan.section.classList.add("module-capabilities");
  view.append(moduleScan.section);
  moduleScan.load();
}

function renderModuleCapabilities(data, files, results) {
  const gains = data.newCapabilities || [];
  const allList = element("div");
  for (const item of data.capabilities || []) allList.append(capabilityEntry(item, files));
  if (gains.length) {
    const newList = element("div");
    for (const item of gains) newList.append(capabilityEntry(item, files));
    allList.hidden = true;
    const toggle = switcher("Module capabilities", [["new", "New capabilities"], ["all", "Capabilities"]], "new", next => {
      newList.hidden = next !== "new";
      allList.hidden = next !== "all";
      for (const control of toggle.children) control.setAttribute("aria-pressed", control.value === next);
    });
    results.append(toggle, newList);
  }
  results.append(allList);
  for (const [label, packages] of [
    ["Packages skipped", data.skipped],
    ["Base comparison unavailable", data.comparisonSkipped]
  ]) {
    if (!packages?.length) continue;
    const skipped = element("details", "coverage");
    skipped.append(element("summary", "", label + " (" + packages.length + ")"));
    const list = element("ul");
    for (const item of packages) {
      const row = element("li");
      row.append(element("code", "", item.package), element("span", "", item.reason));
      list.append(row);
    }
    skipped.append(list);
    results.append(skipped);
  }
  if (data.unavailable) return data.unavailable;
  return gains.length || data.skipped?.length || data.comparisonSkipped?.length ? "" : "Capslock found no new package capabilities.";
}

function scanPanel(heading, tool, endpoint, loading, render, subject = heading.textContent) {
  const section = element("section", "package-scan");
  section.setAttribute("aria-label", tool + " results for " + subject);
  const header = element("header");
  const snapshots = tool === "Capslock" ? (review.base || "HEAD") + " → Working tree" : "Working tree";
  const scopeText = platform => tool + " · " + snapshots + " · " + platform + " · cgo disabled";
  const scope = element("span", "", scopeText("host platform"));
  if (heading) header.append(heading);
  header.append(scope);
  const status = element("p");
  status.setAttribute("role", "status");
  const results = element("div");
  section.append(header, status, results);

  let request, loaded = false;
  async function load(report) {
    if (loaded || (request && !request.signal.aborted)) return;
    request = new AbortController();
    const {signal} = request;
    status.textContent = loading;
    results.replaceChildren();
    try {
      const data = report ?? await api(endpoint, {signal});
      if (signal.aborted) return;
      if (data.platform) scope.textContent = scopeText(data.platform);
      const files = new Map(review.files.filter(f => f.status !== "D").map(f => [f.path, f]));
      status.textContent = render(data, files, results);
      loaded = true;
    } catch (error) {
      if (signal.aborted) return;
      status.textContent = error.message;
      results.append(button("Try again", "action", () => {
        status.tabIndex = -1;
        status.focus({preventScroll: true});
        load();
      }));
    } finally {
      if (request?.signal === signal) request = null;
    }
  }
  return {section, load, cancel: () => request?.abort()};
}

function fileCapabilities(f) {
  const heading = element("h2");
  const notice = element("p", "coverage");
  let report;
  const scan = scanPanel(heading, "Capslock", "capabilities?id=" + f.id, "Comparing base and working-tree capabilities across all modules…", (data, files, results) => {
    report = data;
    const gains = new Set(data.newCapabilities?.map(item => item.name));
    for (const item of data.capabilities || []) {
      const entry = capabilityEntry(item, files, true);
      if (!gains.has(item.name)) entry.classList.add("full-file-only");
      results.append(entry);
    }
    setMode(mode);
    return "";
  });
  const {section} = scan;
  section.id = "file-capabilities";
  section.hidden = true;
  section.append(notice);
  let open = fullFileCapabilitiesOpen;
  const toggle = button("", "action", () => {
    open = !open;
    fullFileCapabilitiesOpen = open;
    if (open) collapsedCapabilityFiles.delete(f.id);
    else collapsedCapabilityFiles.add(f.id);
    setMode(mode);
  });
  toggle.hidden = true;
  toggle.setAttribute("aria-controls", section.id);
  function setMode(value) {
    const diff = value === "diff";
    heading.textContent = diff ? "Call sites for new package capabilities in this file" : "Capability call sites in this file";
    section.setAttribute("aria-label", heading.textContent);
    section.classList.toggle("diff", diff);
    toggle.textContent = diff ? "New capabilities" : "Capabilities";
    toggle.title = diff ? "Show call sites for capabilities this package gained since the base revision" : "Show capability call sites in this file";
    toggle.hidden = !section.querySelector(diff ? "details:not(.full-file-only)" : "details");
    if (diff && !toggle.hidden) open = !collapsedCapabilityFiles.has(f.id);
    notice.textContent = report?.unavailable ||
      (diff && report?.comparisonUnavailable ? "Base comparison unavailable. " + report.comparisonUnavailable : "");
    notice.hidden = !notice.textContent;
    section.hidden = notice.hidden && (toggle.hidden || !open);
    toggle.setAttribute("aria-expanded", !section.hidden);
  }
  return {id: f.id, section, toggle, setMode, load: scan.load, cancel: scan.cancel};
}

function renderVulnerabilities(data, files, results) {
  vulnerabilityCount = data.findings.length;
  updateFindingsCount();
  if (data.unversioned?.length) {
    results.append(element("p", "coverage", "govulncheck could not match advisories by version for " + data.unversioned.join(", ") + "."));
  }
  for (const item of data.findings) results.append(vulnerabilityEntry(item, files));
  if (data.findings.length) return "";
  return data.unversioned?.length ? "No known vulnerabilities found in the versioned modules checked." :
    "No known vulnerabilities found in the project scan.";
}

function capabilityEntry(item, files, fileView = false) {
  const entry = element("details");
  const label = item.name.toLowerCase().replaceAll("_", " ");
  const summary = element("summary", "", label.charAt(0).toUpperCase() + label.slice(1));
  if (item.type) summary.append(element("small", "", item.type));
  entry.append(summary);
  entry.addEventListener("toggle", () => {
    if (!entry.open || entry.children.length > 1) return;
    if (item.packages?.length) entry.append(element("p", "", "Gained by " + item.packages.join(", ")));
    if (!item.locations?.length) {
      entry.append(element("p", "", "No source locations reported."));
      return;
    }
    entry.append(scanLocations(item.locations, files, fileView));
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
  const link = element("a", "symbol-doc", "↗");
  link.href = url;
  link.target = "_blank";
  link.rel = "noopener noreferrer";
  link.title = "Documentation for " + subject + " on pkg.go.dev (opens in a new tab)";
  link.setAttribute("aria-label", link.title);
  return link;
}

function scanLocations(locations, files, fileView = false) {
  const list = element("ul");
  for (const location of locations) {
    const li = element("li");
    const path = location.path + ":" + location.line;
    const label = fileView ? String(location.line) : path;
    const target = !location.project && files.get(location.path);
    if (target) {
      const jump = button(label, "quiet", () => openFile(target, {line: location.line}));
      jump.title = "Open " + path + " in full file";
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

// A scoped review streams one JSON progress record per line. A broken or
// canceled connection must never be reported as a successful review.
async function readAIProgress(response, update) {
  const reader = response.body.pipeThrough(new TextDecoderStream()).getReader();
  let pending = "";
  try {
    while (true) {
      const {value, done} = await reader.read();
      pending += value || "";
      const lines = pending.split("\n");
      pending = done ? "" : lines.pop();
      for (const line of lines) {
        if (!line) continue;
        const progress = JSON.parse(line);
        update(progress);
        if (progress.error) throw new Error(progress.error);
        if (progress.done) return;
      }
      if (done) throw new Error("The review connection closed before completion.");
    }
  } finally {
    reader.releaseLock();
  }
}

function scopeAIReview(module) {
  const all = module === undefined;
  const scope = all ? {scope: "all"} : {scope: "module", module};
  const changed = review.files.filter(f => f.status !== "=" && (all || f.module === module)).length;
  const section = element("section", "ai-review");
  section.id = "ai-review";
  section.setAttribute("aria-label", "AI security review");
  section.hidden = true;
  const toggle = button(all ? "AI review all" : "AI review", "action", () => {
    section.hidden = !section.hidden;
    toggle.setAttribute("aria-expanded", String(!section.hidden));
    if (!section.hidden) {
      (running ? stop : select).focus();
      if (initial && !plan && !planning) loadPlan();
    } else if (planning) {
      planning.abort();
      planning = null;
    }
  });
  toggle.disabled = changed === 0;
  toggle.title = changed ? (all ? "Review all changed dependencies" : "Review changes in " + module) : "No changed files to review";
  toggle.setAttribute("aria-controls", section.id);
  toggle.setAttribute("aria-expanded", "false");
  const label = element("label", "", "Provider");
  const select = element("select");
  for (const p of review.aiProviders) {
    const option = element("option", "", p.name + (p.unavailable ? " (unavailable)" : p.auth ? " · " + p.auth : ""));
    option.value = p.id;
    select.append(option);
  }
  const initial = review.aiProviders.find(p => p.id === preferredProvider && !p.unavailable) ||
    review.aiProviders.find(p => !p.unavailable);
  if (initial) select.value = initial.id;
  label.append(select);
  const modelLabel = element("label", "", "Model");
  const model = element("input");
  model.placeholder = "CLI default";
  model.setAttribute("autocomplete", "off");
  model.spellcheck = false;
  model.maxLength = 128;
  modelLabel.append(model);

  const info = element("p");
  info.id = "ai-disclosure";
  const estimate = element("p");
  const status = element("p");
  status.setAttribute("role", "status");
  const skips = element("details", "ai-skips");
  skips.hidden = true;
  const skippedFiles = element("ul");
  skips.append(element("summary", "", "Skipped files"), skippedFiles);
  let planning, plan, running;

  async function loadPlan() {
    planning = new AbortController();
    const {signal} = planning;
    retry.hidden = true;
    estimate.textContent = "Checking " + changed.toLocaleString() + " changed files locally…";
    try {
      const result = await api("ai-plan?" + new URLSearchParams(scope), {signal});
      if (signal.aborted) return;
      plan = result;
      estimate.textContent = plan.eligible
        ? plan.eligible.toLocaleString() + " of " + plan.total.toLocaleString() + " changed files · " +
          plan.batches.toLocaleString() + (plan.batches === 1 ? " provider run" : " provider runs") + " · " +
          Math.ceil(plan.bytes / 1024).toLocaleString() + " KiB of input." +
          (plan.capabilities ? " Includes available Capslock hints for newly gained capabilities." : "")
        : "No changed text diffs within the review limits.";
    } catch (error) {
      if (!signal.aborted) {
        estimate.textContent = error.message;
        retry.hidden = false;
      }
    } finally {
      if (planning?.signal === signal) planning = null;
      updateProvider();
    }
  }

  function updateProvider() {
    const p = review.aiProviders.find(p => p.id === select.value);
    run.disabled = !plan?.eligible || !p || Boolean(p.unavailable) || Boolean(running);
    info.textContent = !p || p.unavailable ? p?.unavailable || "No AI provider is available." :
      "Run review sends changed dependency diffs " + (all ? "across all modules in this review" : "in " + module) +
      " to " + p.name + ". " + (model.value.trim() ? "Selected model: " + model.value.trim() + "." :
      "The CLI selects its default model.") + " Each batch has a 3-minute timeout.";
  }
  const retry = button("Retry preview", "action", loadPlan);
  retry.hidden = true;
  const stop = button("Cancel review", "", () => running?.abort());
  stop.hidden = true;
  const run = button("Run review", "action", async () => {
    if (run.disabled || running) return;
    const provider = review.aiProviders.find(p => p.id === select.value);
    const selectedModel = model.value.trim();
    preferredProvider = provider.id;
    running = new AbortController();
    const {signal} = running;
    select.disabled = model.disabled = run.disabled = true;
    stop.hidden = false;
    stop.focus();
    skips.hidden = true;
    skippedFiles.replaceChildren();
    const reviewer = provider.name + " · " + (selectedModel || "CLI default");
    const modelsUsed = new Set();
    let summary = "";
    let reviewed = 0;
    let added = 0;
    status.textContent = reviewer + " · Starting review…";
    try {
      const response = await apiResponse("ai-review", {
        method: "POST", headers: {"Content-Type": "application/json"}, signal,
        body: JSON.stringify({...scope, provider: provider.id, model: selectedModel || undefined,
          maxBatches: plan.batches, capabilities: plan.capabilities})
      });
      await readAIProgress(response, p => {
        if (p.added > added && !p.done) fetchNotes(true);
        added = p.added;
        if (p.reviewed > reviewed) modelsUsed.add(p.model || selectedModel || "CLI default (model unreported)");
        reviewed = p.reviewed;
        if (p.skip) {
          const item = element("li");
          const skipped = review.files.find(f => f.path === p.skip.path);
          item.append(skipped ? filePathButton(skipped) : p.skip.path, " — " + p.skip.reason);
          skippedFiles.append(item);
          skips.hidden = false;
        }
        summary = p.reviewed.toLocaleString() + " of " + p.total.toLocaleString() + " files reviewed · " +
          p.skipped.toLocaleString() + " skipped · " + p.added.toLocaleString() + (p.added === 1 ? " new note" : " new notes");
        const batch = p.batches ? " · Run " + p.batches + " of " + plan.batches + (p.module ? " · " + p.module : "") : "";
        const reported = p.done ? [...modelsUsed].join(", ") : p.model;
        const attribution = reported ? provider.name + " · " + reported : reviewer;
        if (p.findings > p.added) summary += " · " + p.findings + " findings including existing notes";
        status.textContent = (p.done && !p.error ? "Review complete · " : "") + attribution + batch + " · " + summary + ".";
      });
    } catch (error) {
      status.textContent = (signal.aborted ? "Review canceled." : error.message) +
        (summary ? " " + summary + "." : "") +
        (reviewed ? " Saved notes are in Findings. Starting again resends completed batches." : "");
    } finally {
      running.abort();
      running = null;
      select.disabled = model.disabled = false;
      updateProvider();
      stop.hidden = true;
      if (section.isConnected && !section.hidden && (document.activeElement === stop || document.activeElement === document.body)) {
        run.focus({preventScroll: true});
      }
      if (all && section.isConnected) loadNotes(byId("notes-content"));
      else fetchNotes(true);
    }
  });
  run.setAttribute("aria-describedby", "ai-disclosure ai-estimate");
  estimate.id = "ai-estimate";
  select.addEventListener("change", () => {
    model.value = "";
    updateProvider();
  });
  model.addEventListener("input", updateProvider);
  updateProvider();
  const controls = element("div", "ai-controls");
  controls.append(label, modelLabel, run, stop);
  section.append(controls, info, estimate, retry, status, skips);
  return {module, toggle, section, cancel() { planning?.abort(); running?.abort(); }};
}

function renderFile(sourceLine) {
  const heading = element("h1", "heading");
  const slash = file.path.lastIndexOf("/") + 1;
  heading.append(element("span", "dir", file.path.slice(0, slash)), file.path.slice(slash));
  const [label, cls] = statuses[file.status];
  const metadata = element("div", "metadata");
  metadata.append(element("span", "status " + cls, label));
  const versions = file.oldVersion && file.newVersion && file.oldVersion !== file.newVersion ?
    file.oldVersion + " → " + file.newVersion : file.newVersion || file.oldVersion;
  if (versions) metadata.append(element("span", "", versions));
  const bar = element("div", "controls");
  bar.append(switcher("File view", [["diff", "Diff", file.status === "="], ["source", "Full file"]], mode, async next => {
    if (next === mode || !await canLeave()) return;
    mode = next;
    renderFile();
  }));
  const actions = element("div", "file-actions");
  if (capabilities) {
    capabilities.setMode(mode);
    actions.append(capabilities.toggle);
  }
  if (detail.compareURL) {
    const compare = element("a", "action", "Compare on Open Source Insights ↗");
    compare.href = detail.compareURL;
    compare.target = "_blank";
    compare.rel = "noopener noreferrer";
    compare.title = "Compare published module versions and their Capslock capabilities (opens in a new tab)";
    actions.append(compare);
  }
  if (actions.childElementCount) bar.append(actions);
  view.replaceChildren(heading, metadata, bar);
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
  let largestLine = 0;
  const sourceOld = file.status === "D";
  const reviewable = new Map();
  let hunk = 0;
  if (mode === "source") {
    for (const r of detail.rows) {
      if (!r.old && !r.new && r.text.startsWith("@@")) hunk++;
      const number = sourceOld ? r.old : r.new;
      if (number) reviewable.set(number, hunk);
    }
  }
  function gutter(number, old, group, primary) {
    if (!number || group === undefined) return element("span", "gutter", number || "");
    const g = element("button", primary ? "gutter primary-gutter" : "gutter", number);
    g.type = "button";
    g.value = number;
    g.dataset.side = old ? "base" : "working";
    g.dataset.hunk = group;
    g.id = gutterID(old, number);
    g.title = "Add note on " + (old ? "base " : "") + "line " + number;
    g.setAttribute("aria-label", g.title);
    g.title += " · Drag to select a range";
    return g;
  }
  function line(text, old, current) {
    largestLine = Math.max(largestLine, old, current);
    const row = element("div", "line");
    if (sourceLine && sourceLine === current) {
      row.id = "reported-line";
      row.tabIndex = -1;
    }
    for (const n of detail.notes) {
      const number = n.old ? old : current;
      if (number < n.start || number > n.end) continue;
      row.classList.add("marked");
      if (number === n.start) {
        grid.append(draft?.original?.id === n.id ? editor() : annotation(n));
      }
    }
    if (draft && !draft.original && draft.start === (draft.old ? old : current)) grid.append(editor());
    if (mode === "diff") {
      if (old && !current) row.classList.add("del");
      else if (current && !old) row.classList.add("add");
      else if (!current && !old) row.classList.add(text.startsWith("@@") ? "hunk" : "meta");
      row.append(gutter(old, true, hunk, !current), gutter(current, false, hunk, true));
    } else {
      const number = old || current;
      row.append(gutter(number, sourceOld, reviewable.get(number), true));
    }
    const code = element("span", "code");
    if (mode === "diff" && (old || current)) {
      // The patch marker is selectable, and source tab stops start after it.
      code.append(text[0], element("span", "source-text", text.slice(1)));
    } else {
      code.textContent = text;
    }
    row.append(code);
    grid.append(row);
  }
  if (mode === "source") {
    detail.source.forEach((text, i) => line(text, sourceOld ? i + 1 : 0, sourceOld ? 0 : i + 1));
  } else {
    for (const r of detail.rows) {
      if (!r.old && !r.new && (r.text.startsWith("--- ") || r.text.startsWith("+++ "))) continue;
      if (!r.old && !r.new && r.text.startsWith("@@")) hunk++;
      line(r.text, r.old, r.new);
    }
  }
  if (!grid.children.length) grid.append(element("p", "empty", "No text changes."));
  if (draft && !grid.querySelector(".editor")) grid.prepend(editor());
  grid.style.setProperty("--number-width", String(largestLine).length + "ch");
  box.append(grid);
  view.append(box);
  bindLineSelection(grid);
}

async function showFindings() {
  if (!review || !await canLeave()) return;
  ++loadNumber;
  selectPanel("findings");
  mobileTree(false);
  renderTree();
  view.replaceChildren(element("h1", "heading", "Findings"));
  if (review.vulnerabilities) {
    vulnerabilities ??= scanPanel(element("h3", "", review.project), "govulncheck", "vulnerabilities",
      "Checking the project against the configured Go vulnerability database…", renderVulnerabilities);
    view.append(element("h2", "findings-heading", "Known vulnerabilities"), vulnerabilities.section);
    vulnerabilities.load();
  }
  const header = element("div", "review-heading findings-heading");
  const heading = element("h2", "", "Review notes");
  heading.id = "notes-heading";
  heading.tabIndex = -1;
  const content = element("div");
  content.id = "notes-content";
  aiReview ??= scopeAIReview();
  header.append(heading, aiReview.toggle);
  view.append(header, aiReview.section, content);
  view.setAttribute("aria-busy", "false");
  byId("main").scrollTop = 0;
  loadNotes(content);
}

async function loadNotes(content) {
  const loading = element("p", "empty", "Opening notes…");
  content.replaceChildren(loading);
  content.setAttribute("aria-busy", "true");
  try {
    const data = await fetchNotes();
    if (!loading.isConnected) return;
    setWarning(data.warning);
    renderNotes(content, data.notes);
  } catch (error) {
    if (loading.isConnected) problem(error, () => loadNotes(content), content);
  }
}

function filePathButton(f) {
  return button(f.path, "file-path", () => openFile(f));
}

function noteFileHeading(f) {
  const heading = element("h3");
  heading.append(filePathButton(f));
  if (f.docURL) heading.append(" ", docsLink(f.path, f.docURL));
  return heading;
}

function renderNotes(content, notes) {
  const bar = element("div", "controls");
  const list = element("div", "note-list");
  function filterGroup(label, choices, active, select) {
    const group = switcher(label, choices, active, next => {
      if (next === active) return;
      active = next;
      select(next);
      for (const control of group.children) control.setAttribute("aria-pressed", control.value === next);
      renderNoteList(list, notes);
    });
    return group;
  }
  bar.append(filterGroup("Note scope", [["all", "All files"], ["file", "This file", !file]], noteScope, next => { noteScope = next; }),
    filterGroup("Note status", [["open", "Open"], ["resolved", "Resolved"], ["all", "All"]], noteStatus, next => { noteStatus = next; }));
  const label = element("label", "note-filter");
  const checkbox = element("input");
  checkbox.type = "checkbox";
  checkbox.checked = humanNotesOnly;
  checkbox.addEventListener("change", () => {
    humanNotesOnly = checkbox.checked;
    renderNoteList(list, notes);
  });
  label.append(checkbox, "Human-written only");
  bar.append(label);
  renderNoteList(list, notes);
  content.replaceChildren(bar, list);
  content.setAttribute("aria-busy", "false");
}

function renderNoteList(list, notes) {
  list.replaceChildren();
  let shown = 0, prev;
  if (noteScope === "file" && file) list.append(noteFileHeading(file));
  for (const n of notes) {
    if ((noteStatus === "open" && n.resolved) || (noteStatus === "resolved" && !n.resolved)) continue;
    if (humanNotesOnly && n.tool) continue;
    if (noteScope === "file" && n.file !== file?.id) continue;
    const target = review.files.find(f => f.id === n.file);
    if (!target) continue;
    if (prev !== n.file && noteScope === "all") list.append(noteFileHeading(target));
    const card = element("article", n.tool ? "card tool-note" : "card");
    const head = element("header");
    const jump = button(locationLabel(n), "jump", () => openFile(target, n));
    jump.title = "Open note in diff";
    head.append(jump);
    if (n.tool) head.append(toolLabel(n));
    if (n.resolved) head.append(element("span", "note-status", "Resolved"));
    head.append(noteActions(n, () => openFile(target, n, true), focus => {
      if (!list.isConnected) {
        loadNotes(byId("notes-content"));
        return;
      }
      const position = Array.from(list.querySelectorAll(".card")).indexOf(card);
      renderNoteList(list, notes);
      if (focus && position >= 0) {
        const buttons = list.querySelectorAll(".resolve-note");
        const next = buttons[Math.min(position, buttons.length - 1)] || byId("notes-heading");
        next.focus({preventScroll: true});
      }
    }));
    card.append(head, element("p", "comment", n.comment));
    list.append(card);
    prev = n.file;
    shown++;
  }
  if (!shown) {
    const status = noteStatus === "all" ? "" : noteStatus + " ";
    const kind = humanNotesOnly ? "human-written notes" : "notes";
    const scope = noteScope === "file" ? "on this file" : "in this review";
    const hint = !notes.length && noteScope === "all" && noteStatus === "open" && !humanNotesOnly ?
      " To add one, open a changed file and select a line number." : "";
    list.append(element("p", "empty", "No " + status + kind + " " + scope + "." + hint));
  }
}

byId("changed").addEventListener("click", () => changeScope("changed"));
byId("all").addEventListener("click", () => changeScope("all"));
byId("filter").addEventListener("input", renderTree);
if (!CSS.supports("field-sizing", "content")) window.addEventListener("resize", fitComment);
byId("tree-toggle").addEventListener("click", e => mobileTree(e.currentTarget.getAttribute("aria-expanded") !== "true"));
byId("files-tab").addEventListener("click", () => { if (panel !== "files") showFiles(); });
byId("findings-tab").addEventListener("click", () => { if (panel !== "findings") showFindings(); });
const helpButton = byId("help-button");
function showShortcuts(opener) {
  // The dialog returns focus to this element on Close or Escape.
  (opener && opener !== document.body ? opener : helpButton).focus({preventScroll: true});
  byId("keyboard-shortcuts").showModal();
}
helpButton.addEventListener("click", () => showShortcuts(helpButton));
document.addEventListener("keydown", e => {
  if (e.defaultPrevented || e.isComposing || e.ctrlKey || e.altKey || e.metaKey || document.querySelector("dialog[open]") ||
      e.target.isContentEditable) return;
  if (e.target === byId("filter") && e.key === "ArrowDown" && !e.shiftKey) {
    moveTreeFocus(e);
    return;
  }
  if (e.target.closest?.("input,textarea,select")) return;
  if (e.key === "?") {
    e.preventDefault();
    showShortcuts(document.activeElement);
  } else if (e.key === "/") {
    e.preventDefault();
    if (window.matchMedia("(max-width: 750px)").matches) mobileTree(true);
    byId("filter").focus();
  } else if (e.key === "n") {
    e.preventDefault();
    if (panel === "findings") showFiles();
    else showFindings();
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
      (e.target === document.body || e.target.closest?.("#sidebar, .mast"))) {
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
  if (review && !document.hidden) fetchNotes(true);
});

async function init() {
  try {
    review = await api("review");
    document.title = review.project + " · vendorseal";
    const project = byId("project");
    const [host, ...parts] = review.project.split("/");
    project.textContent = host;
    for (const part of parts) project.append("/", element("wbr"), part);
    byId("base").textContent = review.base || "HEAD";
    byId("sources").textContent = review.sources || "";
    byId("comparison").hidden = false;
    byId("all-count").textContent = review.files.length;
    byId("changed-count").textContent = review.files.filter(f => f.status !== "=").length;
    fetchNotes(true);
    showFiles(review.warning);
  } catch (error) {
    problem(error, init);
  }
}
init();
