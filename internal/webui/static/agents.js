import {api} from "./api.js";
import {button, commitCode, element, noteDate, numberOf, runLink, runName, shortCommit, tableHeader, view} from "./dom.js";
import {acknowledgeCLI, authLabel, canRunProvider, confirmCLIReview, needsCLIConfirmation} from "./models.js";
import {modulePathLink, reviewModules} from "./modules.js";
import {mobileTree, renderTree} from "./sidebar.js";
import {actions, activeJob, state} from "./state.js";

export const reviewStates = {
  queued: "Queued",
  running: "Running",
  canceling: "Canceling",
  canceled: "Canceled",
  finished: "Partially canceled",
  complete: "Completed",
  failed: "Failed",
  interrupted: "Interrupted",
  "not started": "Not started"
};

export function resumableRun(runState) {
  return ["canceled", "finished", "failed", "interrupted"].includes(runState);
}

function runFailure(job) {
  if (job.state !== "failed") return "";
  // Older agy runs appended sign-in advice to every provider error.
  const hint = ". To sign in, open agy in your terminal";
  if (job.provider === "agy" && job.error?.startsWith("Antigravity review: ") && job.error.endsWith(hint)) {
    const reason = job.error.slice("Antigravity review: ".length, -hint.length);
    return reason === "Antigravity did not return one successful review"
      ? "Antigravity returned an unusable review result. This run did not record the specific reason."
      : reason;
  }
  return job.error;
}

function runTitle(job) {
  return job.filePath || job.target || numberOf(job.moduleCount, "module");
}

function findingLocationLink(event, run, prefixes) {
  let {path, location} = event;
  if (!path) {
    // Older run histories stored the location only in the event message.
    const saved = /^Saved a finding in (.+) at (.+)\.$/u.exec(event.text);
    if (saved) [, path, location] = saved;
  }
  const prefix = path && prefixes.find(p => path.startsWith(p));
  const file = prefix ? path.slice(prefix.length) : path;
  const range = location?.replaceAll("-", "–");
  const link = runLink(file && range ? file + ":" + range : file || event.text || "Saved finding",
    {panel: "findings", run, note: event.note});
  if (path && range) {
    link.title = path + ":" + range;
    link.setAttribute("aria-label", link.title);
  }
  return link;
}

