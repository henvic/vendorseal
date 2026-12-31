import {parseRoute, routePath} from "./routes.js";
import {access, actions, activeJob, currentRoutePath, routeURL, state} from "./state.js";
import {byId, element, onLinkClick, problem, view} from "./dom.js";
import {api, apiResponse} from "./api.js";
import {modelShortlist} from "./models.js";
import {exportReport} from "./export.js";
import {
  checklistError, focusCurrentTreeRow, matchesScope, mobileTree, moveAcrossTree,
  moveTreeFocus, renderComparison, renderStale, renderTree, setReviewed, setScopeReviewed
} from "./sidebar.js";
import {reviewSelection, showModule, showModules} from "./modules.js";
import {showAgents} from "./agents.js";
import {canLeave, dirtyDraft, fitComment} from "./annotations.js";
import {
  changeFileView, changeScope, disconnectFileObservers,
  nextUnreviewed, openFile, openOutsideNote, refreshBackgroundFileNotes,
  setFileView, showFiles, showFileTarget, stepFile
} from "./fileview.js";
import {fetchNotes, otherDiffNotes, showFindings, updateFindingsCount} from "./findings.js";

const STALE_POLL_MS = 2000;
const STALE_FOCUS_THROTTLE_MS = 2000;

function setWarning(text) {
  byId("warning").textContent = text;
  byId("warning").hidden = !text;
}

function selectPanel(value) {
  disconnectFileObservers();
  if (state.nav.panel === "findings") state.notes.findingsPanel = null;
  // A review launched from Modules can use a completed module scan.
  if (value !== "module" && value !== "modules" && value !== "agents") state.scans.moduleScan?.cancel();
  if (value !== "module") {
    state.scans.moduleVulns?.cancel();
    state.scans.moduleVulns = null;
  }
  if (state.scans.capabilities && (value !== "files" || state.scans.capabilities.id !== state.file.current?.id)) {
    state.scans.capabilities.cancel();
    if (state.scans.capabilities.id !== state.file.current?.id) state.scans.capabilities = null;
  }
  if (state.jobs.aiReview && (state.nav.panel !== value ||
      (value === "files" && state.jobs.aiReview.fileID !== state.file.current?.id))) {
    state.jobs.aiReview.cancel();
    state.jobs.aiReview = null;
  }
  state.jobs.agentsView?.dispose();
  state.jobs.agentsView = null;
  state.jobs.updateModuleToolbar = null;
  state.jobs.refreshModuleFlags = null;
  state.jobs.refreshModuleProgress = null;
  state.nav.panel = value;
  if (value === "modules") state.jobs.known = false;
  const pageScroll = value === "modules" || value === "agents";
  if (pageScroll || document.body.classList.contains("overview-page")) window.scrollTo(0, 0);
  document.body.classList.toggle("overview-page", pageScroll);
  byId("job-status").hidden = true;
  refreshJobStatus();
  const activeTab = ["files", "module"].includes(state.nav.panel) ? "modules" : state.nav.panel;
  for (const name of ["modules", "agents", "findings"]) {
    const id = name + "-tab";
    if (activeTab === name) byId(id).setAttribute("aria-current", "page");
    else byId(id).removeAttribute("aria-current");
  }
  setWarning("");
}

function recordRoute(route, index) {
  // If navigation discarded a draft, finish recording the destination
  // before applying a deferred update from another tab.
  if (state.session.pendingSync && !state.file.draft) queueMicrotask(flushPendingSync);
  const path = routePath(route);
  if (index === undefined) {
    if (state.nav.displayedEntry?.path === path) return;
    index = (state.nav.displayedEntry?.index ?? -1) + 1;
    window.history.pushState({reviewIndex: index}, "", access.project + path);
  } else {
    window.history.replaceState({reviewIndex: index}, "", access.project + path);
  }
  // An anchored entry restores its target after the asynchronous file render.
  window.history.scrollRestoration = route.note || route.line ? "manual" : "auto";
  state.nav.browserEntry = state.nav.displayedEntry = {path, index};
}

