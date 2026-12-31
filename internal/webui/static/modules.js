import {api} from "./api.js";
import {appendComparison, button, byId, element, numberOf, onLinkClick, redFlagLabel, setPressed, switcher, tableHeader, view} from "./dom.js";
import {acknowledgeCLI, aiProviderFields, confirmCLIReview, needsCLIConfirmation} from "./models.js";
import {moduleCapabilities, scannerSetup, vulnerabilityPanel} from "./scanners.js";
import {mobileTree, renderTree} from "./sidebar.js";
import {access, actions, activeJob, routeURL, state} from "./state.js";

export function reviewModules() {
  if (state.modules.catalog) return state.modules.catalog;
  const modules = new Map();
  for (const f of state.session.treeFiles) {
    let m = modules.get(f.module);
    if (!m) {
      m = {name: f.module, before: f.oldVersion, after: f.newVersion, changed: 0, files: 0};
      modules.set(f.module, m);
    }
    m.files++;
    if (f.status !== "=") m.changed++;
  }
  state.modules.catalog = [...modules.values()].sort((a, b) => a.name < b.name ? -1 : a.name > b.name ? 1 : 0);
  return state.modules.catalog;
}

export function updateRedFlags(counts) {
  const next = new Map(Object.entries(counts ?? {}));
  if (next.size === state.jobs.redFlagsByModule.size &&
      [...next].every(([name, count]) => state.jobs.redFlagsByModule.get(name) === count)) return;
  state.jobs.redFlagsByModule = next;
  for (const link of view.querySelectorAll(".module-red-flags")) renderModuleFlags(link);
  state.jobs.refreshModuleFlags?.();
}

function moduleFlagLink(name) {
  const link = element("a", "module-red-flags");
  const route = {panel: "findings", redFlags: name};
  link.dataset.module = name;
  link.setAttribute("href", routeURL(route));
  onLinkClick(link, () => actions.openRoute(route));
  renderModuleFlags(link);
  return link;
}

function renderModuleFlags(link) {
  const name = link.dataset.module;
  const count = state.jobs.redFlagsByModule.get(name);
  link.hidden = !count;
  link.replaceChildren();
  if (count) {
    const text = numberOf(count, "red flag");
    link.append(redFlagLabel(text));
    link.setAttribute("aria-label", "View " + text + " in " + name);
  }
}

export function modulePathLink(name) {
  const link = element("a", "module-path", name);
  const route = {panel: "module", path: name};
  link.setAttribute("href", routeURL(route));
  onLinkClick(link, () => actions.openRoute(route));
  return link;
}

function moduleVersion({before, after}) {
  const cell = element("span", "module-version");
  if (before && after && before !== after) {
    cell.append(element("span", "version-part prior-version", before + " →"), " ", element("span", "version-part", after));
  } else {
    cell.append(before || after || "—");
    if (Boolean(before) !== Boolean(after)) cell.append(element("span", "version-change", before ? " (removed)" : " (new)"));
  }
  return cell;
}

function importEvidence(name, dep, focusOnRetry) {
  const panel = element("div", "import-evidence");
  const source = dep.file ? dep.file + (dep.line ? ":" + dep.line : "") : "";
  const requirement = source ? dep.kind + " requirement · " + source :
    dep.kind === "Unlisted" ? "No require directive in the project manifests." : "Requirement information unavailable.";
  const result = element("div", "import-result");
  result.setAttribute("aria-live", "polite");
  panel.append(element("h3", "", "Shortest import path"), element("p", "requirement-source", requirement), result);
  function retry() {
    if (panel.contains(document.activeElement)) {
      if (focusOnRetry) focusOnRetry();
      else {
        result.tabIndex = -1;
        result.focus({preventScroll: true});
      }
    }
    load();
  }
  async function load() {
    result.textContent = "Finding import path…";
    try {
      if (!state.modules.pathRequests.has(name)) {
        const request = api("module-why?module=" + encodeURIComponent(name), {method: "POST"}).catch(error => {
          state.modules.pathRequests.delete(name);
          throw error;
        });
        state.modules.pathRequests.set(name, request);
      }
      const path = await state.modules.pathRequests.get(name);
      if (!path.packages?.length) {
        result.textContent = "No import path found for " + path.platform + " with cgo disabled.";
        return;
      }
      const chain = element("ol", "import-chain");
      chain.setAttribute("aria-label", "Packages in import order");
      chain.title = "Resolved for " + path.platform + " with cgo disabled";
      for (const pkg of path.packages) chain.append(element("li", "", pkg));
      result.replaceChildren(chain);
    } catch (error) {
      result.replaceChildren("Couldn’t load the import path. " + error.message + " ", button("Retry", "quiet", retry));
    }
  }
  load();
  return panel;
}

