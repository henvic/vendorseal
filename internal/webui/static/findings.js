import {runIDPattern} from "./routes.js";
import {api} from "./api.js";
import {
  button, byId, countLabel, docsLink, element, fileLink, fileVersions,
  locationLabel, noteDate, noteRunLink, noteText, numberOf, problem,
  rangeText, reconcileChildren, redFlagLabel, runLink, runName,
  setPressed, switcher, toolLabel, view
} from "./dom.js";
import {openExport} from "./export.js";
import {noteActions, noteBody, sharedNoteOrigin} from "./annotations.js";
import {openFile} from "./fileview.js";
import {updateRedFlags} from "./modules.js";
import {scannerSetup, vulnerabilityPanel} from "./scanners.js";
import {mobileTree, renderTree} from "./sidebar.js";
import {actions, state} from "./state.js";

function findingViewKey(item) {
  return item.file + "/" + (item.sourceID ? "source/" + item.sourceID : "diff/" + item.patchID);
}

function openRedFlagCount() {
  let total = 0;
  for (const count of state.jobs.redFlagsByModule.values()) total += count;
  return total;
}

export function updateFindingsCount() {
  const badge = byId("findings-count");
  const tab = byId("findings-tab");
  const openCount = state.notes.openCount;
  const vulnCount = state.scans.vulnerabilityCount;
  badge.hidden = openCount === undefined;
  const redFlags = openRedFlagCount();
  badge.classList.toggle("has-red-flags", !badge.hidden && redFlags > 0);
  let description = "Findings count unavailable";
  if (!badge.hidden) {
    badge.textContent = (openCount + (vulnCount ?? 0)).toLocaleString();
    description = openCount.toLocaleString() + (openCount === 1 ? " open review note" : " open review notes");
    if (redFlags) description += " (" + redFlags.toLocaleString() + (redFlags === 1 ? " red flag" : " red flags") + ")";
    if (vulnCount !== undefined) {
      description += " · " + vulnCount.toLocaleString() + (vulnCount === 1 ? " known vulnerability" : " known vulnerabilities");
    } else if (state.session.review?.vulnerabilities) {
      description += " · No completed vulnerability scan yet";
    } else if (state.session.review && !state.session.review.vulnerabilitiesSkipped) {
      description += " · Known vulnerabilities not checked";
    }
  }
  tab.title = description;
  tab.setAttribute("aria-description", description);
}

export async function fetchNotes(summaryOnly = false) {
  const epoch = state.session.epoch;
  const request = ++state.notes.request;
  const signal = state.session.controller.signal;
  try {
    const data = await api(summaryOnly ? "notes?summary=1" : "notes", {signal});
    if (epoch !== state.session.epoch) return null;
    if (request === state.notes.request) {
      state.notes.openCount = data.open ?? (data.notes?.length ? data.notes.filter(n => !n.resolved).length : data.count);
      updateRedFlags(data.redFlags);
      state.scans.vulnerabilityCount = data.vulnerabilities ?? state.scans.vulnerabilityCount;
      updateFindingsCount();
    }
    return data;
  } catch (error) {
    if (epoch !== state.session.epoch) return null;
    if (request === state.notes.request) {
      state.notes.openCount = undefined;
      updateFindingsCount();
    }
    if (!summaryOnly) throw error;
  }
}

