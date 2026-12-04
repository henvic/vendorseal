"use strict";

let moduleCatalog, moduleLineCounts, moduleLineRequest, overviewScope = "changed", overviewFilter = "";
let overviewSort = "Module", overviewDescending = false;
const modulePathRequests = new Map();

function reviewModules() {
  if (moduleCatalog) return moduleCatalog;
  const modules = new Map();
  for (const f of treeFiles) {
    let m = modules.get(f.module);
    if (!m) {
      m = {name: f.module, before: f.oldVersion, after: f.newVersion, changed: 0, files: 0};
      modules.set(f.module, m);
    }
    m.files++;
    if (f.status !== "=") m.changed++;
  }
  moduleCatalog = [...modules.values()].sort((a, b) => a.name < b.name ? -1 : a.name > b.name ? 1 : 0);
  return moduleCatalog;
}

let redFlagsByModule = new Map(), refreshModuleFlags;

function updateRedFlags(counts) {
  const next = new Map(Object.entries(counts ?? {}));
  if (next.size === redFlagsByModule.size && [...next].every(([name, count]) => redFlagsByModule.get(name) === count)) return;
  redFlagsByModule = next;
  for (const link of view.querySelectorAll(".module-red-flags")) renderModuleFlags(link);
  refreshModuleFlags?.();
}

function moduleFlagLink(name) {
  const link = element("a", "module-red-flags");
  const route = {panel: "findings", redFlags: name};
  link.dataset.module = name;
  link.setAttribute("href", routeURL(route));
  onLinkClick(link, () => openRoute(route));
  renderModuleFlags(link);
  return link;
}

function renderModuleFlags(link) {
  const name = link.dataset.module;
  const count = redFlagsByModule.get(name);
  link.hidden = !count;
  link.replaceChildren();
  if (count) {
    const text = numberOf(count, "red flag");
    link.append(redFlagLabel(text));
    link.setAttribute("aria-label", "View " + text + " in " + name);
  }
}

function modulePathLink(name) {
  const link = element("a", "module-path", name);
  const route = {panel: "module", path: name};
  link.setAttribute("href", routeURL(route));
  onLinkClick(link, () => openRoute(route));
  return link;
}

function moduleVersion({before, after}) {
  const cell = element("span", "module-version");
  if (before && after && before !== after) {
    cell.append(element("span", "prior-version", before + " → "), after);
  } else {
    cell.append(before || after || "—");
    if (Boolean(before) !== Boolean(after)) cell.append(element("span", "version-change", before ? " (removed)" : " (new)"));
  }
  return cell;
}

function importEvidence(name, dep) {
  const panel = element("div", "import-evidence");
  const meta = element("p", "requirement-source");
  const source = dep.file ? dep.file + (dep.line ? ":" + dep.line : "") : "";
  const requirement = source ? dep.kind + " requirement · " + source :
    dep.kind === "Unlisted" ? "No require directive in the project manifests." : "Requirement information unavailable.";
  meta.textContent = requirement;
  const result = element("div");
  result.setAttribute("aria-live", "polite");
  panel.append(element("h3", "", "Shortest import path"), meta, result);
  async function load() {
    result.textContent = "Finding import path…";
    try {
      if (!modulePathRequests.has(name)) {
        const request = api("module-why?module=" + encodeURIComponent(name), {method: "POST"}).catch(error => {
          modulePathRequests.delete(name);
          throw error;
        });
        modulePathRequests.set(name, request);
      }
      const path = await modulePathRequests.get(name);
      if (!path.packages?.length) {
        result.textContent = "No import path found for " + path.platform + " with cgo disabled.";
        return;
      }
      meta.textContent = requirement + (path.tool ? " · From a Go tool" : "");
      const chain = element("ol", "import-chain");
      chain.setAttribute("aria-label", "Packages in import order");
      chain.title = "Resolved for " + path.platform + " with cgo disabled";
      for (const pkg of path.packages) chain.append(element("li", "", pkg));
      result.replaceChildren(chain);
    } catch (error) {
      result.replaceChildren("Couldn’t load the import path. " + error.message + " ", button("Retry", "quiet", load));
    }
  }
  load();
  return panel;
}