function openRoute(route, index) {
  if (!state.session.review) return;
  if (route?.panel === "modules") return showModules(index);
  if (route?.panel === "agents") return showAgents(route.run, index);
  if (route?.panel === "files") return showFiles(index);
  if (route?.panel === "module") {
    const members = state.session.treeFiles.filter(f => f.module === route.path);
    if (members.length) {
      if (!members.some(matchesScope)) state.nav.fileScope = "all";
      const filter = byId("filter");
      const query = filter.value.trim().toLowerCase();
      if (query && !members.some(f => matchesScope(f) && f.path.toLowerCase().includes(query))) filter.value = "";
      return showModule(route.path, false, index);
    }
  }
  if (route?.panel === "file") {
    const f = state.session.fileByPath.get(route.path);
    if (f) {
      const destination = {...route, view: f.status === "=" || route.view === "full" ? "full" : "diff"};
      if (state.nav.panel === "files" && state.file.current === f && state.file.detail) {
        setFileView(destination, index);
        setWarning(state.file.detail.warning);
        showFileTarget(destination);
        return;
      }
      return openFile(f, undefined, false, index, destination);
    }
  }
  return showFindings(index, route?.panel === "findings" ? "" : "This link does not match a page in this review.", route?.panel === "findings" ? route : undefined);
}

async function followHistory() {
  if (!state.nav.displayedEntry) return; // Startup will read the current URL after the catalog arrives.
  const history = window.history;
  const path = currentRoutePath();
  let index = history.state?.reviewIndex;
  if (index === undefined) {
    // A browser history entry can predate our navigation state.
    index = state.nav.browserEntry.index + 1;
    history.replaceState({reviewIndex: index}, "");
  }
  if (index === state.nav.browserEntry.index && path === state.nav.browserEntry.path) return;
  state.nav.browserEntry = {index, path};
  if (state.nav.checkingHistory) return;
  state.nav.checkingHistory = true;
  try {
    while (state.nav.browserEntry.index !== state.nav.displayedEntry.index || state.nav.browserEntry.path !== state.nav.displayedEntry.path) {
      const entry = state.nav.browserEntry;
      const route = parseRoute(entry.path);
      if (!await canLeave()) {
        if (state.nav.browserEntry.index !== state.nav.displayedEntry.index) history.go(state.nav.displayedEntry.index - state.nav.browserEntry.index);
        return;
      }
      // Recheck the destination if Back or Forward was used again during a dialog.
      if (entry === state.nav.browserEntry) {
        openRoute(route, entry.index);
        return;
      }
    }
  } finally {
    state.nav.checkingHistory = false;
  }
}