function appendModuleWhy(controls, name, dep) {
  const why = element("button", "action module-why", "Why this module?");
  why.type = "button";
  why.setAttribute("aria-haspopup", "dialog");
  const panel = element("div", "import-popover");
  panel.popover = "auto";
  panel.setAttribute("role", "dialog");
  panel.setAttribute("aria-label", "Shortest import path");
  why.popoverTargetElement = panel;
  const close = button("×", "close-imports", () => panel.hidePopover());
  close.setAttribute("aria-label", "Close import path");
  close.autofocus = true;
  panel.append(close);
  let resizeController;
  function position() {
    if (!panel.isConnected) {
      resizeController.abort();
      return;
    }
    const rect = why.getBoundingClientRect();
    const above = rect.top > window.innerHeight - rect.bottom;
    panel.classList.toggle("above", above);
    if (!CSS.supports("position-area", "bottom span-all")) {
      const available = above ? rect.top : window.innerHeight - rect.bottom;
      panel.style.setProperty("--right", (document.documentElement.clientWidth - rect.right) + "px");
      panel.style.top = above ? "auto" : Math.max(0, rect.bottom) + "px";
      panel.style.bottom = above ? Math.max(0, window.innerHeight - rect.top) + "px" : "auto";
      panel.style.maxHeight = Math.max(80, available - 24) + "px";
    }
  }
  panel.addEventListener("beforetoggle", event => {
    resizeController?.abort();
    if (event.newState !== "open") return;
    if (!panel.querySelector(".import-evidence")) {
      panel.append(importEvidence(name, dep, () => close.focus({preventScroll: true})));
    }
    resizeController = new AbortController();
    window.addEventListener("resize", position, {signal: resizeController.signal});
    position();
  });
  function dismissOnFocusOut({relatedTarget}) {
    if (relatedTarget && relatedTarget !== why && !panel.contains(relatedTarget) && panel.matches(":popover-open")) panel.hidePopover();
  }
  why.addEventListener("focusout", dismissOnFocusOut);
  panel.addEventListener("focusout", dismissOnFocusOut);
  controls.append(why, panel);
}

function moduleDetails(name) {
  const back = element("a", "module-back", "← Modules");
  back.href = routeURL({panel: "modules"});
  onLinkClick(back, () => showModules());
  const module = reviewModules().find(m => m.name === name);
  const launch = button(module?.changed ? "Review module changes" : "Review module", "action", () => activeJob(state.jobs.last) ? actions.showAgents(state.jobs.last.id) : showModules(undefined, name));
  launch.id = "module-review";
  launch.dataset.label = launch.textContent;
  launch.hidden = !module;
  const controls = element("div", "module-actions");
  controls.append(launch);
  appendComparison(controls, state.session.review.moduleComparisons?.[name]);
  const header = element("div", "review-heading module-heading");
  header.append(element("h1", "heading", name), controls);
  view.replaceChildren(back, header);
  if (!module) return;
  const dep = state.session.review.moduleDependencies?.[name];
  if (dep) appendModuleWhy(controls, name, dep);
  const sub = element("p", "overview-summary");
  sub.append(moduleVersion(module));
  if (dep?.file) sub.append(" · " + dep.kind + " dependency");
  sub.append(moduleFlagLink(name));
  header.append(sub);
}