export async function showFindings(index, linkWarning = "", route = {panel: "findings"}) {
  const {review} = state.session;
  if (!review || (index === undefined && !await actions.canLeave())) return;
  if (route.resetFilters) {
    state.notes.module = "";
    state.notes.scope = "all";
    state.notes.status = "open";
    state.notes.author = "all";
  } else if (route.redFlags) {
    state.notes.module = route.redFlags;
    state.notes.scope = "all";
    state.notes.status = "open";
    state.notes.author = "ai";
  } else if (route.filtered && !route.note) {
    if (state.notes.author === "human") state.notes.author = "ai";
  } else if (route.run) {
    state.notes.module = "";
    state.notes.scope = state.notes.status = "all";
    state.notes.author = "all";
  }
  actions.recordRoute(route, index);
  ++state.nav.loadNumber;
  actions.selectPanel("findings");
  actions.setWarning([linkWarning, review.warning].filter(Boolean).join(" "));
  mobileTree(false);
  renderTree();
  const pageHeader = element("div", "review-heading");
  const exportReview = button("Export review", "action export-trigger", openExport);
  exportReview.setAttribute("aria-haspopup", "dialog");
  pageHeader.append(element("h1", "heading", "Findings"), exportReview);
  view.replaceChildren(pageHeader);
  if (!route.filtered && !route.redFlags) {
    if (review.vulnerabilities) {
      state.scans.vulnerabilities ??= vulnerabilityPanel();
      view.append(state.scans.vulnerabilities.section);
      state.scans.vulnerabilities.load();
    } else {
      view.append(scannerSetup());
    }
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
  header.append(heading, count);
  const section = element("section");
  section.setAttribute("aria-labelledby", heading.id);
  section.append(header, content);
  view.append(section);
  view.setAttribute("aria-busy", "false");
  byId("main").scrollTop = 0;
  state.notes.findingsPanel = reviewNotesPanel(content, count, linkWarning, route);
  state.notes.findingsPanel.loadNotes();
}

function reviewNotesPanel(content, count, linkWarning, route) {
  let notes;
  let focusFinding = Boolean(route.run), missingFinding = false;
  const contextLine = element("p", "run-context");
  const runFilter = element("label", "note-filter run-filter", "Reported by ");
  runFilter.hidden = true;
  const runSelect = element("select");
  runFilter.append(runSelect);
  runSelect.addEventListener("change", () => actions.openRoute(runSelect.value ?
    {panel: "findings", run: runSelect.value, filtered: true} : {panel: "findings"}));
  let cards, stream, emptyFileHeading;
  const groups = new Map();
  const list = element("div", "note-list finding-diff");
  const results = element("div", "note-results");
  const notesMessage = element("div");
  const modules = noteModuleFilter(changeFilters, route.redFlags, name => {
    if (!route.redFlags) return false;
    actions.openRoute(name ? {panel: "findings", redFlags: name} : {panel: "findings"});
    return true;
  });
  const history = element("div");
  results.append(notesMessage, list, history);
  const bar = noteControls(modules.group, changeFilters, () => {
    if ((route.filtered || route.redFlags) && state.notes.author === "human") {
      actions.openRoute({panel: "findings"});
      return;
    }
    changeFilters();
    renderHistory();
  });
  bar.append(runFilter);
  content.append(contextLine, bar, results);

  function resetRows() {
    cards = new WeakMap();
    stream = findingStream(itemRow);
  }
  resetRows();

  function changeFilters() {
    resetRows();
    redraw();
  }

  function itemRow(item, inline = false) {
    if (!cards.has(item)) cards.set(item, noteCard(item, focus => noteStatusChanged(item, focus), inline));
    return cards.get(item);
  }

  function redraw() {
    const {review} = state.session;
    const {status: noteStatus, author: noteAuthor, scope: noteScope, module: noteModule} = state.notes;
    const visibleNotes = (notes ?? []).filter(n => (!route.redFlags || n.redFlag) && (!route.filtered || n.runID === route.run) && matchesNoteScope(review.files[n.file]) &&
      (noteStatus === "all" || Boolean(n.resolved) === (noteStatus === "resolved")) && matchesAuthor(n));
    if (notes) {
      const total = countLabel(notes.length, "note");
      const status = noteStatus === "all" ? "" : " " + noteStatus;
      const filtered = route.filtered || Boolean(route.redFlags) || status || noteAuthor !== "all" || noteScope === "file" || noteModule;
      count.textContent = filtered && notes.length ? visibleNotes.length.toLocaleString() + status + " of " + total : total;
    }

    const items = [...visibleNotes].sort(compareFindings);
    const children = [];
    if (noteScope === "file" && state.file.current && !items.length) children.push(emptyFileHeading ??= noteFileHeading(state.file.current));
    const byFile = new Map();
    for (const item of items) {
      if (!byFile.has(item.file)) byFile.set(item.file, []);
      byFile.get(item.file).push(item);
    }
    for (const [id, members] of byFile) {
      if (!groups.has(id)) groups.set(id, findingFileGroup(review.files[id]));
      const group = groups.get(id);
      group.count.textContent = countLabel(members.length, "note");
      const rows = [group.header];
      stream(rows, members);
      reconcileChildren(group.section, rows);
      children.push(group.section);
    }
    for (const id of groups.keys()) if (!byFile.has(id)) groups.delete(id);
    if (notes && !items.length) children.push(route.redFlags ? element("p", "empty", "No red flags match these filters.") : emptyNoteList(notes));
    reconcileChildren(list, children);
  }

  function noteStatusChanged(n, focus) {
    if (!list.isConnected || !notes?.includes(n)) {
      state.notes.findingsPanel?.loadNotes();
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
  api("ai-runs", {signal: state.session.controller.signal}).then(data => {
    if (!content.isConnected || !Array.isArray(data)) return;
    runByID = new Map(data.map(r => [r.id, r]));
    updateRunFilter(earlierNotes);
  }).catch(() => { /* Notes still identify their originating run when history is unavailable. */ });

  function updateRunFilter(earlier) {
    // The history API returns newest first. Append any note-only origins after it.
    const origins = new Map();
    for (const id of runByID.keys()) origins.set(id, 0);
    for (const n of [...(notes || []), ...earlier]) {
      if (n.runID && runIDPattern.test(n.runID)) origins.set(n.runID, (origins.get(n.runID) || 0) + 1);
    }
    if (route.run && !origins.has(route.run)) origins.set(route.run, 0);
    const every = element("option", "", "All");
    every.value = "";
    runSelect.replaceChildren(every);
    for (const [id, total] of origins) {
      const run = runByID.get(id);
      const label = run ? [runName(id), run.provider, noteDate.format(new Date(run.started))].join(" · ") : runName(id);
      const option = element("option", "", label + " · " + numberOf(total, "finding"));
      option.value = id;
      runSelect.append(option);
    }
    runSelect.value = route.filtered ? route.run : "";
    runFilter.hidden = !origins.size;
    contextLine.replaceChildren();
    if (route.redFlags) contextLine.append(redFlagLabel("Red flags only"), " · ", runLink("Clear filter", {panel: "findings"}));
    if (route.run) {
      contextLine.append(runLink(runName(route.run), {panel: "agents", run: route.run}), " · " + numberOf(origins.get(route.run), "finding") + " in this project view. ",
        route.filtered ? runLink("Clear filter", {panel: "findings"}) :
        runLink("Show only this run", {panel: "findings", run: route.run, filtered: true}));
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
      if (!data || !loading.isConnected || !state.session.review) return;
      actions.setWarning([linkWarning, data.warning].filter(Boolean).join(" "));
      if (notes) {
        cards = new WeakMap();
        stream = findingStream(itemRow);
      }
      notes = data.notes;
      modules.update(notes);
      redraw();
      earlierNotes = data.otherDiffNotes || [];
      updateRunFilter(earlierNotes);
      const other = renderHistory();
      if (focusFinding) {
        focusFinding = false;
        const matching = [...notes, ...other].filter(n => n.runID === route.run);
        matching.sort((a, b) => (a.createdAt || "").localeCompare(b.createdAt || ""));
        const id = route.note || matching[0]?.id;
        if (id && other.some(n => n.id === id)) {
          const disclosure = history.querySelector("details");
          if (disclosure) { disclosure.open = true; disclosure.dispatchEvent(new Event("toggle")); }
        }
        const target = id && byId("finding-" + id);
        if (target) { target.focus({preventScroll: true}); target.scrollIntoView({block: "nearest"}); }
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

  return {loadNotes};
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
  const deleted = state.session.review.files[members[0].file].status === "D";
  for (const item of members) {
    const viewKey = findingViewKey(item);
    const source = Boolean(item.sourceID);
    const lines = item.excerpt?.lines;
    if (!lines?.[0]?.position) {
      // A saved note can lack source evidence. Keep its actions available.
      blocks.push({view: viewKey, source, start: item.start, item});
      continue;
    }
    if (!views.has(viewKey)) views.set(viewKey, {source, rows: new Map()});
    const {rows} = views.get(viewKey);
    const origin = item.tool ? "tool" : "human";
    for (const line of lines) {
      const row = rows.get(line.position);
      if (!row) {
        rows.set(line.position, {line, end: line.position, notes: [], anchor: item, origin});
      } else {
        row.origin = sharedNoteOrigin(row.origin, origin);
      }
    }
    const first = rows.get(lines[0].position);
    first.end = Math.max(first.end, lines.at(-1).position);
    first.notes.push(item);
  }
  // Keep overlapping selections together. A removed row sorts at its
  // insertion point in the working tree, even when the gutter numbers differ.
  for (const [viewKey, {source, rows}] of views) {
    let block;
    for (const row of [...rows.values()].sort((a, b) => a.line.position - b.line.position)) {
      const {line} = row;
      if (!block || line.position > block.end) {
        const start = deleted ? line.old : line.new || line.before || line.old;
        block = {view: viewKey, source, start, end: row.end, rows: []};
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

  function codeRow(viewKey, {line, anchor}) {
    const key = viewKey + "/" + line.position;
    const cached = rendered.get(key);
    if (cached && cached.text === line.text) return cached.node;
    const node = excerptRow(line, anchor);
    node.id = "finding-row-" + key;
    node.classList.add("finding-code");
    rendered.set(key, {node, text: line.text});
    return node;
  }

  return function appendFile(children, members) {
    let previousView, previous;
    for (const {view: viewKey, rows, item} of findingBlocks(members)) {
      if (item) {
        children.push(itemRow(item));
        previous = undefined;
        continue;
      }
      for (const row of rows) {
        const line = row.line;
        if (previous && previousView === viewKey && (previous.hunk !== line.hunk || previous.position + 1 < line.position)) {
          const gap = element("div", "finding-gap");
          gap.setAttribute("role", "separator");
          gap.setAttribute("aria-label", previous.hunk !== line.hunk ? "Next diff hunk" : "Lines omitted");
          children.push(gap);
        }
        for (const n of row.notes) children.push(itemRow(n, true));
        const node = codeRow(viewKey, row);
        node.classList.toggle("tool-range", row.origin === "tool");
        children.push(node);
        previousView = viewKey;
        previous = line;
      }
    }
  };
}

function compareFindings(a, b) {
  // Stable sorting preserves the API's ordering of note ranges with the same start.
  return a.file - b.file || a.start - b.start;
}

function matchesNoteScope(target) {
  return target && (state.notes.scope !== "file" || target.id === state.file.current?.id) && (!state.notes.module || target.module === state.notes.module);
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

function noteModuleFilter(redraw, linkedModule, onSelect) {
  const group = element("div", "module-filter");
  group.setAttribute("role", "group");
  group.setAttribute("aria-label", "Module filter");
  const picker = element("label", "module-picker");
  const caption = element("span", "module-name");
  caption.setAttribute("aria-hidden", "true");
  const select = element("select");
  select.id = "note-module";
  select.setAttribute("aria-label", "Filter notes by module");
  const all = element("option", "", "All modules");
  all.value = "";
  select.addEventListener("change", () => {
    setModule(select.value);
    if (!onSelect?.(select.value)) redraw();
  });
  const clear = button("×", "clear-module", () => {
    setModule("");
    if (onSelect?.("")) return;
    select.focus({preventScroll: true});
    redraw();
  });
  clear.id = "clear-note-module";
  clear.title = "Clear module filter";
  clear.setAttribute("aria-label", clear.title);
  picker.append(caption, select);
  group.append(picker, clear);

  function setModule(name) {
    state.notes.module = name;
    select.value = name;
    caption.textContent = name || all.textContent;
    select.title = name || select.getAttribute("aria-label");
    clear.hidden = !name;
    group.classList.toggle("active", Boolean(name));
  }
  function update(notes) {
    const modules = new Map();
    for (const item of notes ?? []) {
      const name = state.session.review.files[item.file]?.module;
      if (!name) continue;
      modules.set(name, (modules.get(name) ?? 0) + 1);
    }
    if (state.notes.module && !modules.has(state.notes.module) && (!notes || linkedModule === state.notes.module)) modules.set(state.notes.module, 0);
    select.replaceChildren(all);
    for (const name of [...modules.keys()].sort()) {
      const count = modules.get(name);
      const option = element("option", "", count ? name + " (" + count.toLocaleString() + ")" : name);
      option.value = name;
      select.append(option);
    }
    select.disabled = !modules.size;
    setModule(modules.has(state.notes.module) ? state.notes.module : "");
  }
  update();
  return {group, update};
}

function noteControls(modules, redraw, changeAuthor) {
  const bar = element("div", "controls note-controls");
  if (!state.file.current) state.notes.scope = "all";
  const scope = switcher("Note scope", [["all", "All files"], ["file", "This file", !state.file.current]], state.notes.scope, next => {
    if (next === state.notes.scope) return;
    state.notes.scope = next;
    setPressed(scope, next);
    redraw();
  });
  scope.id = "note-scope";
  bar.append(scope, modules);
  const status = switcher("Note status", [["open", "Open"], ["resolved", "Resolved"], ["all", "All"]], state.notes.status, next => {
    if (next === state.notes.status) return;
    state.notes.status = next;
    setPressed(status, next);
    redraw();
  });
  bar.append(status);
  const label = element("div", "note-filter", "Reviewer");
  const author = switcher("Reviewer", [["all", "All"], ["human", "Human"], ["ai", "AI"]], state.notes.author, next => {
    if (next === state.notes.author) return;
    state.notes.author = next;
    setPressed(author, next);
    changeAuthor();
  });
  label.append(author);
  bar.append(label);
  return bar;
}

function excerptRow(line, anchor) {
  const row = element("div", "excerpt-row " + line.kind);
  function gutter(base) {
    const number = base ? line.old : line.new;
    let cell;
    if (anchor && number) {
      const file = state.session.review.files[anchor.file];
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
  const target = state.session.review.files[n.file];
  const card = element("article", "card note-thread");
  card.id = "finding-" + n.id;
  card.tabIndex = -1;
  const cardActions = noteActions(n, () => openFile(target, n, true), onStatusChange);
  const jump = fileLink(target, "jump", "", n);
  jump.append(rangeText(locationLabel(n)));
  jump.title = n.sourceID ? "Open note in full file" : "Open note in diff";
  card.append(noteBody(n, jump, cardActions));
  if (!inline && n.excerpt) {
    const excerpt = element("div", "note-excerpt");
    for (const line of n.excerpt.lines) excerpt.append(excerptRow(line));
    card.append(excerpt);
  }
  return card;
}

function matchesAuthor(n) {
  return state.notes.author === "all" || state.notes.author === (n.tool ? "ai" : "human");
}

function emptyNoteList(notes) {
  const {status: noteStatus, author: noteAuthor, scope: noteScope, module: noteModule} = state.notes;
  const status = noteStatus === "all" ? "" : noteStatus + " ";
  const kind = ({all: "notes", human: "human-written notes", ai: "AI-generated notes"})[noteAuthor];
  const scope = noteScope === "file" ? "on this file" : noteModule ? "in " + noteModule : "in this review";
  const hint = !notes.length && noteScope === "all" && noteStatus === "open" && noteAuthor === "all" && state.session.treeFiles.length ?
    " To add one, open a text file and select a line number." : "";
  const message = noteScope === "file" && noteModule && state.file.current.module !== noteModule ?
    "This file is outside the selected module (" + noteModule + ")." :
    "No " + status + kind + " " + scope + "." + hint;
  return element("p", "empty", message);
}

export function otherDiffNotes(notes) {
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
      if (n.id) { card.id = "finding-" + n.id; card.tabIndex = -1; }
      const head = element("header");
      if (hasSource) head.append(n.sourceID ? "Earlier file contents · " : "Other diff · ");
      const status = n.resolved ? "Resolved" : "Open";
      head.append(rangeText(locationLabel(n, true)), " · ", status, " · ", n.tool ? toolLabel(n) : "Human-written");
      if (n.tool && n.redFlag) head.append(redFlagLabel("Red flag"));
      if (runIDPattern.test(n.runID)) head.append(noteRunLink(n));
      card.append(head, element("p", "comment", noteText(n)));
      list.append(card);
    }
  });
  return group;
}