async function refreshJobStatus() {
  if (!state.session.review) return;
  const request = ++state.jobs.request;
  clearTimeout(state.jobs.timer);
  const {panel} = state.nav;
  const showBanner = panel === "files" || panel === "module";
  const module = panel === "module" ? state.scans.moduleName : panel === "files" ? state.file.current?.module : "";
  try {
    const data = await api("ai-job" + (panel === "modules" ? "?coverage=1" : module ? "?" + new URLSearchParams({module}) : ""));
    if (request !== state.jobs.request || !state.session.review) return;
    const job = data.latest;
    const previous = state.jobs.last;
    state.jobs.last = job;
    state.jobs.known = true;
    if (state.nav.panel === "modules" && !activeJob(job)) {
      state.jobs.analyzedModules = new Set(Object.keys(data.analyzedModules || {}));
      state.jobs.coverageError = data.coverageError || "";
    }
    state.jobs.updateModuleToolbar?.();
    byId("agents-state").hidden = !activeJob(job);
    await state.jobs.agentsView?.update(data);
    if (request !== state.jobs.request) return;
    state.jobs.aiReview?.updateProvider?.();
    if (job?.added && (previous?.id !== job.id || previous.added !== job.added)) {
      if (state.nav.panel === "findings") state.notes.findingsPanel?.loadNotes();
      else {
        fetchNotes(true);
        if (state.nav.panel === "files" && state.file.detail && state.jobs.aiReview?.jobID !== job.id && data.module?.id === job.id) {
          refreshBackgroundFileNotes(state.file.current, state.file.detail);
        }
      }
    }
    const here = data.module;
    const moduleAction = state.nav.panel === "module" && byId("module-review");
    if (moduleAction) {
      const included = activeJob(job) && here?.id === job.id;
      moduleAction.textContent = included ? "View review status" : moduleAction.dataset.label;
      moduleAction.disabled = activeJob(job) && !included;
      moduleAction.title = moduleAction.disabled ? "Another review is running" : "";
    }
    const current = activeJob(job) ? job : module ? here : job;
    const banner = byId("job-status");
    const {aiReview} = state.jobs;
    banner.hidden = !showBanner || !current?.id || (aiReview?.jobID === current.id && aiReview.isRunning() && !aiReview.section.hidden);
    if (!banner.hidden) {
      const scope = current === here ? module : current.scope === "all" ? "All changes" : current.target || "Selected modules";
      const states = {running: "Reviewing", canceling: "Canceling review", queued: "Queued", complete: "Review complete", failed: "Review failed", canceled: "Review canceled", finished: "Review finished", interrupted: "Review interrupted", "not started": "Not started"};
      const progress = current.reviewed + " of " + current.total + " files reviewed";
      let text = states[current.state] + " · " + scope + " · " + progress + " · " + current.added + (current.added === 1 ? " new note" : " new notes");
      if (current.state === "running" && current.batches) {
        text += " · Batch " + current.batches;
      }
      if (current.skipped) text += " · " + current.skipped + " skipped";
      if (activeJob(current) && ["all", "modules"].includes(current.scope) && here?.id === current.id) {
        text += " · This module " + here.reviewed + " of " + here.total + " (" + here.state + ")";
      }
      if (current.state === "failed") text += " · " + current.error;
      if (byId("job-message").textContent !== text) byId("job-message").textContent = text;
      const notes = byId("job-notes");
      notes.hidden = !current.added;
      notes.onclick = () => openRoute({panel: "findings", resetFilters: true});
      const stop = byId("cancel-job");
      stop.hidden = !activeJob(current);
      stop.disabled = current.state === "canceling";
      stop.textContent = current.scope === "file" ? "Cancel review" : "View in Agents";
      stop.onclick = () => current.scope === "file" ? cancelReviewJob(current.id) : showAgents(current.id);
    }
  } catch (error) {
    if (request === state.jobs.request && state.jobs.agentsView) state.jobs.agentsView.statusError(error);
    else if (request === state.jobs.request && showBanner && activeJob(state.jobs.last)) {
      byId("job-status").hidden = false;
      byId("job-message").textContent = "Reconnecting to review status…";
    }
  } finally {
    if (request === state.jobs.request && state.session.review && !document.hidden) {
      state.jobs.timer = setTimeout(refreshJobStatus, activeJob(state.jobs.last) ? 1000 : 10000);
    }
  }
}

async function cancelReviewJob(id, module) {
  if (!id) return;
  try {
    await api("ai-job/cancel", {method: "POST", headers: {"Content-Type": "application/json"}, body: JSON.stringify({id, module})});
  } catch (error) { setWarning(error.message); }
  await refreshJobStatus();
}

function scheduleStaleCheck() {
  clearTimeout(state.stale.timer);
  if (!state.session.review || state.session.review.target || document.hidden || state.session.updating) return;
  state.stale.timer = setTimeout(() => checkStale(true), STALE_POLL_MS);
}

async function checkStale(force = false) {
  clearTimeout(state.stale.timer);
  if (!state.session.review || state.session.review.target || document.hidden || state.session.updating) return;
  const now = Date.now();
  if (!force && now - state.stale.lastCheck < STALE_FOCUS_THROTTLE_MS) {
    scheduleStaleCheck();
    return;
  }
  state.stale.lastCheck = now;
  const epoch = state.session.epoch;
  const request = ++state.stale.request;
  try {
    const data = await api("stale", {signal: state.session.controller.signal});
    if (epoch !== state.session.epoch || request !== state.stale.request || !state.session.review || state.session.review.target) return;
    renderStale(data.files);
  } catch {
    // Keep the current indicator and retry on the next focus or poll.
  } finally {
    if (epoch === state.session.epoch && request === state.stale.request && state.session.review && !state.session.review.target && !document.hidden && !state.session.updating) {
      scheduleStaleCheck();
    }
  }
}