function moduleChangesTable(className, columns) {
  const table = element("table", className);
  for (const span of [columns.length, 2]) {
    const group = element("colgroup");
    group.setAttribute("span", span);
    table.append(group);
  }
  const head = tableHeader(columns);
  const changes = element("th", "", "Changes");
  changes.setAttribute("colspan", 2);
  changes.setAttribute("scope", "colgroup");
  head.querySelector("tr").append(changes);
  table.append(head);
  return table;
}

function updateModuleLineCells(rows) {
  for (const [m, cells] of rows) {
    const totals = state.modules.lineCounts?.get(m.name);
    for (const [key, sign] of [["added", "+"], ["deleted", "−"]]) {
      const value = m.changed ? totals?.[key] : 0;
      cells[key].className = value == null ? "line-pending" : value === 0 ? "zero" : "lines-" + key;
      cells[key].title = value == null ? "Line count unavailable" : numberOf(value, "line") + " " + key;
      cells[key].setAttribute("aria-label", cells[key].title);
      cells[key].textContent = value == null ? "—" : (value ? sign : "") + value.toLocaleString();
    }
  }
}

async function loadModuleLines(status, onLoad) {
  status.textContent = "Counting changed lines…";
  const signal = state.session.controller.signal;
  const request = state.modules.lineRequest ??= api("module-lines", {signal}).then(counts => new Map(Object.entries(counts)));
  let lines;
  try {
    lines = await request;
  } catch (error) {
    if (request === state.modules.lineRequest) state.modules.lineRequest = undefined;
    if (signal.aborted) return;
    if (status.isConnected) status.replaceChildren("Couldn’t load line counts. " + error.message + " ",
      button("Retry", "quiet", () => loadModuleLines(status, onLoad)));
    return;
  }
  if (request !== state.modules.lineRequest) return;
  state.modules.lineCounts = lines;
  if (!status.isConnected) return;
  status.textContent = "";
  onLoad();
}

// Each browser authorization belongs to a single review. Keep its draft in this tab
// so reloading or following a run link does not reset a filtered selection.
function moduleDraftKey() { return "vendorseal.modules." + access.draftID; }

function restoreModuleDraft(modules, changed) {
  let draft;
  try { draft = JSON.parse(sessionStorage.getItem(moduleDraftKey())); } catch {}
  if (Array.isArray(draft?.selected)) {
    const known = new Set(modules.map(m => m.name));
    state.modules.selected = new Set(draft.selected.filter(name => known.has(name)));
    state.modules.scope = ["all", "flagged"].includes(draft.scope) ? draft.scope : "changed";
    state.modules.filter = typeof draft.filter === "string" ? draft.filter : "";
  } else {
    state.modules.selected = new Set(changed.map(m => m.name));
    state.modules.scope = changed.length ? "changed" : "all";
  }
}

function saveModuleDraft() {
  try {
    sessionStorage.setItem(moduleDraftKey(), JSON.stringify({
      selected: [...state.modules.selected],
      scope: state.modules.scope,
      filter: state.modules.filter
    }));
  } catch { /* Selection is still available in memory for this page. */ }
}

