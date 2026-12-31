import {api} from "./api.js";
import {button, byId, docsLink, element, problem, setPressed, switcher, view} from "./dom.js";
import {actions, state} from "./state.js";

const capslock = {
  name: "Capslock",
  status: "Capability changes not checked",
  description: "Spot new capabilities like network access.",
  command: "go install github.com/google/capslock/cmd/capslock@latest"
};
const govulncheck = {
  name: "govulncheck",
  status: "Known vulnerabilities not checked",
  description: "Check for known Go vulnerabilities.",
  command: "go install golang.org/x/vuln/cmd/govulncheck@latest"
};

function installRow(tool, announce, clearAnnouncement) {
  const row = element("div", "scanner-install");
  const caption = element("div", "scanner-caption");
  caption.append(element("strong", "", tool.name), element("span", "", tool.description));
  const command = element("div", "scanner-command");
  const code = element("code");
  for (const part of tool.command.split("/")) {
    if (code.textContent) code.append("/", element("wbr"));
    code.append(part);
  }
  const label = "Copy " + tool.name + " install command";
  let reset;
  const copy = button("Copy", "copy-install", async () => {
    if (copy.getAttribute("aria-disabled") === "true") return;
    clearTimeout(reset);
    copy.setAttribute("aria-disabled", "true");
    let announced = "";
    try {
      await navigator.clipboard.writeText(tool.command);
      if (!copy.isConnected) return;
      copy.textContent = "Copied";
      copy.classList.add("copied");
      copy.setAttribute("aria-label", tool.name + " command copied");
      announced = tool.name + " command copied.";
      announce(announced);
    } catch {
      if (!code.isConnected) return;
      window.getSelection()?.selectAllChildren(code);
      copy.classList.remove("copied");
      copy.textContent = "Selected";
      copy.setAttribute("aria-label", "Command selected. Copy it manually.");
      announced = "Command selected. Copy it manually.";
      announce(announced);
    } finally {
      copy.removeAttribute("aria-disabled");
    }
    reset = setTimeout(() => {
      copy.textContent = "Copy";
      copy.classList.remove("copied");
      copy.setAttribute("aria-label", label);
      clearAnnouncement(announced);
    }, 2200);
  });
  copy.setAttribute("aria-label", label);
  command.append(code, copy);
  row.append(caption, command);
  return row;
}

// Only offer tools missing from this snapshot. Installed scanners handle
// their own errors and retries, and Findings only uses govulncheck.
export function scannerSetup(summary) {
  const {review} = state.session;
  const tools = [];
  if (state.nav.panel !== "findings" && !review.capabilities && !review.capabilitiesSkipped) tools.push(capslock);
  if (!review.vulnerabilities && !review.vulnerabilitiesSkipped) tools.push(govulncheck);
  if (!tools.length) return summary ?? document.createDocumentFragment();

  const both = tools.length === 2;
  const label = both ? "Set up scanners" : "Set up " + tools[0].name;
  const setup = element("div", "scanner-setup");
  const header = element("div", "scanner-heading");
  if (summary) header.append(summary);
  const notice = element("div", "scanner-notice");
  const panel = element("div", "scanner-instructions");
  panel.id = "scanner-instructions";
  const toggle = button(label, "scanner-toggle", () => expand(panel.hidden));
  toggle.setAttribute("aria-controls", panel.id);
  notice.append(element("span", "", both ? "2 optional scans unavailable" : tools[0].status), toggle);
  header.append(notice);

  const status = element("span", "sr-only");
  status.setAttribute("role", "status");
  let announceTimer;
  const announce = message => {
    clearTimeout(announceTimer);
    if (status.textContent === message) {
      status.textContent = "";
      announceTimer = setTimeout(() => {
        if (status.isConnected) status.textContent = message;
      }, 0);
      return;
    }
    status.textContent = message;
  };
  const clearAnnouncement = message => {
    if (status.textContent === message) status.textContent = "";
  };
  const subject = both ? "these tools" : tools[0].name;
  panel.append(element("p", "", "Vendorseal couldn’t find " + subject + " on PATH outside this repository. " +
    (both ? "You can keep reviewing without them." : "You can keep reviewing without it.")));
  for (const tool of tools) panel.append(installRow(tool, announce, clearAnnouncement));
  const footer = element("div", "scanner-footer");
  const hint = element("p");
  hint.append(both ? "Run either command" : "Run the command", " in a terminal, then reload. If you change ",
    element("code", "", "PATH"), ", restart vendorseal.");
  const reload = button("Reload comparison", "scanner-reload", actions.reloadReview);
  reload.id = "scanner-reload";
  reload.disabled = state.session.updating;
  footer.append(hint, reload);
  panel.append(footer);
  setup.append(header, panel, status);

  function expand(open) {
    panel.hidden = !open;
    toggle.textContent = open ? "Hide setup" : label;
    toggle.setAttribute("aria-expanded", String(open));
  }
  expand(false);
  setup.addEventListener("keydown", event => {
    if (event.key !== "Escape" || panel.hidden) return;
    event.stopPropagation();
    expand(false);
    toggle.focus();
  });
  return setup;
}