function resetSessionState(sameComparison) {
  const exportDialog = byId("export-dialog");
  if (exportDialog.open) exportDialog.close();
  state.session.epoch++;
  state.session.controller.abort();
  state.session.controller = new AbortController();
  state.nav.loadNumber++;
  state.notes.request++;
  state.jobs.request++;
  state.stale.request++;
  clearTimeout(state.jobs.timer);
  clearTimeout(state.stale.timer);
  clearTimeout(state.file.noticeTimer);
  disconnectFileObservers();
  state.scans.capabilities?.cancel();
  state.scans.capabilities = null;
  state.scans.moduleScan?.cancel();
  state.scans.moduleScan = null;
  state.scans.moduleVulns?.cancel();
  state.scans.moduleVulns = null;
  state.scans.moduleName = undefined;
  state.scans.vulnerabilities?.cancel();
  state.scans.vulnerabilities = null;
  state.scans.vulnerabilityReport = undefined;
  state.scans.vulnerabilityCount = undefined;
  state.scans.errors.clear();
  state.scans.chains.clear();
  if (!sameComparison) state.scans.collapsedCapFiles.clear();
  state.jobs.aiReview?.cancel();
  state.jobs.aiReview = null;
  state.jobs.agentsView?.dispose();
  state.jobs.agentsView = null;
  state.notes.findingsPanel = null;
  state.jobs.updateModuleToolbar = null;
  state.jobs.refreshModuleProgress = null;
  state.jobs.refreshModuleFlags = null;
  state.file.current = null;
  state.file.detail = null;
  state.file.draft = null;
  state.file.pendingNotes.clear();
  state.notes.openCount = undefined;
  state.jobs.redFlagsByModule = new Map();
  state.modules.catalog = state.modules.lineRequest = undefined;
  if (!sameComparison) {
    state.stale.lastCheck = 0;
    renderStale([]);
    state.session.review = null;
    state.nav.displayedEntry = null;
    state.session.treeFiles = [];
    state.session.fileByPath = new Map();
    state.nav.scopeModules.clear();
    state.nav.listedFiles.length = 0;
    state.modules.lineCounts = state.modules.selected = undefined;
    const tree = byId("tree");
    tree.replaceChildren();
    delete tree.dataset.scope;
    view.replaceChildren(element("p", "empty", "Reloading review…"));
    view.setAttribute("aria-busy", "true");
    const master = byId("review-scope");
    master.disabled = true;
    master.checked = false;
    master.indeterminate = false;
    byId("review-progress").textContent = "";
    byId("review-bar").hidden = true;
    byId("changed-count").textContent = "";
    byId("all-count").textContent = "";
    byId("agents-state").hidden = true;
    checklistError("");
    updateFindingsCount();
  }
  state.modules.pathRequests.clear();
  state.jobs.analyzedModules = new Set();
  state.jobs.coverageError = "";
  state.jobs.last = undefined;
  state.jobs.known = false;
  byId("job-status").hidden = true;
  const targetWarning = byId("target-warning");
  if (targetWarning) {
    targetWarning.textContent = "";
    targetWarning.hidden = true;
  }
}

function recordPendingSync(rev, comp) {
  if (!state.session.pendingSync || Number(rev) >= Number(state.session.pendingSync.rev)) {
    state.session.pendingSync = {rev, comp};
  }
}

function flushPendingSync() {
  if (!state.session.pendingSync || dirtyDraft() || state.session.updating) return false;
  const next = state.session.pendingSync;
  state.session.pendingSync = null;
  if (state.session.revision && Number(next.rev) <= Number(state.session.revision)) return false;
  syncReloadedReview(next.rev, next.comp);
  return true;
}