export function runActivityStream(run, providerID, providerName, modules) {
  const section = element("details", "run-activity");
  const summary = element("summary", "", "Activity stream");
  const status = element("span", "stream-status", "Live");
  summary.append(" ", status);
  const events = element("ol", "run-events");
  events.setAttribute("role", "log");
  events.setAttribute("aria-label", "Run activity");
  const liveItem = element("li");
  const liveDetails = element("details", "run-event-message live");
  liveDetails.open = true;
  const liveDraft = element("pre", "conversation-draft");
  liveDetails.append(element("summary", "", providerName + " is replying…"), liveDraft);
  liveItem.append(element("time", "", "Live"), liveDetails);
  const diagnostic = element("p", "overview-summary");
  section.append(summary, events, diagnostic);
  section.addEventListener("toggle", () => {
    if (section.open && activeJob(state.jobs.last) && state.jobs.last.id === run) actions.refreshJobStatus();
  });
  const prefixes = modules.map(m => m.target + "/").sort((a, b) => b.length - a.length);
  const dayFormat = new Intl.DateTimeFormat(undefined, {dateStyle: "long"});
  let count = 0, links, label, previousDay, pendingRequest, pendingResponse;
  function appendEvent(item) {
    if (liveItem.parentNode === events) liveItem.before(item);
    else events.append(item);
  }
  function ensureDay(at) {
    const day = dayFormat.format(new Date(at));
    if (day !== previousDay) {
      appendEvent(element("li", "run-event-day", day));
      previousDay = day;
      links = null;
      pendingRequest = null;
      pendingResponse = null;
    }
  }
  function row(at, content) {
    const item = element("li");
    const time = element("time", "", new Date(at).toLocaleTimeString());
    time.dateTime = at;
    item.append(time, content);
    appendEvent(item);
    return item;
  }
  function messageDisclosure(text, event) {
    const details = element("details", "run-event-message");
    const title = element("summary", "", text);
    const body = element("pre");
    details.append(title, body);
    let loading = false, loaded = false;
    async function load() {
      if (!details.open || loading || loaded) return;
      if (!event.message) {
        body.textContent = event.text || "Message unavailable.";
        loaded = true;
        return;
      }
      loading = true;
      body.textContent = "Loading message…";
      try {
        const content = await api("ai-message?id=" + encodeURIComponent(run) + "&message=" + encodeURIComponent(event.message));
        body.textContent = content;
        loaded = true;
      } catch (e) {
        body.replaceChildren(e.message + " ", button("Retry", "quiet", load));
      } finally {
        loading = false;
      }
    }
    details.addEventListener("toggle", load);
    return {details, title};
  }
  function update(record) {
    status.hidden = !activeJob(record.job);
    const offset = record.offset || 0;
    const incoming = record.events || [];
    diagnostic.textContent = runFailure(record.job) || "";
    diagnostic.hidden = !diagnostic.textContent;
    for (const event of incoming.slice(Math.max(0, count - offset))) {
      count++;
      ensureDay(event.at);
      if (event.role) {
        links = null;
        if (event.role === "request") {
          pendingResponse = null;
          const msg = messageDisclosure("Starting " + providerID + " review request.", event);
          row(event.at, msg.details);
          pendingRequest = msg.title;
        } else if (event.role === "reply" && pendingResponse) {
          const msg = messageDisclosure(pendingResponse.text, event);
          pendingResponse.span.replaceWith(msg.details);
          pendingResponse = null;
        } else {
          pendingRequest = null;
          pendingResponse = null;
          const text = event.role === "partial"
            ? "Partial " + providerID + " response."
            : "Received " + providerID + " response.";
          row(event.at, messageDisclosure(text, event).details);
        }
        continue;
      }
      if (!event.note) {
        if (links) {
          links = null;
          // Only fold progress immediately following this group, even across polls.
          const progress = /^Reviewed (\d+) of (\d+) files?\.$/u.exec(event.text);
          if (progress) {
            const [, reviewed, total] = progress;
            label.textContent += " · " + Number(reviewed).toLocaleString() + " of " + numberOf(Number(total), "file") + " reviewed";
            continue;
          }
        }
        if (pendingRequest && /^Starting .+ review request\.$/u.test(event.text)) {
          pendingRequest.textContent = event.text;
          pendingRequest = null;
          continue;
        }
        pendingRequest = null;
        const span = element("span", "", event.text);
        row(event.at, span);
        pendingResponse = /^Received .+ response\.$/u.test(event.text) ? {span, text: event.text} : null;
        continue;
      }
      pendingRequest = null;
      pendingResponse = null;
      if (!links) {
        const group = element("details", "run-event-findings");
        label = element("summary");
        links = element("ul", "run-finding-links");
        group.append(label, links);
        row(event.at, group);
      }
      const item = element("li");
      item.append(findingLocationLink(event, run, prefixes));
      links.append(item);
      label.textContent = numberOf(links.childElementCount, "finding") + " saved";
    }
    const text = record.draft || "";
    if (liveDraft.textContent !== text) liveDraft.textContent = text;
    if (text) {
      if (liveItem.parentNode !== events) {
        liveDetails.open = true;
        events.append(liveItem);
      }
    } else if (liveItem.parentNode) {
      liveItem.remove();
    }
  }
  // The API cursor counts individual events, including each link in a group.
  return {section, update, get offset() { return count; }};
}