function scanPanel(heading, tool, endpoint, loading, render, subject = heading.textContent, onStatus) {
  const epoch = state.session.epoch;
  const section = element("section", "package-scan");
  section.setAttribute("aria-label", tool + " results for " + subject);
  const target = state.nav.panel === "findings" ? state.session.review.target || "Working tree" : "";
  const scopeText = platform => [tool, target, platform, "cgo disabled"].filter(Boolean).join(" · ");
  const scope = tool === "govulncheck" ? element("span", "scan-scope", scopeText(state.session.review.analysisTarget || "host platform")) : null;
  if (heading) {
    const header = element("header");
    header.append(heading);
    if (scope) header.append(scope);
    section.append(header);
  }
  const status = element("p");
  status.setAttribute("role", "status");
  const results = element("div");
  section.append(status, results);

  let request, working, files, loaded = false, failed = false;
  function showFailure(message) {
    failed = true;
    onStatus?.("Scan failed", true);
    status.replaceChildren(message, " ", button("Try again", "action", () => {
      status.tabIndex = -1;
      status.focus({preventScroll: true});
      load(undefined, true);
    }));
  }
  const comparisonKey = tool + ":comparison";
  async function load(report, retry = false) {
    const errorKey = working ? comparisonKey : tool;
    if (loaded || (failed && !retry && !report && state.scans.errors.has(errorKey)) || (request && !request.signal.aborted)) return;
    const retryComparison = retry && Boolean(working);
    if (!report && !retry && state.scans.errors.has(errorKey)) {
      showFailure(state.scans.errors.get(errorKey));
      return;
    }
    if (retry) state.scans.errors.delete(errorKey);
    failed = false;
    request = new AbortController();
    const {signal} = request;
    status.textContent = working ? "Comparing with base…" : loading;
    onStatus?.("Scanning…");
    try {
      if (!working) {
        const first = tool === "Capslock" ? endpoint + "&phase=working" : endpoint;
        const data = report ?? await api(first, {signal, method: "POST"});
        if (signal.aborted || epoch !== state.session.epoch) return;
        state.scans.errors.delete(tool);
        if (scope && data.platform) scope.textContent = scopeText(data.platform);
        files = new Map(state.session.review.files.filter(f => f.status !== "D").map(f => [f.path, f]));
        results.replaceChildren();
        status.textContent = render(data, files, results, false);
        if (data.comparisonPending) working = data;
      }
      if (working) {
        if (!retryComparison && state.scans.errors.has(comparisonKey)) {
          showFailure(state.scans.errors.get(comparisonKey));
          return;
        }
        const comparison = await api(endpoint + "&phase=comparison", {signal, method: retryComparison ? "POST" : "GET"});
        if (signal.aborted || epoch !== state.session.epoch) return;
        state.scans.errors.delete(comparisonKey);
        const data = {...working, ...comparison, comparisonPending: false};
        status.textContent = render(data, files, results, true);
        working = null;
      }
      loaded = true;
    } catch (error) {
      if (signal.aborted || epoch !== state.session.epoch) return;
      const code = error.cause?.status;
      if (!code || code >= 500) state.scans.errors.set(working ? comparisonKey : tool, error.message);
      showFailure(error.message);
    } finally {
      if (request?.signal === signal) request = null;
    }
  }
  return {
    section, results, status,
    get loaded() { return loaded; },
    get active() { return Boolean(request && !request.signal.aborted); },
    get failed() { return failed; },
    load,
    cancel: () => request?.abort()
  };
}