async function syncReloadedReview(rev, comp = "") {
  if (dirtyDraft() || state.file.draft?.saving) {
    const hadPending = Boolean(state.session.pendingSync);
    const compChanged = Boolean(state.session.comparison && comp && comp !== state.session.comparison);
    recordPendingSync(rev, comp);
    if (!hadPending || compChanged) {
      setWarning(compChanged
        ? "Another tab reloaded the comparison. Save to sync if this file is unchanged, or copy your draft before canceling."
        : "The review was updated in another tab. Finish or cancel your draft to sync.");
    }
    return;
  }
  if (state.session.updating) {
    recordPendingSync(rev, comp);
    return;
  }
  state.session.pendingSync = null;
  const sameComparison = Boolean(state.session.comparison && comp && comp === state.session.comparison);
  await updateReview(() => init(true, {sameComparison}));
}

async function reloadReview() {
  if (state.session.updating || (state.session.review && !await canLeave())) return;
  await updateReview(async () => {
    await api("reload", {method: "POST"});
    state.session.pendingSync = null;
    await init(true);
  });
}

async function switchAnalysisTarget(nextTarget) {
  const select = byId("target-select");
  if (!state.session.review || !nextTarget || nextTarget === state.session.review.analysisTarget) return;
  if (state.session.updating || !await canLeave()) {
    if (select) select.value = state.session.review.analysisTarget || "";
    return;
  }
  await updateReview(async () => {
    const result = await api("target", {
      method: "POST",
      headers: {"Content-Type": "application/json"},
      body: JSON.stringify({target: nextTarget})
    });
    state.session.pendingSync = null;
    const nextComparison = result.comparison != null ? String(result.comparison) : "";
    const sameComparison = Boolean(state.session.comparison && nextComparison && nextComparison === state.session.comparison);
    if (!await init(true, {sameComparison})) return;
    const warning = byId("target-warning");
    warning.textContent = result.warning || "";
    warning.hidden = !result.warning;
  });
}

// Keep the controls and note editor in sync for the entire update, including
// the time spent loading the current file after the server changes targets.
async function updateReview(update) {
  if (state.session.updating) return;
  state.session.updating = true;
  const control = byId("reload-button");
  const staleReload = byId("stale-reload");
  const scannerReload = byId("scanner-reload");
  const select = byId("target-select");
  control.disabled = select.disabled = true;
  if (staleReload) staleReload.disabled = true;
  if (scannerReload) scannerReload.disabled = true;
  control.setAttribute("aria-busy", "true");
  try {
    // Marks and bulk confirmations refer to file IDs in the current catalog.
    if (byId("review-scope-dialog").open) byId("cancel-review-scope").click();
    if (byId("cli-review-dialog")?.open) byId("cancel-cli-review").click();
    if (state.file.pendingMarks.size || state.file.pendingNotes.size) {
      await Promise.allSettled([...state.file.pendingMarks, ...state.file.pendingNotes.values()]);
    }
    await update();
  } catch (error) {
    setWarning(error.message);
  } finally {
    state.session.updating = false;
    select.value = state.session.review?.analysisTarget || "";
    control.disabled = false;
    if (staleReload) staleReload.disabled = false;
    if (scannerReload) scannerReload.disabled = false;
    const currentScannerReload = byId("scanner-reload");
    if (currentScannerReload) currentScannerReload.disabled = false;
    select.disabled = !state.session.review;
    control.removeAttribute("aria-busy");
    if (!flushPendingSync() && state.session.review && !state.session.review.target && !document.hidden) {
      checkStale(true);
    }
  }
}

function rememberReviewPosition() {
  const path = currentRoutePath();
  const top = window.scrollY, left = window.scrollX;
  const filter = byId("filter").value;
  const positions = ["#main", "#sidebar", "#tree", ".codebox", ".module-scroll"].map(selector => {
    const node = document.querySelector(selector);
    return [selector, node?.scrollTop, node?.scrollLeft];
  });
  return () => {
    if (path !== currentRoutePath()) return;
    if (byId("filter").value !== filter) {
      byId("filter").value = filter;
      renderTree();
    }
    for (const [selector, y, x] of positions) {
      const node = document.querySelector(selector);
      if (node && y != null) node.scrollTop = y;
      if (node && x != null) node.scrollLeft = x;
    }
    window.scrollTo(left, top);
  };
}