export function reviewSelection(modules, changed, selected, analyzed, includeAnalyzed, onlyModule) {
  const queued = [];
  let changedFiles = 0, unchangedFiles = 0, coveredModules = 0, coveredFiles = 0;
  for (const m of modules) {
    if (!selected.has(m.name)) continue;
    if (analyzed.has(m.name)) {
      coveredModules++;
      coveredFiles += m.changed || m.files;
      if (!includeAnalyzed) continue;
    }
    queued.push(m);
    if (m.changed) changedFiles += m.changed;
    else unchangedFiles += m.files;
  }
  const names = queued.map(m => m.name);
  const queuedSet = new Set(names);
  const parts = [changedFiles && numberOf(changedFiles, "changed file"), unchangedFiles && numberOf(unchangedFiles, "unchanged file")].filter(Boolean);
  const moduleCount = numberOf(queued.length, "module");
  const scope = parts.length ? parts.join(" and ") + " in " + moduleCount :
    selected.size ? "All selected modules have already been analyzed." : "Select modules to review.";
  const request = names.length === changed.length && changed.every(m => queuedSet.has(m.name)) && !onlyModule ?
    {scope: "all"} : names.length === 1 ? {scope: "module", module: names[0]} : {scope: "modules", modules: names};
  if (queued.some(m => !m.changed)) request.includeUnchangedModules = true;
  request.skipAnalyzed = !includeAnalyzed;
  return {queued: names, changedFiles, unchangedFiles, coveredModules, coveredFiles, parts, moduleCount, scope, request};
}

function reviewToolbar(modules, changed, selected, onlyModule) {
  const section = element("section", "review-toolbar");
  section.id = "ai-review";
  const selectionSummary = element("p");
  selectionSummary.id = "ai-selection";
  selectionSummary.setAttribute("role", "status");
  const heading = element("div", "review-counts");
  heading.append(element("h2", "", "Review with AI"), selectionSummary);
  const fields = aiProviderFields(update);
  fields.feedback.className = "model-feedback";
  const feedback = element("p");
  feedback.setAttribute("role", "status");
  const launch = button("Start review", "action", start);
  launch.setAttribute("aria-describedby", selectionSummary.id);
  const active = button("View running review", "quiet", () => actions.showAgents(state.jobs.last.id));
  fields.controls.append(launch);
  const override = element("div", "reanalyze");
  const caption = element("span");
  caption.id = "reanalyze-label";
  const label = element("label", "include-analyzed");
  const include = element("input");
  include.type = "checkbox";
  include.setAttribute("aria-describedby", caption.id);
  include.addEventListener("change", update);
  const includeText = element("span");
  label.append(include, includeText);
  override.append(caption, label);
  const summary = element("div", "review-summary");
  summary.append(heading, override);
  let confirming = false, currentSelection, reviewScope, previousError;
  section.append(summary, fields.feedback, fields.controls, feedback, active);
  function showCounts(plan) {
    // Polling the job status should not repeat an unchanged live announcement.
    if (plan.scope === reviewScope && state.jobs.coverageError === previousError) return;
    reviewScope = plan.scope;
    previousError = state.jobs.coverageError;
    if (plan.queued.length) {
      const files = plan.parts.length === 1 ? plan.parts[0] : numberOf(plan.changedFiles + plan.unchangedFiles, "file");
      selectionSummary.replaceChildren(element("strong", "", files), " in ", element("span", "module-count", plan.moduleCount));
      if (plan.changedFiles && plan.unchangedFiles) {
        const breakdown = element("span", "file-breakdown");
        breakdown.append(element("span", "", "·"), " ", plan.changedFiles.toLocaleString() + " changed, " + plan.unchangedFiles.toLocaleString() + " unchanged");
        selectionSummary.append(" ", breakdown);
      }
    } else {
      selectionSummary.textContent = plan.scope;
    }
    if (state.jobs.coverageError) selectionSummary.append(" · " + state.jobs.coverageError);
  }
  function update() {
    if (!state.session.review) return;
    const {analyzedModules, coverageError} = state.jobs;
    let plan = reviewSelection(modules, changed, selected, analyzedModules, include.checked, onlyModule);
    override.hidden = !plan.coveredModules && !(coverageError && selected.size);
    if (override.hidden && include.checked) {
      include.checked = false;
      plan = reviewSelection(modules, changed, selected, analyzedModules, false, onlyModule);
    }
    currentSelection = plan;
    showCounts(plan);
    if (!override.hidden) {
      caption.textContent = coverageError ? "Review history unavailable" : numberOf(plan.coveredModules, "module") + " already analyzed";
      includeText.textContent = coverageError ? "Review all selected modules" : "Include " + numberOf(plan.coveredFiles, "file");
    }
    fields.model.disabled = Boolean(confirming || !fields.provider);
    launch.disabled = !state.jobs.known || state.jobs.moduleLaunchPending || confirming || activeJob(state.jobs.last) || Boolean(coverageError && !include.checked) ||
      !plan.queued.length || !fields.canRun();
    launch.title = fields.provider ? "" : "No provider available";
    active.hidden = !activeJob(state.jobs.last);
  }
  async function start() {
    if (launch.disabled || !state.session.review) return;
    const epoch = state.session.epoch;
    const activeProvider = fields.provider;
    const selectedModel = fields.model.value;
    const plan = currentSelection;
    const requestKey = JSON.stringify(plan.request);
    const payload = {...plan.request, capabilities: Boolean(state.session.review.capabilities)};
    if (needsCLIConfirmation(activeProvider)) {
      confirming = true;
      update();
      let confirmed = false;
      try {
        confirmed = await confirmCLIReview(activeProvider, fields.modelName, plan.scope);
      } finally {
        confirming = false;
        if (section.isConnected && epoch === state.session.epoch && state.session.review) update();
      }
      if (!confirmed || !section.isConnected || epoch !== state.session.epoch || !state.session.review || launch.disabled ||
          fields.provider !== activeProvider || fields.model.value !== selectedModel ||
          currentSelection.scope !== plan.scope || JSON.stringify(currentSelection.request) !== requestKey) {
        if (section.isConnected && epoch === state.session.epoch && state.session.review) {
          fields.discover();
          if (!state.session.updating && !launch.disabled) launch.focus({preventScroll: true});
        }
        return;
      }
      acknowledgeCLI(activeProvider);
    }
    const id = crypto.randomUUID();
    const body = JSON.stringify({...payload, provider: activeProvider.id, model: selectedModel || undefined});
    state.jobs.moduleLaunchPending = true;
    update();
    feedback.textContent = "Starting review…";
    try {
      await api("ai-review", {method: "POST", headers: {"Content-Type": "application/json", "X-Vendorseal-Job": id},
        body, keepalive: new Blob([body]).size < 60000});
      if (section.isConnected && epoch === state.session.epoch && state.session.review) await actions.showAgents(id);
    } catch (error) { feedback.textContent = error.message; }
    finally {
      state.jobs.moduleLaunchPending = false;
      if (epoch === state.session.epoch && state.session.review) {
        actions.refreshJobStatus();
        update();
        if (section.isConnected) fields.discover();
      }
    }
  }
  update();
  fields.discover();
  return {section, update};
}

