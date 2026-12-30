import {api} from "./api.js";
import {
  addDraft, canLeave, draftSelection, editNote, ensureSourceLine,
  gutterID, renderAnnotations, selectedRange
} from "./annotations.js";
import {
  appendComparison, button, byId, element, empty, fileRoute, fileVersions,
  problem, refreshFileLinks, runLink, statuses, switcher, view
} from "./dom.js";
import {acknowledgeCLI, aiProviderFields, confirmCLIReview, needsCLIConfirmation} from "./models.js";
import {fileCapabilities, markCapabilityLines} from "./scanners.js";
import {
  matchesScope, mobileTree, renderTree, revealCurrentFile, reviewCheckbox,
  showFileNotice, staleReview, updateFilePager
} from "./sidebar.js";
import {actions, activeJob, state} from "./state.js";

export function disconnectFileObservers() {
  state.file.headerObserver?.disconnect();
  state.file.headerObserver = null;
  byId("main")?.style.removeProperty("--file-header-height");
  state.file.sourceWindow?.disconnect();
  state.file.sourceWindow = null;
}

export async function showFiles(index) {
  const {review, treeFiles} = state.session;
  if (!review) return;
  if (state.file.current && matchesScope(state.file.current)) return openFile(state.file.current, undefined, false, index);
  const next = (state.scans.moduleName && treeFiles.find(f => f.module === state.scans.moduleName && matchesScope(f))) ||
    treeFiles.find(matchesScope);
  if (next) return actions.showModule(next.module, false, index);
  if (index === undefined && !await canLeave()) return;
  const request = ++state.nav.loadNumber;
  state.file.current = state.file.detail = null;
  actions.recordRoute({panel: "files"}, index);
  refreshFileLinks();
  if (state.notes.scope === "file") state.notes.scope = "all";
  actions.selectPanel("files");
  renderTree();
  if (treeFiles.length) {
    empty("No changed dependency files", "", button("Browse all files", "action", () => changeScope("all")));
  } else {
    empty("No dependency files", "The selected review contains no dependency files.");
  }
  try {
    const warning = (await api("review")).warning;
    if (request === state.nav.loadNumber) actions.setWarning(warning);
  } catch (error) {
    if (request === state.nav.loadNumber) problem(error, () => showFiles());
  }
}

export async function changeScope(scope) {
  if (scope === state.nav.fileScope || !state.session.review) return;
  if (state.nav.panel === "files" && scope === "changed" && state.file.current?.status === "=" && !await canLeave()) return;
  state.nav.fileScope = scope;
  if ((state.nav.panel === "files" && (!state.file.current || !matchesScope(state.file.current))) ||
      (state.nav.panel === "module" && !state.session.treeFiles.some(f => f.module === state.scans.moduleName && matchesScope(f)))) showFiles();
  else renderTree();
}