function showBuildDetails(build) {
  if (!build) return;
  byId("build-version").textContent = "vendorseal " + build.version;
  byId("build-go-version").textContent = build.goVersion;
  byId("build-platform").textContent = build.platform;
  byId("build-revision-row").hidden = !build.revision && !build.modified;
  byId("build-revision").textContent = (build.revision || "Unknown") + (build.modified ? " · modified" : "");
  byId("build-details").hidden = false;
}

async function init(reloading = false, {sameComparison = false} = {}) {
  try {
    if (!access?.token || !currentRoutePath()) {
      problem(new Error("Open the launch link printed by vendorseal, then reload this tab."));
      return false;
    }
    const prevComparison = state.session.comparison;
    const restore = sameComparison && rememberReviewPosition();
    if (reloading) resetSessionState(sameComparison);
    for (const name of ["modules", "agents", "findings"]) byId(name + "-tab").setAttribute("href", routeURL({panel: name}));
    const epoch = state.session.epoch;
    const response = await apiResponse("review");
    const data = await response.json();
    if (epoch !== state.session.epoch) return false;
    // Only acknowledge the revision when installing its catalog. An interrupted
    // body must leave the previous revision in place so the next poll retries.
    const revision = response.headers?.get?.("X-Vendorseal-Revision");
    const comparison = response.headers?.get?.("X-Vendorseal-Comparison");
    if (revision && Number(revision) < Number(state.session.revision)) return false;
    const comparisonChanged = Boolean(sameComparison && prevComparison && comparison && comparison !== prevComparison);
    if (comparisonChanged) {
      state.scans.collapsedCapFiles.clear();
      state.modules.lineCounts = state.modules.selected = undefined;
      state.stale.request++;
      clearTimeout(state.stale.timer);
      state.stale.lastCheck = 0;
      renderStale([]);
    }
    const activeEpoch = state.session.epoch;
    state.session.review = data;
    if (revision) state.session.revision = revision;
    if (comparison) state.session.comparison = comparison;
    showBuildDetails(data.build);
    // Keep generated manifests addressable by ID for saved findings.
    state.session.treeFiles = data.files.filter(f => !f.generatedManifest);
    state.modules.catalog = undefined;
    // Startup can be retried after rendering the tree. Rebind its controls to the new catalog.
    delete byId("tree").dataset.scope;
    checklistError(data.checklistError || "");
    state.session.fileByPath = new Map(data.files.map(f => [f.path, f]));
    document.title = data.project + " · vendorseal";
    const project = byId("project");
    const [host, ...parts] = data.project.split("/");
    project.textContent = host;
    for (const part of parts) project.append("/", element("wbr"), part);
    renderComparison();
    byId("all-count").textContent = state.session.treeFiles.length;
    const changed = state.session.treeFiles.filter(f => f.status !== "=").length;
    byId("changed-count").textContent = changed;
    const first = state.session.treeFiles.find(matchesScope);
    if (!state.nav.expanded.size && first) state.nav.expanded.add(first.module);
    const opening = openRoute(parseRoute(currentRoutePath()), state.nav.displayedEntry?.index ?? window.history.state?.reviewIndex ?? 0);
    if (state.nav.panel !== "findings") fetchNotes(true);
    if (data.vulnerabilities && state.nav.panel !== "findings" && state.nav.panel !== "module") {
      api("vulnerabilities", {signal: state.session.controller.signal}).then(vulnData => {
        if (activeEpoch === state.session.epoch && !state.scans.vulnerabilityReport) {
          state.scans.vulnerabilityReport = vulnData;
          state.scans.vulnerabilityCount = vulnData.findings.length;
          updateFindingsCount();
        }
      }).catch(() => {});
    }
    await opening;
    if (restore && !comparisonChanged && activeEpoch === state.session.epoch) restore();
    if (activeEpoch === state.session.epoch) {
      if (state.session.review.target) renderStale([]);
      else if (!state.session.updating) checkStale(true);
    }
    return true;
  } catch (error) {
    const retry = reloading ? () => updateReview(() => init(true)) : () => init();
    problem(error, error.cause?.status === 401 ? () => window.location.reload() : retry);
    return false;
  }
}