function moduleDetails(name, header) {
  const back = element("a", "module-back", "← Modules");
  back.href = routeURL({panel: "modules"});
  onLinkClick(back, () => showModules());
  view.replaceChildren(back, header);
  const module = reviewModules().find(m => m.name === name);
  const dep = review.moduleDependencies?.[name];
  if (!module) return;
  const sub = element("p", "overview-summary");
  sub.append(moduleVersion(module));
  if (dep?.file) sub.append(" · " + dep.kind + " dependency");
  sub.append(moduleFlagLink(name));
  view.append(sub);
  if (!dep) return;
  const why = element("details", "module-why");
  why.open = true;
  why.append(element("summary", "", "Why this module?"), importEvidence(name, dep));
  if (module.after) {
    const versions = createVersionCheck(name);
    header.append(versions.check);
    sub.append(versions.results);
  }
  view.append(why);
}

let versionCheck;
const newerVersions = new Map();

function showModuleVersion(results, name, report) {
  const change = newerVersions.get(name);
  if (change) {
    results.append(element("strong", "module-outdated", "Outdated"),
      " · ", element("code", "", change.after), " available");
  } else if (report?.replaced?.length) {
    results.append("This module uses a replacement. Its version wasn’t checked.");
  } else if (report) {
    results.append(report.checked ? "No newer version found." : "Couldn’t check for newer versions.");
  }
}

function updateInstructions() {
  const details = element("details", "update-instructions");
  details.append(element("summary", "", "How to update dependencies"),
    element("p", "", review.workspace
      ? "Run these commands in each workspace module’s root directory."
      : "Run these commands from the module root."));

  const commands = ["go get -u -t ./...", "go mod tidy"];
  if (review.vendored && !review.workspace) commands.push("go mod vendor");
  const block = element("div", "update-commands");
  const code = element("pre", "", commands.join("\n"));
  const status = element("span");
  status.setAttribute("role", "status");
  let reset;
  const copy = button("Copy", "action", async () => {
    clearTimeout(reset);
    status.textContent = "";
    try {
      await navigator.clipboard.writeText(code.textContent);
      copy.textContent = "Copied";
      reset = setTimeout(() => { copy.textContent = "Copy"; }, 2000);
    } catch {
      copy.textContent = "Copy";
      status.textContent = "Couldn’t copy automatically. Select and copy the commands above.";
    }
  });
  copy.setAttribute("aria-live", "polite");
  copy.title = "Copy update commands";
  block.append(code, copy);
  details.append(block, status);
  if (review.workspace && review.vendored) {
    const vendor = element("p");
    vendor.append("After updating all modules, run ", element("code", "", "go work vendor"), " from the workspace root.");
    details.append(vendor);
  }
  const restart = element("p");
  restart.append("Then rerun ", element("code", "", "vendorseal web"), " with the same options to review the changes.");
  details.append(restart);
  return details;
}