export function moduleCapabilities(name) {
  const section = element("details", "module-capabilities");
  section.open = true;
  const summary = element("summary");
  const heading = element("h2", "findings-heading", "Capslock findings");
  const result = element("span", "cap-result");
  result.setAttribute("role", "status");
  heading.append(result);
  summary.append(heading);
  const scan = scanPanel(null, "Capslock", "capabilities?module=" + encodeURIComponent(name),
    "Analyzing capabilities…", (data, files, results, compared) => {
      renderModuleCapabilities(name, data, files, results, compared);
      result.classList.remove("gained", "unchanged");
      if (data.unavailable) {
        result.textContent = "Unavailable";
        return data.unavailable;
      }
      if (data.comparisonPending) return "Comparing with base…";
      const partial = Boolean(data.skipped?.length || data.comparisonSkipped?.length);
      if (data.newCapabilities?.length) {
        // Direct and transitive call sites can describe the same capability.
        const count = new Set(data.newCapabilities.map(item => item.name)).size;
        const label = count === 1 ? "1 new package capability" : count + " new package capabilities";
        result.classList.add("gained");
        result.textContent = partial ? label + " · Partial scan" : label;
      } else if (partial) {
        result.textContent = "Partial scan";
      } else {
        result.classList.add("unchanged");
        result.textContent = "No new package capabilities";
      }
      return results.querySelector("details") ? "" : "No package capabilities reported for this module.";
    }, name, (message, failed) => {
      result.classList.remove("gained", "unchanged");
      result.textContent = failed ? message : "";
    });
  section.append(summary, scan.section);
  return {section, load: scan.load, cancel: scan.cancel};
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
}