Object.assign(actions, {
  canLeave,
  cancelReviewJob,
  fetchNotes,
  flushPendingSync,
  init,
  openFile,
  openOutsideNote,
  openRoute,
  recordPendingSync,
  recordRoute,
  refreshJobStatus,
  reloadReview,
  selectPanel,
  setWarning,
  showAgents,
  showModule,
  syncReloadedReview,
  updateFindingsCount,
  updateReview
});

window.addEventListener("popstate", followHistory);
document.addEventListener("selectionchange", () => state.file.sourceWindow?.selectionChanged());

byId("changed").addEventListener("click", () => changeScope("changed"));
byId("all").addEventListener("click", () => changeScope("all"));
byId("filter").addEventListener("input", renderTree);
byId("review-scope").addEventListener("change", event => setScopeReviewed(event.currentTarget));
if (!CSS.supports("field-sizing", "content")) window.addEventListener("resize", fitComment);
byId("tree-toggle").addEventListener("click", e => mobileTree(e.currentTarget.getAttribute("aria-expanded") !== "true"));
onLinkClick(byId("skip-to-review"), () => byId("main").focus());
onLinkClick(byId("modules-tab"), () => { if (state.nav.panel !== "modules") showModules(); });
onLinkClick(byId("agents-tab"), () => { if (state.nav.panel !== "agents") showAgents(); });
onLinkClick(byId("findings-tab"), () => { if (state.nav.panel !== "findings" || state.nav.displayedEntry?.path !== "/findings") showFindings(); });

const helpButton = byId("help-button");
const shortcuts = byId("keyboard-shortcuts");
function showShortcuts(opener) {
  // The dialog returns focus to this element when it closes.
  (opener && opener !== document.body ? opener : helpButton).focus({preventScroll: true});
  shortcuts.showModal();
}
helpButton.addEventListener("click", () => showShortcuts(helpButton));
let launchCopyTimer;
shortcuts.addEventListener("close", () => {
  clearTimeout(launchCopyTimer);
  byId("copy-launch-link").textContent = "Copy launch link";
  byId("launch-link-result").replaceChildren();
});