function createVersionCheck(moduleName) {
  const label = moduleName ? "Check for newer versions" : "Show available updates";
  const results = moduleName ? element("span", "module-update") : element("section", "version-results");
  results.setAttribute("aria-live", "polite");
  if (moduleName) showModuleVersion(results, moduleName);
  let controller;
  const check = button(label, "action check-versions", async () => {
    if (controller) {
      controller.abort();
      return;
    }
    controller = new AbortController();
    check.textContent = "Cancel check";
    results.replaceChildren("Checking for newer versions…");
    try {
      const query = moduleName ? "?module=" + encodeURIComponent(moduleName) : "";
      const report = await api("module-versions" + query, {method:"POST", signal:controller.signal});
      if (controller.signal.aborted) return;
      results.replaceChildren();
      if (moduleName) newerVersions.delete(moduleName);
      else newerVersions.clear();
      for (const change of report.newer || []) newerVersions.set(change.path, change);
      for (const label of view.querySelectorAll(".module-table .module-outdated")) {
        label.textContent = newerVersions.has(label.dataset.module) ? "Outdated" : "";
      }
      if (moduleName) {
        showModuleVersion(results, moduleName, report);
        return;
      }
      if (report.newer?.length) {
        const list = element("details");
        list.open = true;
        const count = report.newer.length;
        list.append(element("summary", "", count === 1 ? "1 module has a newer version" : numberOf(count, "module") + " have newer versions"));
        const table = element("table", "version-table");
        table.append(tableHeader(["Module", "Current", "Newer version"]));
        const body = element("tbody");
        for (const change of report.newer) {
          const row = element("tr"), name = element("td");
          name.append(modulePathLink(change.path));
          row.append(name, element("td", "", change.before), element("td", "", change.after));
          body.append(row);
        }
        table.append(body);
        const rows = element("div", "version-rows");
        rows.append(table);
        list.append(rows, updateInstructions());
        results.append(list);
      } else {
        const message = report.checked ? "No newer versions found · " + numberOf(report.checked, "module") + " checked" :
          report.unchecked?.length ? "Couldn’t check for newer versions." : "No eligible modules to check.";
        results.append(element("p", "", message));
      }
      for (const [paths, reason] of [[report.unchecked, "couldn’t be checked"], [report.replaced, "skipped due to replacement"]]) {
        if (!paths?.length) continue;
        const more = element("details");
        more.append(element("summary", "", numberOf(paths.length, "module") + " " + reason),
          element("pre", "version-paths", paths.join("\n")));
        results.append(more);
      }
    } catch (error) {
      results.replaceChildren(controller.signal.aborted ? "Version check canceled." : "Couldn’t check for newer versions. " + error.message);
    } finally {
      controller = null;
      check.textContent = label;
    }
  });
  check.title = moduleName ? "Check " + moduleName : "Check all modules in this review, regardless of filter or selection";
  return {check, results};
}

