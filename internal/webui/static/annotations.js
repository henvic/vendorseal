import {parseRoute} from "./routes.js";
import {api, apiResponse} from "./api.js";
import {
  button, byId, confirmDialog, element, fileRoute, locationLabel,
  locationOf, noteBadges, noteText, rangeText, toolLabel, view
} from "./dom.js";
import {showFileNotice} from "./sidebar.js";
import {actions, state} from "./state.js";

export function ensureSourceLine(number) {
  state.file.sourceWindow?.ensure(number);
}

export function gutterID(old, number) {
  return "line-" + (old ? "base-" : "working-") + number;
}

function focusLine(old, number) {
  ensureSourceLine(number);
  (byId(gutterID(old, number)) || view.querySelector('.switch button[aria-pressed="true"]'))?.focus({preventScroll: true});
}

function hasNoteText(comment) {
  // Match Go's strings.TrimSpace when checking whether a comment can be saved.
  return /\P{White_Space}/u.test(comment);
}

export function dirtyDraft() {
  const {draft} = state.file;
  if (!draft) return false;
  if (!draft.original) return hasNoteText(draft.comment);
  return draft.comment !== draft.initialComment || draft.range !== draft.initialRange;
}

export async function canLeave() {
  const draftDialog = byId("discard-draft");
  if (draftDialog.open || state.file.draft?.saving) return false;
  if (dirtyDraft()) {
    const discard = await confirmDialog("discard-draft", "keep-editing", "confirm-discard");
    if (!discard) {
      if (!document.activeElement?.matches(".editor input,.editor textarea")) {
        byId("note-comment")?.focus({preventScroll: true});
      }
      return false;
    }
  }
  if (state.file.draft) {
    byId("note-editor")?.remove();
    const original = state.file.draft.original && byId("note-" + state.file.draft.original.id);
    if (original) original.hidden = false;
    state.file.draft = null;
    view.querySelector(".codegrid")?.dispatchEvent(new Event("draftchange"));
  }
  return true;
}

const draftRangeHint = "Select another line number to extend the range.";

export function selectedRange(first, last) {
  if (!first || !last || first.dataset.hunk !== last.dataset.hunk) return null;
  const old = first.dataset.side === "base";
  const a = Number(first.value), b = Number(last.value);
  if (first.dataset.side === last.dataset.side) return {old, start: Math.min(a, b), end: Math.max(a, b)};

  // The sides have independent line numbers. Order mixed endpoints by diff row
  // and collect the lines on each side, including both numbers on context rows.
  const i = Number(first.closest(".line").dataset.diffIndex), j = Number(last.closest(".line").dataset.diffIndex);
  if (i > j) return selectedRange(last, first);
  if (i === j) return {old: false, start: state.file.detail.rows[i].new, end: state.file.detail.rows[i].new};
  const range = {old, start: a, end: a, otherStart: 0, otherEnd: b};
  for (let k = i; k <= j; k++) {
    const row = state.file.detail.rows[k];
    const own = old ? row.old : row.new;
    if (own) range.end = own;
    if (!range.otherStart) range.otherStart = old ? row.new : row.old;
  }
  return range;
}

export function draftSelection(text) {
  const parts = text.trim().split(/\s*(?:→|->)\s*/);
  const spans = parts.map(part => /^(?:(old|new)\s+)?(\d+)(?:\s*[-–]\s*(\d+))?$/.exec(part));
  if (spans.length > 2 || spans.some(m => !m)) return null;
  const [a, b] = spans;
  const old = a[1] === "old" || (!a[1] && state.file.current.status === "D");
  const start = Number(a[2]), end = Number(a[3] || a[2]);
  if (!b) return {old, start, end};
  if (state.nav.mode !== "diff" || !a[1] || !b[1] || a[1] === b[1]) return null;
  const otherStart = Number(b[2]), otherEnd = Number(b[3] || b[2]);
  const range = selectedRange(byId(gutterID(old, start)), byId(gutterID(!old, otherEnd)));
  return range?.old === old && range.start === start && range.end === end &&
    range.otherStart === otherStart && range.otherEnd === otherEnd ? range : null;
}