export function fileCapabilities(f) {
  const heading = element("h2");
  const notice = element("p", "coverage");
  let report;
  const scan = scanPanel(heading, "Capslock", "capabilities?id=" + f.id, state.session.review.target ? "Analyzing target capabilities…" : "Analyzing working-tree capabilities…", (data, files, results, compared) => {
    report = data;
    if (state.nav.panel === "files" && state.file.current?.id === f.id && state.file.detail) {
      preserveVisibleCodePosition();
      state.file.detail.capabilityReport = data;
      state.jobs.aiReview?.updateProvider?.();
      if (!compared || state.nav.mode === "diff") markCapabilityLines(view.querySelector(".codegrid"), data);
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
    setMode(state.nav.mode);
    return data.comparisonPending ? "Comparing with base…" : "";
  });
  const {section} = scan;
  section.id = "file-capabilities";
  section.hidden = true;
  section.append(notice);
  const toggle = button("", "action", () => {
    if (state.nav.mode === "source") state.scans.fullFileCapsOpen = !state.scans.fullFileCapsOpen;
    else if (state.scans.collapsedCapFiles.has(f.id)) state.scans.collapsedCapFiles.delete(f.id);
    else state.scans.collapsedCapFiles.add(f.id);
    setMode(state.nav.mode);
  });
  toggle.hidden = true;
  scan.results.id = "file-capability-groups";
  toggle.setAttribute("aria-controls", scan.results.id);
  function setMode(value) {
    const diff = value === "diff";
    heading.textContent = diff ? "Call sites for new package capabilities in this file" : "Capability call sites in this file";
    section.setAttribute("aria-label", heading.textContent);
    section.classList.toggle("diff", diff);
    if (!report) {
      const busy = scan.active || scan.failed;
      toggle.hidden = true;
      toggle.removeAttribute("aria-expanded");
      scan.results.hidden = true;
      notice.hidden = true;
      section.hidden = !busy;
      return;
    }
    toggle.textContent = diff ? "New capabilities" : "Capabilities";
    toggle.title = diff ? "Show call sites for capabilities this package gained since the base revision" : "Show capability call sites in this file";
    const hasEntries = Boolean(section.querySelector(diff ? "details:not(.full-file-only)" : "details"));
    toggle.hidden = !hasEntries;
    const open = diff ? !state.scans.collapsedCapFiles.has(f.id) : state.scans.fullFileCapsOpen;
    scan.results.hidden = toggle.hidden || !open;
    notice.textContent = [report?.unavailable, report?.locationWarning,
      diff && report?.comparisonUnavailable && "Base comparison unavailable. " + report.comparisonUnavailable].filter(Boolean).join(" ");
    notice.hidden = !notice.textContent;
    if (!report.comparisonPending && !scan.failed) scan.status.textContent = "";
    section.hidden = notice.hidden && !report.comparisonPending && scan.results.hidden && !scan.failed;
    toggle.setAttribute("aria-expanded", !scan.results.hidden);
  }
  function load(initial) {
    section.hidden = false;
    return scan.load(initial);
  }
  return {id: f.id, section, toggle, setMode, load, cancel: scan.cancel, get report() { return report; }};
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
  state.scans.vulnerabilityCount = data.findings.length;
  actions.updateFindingsCount();
  if (module) {
    const release = state.session.review.files.find(f => f.module === module && f.newVersion)?.newVersion;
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

export function vulnerabilityPanel(module) {
  const section = element("details");
  section.id = "known-vulnerabilities";
  const summary = element("summary");
  const heading = element("h2", "findings-heading", "Known vulnerabilities via govulncheck");
  const result = element("span", "vuln-result");
  result.setAttribute("role", "status");
  const statusEl = element("span", "vuln-state");
  const count = element("span", "vuln-count");
  count.hidden = true;
  result.append(count, statusEl);
  heading.append(result);
  summary.append(heading);
  let userToggled = false;
  summary.addEventListener("click", () => { userToggled = true; });
  function setStatus(message, open = false, total) {
    statusEl.textContent = message;
    statusEl.hidden = !message;
    count.hidden = total === undefined;
    count.textContent = total?.toLocaleString() ?? "";
    if (!userToggled) {
      if (!open && section.open && section.contains(document.activeElement)) summary.focus({preventScroll: true});
      section.open = open;
    }
  }
  const scan = scanPanel(element("h3", "", state.session.review.project), "govulncheck", "vulnerabilities",
    "Checking the project against the configured Go vulnerability database…", (data, files, results) => {
      state.scans.vulnerabilityReport = data;
      const message = renderVulnerabilities(data, files, results, module);
      const partial = Boolean(results.querySelector(".coverage"));
      const total = [...results.children].filter(el => el.tagName === "DETAILS").length;
      setStatus(partial ? "Partial scan" : "", partial || total > 0, total);
      return message;
    }, state.session.review.project, setStatus);
  section.append(summary, scan.section);
  return {
    section,
    load() {
      return scan.load(state.scans.vulnerabilityReport ?? undefined);
    },
    cancel: scan.cancel
  };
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

function capabilitySymbol(step) {
  const symbol = element("span", "cap-symbol");
  symbol.append(element("code", "", step.function));
  if (step.docURL) symbol.append(" ", docsLink(step.function, step.docURL));
  return symbol;
}

function requestCapabilityChains(findings) {
  const ids = [...new Set(findings.map(f => f.loc.chainID).filter(id => id && !state.scans.chains.has(id)))];
  if (!ids.length) return;
  const request = api("capability-chains", {
    method: "POST", headers: {"Content-Type": "application/json"}, body: JSON.stringify(ids)
  });
  for (const id of ids) {
    const pending = request.then(paths => {
      const via = paths[id];
      if (!Array.isArray(via)) throw new Error("Missing capability call path.");
      if (state.scans.chains.get(id) === pending) state.scans.chains.set(id, via);
      return via;
    }).catch(error => {
      if (state.scans.chains.get(id) === pending) state.scans.chains.delete(id);
      throw error;
    });
    state.scans.chains.set(id, pending);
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
    const via = state.scans.chains.get(loc.chainID);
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
  const {mode} = state.nav;
  const file = state.file.current;
  const cached = capabilityLineIndexes.get(report);
  if (cached?.mode === mode && cached.path === file.path) return cached.byLine;
  for (const [id, steps] of Object.entries(report.directChains || {})) {
    state.scans.chains.set(Number(id), steps);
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

export function markCapabilityLines(grid, report) {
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
  function trigger(labelText, cls, findings) {
    const b = button(labelText, cls, () => {
      const same = opener === b;
      close();
      if (same) return;
      opener = b;
      b.setAttribute("aria-expanded", "true");
      row.classList.add("cap-open");
      showCapabilityEvidence(panel, findings);
      panel.hidden = false;
    });
    b.setAttribute("aria-label", labelText + " · Show capabilities: " + [...new Set(findings.map(f => f.name))].join(", "));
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
  const capActions = element("span", "cap-actions");
  capActions.append(trigger(label, "cap-label", items));
  const loc = items[0].loc;
  if (loc.docURL && items.every(i => i.loc.docURL === loc.docURL)) capActions.append(docsLink(loc.function, loc.docURL));
  margin.append(capActions);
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
      const jump = button(label, "quiet", () => actions.openFile(target, {line: location.line, preferDiff}));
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