export async function openFile(f, target, editing = false, index, destination = fileRoute(f, target), focusID = "", fromTree = false) {
  if (!state.session.review) return;
  const reopening = state.nav.panel === "files" && state.file.current?.id === f.id;
  if (reopening && target?.line && focusReportedLine(target.line)) {
    actions.recordRoute({...fileRoute(f), line: target.line}, index);
    actions.setWarning(state.file.detail.warning);
    return;
  }
  if (index === undefined && !await canLeave()) return;
  const previous = state.file.current;
  const scrollTop = byId("main").scrollTop;
  const pageTop = window.scrollY;
  const request = ++state.nav.loadNumber;
  const coordinate = target?.coordinate;
  state.nav.mode = destination.view === "full" ? "source" : "diff";
  state.file.current = f;
  state.file.detail = null;
  actions.recordRoute(destination, index);
  refreshFileLinks();
  actions.selectPanel("files");
  const reviewing = state.jobs.aiReview;
  if (!matchesScope(f)) state.nav.fileScope = "all";
  if (!f.path.toLowerCase().includes(byId("filter").value.trim().toLowerCase())) byId("filter").value = "";
  state.nav.expanded.add(f.module);
  mobileTree(false);
  renderTree();
  revealCurrentFile();
  if (fromTree && !window.matchMedia("(max-width: 750px)").matches) {
    byId("file-" + f.id)?.focus({preventScroll: true});
  } else if (index === undefined && !target) {
    byId("main").focus({preventScroll: true});
  }
  view.setAttribute("aria-busy", "true");
  view.replaceChildren(element("p", "empty", "Opening " + f.path + "…"));
  try {
    let data, version, wasReviewing;
    do {
      version = state.file.notesVersion;
      wasReviewing = reviewing?.isRunning();
      data = await api("file?id=" + f.id);
      if (request !== state.nav.loadNumber) return;
      // The response can contain notes read just before a write finished.
    } while (version !== state.file.notesVersion || (wasReviewing && !reviewing.isRunning()));
    state.file.detail = data;
    actions.setWarning(data.warning);
    if (target?.line && target.preferDiff && state.nav.mode === "diff" && !data.rows.some(row => row.new === target.line)) {
      state.nav.mode = "source";
      destination = {...destination, view: "full"};
      actions.recordRoute(destination, state.nav.displayedEntry.index);
      refreshFileLinks();
    }
    // Keep expanded entries when jumping to a call site in the open file.
    if (data.capabilityPackage) {
      state.scans.capabilities ??= fileCapabilities(f);
      state.scans.capabilities.load(data.capabilityReport);
      data.capabilityReport = state.scans.capabilities.report ?? data.capabilityReport;
    }
    view.setAttribute("aria-busy", "false");
    renderFile();
    if (focusID && (document.activeElement === byId("main") || document.activeElement === document.body)) {
      const control = byId(focusID);
      if (control && !control.disabled) control.focus({preventScroll: true});
    }
    if (coordinate && (coordinate.sourceID ? coordinate.sourceID !== data.sourceID : coordinate.patchID !== data.patchID)) {
      actions.recordRoute(fileRoute(f), state.nav.displayedEntry.index);
      actions.setWarning("The file has changed. Reopen Findings to refresh this location.");
    } else if (target?.line) {
      if (!focusReportedLine(target.line)) actions.setWarning("The reported line is outside this working file.");
    } else if (destination.note || destination.line) {
      showFileTarget(destination, editing);
    } else if (reopening) {
      byId("main").scrollTop = scrollTop;
      window.scrollTo(window.scrollX, pageTop);
    } else {
      byId("main").scrollTop = 0;
      if (previous && window.matchMedia("(max-width: 750px)").matches) byId("main").scrollIntoView({block: "start"});
    }
  } catch (error) {
    if (request !== state.nav.loadNumber) return;
    if (error.cause?.status === 409) {
      if (!f.generatedManifest) staleReview(f);
      problem(error, () => actions.reloadReview(), view, "Reload comparison");
      return;
    }
    problem(error, () => openFile(f, target, editing, undefined, destination));
  }
}

export function showFileTarget(route, editing = false) {
  if (route.note) {
    showFileNote(route.note, editing);
  } else if (route.line) {
    ensureSourceLine(route.line);
    const gutter = byId(gutterID(route.old, route.line));
    if (!gutter) {
      actions.setWarning("This line is outside the current view.");
      return;
    }
    gutter.focus({preventScroll: true});
    gutter.scrollIntoView({block: "center"});
    return gutter;
  }
}

function showFileNote(id, editing = false) {
  const n = state.file.detail.notes.find(note => note.id === id);
  if (!n) {
    actions.setWarning("This note was removed. Open Findings to refresh the list.");
    return;
  }
  ensureSourceLine(state.nav.mode === "source" && n.old && n.otherStart ? n.otherStart : n.start);
  const anchor = byId("note-" + n.id);
  if (!anchor) {
    actions.setWarning(state.nav.mode === "source" ? "This note starts outside the full file." :
      "This note starts outside the diff. Edit its range to place it on a displayed line.");
  }
  if (editing) editNote(n);
  else if (anchor) {
    anchor.tabIndex = -1;
    anchor.focus({preventScroll: true});
    anchor.scrollIntoView({block: "center"});
  }
}