export async function addDraft(first, last = first, original = null) {
  if (state.session.updating) {
    showFileNotice("Review updating. Try again in a moment.");
    return;
  }
  const extending = state.file.draft && !state.file.draft.original && !original && (first === last || dirtyDraft());
  if (extending) {
    if (state.file.draft.saving) return;
    if (first.dataset.hunk !== state.file.draft.anchor.dataset.hunk) {
      byId("range-hint").textContent = "Choose an end line in the same hunk.";
      return;
    }
    if (first === last) first = state.file.draft.anchor;
  } else {
    if (!await canLeave()) return;
    if (actions.flushPendingSync() || state.session.updating) return;
  }
  const selection = original || selectedRange(first, last);
  if (!selection) return;
  const {old, start} = selection;
  ensureSourceLine(start);
  const range = locationOf(selection);
  if (extending) Object.assign(state.file.draft, {anchor: first, old, start, range});
  else {
    const comment = original?.rawComment || "";
    state.file.draft = {original, old, anchor: first, start, range, comment, initialRange: range, initialComment: comment};
  }
  const grid = view.querySelector(".codegrid");
  const form = extending ? byId("note-editor") : editor();
  if (extending) {
    byId("note-range").value = range;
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

async function retryNoteAcrossComparison(current, active, rangeValue, commentValue) {
  const patchID = active.original ? (active.original.patchID || "") : (state.nav.mode === "diff" ? state.file.detail.patchID : "");
  let freshReview, freshComp = "", freshRev = "";
  try {
    const response = await apiResponse("review");
    freshComp = response.headers?.get?.("X-Vendorseal-Comparison") || "";
    freshRev = response.headers?.get?.("X-Vendorseal-Revision") || "";
    freshReview = await response.json();
  } catch {
    return false;
  }
  if (freshRev) actions.recordPendingSync(freshRev, freshComp);
  const nextFile = freshReview.files.find(f => f.path === current.path);
  if (!nextFile || (patchID && nextFile.status === "=") || (nextFile.status === "D") !== (current.status === "D")) return false;
  try {
    await writeNote(active.original ? "edit" : "add", active.original, rangeValue, commentValue, {
      file: nextFile.id,
      comparison: freshComp || undefined,
      skipRevisionSync: true
    });
    return true;
  } catch (error) {
    if (error.cause?.status === 422) throw error;
    return false;
  }
}

export function editNote(n) {
  if (state.session.updating) return;
  if ((n.sourceID && state.nav.mode === "diff") || (n.otherStart && state.nav.mode === "source")) return actions.openFile(state.file.current, n, true);
  addDraft(null, null, n);
}

export function fitComment() {
  const comment = byId("note-comment");
  if (!comment) return;
  const style = getComputedStyle(comment);
  comment.rows = 1;
  const padding = parseFloat(style.paddingTop) + parseFloat(style.paddingBottom);
  comment.rows = Math.ceil((comment.scrollHeight - padding) / parseFloat(style.lineHeight));
}

function writeNote(action, n, range, comment, override) {
  const {patchID, sourceID} = n ?? (state.nav.mode === "source" ? {sourceID: state.file.detail.sourceID} : {patchID: state.file.detail.patchID});
  const headers = {"Content-Type": "application/json"};
  if (override?.comparison) headers["X-Vendorseal-Comparison"] = override.comparison;
  return api("notes", {
    method: "POST",
    headers,
    skipRevisionSync: Boolean(override?.skipRevisionSync),
    body: JSON.stringify({action, file: override?.file ?? n?.file ?? state.file.current.id, patchID, sourceID, id: n?.id, version: n?.version, range, comment})
  });
}

function removeAnnotation(n, focus) {
  state.file.detail.notes = state.file.detail.notes.filter(note => note.id !== n.id);
  byId("note-" + n.id)?.remove();
  byId("outside-note-" + n.id)?.closest("li").remove();
  renderAnnotations(view.querySelector(".codegrid"));
  if (focus && document.activeElement === document.body) {
    if (state.nav.mode === "source" && n.old && n.otherStart) focusLine(false, n.otherStart);
    else focusLine(n.old, n.start);
  }
}

function disableNoteActions(actionGroup, disabled) {
  for (const control of actionGroup?.querySelectorAll("button") ?? []) control.disabled = disabled;
}

async function changeSavedNote(action, n) {
  const epoch = state.session.epoch;
  const id = "note-actions-" + n.id;
  disableNoteActions(byId(id), true);
  const write = writeNote(action, n);
  state.file.pendingNotes.set(n.id, write);
  try {
    const updated = await write;
    if (epoch === state.session.epoch && state.nav.panel === "files" && state.file.current?.id === n.file) state.file.notesVersion++;
    return updated;
  } finally {
    if (state.file.pendingNotes.get(n.id) === write) state.file.pendingNotes.delete(n.id);
    // A mode or filter change may have replaced the original buttons.
    if (epoch === state.session.epoch && !state.file.pendingNotes.has(n.id)) disableNoteActions(byId(id), false);
  }
}

export function noteActions(n, onEdit, onStatusChange) {
  const actionGroup = element("span", "note-actions");
  actionGroup.id = "note-actions-" + n.id;
  actionGroup.setAttribute("role", "group");
  const location = locationLabel(n).toLowerCase();
  actionGroup.setAttribute("aria-label", "Note actions for " + location);
  function showError(error, request, epoch) {
    if (epoch !== state.session.epoch) return;
    const current = byId(actionGroup.id);
    if (current) {
      const message = element("span", "problem", error.message);
      message.setAttribute("role", "alert");
      (current.querySelector(".delete-prompt") ?? current).append(message);
    } else if (!state.session.updating && request === state.nav.loadNumber) actions.setWarning(error.message);
  }
  const toggle = button(n.resolved ? "Reopen" : "Resolve", "resolve-note", async () => {
    if (state.session.updating || state.file.pendingNotes.has(n.id)) return;
    const epoch = state.session.epoch;
    const request = state.nav.loadNumber;
    actionGroup.querySelector(".problem")?.remove();
    try {
      const updated = await changeSavedNote(n.resolved ? "reopen" : "resolve", n);
      if (epoch !== state.session.epoch) return;
      if (!state.session.updating) actions.fetchNotes(true);
      const status = {resolved: Boolean(updated.resolved), version: updated.version};
      const focus = !state.session.updating && request === state.nav.loadNumber && (document.activeElement === document.body || actionGroup.contains(document.activeElement));
      if (state.nav.panel === "files" && state.file.current?.id === n.file) {
        updateAnnotationStatus(n.id, status, focus);
      } else if (state.nav.panel === "findings") {
        if (request === state.nav.loadNumber) {
          Object.assign(n, status);
          onStatusChange(focus);
        } else if (!state.session.updating) state.notes.findingsPanel?.loadNotes();
      }
    } catch (error) {
      showError(error, request, epoch);
    } finally {
      if (epoch === state.session.epoch && !state.session.updating && toggle.isConnected && document.activeElement === document.body) toggle.focus({preventScroll: true});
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
    if (state.session.updating || state.file.pendingNotes.has(n.id)) return;
    menu.hidePopover();
    const prompt = element("span", "delete-prompt");
    prompt.setAttribute("role", "group");
    prompt.setAttribute("aria-label", "Delete note on " + location);
    const cancel = button("Cancel", "", () => {
      actionGroup.replaceChildren(...controls);
      more.focus({preventScroll: true});
    });
    const accept = button("Delete note", "danger", async () => {
      if (state.session.updating || state.file.pendingNotes.has(n.id)) return;
      const epoch = state.session.epoch;
      const request = state.nav.loadNumber;
      accept.textContent = "Deleting…";
      prompt.querySelector(".problem")?.remove();
      try {
        await changeSavedNote("delete", n);
      } catch (error) {
        if (epoch !== state.session.epoch) return;
        accept.textContent = "Delete note";
        showError(error, request, epoch);
        return;
      }
      if (epoch !== state.session.epoch) return;
      if (state.jobs.aiReview?.fileID === n.file) state.jobs.aiReview.noteDeleted(n.id);
      if (state.nav.panel === "findings") {
        await state.notes.findingsPanel?.loadNotes();
        if (epoch === state.session.epoch && !state.session.updating && request === state.nav.loadNumber && document.activeElement === document.body) byId("notes-heading").focus({preventScroll: true});
      } else {
        if (!state.session.updating) actions.fetchNotes(true);
        if (state.nav.panel === "files" && state.file.current?.id === n.file && state.file.detail) removeAnnotation(n, !state.session.updating && request === state.nav.loadNumber);
      }
    });
    prompt.append(element("span", "", "Delete this note?"), cancel, accept);
    prompt.addEventListener("keydown", e => {
      if (e.key === "Escape") { e.preventDefault(); cancel.click(); }
    });
    actionGroup.replaceChildren(prompt);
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
  actionGroup.append(...controls);
  if (state.file.pendingNotes.has(n.id)) disableNoteActions(actionGroup, true);
  return actionGroup;
}

function editor() {
  const active = state.file.draft;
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
  const footer = element("footer");
  const submit = element("button", "save");
  submit.type = "submit";
  const cancel = button("Cancel", "quiet", async () => {
    if (!await canLeave()) return;
    if (actions.flushPendingSync()) return;
    focusLine(active.old, active.start);
  });
  footer.append(submit, cancel);
  submit.textContent = "Save note";
  submit.title = "Save note (Ctrl or Command + Enter)";
  comment.required = true;
  function updateSubmit() {
    submit.disabled = Boolean(active.saving || !hasNoteText(comment.value));
  }
  function busy(value) {
    active.saving = cancel.disabled = range.disabled = comment.disabled = value;
    updateSubmit();
  }
  function failed(error, {copyNote = false} = {}) {
    busy(false);
    const message = element("p", "problem", error.message);
    message.setAttribute("role", "alert");
    if (copyNote) {
      const copy = button("Copy note", "quiet copy-draft", async () => {
        try {
          await navigator.clipboard.writeText(comment.value);
          copy.textContent = "Copied";
        } catch {
          comment.focus();
          comment.select?.();
          copy.textContent = "Selected";
        }
      });
      message.append(" ", copy);
    }
    form.prepend(message);
    comment.focus();
  }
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
  form.append(comment, footer);
  form.addEventListener("keydown", e => {
    if (e.key === "Escape") { e.preventDefault(); cancel.click(); }
    if (e.key === "Enter" && (e.ctrlKey || e.metaKey)) { e.preventDefault(); form.requestSubmit(); }
  });
  form.addEventListener("submit", async e => {
    e.preventDefault();
    updateSubmit();
    if (submit.disabled || state.session.updating) return;
    const epoch = state.session.epoch;
    busy(true);
    form.querySelector(".problem")?.remove();
    const current = state.file.current;
    try {
      await writeNote(active.original ? "edit" : "add", active.original, range.value, comment.value);
    } catch (error) {
      if (epoch !== state.session.epoch) return;
      const nextComp = error.cause?.headers?.get?.("X-Vendorseal-Comparison") || state.session.pendingSync?.comp || "";
      if (error.cause?.status === 409 && state.session.comparison && nextComp && nextComp !== state.session.comparison) {
        let saved = false;
        try {
          saved = await retryNoteAcrossComparison(current, active, range.value, comment.value);
        } catch (retryError) {
          if (epoch === state.session.epoch) failed(retryError);
          return;
        }
        if (epoch !== state.session.epoch) return;
        if (saved) {
          state.file.draft = null;
          state.session.pendingSync = null;
          actions.setWarning("");
          await actions.updateReview(() => actions.init(true));
          return;
        }
        failed(new Error("The comparison changed in another tab. Copy your note before reloading."), {copyNote: true});
        return;
      }
      failed(error);
      return;
    }
    if (epoch !== state.session.epoch) return;
    state.file.draft = null;
    if (actions.flushPendingSync() || state.session.updating) return;
    if (!active.original) actions.fetchNotes(true);
    const route = parseRoute(state.nav.displayedEntry.path);
    const destination = route.note && route.note === active.original?.id ? route : fileRoute(current);
    await actions.openFile(current, undefined, false, state.nav.displayedEntry.index, destination);
  });
  return form;
}

function updateAnnotationStatus(id, status, focus) {
  const note = state.file.detail?.notes.find(n => n.id === id);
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

export function noteBody(n, location, actionGroup) {
  const box = element("div", n.tool ? "note-body tool-note" : "note-body");
  const label = element("strong", "", "Note · ");
  label.append(location);
  const head = element("header");
  head.append(label, noteBadges(n), actionGroup);
  box.append(head, element("p", "comment", noteText(n)));
  return box;
}

// Human notes take precedence where both authors cover the same code row.
export function sharedNoteOrigin(a, b) {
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
        actions.openOutsideNote(n);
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
export function renderAnnotations(grid) {
  if (!grid) return;
  const {mode} = state.nav;
  const {current: file, detail, draft} = state.file;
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