byId("copy-launch-link").addEventListener("click", async event => {
  const trigger = event.currentTarget, result = byId("launch-link-result");
  if (trigger.getAttribute("aria-disabled") === "true") return;
  clearTimeout(launchCopyTimer);
  trigger.textContent = "Copy launch link";
  trigger.setAttribute("aria-disabled", "true");
  result.replaceChildren();
  try {
    const {path} = await api("launch-link", {method: "POST"});
    if (!shortcuts.open) return;
    const url = window.location.origin + path;
    try {
      await navigator.clipboard.writeText(url);
      if (shortcuts.open) {
        trigger.textContent = "Copied";
        launchCopyTimer = setTimeout(() => { trigger.textContent = "Copy launch link"; }, 2000);
      }
    } catch {
      if (!shortcuts.open) return;
      const link = element("input");
      link.readOnly = true;
      link.value = url;
      link.setAttribute("aria-label", "Launch link");
      result.replaceChildren("Copy the selected link manually. Keep it private. ", link);
      link.focus();
      link.select();
    }
  } catch (error) {
    if (shortcuts.open) result.textContent = error.message;
  } finally { trigger.removeAttribute("aria-disabled"); }
});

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
  if (e.defaultPrevented || e.isComposing || e.ctrlKey || e.altKey || e.metaKey || e.target.isContentEditable) return;
  if (shortcuts.open) {
    if (e.key === "?" && !e.repeat) {
      e.preventDefault();
      shortcuts.close();
    }
    return;
  }
  if (document.querySelector("dialog[open]")) return;
  if (e.target === byId("filter")) {
    if (e.key === "ArrowDown" && !e.shiftKey) moveTreeFocus(e);
    if (e.key === "Escape") {
      e.preventDefault();
      if (e.target.value) {
        e.target.value = "";
        renderTree();
      } else {
        byId("main").focus({preventScroll: true});
        mobileTree(false);
      }
    }
    return;
  }
  if (e.target.closest?.("input,textarea,select,.model-menu,.import-popover") && !e.target.classList?.contains("review-check")) return;
  if (e.key === "?") {
    e.preventDefault();
    if (!e.repeat) showShortcuts(document.activeElement);
  } else if (e.key === "/") {
    e.preventDefault();
    if (window.matchMedia("(max-width: 750px)").matches) mobileTree(true);
    byId("filter").focus();
  } else if (e.key === "t") {
    e.preventDefault();
    focusCurrentTreeRow();
  } else if (!e.shiftKey && (e.key === "ArrowUp" || e.key === "ArrowDown") &&
      (e.target.closest?.("#sidebar, #tree, .mast") ||
        ((e.target === document.body || e.target === document.documentElement) && !window.matchMedia("(max-width: 750px)").matches))) {
    moveTreeFocus(e);
  } else if (!e.shiftKey && (e.key === "ArrowLeft" || e.key === "ArrowRight") && e.target.matches?.("#tree summary, #tree .file-row")) {
    moveAcrossTree(e);
  } else if (!e.shiftKey && e.key === "ArrowLeft" && e.target === byId("main")) {
    e.preventDefault();
    focusCurrentTreeRow();
  } else if (state.nav.panel === "files" && state.file.detail && !state.file.current.generatedManifest && !e.repeat &&
      !e.target.closest?.('.editor, [role="menu"]') &&
      (!e.target.closest?.("#sidebar, #tree") || e.target.matches?.("#tree summary, #tree .file-row"))) {
    const fromTree = Boolean(e.target.closest?.("#tree"));
    switch (e.key) {
    case "[": stepFile(-1, "", fromTree); break;
    case "]": stepFile(1, "", fromTree); break;
    case "u": nextUnreviewed(fromTree); break;
    case "r":
      if (fromTree && e.target !== byId("file-" + state.file.current.id)) return;
      setReviewed(state.file.current, !state.file.current.reviewed);
      break;
    case "f": changeFileView(state.nav.mode === "diff" ? "source" : "diff", fromTree); break;
    default: return;
    }
    e.preventDefault();
  }
});

window.addEventListener("beforeunload", e => {
  if (dirtyDraft()) {
    e.preventDefault();
    e.returnValue = "";
  }
});

window.addEventListener("pagehide", () => {
  clearTimeout(state.stale.timer);
  state.jobs.aiReview?.cancel();
});

document.addEventListener("visibilitychange", () => {
  if (document.hidden) {
    clearTimeout(state.stale.timer);
    return;
  }
  if (state.session.review) {
    fetchNotes(true);
    refreshJobStatus();
    checkStale(true);
  }
});

window.addEventListener("focus", () => {
  if (state.session.review && !document.hidden) checkStale(false);
});

byId("reload-button")?.addEventListener("click", reloadReview);
byId("stale-reload")?.addEventListener("click", reloadReview);
byId("stale-dismiss")?.addEventListener("click", () => {
  state.stale.dismissedKey = state.stale.key;
  const banner = byId("stale-banner");
  if (banner) banner.hidden = true;
  byId("main")?.focus({preventScroll: true});
});
byId("target-select")?.addEventListener("change", e => switchAnalysisTarget(e.target.value));

const mast = document.querySelector(".mast");
if (mast) {
  function measureMast() {
    if (mast.offsetHeight) document.body.style.setProperty("--mast-height", mast.offsetHeight + "px");
  }
  new ResizeObserver(measureMast).observe(mast, {box: "border-box"});
  measureMast();
}

renderStale([]);
init();

export {exportReport, fetchNotes, modelShortlist, otherDiffNotes, refreshJobStatus, reviewSelection, showModule};