export async function showAgents(id, index) {
  if (!state.session.review || (index === undefined && !(await actions.canLeave()))) return;
  actions.recordRoute({panel: "agents", run: id}, index);
  ++state.nav.loadNumber;
  actions.selectPanel("agents");
  mobileTree(false);
  renderTree();
  const section = element("section", "agents-page");
  const history = element("section", "run-history"),
    listing = element("div", "run-list");
  history.append(element("h2", "", "Run history"), listing);
  const details = element("section", "run-detail");
  const layout = element("div", "run-layout");
  const error = element("p", "warning");
  layout.append(history, details);
  section.append(element("h1", "heading", "Agents"), error, layout);
  view.replaceChildren(section);
  view.setAttribute("aria-busy", "false");
  actions.setWarning(state.session.review.warning);
  let entries,
    selected,
    signature,
    runs,
    latestKey,
    listedAt = 0,
    request = 0;
  let stream, continuing = false, stateBadge, meta, comparison, findingsCount, openFindings, stop, resume, resumeHint, resumeInfo, progress, skips;
  const catalog = new Set(reviewModules().map((m) => m.name));
  function updateResume(latest) {
    resume.disabled = continuing || activeJob(latest) || !resumeHint.hidden;
  }
  function showDetail(record, local) {
    const job = record.job;
    const provider = state.session.review.aiProviders.find(p => p.id === job.provider);
    if (selected !== job.id) {
      selected = job.id;
      const title = element("div", "review-heading");
      stateBadge = element("span");
      title.append(element("h2", "", runTitle(job)), stateBadge);
      meta = element("p", "overview-summary");
      comparison = element("p", "overview-summary run-comparison");
      comparison.hidden = true;
      const controls = element("div", "run-actions");
      findingsCount = element("span");
      openFindings = runLink("Open Findings", {panel: "findings", resetFilters: true});
      openFindings.classList.add("action");
      stop = cancel();
      resume = button("", "action continue-run", async () => {
        if (resume.disabled) return;
        const epoch = state.session.epoch;
        const currentProvider = state.session.review?.aiProviders.find(p => p.id === job.provider);
        if (needsCLIConfirmation(currentProvider)) {
          const info = resumeInfo;
          const confirmed = await confirmCLIReview(currentProvider, info.model, info.scope);
          if (!confirmed || !section.isConnected || epoch !== state.session.epoch || !state.session.review || selected !== job.id || resume.disabled || info !== resumeInfo) {
            if (section.isConnected && epoch === state.session.epoch && state.session.review && selected === job.id && !state.session.updating && !resume.disabled) {
              resume.focus({preventScroll: true});
            }
            return;
          }
          acknowledgeCLI(currentProvider);
        }
        continuing = resume.disabled = true;
        try {
          await api("ai-job/continue", {method: "POST", headers: {"Content-Type": "application/json"}, body: JSON.stringify({id: job.id})});
          runs = null;
          await actions.refreshJobStatus();
        } catch (e) {
          actions.setWarning(e.message);
        } finally {
          continuing = false;
          updateResume(state.jobs.last);
        }
      });
      resumeHint = element("p", "run-context");
      resumeHint.id = "continue-hint";
      controls.append(findingsCount, openFindings, stop, resume);
      stream = runActivityStream(job.id, job.provider, provider?.name || job.provider, record.modules || []);
      const disclosure = element("details", "run-progress");
      disclosure.open = true;
      progress = element("div");
      disclosure.append(element("summary", "", "Module progress"), progress);
      skips = element("details", "ai-skips");
      skips.open = true;
      details.replaceChildren(title, meta, comparison, controls, resumeHint, disclosure, skips, stream.section);
    }
    const focused = document.activeElement?.dataset.runAction;
    stateBadge.className = "job-state " + job.state;
    stateBadge.textContent = reviewStates[job.state] || job.state;
    meta.textContent = [
      runName(job.id),
      noteDate.format(new Date(job.started)),
      provider?.name || job.provider,
      job.mixedAuth ? "Mixed authentication (latest " + authLabel(job.auth) + ")" : authLabel(job.auth),
      job.model,
      job.mixedTargets ? "Mixed targets (latest " + job.analysisTarget + ")" : job.analysisTarget,
      job.ended && "Ended " + noteDate.format(new Date(job.ended)),
      job.reviewed.toLocaleString() + " of " + numberOf(job.total - job.skipped, "file") + " reviewed"
    ]
      .filter(Boolean)
      .join(" · ");
    const comp = job.comparison;
    if (comp && (comp.base || comp.target)) {
      const baseShort = shortCommit(comp.baseCommit);
      const targetShort = shortCommit(comp.targetCommit);
      const baseLabel = comp.base || "HEAD";
      if (!comp.target) {
        const same = baseShort && baseShort === baseLabel;
        comparison.replaceChildren("Comparing working tree with ", same ? commitCode(comp.baseCommit, baseLabel) : element("code", "", baseLabel));
        if (baseShort && !same) comparison.append(" (", commitCode(comp.baseCommit), ")");
      } else if (comp.mergeBase) {
        comparison.replaceChildren("Comparing ", element("code", "", baseLabel), "...", element("code", "", comp.target));
        if (baseShort && targetShort) comparison.append(" (merge base ", commitCode(comp.baseCommit), " → ", commitCode(comp.targetCommit), ")");
      } else {
        const same = baseShort && targetShort && baseLabel === baseShort && comp.target === targetShort;
        comparison.replaceChildren(
          "Comparing ",
          same ? commitCode(comp.baseCommit, baseLabel) : element("code", "", baseLabel),
          " → ",
          same ? commitCode(comp.targetCommit, comp.target) : element("code", "", comp.target)
        );
        if (baseShort && targetShort && !same) {
          comparison.append(" (", commitCode(comp.baseCommit), " → ", commitCode(comp.targetCommit), ")");
        }
      }
      comparison.hidden = false;
    } else {
      comparison.replaceChildren();
      comparison.hidden = true;
    }
    findingsCount.hidden = openFindings.hidden = !job.added;
    if (job.added) findingsCount.textContent = numberOf(job.added, "finding") + " saved";
    function cancel(module) {
      const action = button(module ? "Cancel" : "Cancel run", module ? "quiet" : "action cancel-run", () => actions.cancelReviewJob(job.id, module));
      action.dataset.runAction = module || "run";
      action.setAttribute("aria-label", module ? "Cancel review for " + module : "Cancel run");
      return action;
    }
    resume.textContent = record.retryModules ? "Retry unfinished modules" : "Continue run";
    resumeInfo = {
      model: record.resumeModel ?? job.model,
      scope: job.filePath || (record.retryModules ? "Retry unfinished modules" : numberOf(job.total - job.reviewed - job.skipped, "file") + " remaining")
    };
    if (provider?.auth && provider.auth !== job.auth) resume.textContent += " · " + authLabel(provider.auth);
    resume.hidden = !resumableRun(job.state);
    resumeHint.hidden = resume.hidden || canRunProvider(provider, resumeInfo.model);
    if (resumeHint.hidden) {
      resume.removeAttribute("aria-describedby");
    } else {
      if (!provider) resumeHint.textContent = "The original provider is unavailable. Start a new review with another provider.";
      else if (provider.unavailable) resumeHint.textContent = provider.name + " is unavailable (" + provider.unavailable + ").";
      else resumeHint.textContent = "This run has no saved model. Choose a model and start a new review.";
      resume.setAttribute("aria-describedby", resumeHint.id);
    }
    stop.hidden = !local || !activeJob(job);
    stop.disabled = job.state === "canceling";
    const table = element("table", "agent-table job-modules");
    table.append(tableHeader(["Module", "Status", "Files reviewed", ""]));
    for (const m of record.modules || []) {
      const row = element("tr"),
        name = element("td"),
        actionCell = element("td");
      if (catalog.has(m.target)) name.append(modulePathLink(m.target));
      else name.textContent = m.target;
      if (local && ["running", "queued"].includes(m.state)) actionCell.append(cancel(m.target));
      row.append(
        name,
        element("td", "", reviewStates[m.state] || m.state),
        element("td", "numeric", m.reviewed + " / " + (m.total - m.skipped)),
        actionCell
      );
      table.append(row);
    }
    progress.replaceChildren(table);
    skips.hidden = !job.skipped;
    if (job.skipped) {
      const list = element("ul");
      for (const skip of record.skips || []) list.append(element("li", "", skip.path + " — " + skip.reason));
      skips.replaceChildren(element("summary", "", numberOf(job.skipped, "file") + " excluded from review"), list);
    }
    if (focused)
      Array.from(details.querySelectorAll("button"))
        .find((b) => b.dataset.runAction === focused)
        ?.focus({preventScroll: true});
  }
  async function update(data) {
    const seq = ++request;
    try {
      const nextKey = [data.latest?.id, data.latest?.state].join("/");
      if (!runs || nextKey !== latestKey || Date.now() - listedAt > 30000) {
        const updated = await api("ai-runs");
        if (seq !== request || !section.isConnected) return;
        runs = updated;
        latestKey = nextKey;
        listedAt = Date.now();
      }
      if (seq !== request || !section.isConnected) return;
      const target = id || runs[0]?.id;
      const listKey = JSON.stringify(runs.map((r) => [r.id, r.state, r.model]));
      if (listKey !== entries) {
        entries = listKey;
        listing.replaceChildren();
        for (const r of runs) {
          const link = runLink("", {panel: "agents", run: r.id});
          if (r.id === target) link.setAttribute("aria-current", "true");
          link.append(
            element("strong", "", runTitle(r)),
            element("span", "job-state " + r.state, reviewStates[r.state] || r.state),
            element("small", "", [r.provider, noteDate.format(new Date(r.started)), runName(r.id)].join(" · "))
          );
          listing.append(link);
        }
      }
      if (!target) {
        details.replaceChildren(element("p", "empty", "No review runs yet. Start a review from Modules."));
        error.textContent = "";
        return;
      }
      const summary = runs.find((r) => r.id === target);
      if (target === selected && summary?.done && details.dataset.finished === summary.state && !resumableRun(summary.state)) return;
      const after = target === selected ? stream.offset : 0;
      const watchReply = target === selected && stream.section.open && activeJob(data.latest?.id === target ? data.latest : summary);
      const record = await api("ai-runs?id=" + encodeURIComponent(target) + (after ? "&after=" + after : "") + (watchReply ? "&conversation=1" : ""));
      if (seq !== request || !section.isConnected) return;
      details.dataset.finished = record.job.done ? record.job.state : "";
      const local = data.latest?.id === target && activeJob(data.latest);
      const key = JSON.stringify([record.job, record.modules, record.resumeModel, record.retryModules, local]);
      if (key !== signature) {
        showDetail(record, local);
        signature = key;
      }
      updateResume(data.latest);
      stream.update(record);
      error.textContent = record.warning || "";
    } catch (e) {
      if (seq === request && section.isConnected) statusError(e);
    }
  }
  function statusError(e) {
    error.replaceChildren(e.message + " ", button("Retry", "quiet", actions.refreshJobStatus));
  }
  state.jobs.agentsView = {
    update,
    statusError,
    dispose() {
      request++;
    }
  };
}