function updateModuleFileCell(m, cell) {
  cell.replaceChildren();
  if (!m.changed || state.session.review.checklistError) {
    cell.textContent = m.changed.toLocaleString();
    cell.removeAttribute("title");
    cell.removeAttribute("aria-label");
    return;
  }
  let reviewed = 0;
  for (const f of state.session.treeFiles) {
    if (f.module === m.name && f.status !== "=" && f.reviewed) reviewed++;
  }
  const progressState = reviewed === m.changed ? "done" : reviewed > 0 ? "partial" : "";
  const pill = element("span", "module-progress" + (progressState ? " " + progressState : ""), reviewed.toLocaleString() + "/" + m.changed.toLocaleString());
  const description = reviewed.toLocaleString() + " of " + numberOf(m.changed, "changed file") + " reviewed";
  cell.title = description;
  cell.setAttribute("aria-label", description);
  cell.append(pill);
}

export async function showModule(name, fromKeyboard = false, index) {
  const {review} = state.session;
  if (!review || (index === undefined && !await actions.canLeave())) return;
  actions.recordRoute({panel: "module", path: name}, index);
  ++state.nav.loadNumber;
  if (state.scans.moduleName !== name) {
    state.scans.moduleScan?.cancel();
    state.scans.moduleScan = null;
    state.scans.moduleVulns?.cancel();
    state.scans.moduleVulns = null;
    state.scans.moduleName = name;
  }
  actions.selectPanel("module");
  const group = byId("module-" + name);
  state.nav.expanded.add(name);
  if (group) group.open = true;
  if (!fromKeyboard) mobileTree(false);
  renderTree();
  byId("main").scrollTop = 0;
  moduleDetails(name);
  view.append(scannerSetup());
  if (review.vulnerabilities) {
    state.scans.moduleVulns?.cancel();
    state.scans.moduleVulns = vulnerabilityPanel(name);
    view.append(state.scans.moduleVulns.section);
    state.scans.moduleVulns.load();
  }
  view.setAttribute("aria-busy", "false");
  if (!review.capabilities) {
    if (review.capabilitiesSkipped) view.append(element("p", "empty", "Capability analysis was skipped with -skip=capslock."));
    return;
  }
  state.scans.moduleScan ??= moduleCapabilities(name);
  view.append(state.scans.moduleScan.section);
  state.scans.moduleScan.load();
}

