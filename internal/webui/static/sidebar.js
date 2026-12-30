import {api} from "./api.js";
import {byId, commitCode, confirmDialog, element, fileLink, numberOf, plainClick, shortCommit, statuses} from "./dom.js";
import {actions, routeURL, state} from "./state.js";

export function mobileTree(open) {
  const returnFocus = !open && byId("file-browser").contains(document.activeElement) &&
    window.matchMedia("(max-width: 750px)").matches;
  byId("sidebar").classList.toggle("expanded", open);
  byId("tree-toggle").setAttribute("aria-expanded", open);
  byId("tree-toggle").textContent = open ? "Hide files" : "Show files";
  if (returnFocus) byId("tree-toggle").focus({preventScroll: true});
}

export function matchesScope(f) {
  return state.nav.fileScope === "all" || f.status !== "=";
}

function syncReviewMaster(input, total, reviewed, stale, pending) {
  input.disabled = Boolean(state.session.review?.checklistError) || pending || total === stale;
  input.checked = reviewed > 0 && reviewed === total - stale;
  input.indeterminate = reviewed > 0 && !input.checked;
}

export function updateReviewProgress() {
  const {review} = state.session;
  if (!review) return;
  let total = 0, reviewed = 0, stale = 0, pending = false;
  for (const [name, files] of state.nav.scopeModules) {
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
    (state.nav.fileScope === "changed" ? " changed " : " ") + noun + " reviewed";
  const bar = byId("review-bar");
  bar.hidden = progress.hidden || total === 0;
  if (!bar.hidden) {
    bar.max = total;
    bar.value = reviewed;
  }
  state.jobs.refreshModuleProgress?.();
}

export function checklistError(message) {
  const error = byId("review-error");
  error.textContent = message;
  error.hidden = !message;
}

function reviewBlockedReason(f) {
  return state.session.review.checklistError || (f.reviewStale ? "File changed on disk. Reload the review." : "");
}

function setReviewCheckbox(input, f) {
  input.checked = Boolean(f.reviewPending ?? f.reviewed);
  const reason = reviewBlockedReason(f);
  input.disabled = Boolean(reason);
  if (f.reviewPending !== undefined) input.setAttribute("aria-disabled", "true");
  else input.removeAttribute("aria-disabled");
  if (reason) input.title = reason;
  const label = input.closest?.("label");
  if (label?.classList.contains("review-current")) label.title = reason || "Toggle Reviewed (r)";
  else if (label && reason) label.title = reason;
}

function reviewDescription(f) {
  if (f.reviewStale || state.session.review.checklistError) return "Review status unavailable";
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
  if (current && state.file.current?.id === f.id) setReviewCheckbox(current, f);
}

export function staleReview(f) {
  f.reviewStale = true;
  f.reviewed = false;
  delete f.reviewPending;
  syncReviewCheckboxes(f);
  updateReviewProgress();
}

function saveReviewMarks(body) {
  const write = api("reviewed", {
    method: "POST", headers: {"Content-Type": "application/json"}, body: JSON.stringify(body)
  }).finally(() => state.file.pendingMarks.delete(write));
  state.file.pendingMarks.add(write);
  return write;
}

export async function setReviewed(f, value) {
  if (state.session.updating) {
    syncReviewCheckboxes(f);
    if (state.file.current === f) showFileNotice("Review updating. Try again in a moment.");
    return;
  }
  const reason = reviewBlockedReason(f);
  if (reason) {
    if (state.file.current === f) showFileNotice(reason);
    return;
  }
  if (f.reviewPending !== undefined) return;
  if (state.file.current === f) showFileNotice("");
  f.reviewPending = value;
  updateReviewProgress();
  syncReviewCheckboxes(f);
  checklistError("");
  try {
    const saved = await saveReviewMarks({file: f.id, reviewed: value});
    if (!f.reviewStale) f.reviewed = saved.reviewed;
  } catch (error) {
    if (error.cause?.status === 409) staleReview(f);
    checklistError("Could not save review progress for " + f.path + ". " + error.message);
    if (state.file.current === f) showFileNotice(reviewBlockedReason(f) || "Could not save review progress. " + error.message);
  } finally {
    delete f.reviewPending;
    syncReviewCheckboxes(f);
    updateReviewProgress();
  }
}

export async function setScopeReviewed(master, module) {
  if (state.session.updating) {
    updateReviewProgress();
    return;
  }
  if (master.disabled) return;
  const value = master.checked;
  const files = module === undefined ? state.session.treeFiles.filter(matchesScope) : state.nav.scopeModules.get(module);
  const targets = files.filter(f => !f.reviewStale && Boolean(f.reviewed) !== value);
  if (!targets.length) return;
  if (module === undefined) {
    updateReviewProgress(); // Keep showing the saved state until confirmed.
    const query = byId("filter").value.trim().toLowerCase();
    const hidden = targets.filter(f => !f.path.toLowerCase().includes(query)).length;
    const changed = state.nav.fileScope === "changed";
    byId("review-scope-title").textContent = "Mark " + numberOf(targets.length, changed ? "changed file" : "file") +
      " as " + (value ? "reviewed?" : "unreviewed?");
    byId("review-scope-description").textContent = (changed ? "Applies to changed files" : "Applies to all files") +
      " in this comparison." + (hidden ? " Includes " + numberOf(hidden, "file") + " hidden by the search." : "");
    byId("confirm-review-scope").textContent = value ? "Mark reviewed" : "Clear marks";
    if (!await confirmDialog("review-scope-dialog", "cancel-review-scope", "confirm-review-scope")) return;
    if (state.session.updating) return;
  }
  for (const f of targets) {
    f.reviewPending = value;
    syncReviewCheckboxes(f);
  }
  updateReviewProgress();
  checklistError("");
  try {
    const result = await saveReviewMarks({files: targets.map(f => f.id), reviewed: value});
    for (const id of result.saved || []) {
      const f = state.session.review.files[id];
      if (!f.reviewStale) f.reviewed = value;
    }
    for (const id of result.stale || []) {
      state.session.review.files[id].reviewStale = true;
      state.session.review.files[id].reviewed = false;
    }
    const warning = result.stale?.length ? "Some files changed on disk. Reload the review to update their marks." : "";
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

export function reviewCheckbox(f, current = false) {
  const label = element("label", current ? "review-current" : "review-target");
  const input = element("input", "review-check");
  input.type = "checkbox";
  input.id = current ? "review-current" : "review-file-" + f.id;
  // Avoid moving focus while a save is pending.
  input.addEventListener("click", event => {
    if (f.reviewPending !== undefined) event.preventDefault();
  });
  input.addEventListener("change", () => setReviewed(f, input.checked));
  label.append(input);
  if (current) {
    input.setAttribute("aria-keyshortcuts", "r");
    label.append("Reviewed");
  } else {
    input.tabIndex = -1; // The filename handles both Enter and Space.
    input.setAttribute("aria-label", "Reviewed: " + f.path);
  }
  setReviewCheckbox(input, f);
  return label;
}

export function renderTree() {
  const tree = byId("tree");
  const {fileScope, panel, expanded, populateTreeGroup, scopeModules, listedFiles} = state.nav;
  const {review, treeFiles} = state.session;
  const file = state.file.current;
  byId("changed").setAttribute("aria-pressed", fileScope === "changed");
  byId("all").setAttribute("aria-pressed", fileScope === "all");
  if (!review) return;
  const query = byId("filter").value.trim().toLowerCase();
  if (tree.dataset.scope === fileScope && tree.dataset.query === query) {
    tree.querySelector('[aria-current="true"]')?.removeAttribute("aria-current");
    if (panel === "module") {
      byId("module-" + state.scans.moduleName)?.querySelector("summary").setAttribute("aria-current", "true");
    } else if (panel === "files" && file) {
      const group = byId("module-" + file.module);
      if (group) {
        populateTreeGroup.get(group)?.();
        group.open = true;
      }
      byId("file-" + file.id)?.setAttribute("aria-current", "true");
    }
    return;
  }
  tree.dataset.scope = fileScope;
  tree.dataset.query = query;
  tree.replaceChildren();
  scopeModules.clear();
  listedFiles.length = 0;
  for (const f of treeFiles) {
    if (!matchesScope(f)) continue;
    if (!scopeModules.has(f.module)) scopeModules.set(f.module, []);
    scopeModules.get(f.module).push(f);
  }
  for (const [name, scopedFiles] of scopeModules) {
    const files = query ? scopedFiles.filter(f => f.path.toLowerCase().includes(query)) : scopedFiles;
    if (!files.length) continue;
    for (const f of files) listedFiles.push(f);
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
    if (panel === "module" && state.scans.moduleName === name) heading.setAttribute("aria-current", "true");
    // A second arrow key can arrive before the browser delivers the toggle event.
    heading.addEventListener("keydown", event => {
      if (event.key === "ArrowRight" && !group.open) populate();
      if (event.key === " " && !event.shiftKey && !event.ctrlKey && !event.altKey && !event.metaKey &&
          !event.isComposing && !event.defaultPrevented) {
        event.preventDefault();
        if (!event.repeat) {
          if (!group.open) populate();
          group.open = !group.open;
        }
      }
    });
    heading.addEventListener("keyup", event => {
      if (event.key === " ") event.preventDefault();
    });
    heading.addEventListener("click", event => {
      if (!plainClick(event)) return;
      // Make the first file reachable before the deferred details toggle event.
      if (!group.open) populate();
      if (arrow.contains(event.target)) return; // Let the native disclosure toggle.
      if (state.nav.panel === "module" && state.scans.moduleName === name) {
        // A link inside a summary has its own native action. Treat an ordinary
        // click on the current module name the same as clicking the disclosure.
        if (link.contains(event.target)) {
          event.preventDefault();
          group.open = !group.open;
        }
        return;
      }
      event.preventDefault();
      actions.showModule(name, event.detail === 0);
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
        const fileLabel = f.path.startsWith(name + "/") ? f.path.slice(name.length + 1) : f.path;
        row.title = f.path + " (" + statuses[f.status][0] + ")";
        row.setAttribute("aria-label", row.title);
        row.setAttribute("aria-current", state.nav.panel === "files" && state.file.current?.id === f.id);
        row.append(element("span", "path", fileLabel));
        if (f.status !== "=") row.append(element("span", "flag " + statuses[f.status][1], f.status));
        const entry = element("div", "file-entry");
        entry.append(reviewCheckbox(f), row);
        list.append(entry);
      }
      group.append(list);
    }
    populateTreeGroup.set(group, populate);
    if (group.open || file?.module === name) populate();
    group.addEventListener("toggle", () => {
      if (!group.isConnected) return;
      if (group.open && group.children.length === 1) {
        populate();
        if (state.nav.panel === "files" && state.file.current?.module === name) revealCurrentFile();
      }
      if (!query) {
        if (group.open) expanded.add(name);
        else expanded.delete(name);
      }
    });
    container.append(label, group);
    tree.append(container);
  }
  updateReviewProgress();
  updateFilePager();
  if (!tree.childElementCount) {
    tree.append(element("p", "tree-empty", query ? "No matching files." : "No files in this scope."));
  }
}

function focusTreeRow(row) {
  if (window.matchMedia("(max-width: 750px)").matches) mobileTree(true);
  row.focus({preventScroll: true});
  row.scrollIntoView({block: "nearest", inline: "nearest"});
}

export function revealCurrentFile() {
  if (!window.matchMedia("(max-width: 750px)").matches) {
    byId("file-" + state.file.current.id)?.scrollIntoView({block: "nearest"});
  }
}

export function focusCurrentTreeRow() {
  const currentFile = state.nav.panel === "module" ? null : state.file.current;
  const group = byId("module-" + (currentFile?.module || state.scans.moduleName));
  if (group) state.nav.populateTreeGroup.get(group)?.();
  const row = currentFile && byId("file-" + currentFile.id);
  if (row) {
    row.closest("details").open = true;
    focusTreeRow(row);
    return;
  }
  focusTreeRow(group?.querySelector("summary") || byId("tree").querySelector("summary") || byId("filter"));
}

export function moveTreeFocus(event) {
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

export function moveAcrossTree(event) {
  const group = event.target.closest("details");
  const summary = group.querySelector("summary");
  event.preventDefault();
  if (event.key === "ArrowLeft") {
    if (event.target === summary) group.open = false;
    else focusTreeRow(summary);
  } else if (event.target !== summary) {
    byId("main").focus({preventScroll: true});
    mobileTree(false);
  } else if (!group.open) {
    group.open = true;
  } else {
    const first = group.querySelector(".file-row");
    if (first) focusTreeRow(first);
  }
}

export function renderComparison() {
  const {review} = state.session;
  const comparison = byId("comparison");
  const baseLabel = review.base || "HEAD";
  if (!review.target) {
    const base = commitCode(review.baseCommit, baseLabel);
    base.id = "base";
    comparison.replaceChildren("Comparing the working tree with ", base);
  } else {
    const baseShort = shortCommit(review.baseCommit);
    const targetShort = shortCommit(review.targetCommit);
    const refs = element("span", "comparison-refs");
    if (review.mergeBase) {
      refs.append(element("code", "", baseLabel), "...", element("code", "", review.target));
    } else {
      const sameShort = baseShort && targetShort && baseLabel === baseShort && review.target === targetShort;
      refs.append(
        sameShort ? commitCode(review.baseCommit, baseLabel) : element("code", "", baseLabel),
        " → ",
        sameShort ? commitCode(review.targetCommit, review.target) : element("code", "", review.target)
      );
    }
    const children = [refs];
    const showCommits = review.mergeBase
      ? Boolean(baseShort && targetShort)
      : Boolean((baseShort || targetShort) && !(baseShort && targetShort && baseLabel === baseShort && review.target === targetShort));
    if (showCommits) {
      const commits = element("span", "comparison-commits");
      if (review.mergeBase) commits.append("Merge base ");
      commits.append(
        baseShort ? commitCode(review.baseCommit) : element("code", "", baseLabel),
        " → ",
        targetShort ? commitCode(review.targetCommit) : element("code", "", review.target)
      );
      children.push(commits);
    }
    comparison.replaceChildren(...children);
  }
  comparison.hidden = false;
  renderStale(review.target ? [] : state.stale.files);
  renderAnalysisTarget();
}

const commonAnalysisTargets = [
  "linux/amd64", "linux/arm64", "darwin/arm64", "darwin/amd64", "windows/amd64", "windows/arm64"
];

function renderAnalysisTarget() {
  const {review} = state.session;
  const wrap = byId("analysis-target");
  const select = byId("target-select");
  if (!wrap || !select) return;
  const active = review.analysisTarget || "";
  const supported = review.supportedTargets || [];
  if (!active || !supported.length) {
    wrap.hidden = true;
    return;
  }
  const host = review.hostTarget || "";
  const supportedSet = new Set(supported);
  const common = [];
  const addCommon = t => {
    if (t && supportedSet.has(t) && !common.includes(t)) common.push(t);
  };
  addCommon(host);
  for (const t of commonAnalysisTargets) addCommon(t);
  addCommon(active);

  const option = t => {
    const opt = element("option", "", t === host ? t + " (host)" : t);
    opt.value = t;
    return opt;
  };
  const commonGroup = element("optgroup");
  commonGroup.label = "Common";
  for (const t of common) commonGroup.append(option(t));

  const rest = supported.filter(t => !common.includes(t));
  const groups = [commonGroup];
  if (rest.length) {
    const allGroup = element("optgroup");
    allGroup.label = "All targets";
    for (const t of rest) allGroup.append(option(t));
    groups.push(allGroup);
  }
  select.replaceChildren(...groups);
  select.value = active;
  select.title = "Go analysis platform for Capslock, govulncheck, and import paths (cgo disabled). Saved privately per project.";
  wrap.classList.toggle("overridden", Boolean(host && active !== host));
  wrap.hidden = false;
}

function formatStaleList(files) {
  if (files.length === 1) return files[0];
  if (files.length === 2) return files[0] + " and " + files[1];
  if (files.length <= 4) return files.slice(0, -1).join(", ") + ", and " + files[files.length - 1];
  const more = files.length - 3;
  return files.slice(0, 3).join(", ") + ", and " + more + (more === 1 ? " other file" : " other files");
}

export function renderStale(files = []) {
  state.stale.files = Array.isArray(files) ? files : [];
  const nextKey = state.stale.files.join("\0");
  const dirty = state.stale.files.length > 0;
  if (!dirty) {
    state.stale.dismissedKey = "";
  } else if (nextKey !== state.stale.key && state.stale.dismissedKey && nextKey !== state.stale.dismissedKey) {
    state.stale.dismissedKey = "";
  }
  state.stale.key = nextKey;

  const control = byId("reload-button");
  const dot = byId("reload-stale-dot");
  const banner = byId("stale-banner");
  const message = byId("stale-message");
  if (!dirty) {
    if (dot) dot.hidden = true;
    if (control) {
      control.classList.remove("is-stale");
      control.title = state.session.review?.target ? "Reload comparison from Git references" : "Reload comparison from disk";
      control.setAttribute("aria-label", "Reload comparison");
    }
    if (banner) banner.hidden = true;
    if (message) message.textContent = "";
    return;
  }
  const list = formatStaleList(state.stale.files);
  if (dot) dot.hidden = false;
  if (control) {
    control.classList.add("is-stale");
    control.title = "Reload comparison — " + list + " changed on disk";
    control.setAttribute("aria-label", "Reload comparison (" + list + " changed on disk)");
  }
  if (message) message.textContent = list + " changed on disk since this review opened.";
  if (banner) banner.hidden = state.stale.dismissedKey === nextKey;
}

export function updateFilePager() {
  const position = byId("file-position");
  if (!position) return;
  const index = state.nav.listedFiles.indexOf(state.file.current);
  const total = state.nav.listedFiles.length;
  // Filtering can leave the open file outside the list. Enter from either end.
  position.textContent = index < 0 ? numberOf(total, "file") :
    (index + 1).toLocaleString() + " of " + total.toLocaleString();
  byId("previous-file").disabled = !total || index === 0;
  byId("next-file").disabled = !total || index === total - 1;
}

export function showFileNotice(text) {
  const message = byId("file-notice");
  if (!message) return;
  clearTimeout(state.file.noticeTimer);
  message.textContent = text;
  if (text) state.file.noticeTimer = setTimeout(() => { message.textContent = ""; }, 2500);
}