function tableHeader(labels) {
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

function numberOf(value, noun) {
  return value.toLocaleString() + " " + noun + (value === 1 ? "" : "s");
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
    const totals = moduleLineCounts?.get(m.name);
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
  const request = moduleLineRequest ??= api("module-lines").then(counts => new Map(Object.entries(counts)));
  let lines;
  try {
    lines = await request;
  } catch (error) {
    if (request === moduleLineRequest) moduleLineRequest = undefined;
    if (status.isConnected) status.replaceChildren("Couldn’t load line counts. " + error.message + " ",
      button("Retry", "quiet", () => loadModuleLines(status, onLoad)));
    return;
  }
  if (request !== moduleLineRequest) return;
  moduleLineCounts = lines;
  if (!status.isConnected) return;
  status.textContent = "";
  onLoad();
}

let selectedModules, analyzedModules = new Set(), coverageError = "", moduleLaunchPending = false;
// Each browser authorization belongs to a single review. Keep its draft in this tab
// so reloading or following a run link does not reset a filtered selection.
function moduleDraftKey() { return "vendorseal.modules." + access.draftID; }

function restoreModuleDraft(modules, changed) {
  let draft;
  try { draft = JSON.parse(sessionStorage.getItem(moduleDraftKey())); } catch {}
  if (Array.isArray(draft?.selected)) {
    const known = new Set(modules.map(m => m.name));
    selectedModules = new Set(draft.selected.filter(name => known.has(name)));
    overviewScope = ["all", "flagged"].includes(draft.scope) ? draft.scope : "changed";
    overviewFilter = typeof draft.filter === "string" ? draft.filter : "";
  } else {
    selectedModules = new Set(changed.map(m => m.name));
    overviewScope = changed.length ? "changed" : "all";
  }
}

function saveModuleDraft() {
  try {
    sessionStorage.setItem(moduleDraftKey(), JSON.stringify({selected:[...selectedModules],scope:overviewScope,filter:overviewFilter}));
  } catch { /* Selection is still available in memory for this page. */ }
}

const estimateUSD = new Intl.NumberFormat(undefined, {style:"currency", currency:"USD", minimumFractionDigits:2, maximumFractionDigits:2});

function estimatedDollars(range) {
  const low = estimateUSD.format(range.low), high = estimateUSD.format(range.high);
  return low === high ? low : low + "–" + high;
}

function renderCostEstimate(body, plan, estimate) {
  const coverage = element("p", "", "Approximate coverage · " + numberOf(plan.eligible, "eligible file") + " · " +
    plan.skipped.toLocaleString() + " excluded · " + numberOf(plan.batches, "planned request"));
  const usage = element("p", "", estimate.inputTokens.toLocaleString() + " estimated input tokens · " +
    estimate.outputTokensLow.toLocaleString() + "–" + estimate.outputTokensHigh.toLocaleString() + " estimated output tokens");
  body.replaceChildren(coverage);
  if (!estimate.rates?.length) body.append(usage);
  if (estimate.referenceModel) body.append(element("p", "", "Public API rates for " + estimate.referenceModel + ". Your plan allowances and provider fees are excluded."));
  if (estimate.reason) body.append(element("p", "", estimate.reason));
  if (estimate.rates?.length) {
    const table = element("table");
    table.append(tableHeader(["Usage", "Estimated tokens", "USD per 1M tokens", "Subtotal (USD)"]));
    const rows = element("tbody");
    for (const rate of estimate.rates) {
      const group = estimate.rates.length > 1 ? " (" + numberOf(rate.requests, "request") + ")" : "";
      const low = estimate.outputTokensLow / plan.batches * rate.requests;
      const high = estimate.outputTokensHigh / plan.batches * rate.requests;
      for (const [label, tokens, price, subtotal] of [
        ["Input", rate.inputTokens.toLocaleString(), rate.inputUSDPerMillion, estimateUSD.format(rate.inputUSD)],
        ["Output", low.toLocaleString() + "–" + high.toLocaleString(), rate.outputUSDPerMillion, estimatedDollars(rate.outputUSD)],
      ]) {
        const row = element("tr");
        row.append(element("td", "", label + group), element("td", "", tokens),
          element("td", "", String(price)), element("td", "", subtotal));
        rows.append(row);
      }
    }
    table.append(rows);
    body.append(table);
  }
  body.append(element("p", "", "Input size and exclusions are estimated from changed line counts. Files without counts use an average size."));
  body.append(element("p", "", estimate.basis));
  if (estimate.source) {
    const source = element("p", "", "Pricing from ");
    const link = element("a", "", "Models.dev");
    link.href = estimate.referenceModel ? "https://models.dev/models/" +
      estimate.referenceModel.split("/").map(encodeURIComponent).join("/") + "/" : "https://models.dev/";
    link.rel = "noreferrer";
    source.append(link);
    if (estimate.fetchedAt) source.append(" · Fetched " + new Date(estimate.fetchedAt).toLocaleString());
    if (estimate.stale) source.append(" · Stale cached rates");
    body.append(source);
  }
}

// Estimate batch sizes from the module table's numstat data.
function quickCostPlan(modules, selected) {
  const promptTokens = [];
  let total = 0, eligible = 0;
  for (const m of modules) {
    if (!selected.has(m.name)) continue;
    const files = m.changed || m.files;
    const counts = m.changed ? moduleLineCounts?.get(m.name)?.fileLines : undefined;
    total += files;
    let batch = 0;
    for (let i = 0; i < files; i++) {
      // Assume 48 bytes per source line and 64 once numbered and encoded.
      // Without numstat, budget 80 lines per diff or 200 per full source file.
      const lines = counts?.[i] ?? (m.changed ? 80 : 200);
      if (!lines || lines * 48 > 128 * 1024) continue;
      const tokens = (lines + (m.changed ? 6 : 0)) * 16 + 32;
      if (batch && batch + tokens > 64 * 1024) {
        promptTokens.push(batch + 400);
        batch = 0;
      }
      batch += tokens;
      eligible++;
    }
    if (batch) promptTokens.push(batch + 400);
  }
  return {eligible, skipped:total - eligible, batches:promptTokens.length, promptTokens};
}

function costDisclosure(fields, selected, modules) {
  const section = element("details", "review-cost");
  const amount = element("span");
  const summary = element("summary", "", "Estimated cost");
  summary.append(amount);
  const body = element("div", "cost-breakdown");
  body.setAttribute("aria-live", "polite");
  section.append(summary, body);
  let estimateKey, controller;
  const prices = new Map();
  async function update() {
    const provider = fields.select.value, model = fields.model.value || "";
    const key = JSON.stringify([provider, model, [...selected], Boolean(moduleLineCounts)]);
    if (key === estimateKey) return;
    estimateKey = key;
    controller?.abort();
    controller = new AbortController();
    amount.textContent = "";
    section.hidden = !selected.size;
    if (!selected.size || !provider) {
      body.textContent = selected.size ? "Select a provider." : "Select modules to estimate a review.";
      return;
    }
    const signal = controller.signal;
    try {
      const plan = quickCostPlan(modules, selected);
      const payload = JSON.stringify({provider, model, promptTokens:plan.promptTokens});
      let estimate = prices.get(payload);
      if (!estimate) {
        body.textContent = "Estimating review…";
        estimate = await api("ai-estimate", {method:"POST", headers:{"Content-Type":"application/json"}, body:payload, signal});
        if (signal.aborted) return;
        if (estimate.referenceUSD || estimate.totalUSD) {
          if (prices.size >= 32) prices.delete(prices.keys().next().value);
          prices.set(payload, estimate);
        }
      }
      const range = estimate.referenceUSD || estimate.totalUSD;
      amount.textContent = range ? "≈ " + estimatedDollars(range) +
        (estimate.referenceUSD ? " USD at model list price" : " USD") : "Pricing unavailable";
      renderCostEstimate(body, plan, estimate);
    } catch (error) {
      if (signal.aborted) return;
      body.replaceChildren("Couldn’t estimate this review. " + error.message + " ",
        button("Retry", "quiet", () => { estimateKey = undefined; update(); }));
    }
  }
  return {section, update};
}

function reviewToolbar(modules, changed, selected, onlyModule) {
  const section = element("section", "review-toolbar");
  section.id = "ai-review";
  const estimate = element("p", "agent-estimate");
  estimate.id = "ai-estimate";
  estimate.setAttribute("role", "status");
  const heading = element("div");
  heading.append(element("h2", "", "Agent review"), estimate);
  const fields = aiProviderFields(update);
  fields.feedback.className = "model-feedback";
  const feedback = element("p");
  feedback.setAttribute("role", "status");
  const launch = button("", "action", start);
  launch.setAttribute("aria-describedby", estimate.id);
  const active = button("View running review", "quiet", () => showAgents(lastJob.id));
  fields.controls.append(launch);
  const include = element("input");
  include.type = "checkbox";
  include.addEventListener("change", update);
  const override = element("label", "include-analyzed");
  override.append(include, " Include previously analyzed modules");
  const queued = new Set();
  const cost = costDisclosure(fields, queued, modules);
  section.append(heading, fields.feedback, fields.controls, feedback, active, override, cost.section);
  function update() {
    queued.clear();
    let diffs = 0, sources = 0, covered = 0;
    for (const m of modules) {
      if (!selected.has(m.name)) continue;
      if (analyzedModules.has(m.name)) {
        covered++;
        if (!include.checked) continue;
      }
      queued.add(m.name);
      if (m.changed) diffs += m.changed;
      else sources += m.files;
    }
    const parts = [diffs && numberOf(diffs,"changed file"), sources && numberOf(sources,"unchanged file")].filter(Boolean);
    let summary = parts.length ? parts.join(" and ") + " in " + (covered && !include.checked ? numberOf(queued.size,"module") + " to review" : numberOf(queued.size,"selected module")) :
      selected.size ? "All selected modules have already been analyzed." : "Select modules to review.";
    if (covered && queued.size) summary += " · " + numberOf(covered,"previously analyzed module") + (include.checked ? " included" : " skipped");
    estimate.textContent = coverageError ? summary + " · " + coverageError : summary;
    override.hidden = !covered && !coverageError;
    if (override.hidden) include.checked = false;
    launch.textContent = !queued.size && covered ? "All selected modules analyzed" : "Review " + numberOf(diffs + sources, sources ? "file" : "change");
    const provider = review.aiProviders.find(p => p.id === fields.select.value);
    launch.disabled = !jobKnown || moduleLaunchPending || activeJob(lastJob) || Boolean(coverageError && !include.checked) || !queued.size || !provider || Boolean(provider.unavailable);
    launch.title = provider?.unavailable || (!provider ? "No provider available" : "");
    active.hidden = !activeJob(lastJob);
    if (jobKnown) cost.update();
    else cost.section.hidden = true;
  }
  function selection() {
    const names = [...queued];
    const scope = names.length === changed.length && changed.every(m => queued.has(m.name)) && !onlyModule ?
      {scope:"all"} : names.length === 1 ? {scope:"module",module:names[0]} : {scope:"modules",modules:names};
    if (modules.some(m => queued.has(m.name) && !m.changed)) scope.includeUnchangedModules = true;
    return {...scope, skipAnalyzed:!include.checked, capabilities:Boolean(review.capabilities)};
  }
  async function start() {
    if (launch.disabled) return;
    const id = crypto.randomUUID();
    const body = JSON.stringify({...selection(), provider:fields.select.value, model:fields.model.value || undefined});
    moduleLaunchPending = true;
    update();
    feedback.textContent = "Starting review…";
    try {
      await api("ai-review", {method:"POST", headers:{"Content-Type":"application/json","X-Vendorseal-Job":id,Prefer:"respond-async"},
        body, keepalive:new Blob([body]).size < 60000});
      if (section.isConnected) await showAgents(id);
    } catch (error) { feedback.textContent = error.message; }
    finally { moduleLaunchPending = false; refreshJobStatus(); update(); }
  }
  update();
  fields.discover();
  return {section, update};
}

async function showModules(index, onlyModule) {
  if (!review || (index === undefined && !await canLeave())) return;
  recordRoute({panel: "modules"}, index);
  ++loadNumber;
  selectPanel("modules");
  mobileTree(false);
  renderTree();
  const modules = reviewModules();
  const changed = modules.filter(m => m.changed);
  if (onlyModule) {
    selectedModules = new Set([onlyModule]);
    overviewScope = changed.some(m => m.name === onlyModule) ? "changed" : "all";
    overviewFilter = "";
  }
  if (!selectedModules) restoreModuleDraft(modules, changed);
  const toolbar = reviewToolbar(modules, changed, selectedModules, onlyModule);
  const heading = element("h1", "heading", "Modules");
  const summary = element("p", "overview-summary",
    numberOf(changed.length, "changed module") + " · " + numberOf(changed.reduce((total, m) => total + m.changed, 0), "changed file"));
  const controls = element("div", "module-toolbar");
  const scope = switcher("Module scope", [["changed", "Changed " + changed.length], ["all", "All modules " + modules.length], ["flagged", "Red flags"]], overviewScope, value => {
    overviewScope = value;
    setPressed(scope, value);
    rows();
  });
  const label = element("label", "", "Filter ");
  const filter = element("input");
  filter.id = "module-filter";
  filter.type = "search";
  filter.placeholder = "Module name";
  filter.value = overviewFilter;
  filter.addEventListener("input", () => { overviewFilter = filter.value; rows(); });
  label.append(filter);
  controls.append(scope, label);
  const table = moduleChangesTable("module-table", ["Module", "Version", "Dependency", "Files"]);
  const body = element("tbody");
  const sortable = new Map();
  for (const th of table.querySelectorAll("th")) {
    const key = th.textContent;
    if (key === "Version") continue;
    const sort = button(key, "module-sort", () => {
      overviewDescending = overviewSort === key ? !overviewDescending : key === "Files" || key === "Changes";
      overviewSort = key;
      updateHeaders();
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
      if (key === overviewSort) th.setAttribute("aria-sort", overviewDescending ? "descending" : "ascending");
      else th.removeAttribute("aria-sort");
    }
  }
  const master = element("input");
  master.type = "checkbox";
  master.setAttribute("aria-label", "Select visible modules");
  sortable.get("Module").prepend(master);
  const outside = element("p", "selection-outside");
  outside.setAttribute("role","status");
  function updateSelection() {
    const checked = [...visibleRows.keys()].filter(m => selectedModules.has(m.name)).length;
    master.checked = checked > 0 && checked === visibleRows.size;
    master.disabled = !visibleRows.size;
    master.indeterminate = checked > 0 && checked < visibleRows.size;
    const hidden = selectedModules.size - checked;
    outside.textContent = hidden ? numberOf(hidden,"selected module") + " outside this view." : "";
    toolbar.update();
    saveModuleDraft();
  }
  master.addEventListener("change", () => {
    for (const [m, cells] of visibleRows) {
      cells.check.checked = master.checked;
      if (master.checked) selectedModules.add(m.name);
      else selectedModules.delete(m.name);
    }
    updateSelection();
  });
  updateHeaders();
  table.append(body);
  const status = element("p", "overview-summary");
  status.setAttribute("role", "status");
  const section = element("section", "module-overview");
  const title = element("div", "review-heading modules-title");
  versionCheck ??= createVersionCheck();
  title.append(heading, versionCheck.check);
  section.append(title, summary, versionCheck.results, toolbar.section, controls, outside, status, table);
  view.replaceChildren(section);
  view.setAttribute("aria-busy", "false");
  setWarning(review.warning);
  let closeExpanded;
  const visibleRows = new Map();
  updateModuleToolbar = () => {
    toolbar.update();
    for (const [m, cells] of visibleRows) cells.analyzed.textContent = analyzedModules.has(m.name) ? "AI analyzed" : "";
  };
  const flagged = scope.children[2];
  function updateFlagScope() {
    const total = modules.filter(m => redFlagsByModule.has(m.name)).length;
    flagged.hidden = !total && overviewScope !== "flagged";
    flagged.title = numberOf(total, "module") + " with open red flags";
    flagged.textContent = "Red flags " + total;
  }
  refreshModuleFlags = () => {
    if (overviewScope === "flagged") rows();
    else updateFlagScope();
  };
  function sortValue(m) {
    if (overviewSort === "Files") return m.changed;
    if (overviewSort === "Dependency") {
      const kind = review.moduleDependencies?.[m.name]?.kind;
      return kind === "Direct" ? 0 : kind === "Indirect" ? 1 : null;
    }
    if (overviewSort === "Changes") {
      const counts = moduleLineCounts?.get(m.name);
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
      const direction = overviewDescending ? -1 : 1;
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
    updateFlagScope();
    closeExpanded?.();
    visibleRows.clear();
    const query = overviewFilter.trim().toLowerCase();
    for (const m of overviewScope === "changed" ? changed : modules) {
      if (overviewScope === "flagged" && !redFlagsByModule.has(m.name)) continue;
      if (!m.name.toLowerCase().includes(query)) continue;
      const row = element("tr");
      const cells = {row, added: element("td"), deleted: element("td")};
      visibleRows.set(m, cells);
      const path = element("td");
      const check = element("input");
      check.type = "checkbox";
      check.checked = selectedModules.has(m.name);
      check.setAttribute("aria-label","Select " + m.name);
      cells.check = check;
      check.addEventListener("change", () => {
        if (check.checked) selectedModules.add(m.name);
        else selectedModules.delete(m.name);
        updateSelection();
      });
      const name = element("span","module-select");
      cells.analyzed = element("small", "module-analyzed", analyzedModules.has(m.name) ? "AI analyzed" : "");
      name.append(check, modulePathLink(m.name), moduleFlagLink(m.name), cells.analyzed);
      path.append(name);
      const version = element("td");
      const outdated = element("small", "module-outdated", newerVersions.has(m.name) ? "Outdated" : "");
      outdated.dataset.module = m.name;
      version.append(moduleVersion(m), outdated);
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
      row.append(path, version, kind, element("td", "file-count", m.changed.toLocaleString()), cells.added, cells.deleted);
    }
    updateSelection();
    if (!visibleRows.size) {
      const row = element("tr");
      const empty = {changed: "No changed modules.", all: "No modules.", flagged: "No modules have open red flags."};
      const cell = element("td", "empty", query ? "No matching modules." : empty[overviewScope]);
      cell.setAttribute("colspan", 6);
      row.append(cell);
      body.replaceChildren(row);
      return;
    }
    updateModuleLineCells(visibleRows);
    orderRows();
  }
  rows();
  if (changed.length && !moduleLineCounts) loadModuleLines(status, () => {
    toolbar.update();
    updateModuleLineCells(visibleRows);
    if (overviewSort === "Changes") orderRows();
  });
}