export async function showModules(index, onlyModule) {
  const {review} = state.session;
  if (!review || (index === undefined && !await actions.canLeave())) return;
  actions.recordRoute({panel: "modules"}, index);
  ++state.nav.loadNumber;
  actions.selectPanel("modules");
  mobileTree(false);
  renderTree();
  const modules = reviewModules();
  const changed = modules.filter(m => m.changed);
  if (onlyModule) {
    state.modules.selected = new Set([onlyModule]);
    state.modules.scope = changed.some(m => m.name === onlyModule) ? "changed" : "all";
    state.modules.filter = "";
  }
  if (!state.modules.selected) restoreModuleDraft(modules, changed);
  const selected = state.modules.selected;
  const toolbar = reviewToolbar(modules, changed, selected, onlyModule);
  const heading = element("h1", "heading", "Modules");
  const summary = element("p", "overview-summary",
    numberOf(changed.length, "changed module") + " · " + numberOf(changed.reduce((total, m) => total + m.changed, 0), "changed file"));
  const controls = element("div", "module-toolbar");
  const scope = switcher("Module scope", [["changed", "Changed " + changed.length], ["all", "All modules " + modules.length], ["flagged", "Red flags"]], state.modules.scope, value => {
    state.modules.scope = value;
    setPressed(scope, value);
    rows();
  });
  const label = element("label", "", "Filter ");
  const filter = element("input");
  filter.id = "module-filter";
  filter.type = "search";
  filter.placeholder = "Module name";
  filter.value = state.modules.filter;
  filter.addEventListener("input", () => { state.modules.filter = filter.value; rows(); });
  label.append(filter);
  controls.append(scope, label);
  const table = moduleChangesTable("module-table ai-selecting", ["Module", "Version", "Dependency", "Files"]);
  const body = element("tbody");
  const sortable = new Map();
  for (const th of table.querySelectorAll("th")) {
    const key = th.textContent;
    if (key === "Version") continue;
    const sort = button(key === "Files" ? "± Files" : key, "module-sort", () => {
      state.modules.descending = state.modules.sort === key ? !state.modules.descending : key === "Files" || key === "Changes";
      state.modules.sort = key;
      updateHeaders();
      scroll.scrollTop = 0;
      orderRows();
    });
    sort.title = {Module: "Sort by module name", Dependency: "Sort by direct or indirect dependency",
      Files: "Sort by changed files", Changes: "Sort by total lines added and deleted"}[key];
    const arrow = element("span", "sort-arrow");
    arrow.setAttribute("aria-hidden", "true");
    sort.append(arrow);
    th.replaceChildren(sort);
    sortable.set(key, th);
  }
  function updateHeaders() {
    for (const [key, th] of sortable) {
      if (key === state.modules.sort) th.setAttribute("aria-sort", state.modules.descending ? "descending" : "ascending");
      else th.removeAttribute("aria-sort");
    }
  }
  const master = element("input");
  master.type = "checkbox";
  master.setAttribute("aria-label", "Select visible modules for AI review");
  sortable.get("Module").prepend(master);
  const outside = element("p", "selection-outside");
  outside.setAttribute("role", "status");
  function updateSelection() {
    const checked = [...visibleRows.keys()].filter(m => selected.has(m.name)).length;
    master.checked = checked > 0 && checked === visibleRows.size;
    master.disabled = !visibleRows.size;
    master.indeterminate = checked > 0 && checked < visibleRows.size;
    for (const [m, cells] of visibleRows) cells.row.classList.toggle("ai-selected", selected.has(m.name));
    const hidden = selected.size - checked;
    outside.textContent = hidden ? numberOf(hidden, "selected module") + " outside this view." : "";
    toolbar.update();
    saveModuleDraft();
  }
  master.addEventListener("change", () => {
    for (const [m, cells] of visibleRows) {
      cells.check.checked = master.checked;
      if (master.checked) selected.add(m.name);
      else selected.delete(m.name);
    }
    updateSelection();
  });
  updateHeaders();
  table.append(body);
  const status = element("p", "overview-summary");
  status.setAttribute("role", "status");
  const section = element("section", "module-overview");
  const scroll = element("div", "module-scroll");
  scroll.tabIndex = 0;
  scroll.setAttribute("role", "region");
  scroll.setAttribute("aria-label", "Module table");
  scroll.append(table);
  section.append(heading, scannerSetup(summary), toolbar.section, controls, outside, status, scroll);
  view.replaceChildren(section);
  view.setAttribute("aria-busy", "false");
  actions.setWarning(review.warning);
  let closeExpanded;
  const visibleRows = new Map();
  state.jobs.updateModuleToolbar = () => {
    toolbar.update();
    for (const [m, cells] of visibleRows) cells.analyzed.textContent = state.jobs.analyzedModules.has(m.name) ? "AI analyzed" : "";
  };
  state.jobs.refreshModuleProgress = () => {
    for (const [m, cells] of visibleRows) updateModuleFileCell(m, cells.files);
  };
  const flagged = scope.children[2];
  function updateFlagScope() {
    const total = modules.filter(m => state.jobs.redFlagsByModule.has(m.name)).length;
    flagged.hidden = !total && state.modules.scope !== "flagged";
    flagged.title = numberOf(total, "module") + " with open red flags";
    flagged.textContent = "Red flags " + total;
  }
  state.jobs.refreshModuleFlags = () => {
    if (state.modules.scope === "flagged") rows();
    else updateFlagScope();
  };
  function sortValue(m) {
    if (state.modules.sort === "Files") return m.changed;
    if (state.modules.sort === "Dependency") {
      const kind = review.moduleDependencies?.[m.name]?.kind;
      return kind === "Direct" ? 0 : kind === "Indirect" ? 1 : null;
    }
    if (state.modules.sort === "Changes") {
      const counts = state.modules.lineCounts?.get(m.name);
      return counts ? counts.added + counts.deleted : m.changed ? null : 0;
    }
    return m.name;
  }
  function orderRows() {
    if (!visibleRows.size) return;
    // The catalog starts in name order, which also breaks ties for every sort.
    const ordered = [...visibleRows.keys()].sort((a, b) => {
      const av = sortValue(a), bv = sortValue(b);
      if (av == null || bv == null) return Number(av == null) - Number(bv == null);
      const direction = state.modules.descending ? -1 : 1;
      return av < bv ? -direction : av > bv ? direction : 0;
    });
    const focus = document.activeElement;
    const restoreFocus = body.contains(focus);
    const fragment = document.createDocumentFragment();
    for (const m of ordered) {
      const item = visibleRows.get(m);
      fragment.append(item.row);
      if (item.detail) fragment.append(item.detail);
    }
    body.replaceChildren(fragment);
    if (restoreFocus && body.contains(focus)) focus.focus({preventScroll: true});
  }
  function rows() {
    scroll.scrollTop = 0;
    updateFlagScope();
    closeExpanded?.();
    visibleRows.clear();
    const query = state.modules.filter.trim().toLowerCase();
    for (const m of state.modules.scope === "changed" ? changed : modules) {
      if (state.modules.scope === "flagged" && !state.jobs.redFlagsByModule.has(m.name)) continue;
      if (!m.name.toLowerCase().includes(query)) continue;
      const row = element("tr");
      const cells = {row, files: element("td", "file-count"), added: element("td"), deleted: element("td")};
      visibleRows.set(m, cells);
      const path = element("td");
      const check = element("input");
      check.type = "checkbox";
      check.checked = selected.has(m.name);
      check.setAttribute("aria-label", "Select " + m.name + " for AI review");
      cells.check = check;
      check.addEventListener("change", () => {
        if (check.checked) selected.add(m.name);
        else selected.delete(m.name);
        updateSelection();
      });
      const name = element("span", "module-select");
      const stack = element("span", "module-name-stack");
      cells.analyzed = element("small", "module-analyzed", state.jobs.analyzedModules.has(m.name) ? "AI analyzed" : "");
      stack.append(modulePathLink(m.name), moduleFlagLink(m.name), cells.analyzed);
      name.append(check, stack);
      path.append(name);
      const version = element("td");
      version.append(moduleVersion(m));
      const kind = element("td", "dependency-kind");
      const dep = review.moduleDependencies?.[m.name];
      if (dep) {
        const disclosure = button(dep.kind, "dependency-toggle", () => {
          const wasOpen = disclosure.getAttribute("aria-expanded") === "true";
          closeExpanded?.();
          if (wasOpen) return;
          const detail = element("tr", "import-row");
          detail.id = "imports-" + m.name;
          const cell = element("td");
          cell.setAttribute("colspan", 6);
          cell.append(importEvidence(m.name, dep));
          detail.append(cell);
          row.after(detail);
          cells.detail = detail;
          row.classList.add("module-expanded");
          disclosure.setAttribute("aria-expanded", true);
          disclosure.setAttribute("aria-controls", detail.id);
          closeExpanded = () => {
            detail.remove();
            cells.detail = null;
            row.classList.remove("module-expanded");
            disclosure.setAttribute("aria-expanded", false);
            disclosure.removeAttribute("aria-controls");
            closeExpanded = undefined;
          };
        });
        if (dep.kind === "Direct") disclosure.classList.add("direct");
        disclosure.setAttribute("aria-label", dep.kind + " dependency. Why " + m.name + "?");
        disclosure.setAttribute("aria-expanded", false);
        kind.append(disclosure);
      } else {
        kind.textContent = "—";
      }
      updateModuleFileCell(m, cells.files);
      row.append(path, version, kind, cells.files, cells.added, cells.deleted);
    }
    updateSelection();
    if (!visibleRows.size) {
      const row = element("tr");
      const empty = {changed: "No changed modules.", all: "No modules.", flagged: "No modules have open red flags."};
      const cell = element("td", "empty", query ? "No matching modules." : empty[state.modules.scope]);
      cell.setAttribute("colspan", 6);
      row.append(cell);
      body.replaceChildren(row);
      return;
    }
    updateModuleLineCells(visibleRows);
    orderRows();
  }
  rows();
  if (changed.length && !state.modules.lineCounts) loadModuleLines(status, () => {
    updateModuleLineCells(visibleRows);
    if (state.modules.sort === "Changes") orderRows();
  });
}