export function openOutsideNote(n) {
  setFileView(fileRoute(state.file.current, n));
  showFileNote(n.id);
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
      } else if (state.nav.mode === "source") {
        if (old !== (state.file.current.status === "D") || end > state.file.detail.source.length) return;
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
    highlight(state.file.draft && draftSelection(state.file.draft.range));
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
      markCapabilityLines(block, state.file.detail.capabilityReport);
      if (state.file.draft) grid.dispatchEvent(new Event("draftchange"));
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

export function stepFile(direction, focusID = "", fromTree = false) {
  const {listedFiles} = state.nav;
  const index = listedFiles.indexOf(state.file.current);
  const start = index < 0 && direction < 0 ? listedFiles.length : index;
  const next = listedFiles[start + direction];
  if (next) openFile(next, undefined, false, undefined, fileRoute(next), focusID, fromTree);
}

export function nextUnreviewed(fromTree = false) {
  const {listedFiles} = state.nav;
  const file = state.file.current;
  const index = listedFiles.indexOf(file);
  const total = listedFiles.length;
  if (!state.session.review.checklistError) {
    for (let offset = 1; offset <= total; offset++) {
      const f = listedFiles[(index + offset) % total];
      if (f !== file && !f.reviewed && !f.reviewStale && f.reviewPending === undefined) {
        return openFile(f, undefined, false, undefined, fileRoute(f), "", fromTree);
      }
    }
  }
  showFileNotice(state.session.review.checklistError || "No other unreviewed files in this list.");
}

function fileNavigation() {
  const nav = element("nav", "file-navigation");
  nav.setAttribute("aria-label", "File review");
  const pager = element("div", "file-pager");
  function arrow(id, name, key, direction) {
    const b = button("", "", event => stepFile(direction, event.detail === 0 ? id : ""));
    b.id = id;
    b.title = name + " (" + key + ")";
    b.setAttribute("aria-label", name);
    b.setAttribute("aria-keyshortcuts", key);
    return b;
  }
  const position = element("span");
  position.id = "file-position";
  pager.append(arrow("previous-file", "Previous file", "[", -1), position, arrow("next-file", "Next file", "]", 1));
  const notice = element("span");
  notice.id = "file-notice";
  notice.setAttribute("role", "status");
  nav.append(reviewCheckbox(state.file.current, true), pager, notice);
  return nav;
}

export async function changeFileView(next, keepTreeFocus = false) {
  const file = state.file.current;
  if (!file || next === state.nav.mode || file.status === "=" || !await canLeave()) return;
  setFileView({...fileRoute(file), view: next === "source" ? "full" : "diff"});
  if (!keepTreeFocus) view.querySelector('.switch button[aria-pressed="true"]')?.focus({preventScroll: true});
}

export function setFileView(destination, index) {
  const next = destination.view === "full" ? "source" : "diff";
  const changed = state.nav.mode !== next;
  state.nav.mode = next;
  actions.recordRoute(destination, index);
  if (changed) {
    refreshFileLinks();
    renderFile();
  }
}

function renderFile() {
  clearTimeout(state.file.noticeTimer);
  disconnectFileObservers();
  const {current: file, detail} = state.file;
  const {mode} = state.nav;
  const heading = element("h1", "heading");
  const slash = file.path.lastIndexOf("/") + 1;
  heading.append(element("span", "dir", file.path.slice(0, slash)), file.path.slice(slash));
  const [label, cls] = statuses[file.status];
  const metadata = element("div", "metadata");
  metadata.append(element("span", "status " + cls, label));
  if (file.module && file.module !== "vendor" && !file.generatedManifest) {
    const modLink = runLink(file.module, {panel: "module", path: file.module});
    modLink.classList.add("module-link");
    metadata.append(modLink);
  }
  const versions = fileVersions(file);
  if (versions) metadata.append(element("span", "", versions));
  const header = element("div", "file-header");
  const title = element("div");
  title.append(heading, metadata);
  header.append(title);
  if (!file.generatedManifest) header.append(fileNavigation());
  const bar = element("div", "controls");
  const views = switcher("File view", [["diff", "Diff", file.status === "="], ["source", "Full file"]], mode, changeFileView);
  if (file.status !== "=") {
    for (const control of views.children) {
      control.title = "Switch between Diff and Full file (f)";
      control.setAttribute("aria-keyshortcuts", "f");
    }
  }
  bar.append(views);
  const fileActions = element("div", "file-actions");
  if (file.status !== "=" && !detail.binary) {
    if (state.jobs.aiReview?.fileID !== file.id) state.jobs.aiReview = fileAIReview(file);
    else state.jobs.aiReview.updateProvider();
    fileActions.append(state.jobs.aiReview.toggle);
  }
  if (state.scans.capabilities) {
    state.scans.capabilities.setMode(mode);
    fileActions.append(state.scans.capabilities.toggle);
  }
  appendComparison(fileActions, detail.compareURL);
  if (fileActions.childElementCount) bar.append(fileActions);
  const toolbar = element("div", "file-tools");
  toolbar.append(header, bar);
  view.replaceChildren(toolbar);
  updateFilePager();
  // Reserve the actual header height for keyboard focus, paging, and linked
  // lines, even when a long path or additional actions wrap onto a second line.
  const main = byId("main");
  function measureHeader() {
    main.style.setProperty("--file-header-height", toolbar.offsetHeight + "px");
  }
  state.file.headerObserver = new ResizeObserver(measureHeader);
  state.file.headerObserver.observe(toolbar, {box: "border-box"});
  measureHeader();
  if (state.jobs.aiReview?.fileID === file.id) view.append(state.jobs.aiReview.section);
  if (state.scans.capabilities) view.append(state.scans.capabilities.section);
  if (mode === "source" && (detail.binary || detail.source.length === 0)) {
    view.append(element("p", "empty", detail.binary ? "Binary file." : "Empty file."));
    return;
  }
  const box = element("div", "codebox");
  box.tabIndex = 0;
  box.setAttribute("role", "region");
  box.setAttribute("aria-label", mode === "diff" ? "File diff" : "File contents");
  const grid = element("div", "codegrid");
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
    g.title = "Add note on " + (old ? "base " : "") + "line " + number;
    g.setAttribute("aria-label", g.title);
    g.title += " · Drag to select a range";
    return g;
  }
  function line(text, old, current) {
    largestLine = Math.max(largestLine, old, current);
    const row = element("div", "line");
    if (current && state.scans.capabilities) row.dataset.working = current;
    if (mode === "diff") {
      if (old && !current) row.classList.add("del");
      else if (current && !old) row.classList.add("add");
      else if (!current && !old) row.classList.add(text.startsWith("@@") ? "hunk" : "meta");
      row.append(gutter(old, true, !current), gutter(current, false, true));
    } else {
      const number = old || current;
      row.append(gutter(number, sourceOld, true));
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
      state.file.sourceWindow = renderSourceChunks(grid, detail.source, sourceRow);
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

export async function refreshBackgroundFileNotes(f, opened) {
  try {
    let saved, version;
    do {
      version = state.file.notesVersion;
      await Promise.allSettled([...state.file.pendingNotes.values()]);
      saved = await api("file?id=" + f.id + "&notes=1");
      if (state.nav.panel !== "files" || state.file.detail !== opened || state.file.current !== f || saved.patchID !== opened.patchID) return;
    } while (version !== state.file.notesVersion || state.file.pendingNotes.size);
    const notes = new Map(opened.notes.map(n => [n.id, n]));
    for (const n of saved.notes) if (n.tool && !notes.has(n.id)) notes.set(n.id, n);
    if (notes.size !== opened.notes.length) {
      opened.notes = [...notes.values()];
      renderAnnotations(view.querySelector(".codegrid"));
    }
  } catch (error) {
    if (state.nav.panel === "files" && state.file.detail === opened) actions.setWarning(error.message);
  }
}

async function mergeFileFindings(f, patchID, result, priorNotes, signal) {
  const isCurrent = () => state.nav.panel === "files" && state.file.current?.id === f.id && state.file.detail?.patchID === patchID && !signal.aborted;
  if (!isCurrent()) return;
  const current = new Set(state.file.detail.notes.map(n => n.id));
  const conflicts = result.added ? result.notes.filter(n => n.tool &&
    (state.file.pendingNotes.has(n.id) || (priorNotes.has(n.id) && !current.has(n.id)))) : [];
  let notes = result.notes;
  if (conflicts.length) {
    // An AI finding can be recreated with its original ID. The two HTTP
    // responses can arrive in either order. Revalidate this file after both writes.
    await Promise.allSettled(conflicts.map(n => state.file.pendingNotes.get(n.id)));
    let version, saved;
    do {
      if (!isCurrent()) return;
      version = state.file.notesVersion;
      saved = await api("file?id=" + f.id + "&notes=1", {signal});
    } while (version !== state.file.notesVersion);
    if (!isCurrent()) return;
    notes = saved.notes;
    if (saved.warning) actions.setWarning(saved.warning);
  }
  const merged = new Map(notes.map(n => [n.id, n]));
  if (!conflicts.length) {
    for (const id of priorNotes) if (!current.has(id)) merged.delete(id);
  }
  // Keep live note actions and the draft in place as new findings arrive.
  for (const n of state.file.detail.notes) merged.set(n.id, n);
  if (merged.size > state.file.detail.notes.length) {
    state.file.detail.notes = [...merged.values()];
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
    actions.refreshJobStatus();
    if (!section.hidden) {
      (reviewing ? stop : run.disabled ? model : run).focus();
      discover();
    }
  });
  toggle.title = "Review changes in " + f.path;
  toggle.setAttribute("aria-controls", section.id);
  toggle.setAttribute("aria-expanded", "false");
  const fields = aiProviderFields(updateProvider);
  const {controls, feedback, model, discover, canRun} = fields;

  feedback.id = "ai-disclosure";
  const status = element("p");
  status.setAttribute("role", "status");
  let reviewing, refreshing, confirming = false, priorNotes, jobID;
  function hasCapabilities() {
    const report = state.file.detail?.capabilityReport;
    return Boolean(report?.gained?.length && !report.comparisonPending && !report.unavailable && !report.comparisonUnavailable);
  }

  function updateProvider() {
    if (!state.session.review) return;
    model.disabled = Boolean(reviewing || confirming || !fields.provider);
    run.disabled = activeJob(state.jobs.last) || !canRun() || Boolean(reviewing || refreshing || confirming);
  }

  const stop = button("Cancel review", "", () => { if (!stop.hidden) actions.cancelReviewJob(jobID); });
  stop.hidden = true;
  const run = button("Run review", "action", async () => {
    if (run.disabled || !state.file.detail || !state.session.review) return;
    const epoch = state.session.epoch;
    const provider = fields.provider;
    const selectedModel = model.value;
    const patchID = state.file.detail.patchID;
    if (needsCLIConfirmation(provider)) {
      confirming = true;
      updateProvider();
      let confirmed = false;
      try {
        confirmed = await confirmCLIReview(provider, fields.modelName, f.path);
      } finally {
        confirming = false;
        if (section.isConnected && epoch === state.session.epoch && state.session.review) updateProvider();
      }
      if (!confirmed || !section.isConnected || epoch !== state.session.epoch || !state.session.review || !state.file.detail ||
          state.file.detail.patchID !== patchID || run.disabled || fields.provider !== provider || model.value !== selectedModel) {
        if (section.isConnected && epoch === state.session.epoch && state.session.review && !section.hidden) {
          discover();
          if (!state.session.updating && !run.disabled) run.focus({preventScroll: true});
        }
        return;
      }
      acknowledgeCLI(provider);
    }
    state.jobs.preferredProvider = provider.id;
    jobID = crypto.randomUUID();
    reviewing = new AbortController();
    const {signal} = reviewing;
    priorNotes = new Set(state.file.detail.notes.map(n => n.id));
    model.disabled = run.disabled = run.hidden = true;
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
      model.disabled = run.hidden = false;
      actions.fetchNotes(true);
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
          ? " This file changed on disk. Reload the review to see its saved notes."
          : " Reopen this file to refresh its saved notes.");
      }
    } catch (error) {
      status.textContent = signal.aborted || error.message === "context canceled" ? "Review canceled." : error.message;
    } finally {
      reviewing = refreshing = null;
      priorNotes = null;
      model.disabled = run.hidden = false;
      stop.hidden = true;
      if (epoch !== state.session.epoch || !state.session.review) return;
      actions.refreshJobStatus();
      updateProvider();
      if (section.isConnected && !section.hidden) discover();
      if (section.isConnected && !section.hidden && (document.activeElement === stop || document.activeElement === status || document.activeElement === document.body)) {
        (run.disabled ? model : run).focus({preventScroll: true});
      }
    }
  });
  run.setAttribute("aria-describedby", "ai-disclosure");
  updateProvider();
  controls.append(run, stop);
  section.append(controls, feedback, status);
  return {
    fileID: f.id, toggle, section,
    get jobID() { return jobID; },
    isRunning: () => Boolean(reviewing),
    updateProvider,
    noteDeleted(id) { priorNotes?.add(id); },
    cancel() { reviewing?.abort(); refreshing?.abort(); }
  };
}
