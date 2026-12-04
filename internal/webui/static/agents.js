"use strict";

const reviewStates = {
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

function runLink(text, route) {
  const link = element("a", "", text);
  link.setAttribute("href", routeURL(route));
  onLinkClick(link, () => openRoute(route));
  return link;
}

function resumableRun(state) {
  return ["canceled", "finished", "failed", "interrupted"].includes(state);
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

function runName(id) {
  return "Run " + id.slice(0, 8);
}

function findingLocationLink(event, run, prefixes) {
  let {path, location} = event;
  if (!path) {
    // Older run histories stored the location only in the event message.
    const saved = /^Saved a finding in (.+) at (.+)\.$/u.exec(event.text);
    if (saved) [, path, location] = saved;
  }
  const prefix = path && prefixes.find(prefix => path.startsWith(prefix));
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

function runConversation(run, provider) {
  const section = element("details", "run-conversation");
  const list = element("div", "conversation-messages");
  list.setAttribute("role", "log");
  list.setAttribute("aria-label", "AI conversation");
  const empty = element("p", "overview-summary");
  const draft = element("pre", "conversation-draft");
  draft.hidden = true;
  section.append(element("summary", "", "AI conversation"), list, empty, draft);
  let latestReply, lastRole;
  function append(event) {
    const message = element("details", "conversation-message");
    const reply = event.role !== "request";
    const title = reply ? provider + (event.role === "partial" ? " partial reply" : " reply") : "Review request";
    const summary = element("summary", "", [title, event.module].filter(Boolean).join(" · "));
    const time = element("time", "", new Date(event.at).toLocaleTimeString());
    time.dateTime = event.at;
    summary.append(" ", time);
    const body = element("pre");
    message.append(summary, body);
    list.append(message);
    lastRole = event.role;
    let loading = false, loaded = false;
    async function load() {
      if (!message.open || !section.open || loading || loaded) return;
      if (!event.message) {
        body.textContent = event.text;
        return;
      }
      loading = true;
      body.textContent = "Loading message…";
      try {
        const text = await api("ai-message?id=" + encodeURIComponent(run) + "&message=" + encodeURIComponent(event.message));
        body.textContent = text;
        loaded = true;
      } catch (e) {
        body.replaceChildren(e.message + " ", button("Retry", "quiet", load));
      } finally {
        loading = false;
      }
    }
    message.addEventListener("toggle", load);
    if (reply) {
      latestReply = () => { message.open = true; load(); };
      if (section.open) latestReply();
    }
  }
  let opened = false;
  section.addEventListener("toggle", () => {
    if (section.open && !opened) {
      latestReply?.();
      opened = true;
    }
  });
  function update(record) {
    const job = record.job;
    const text = record.draft || "";
    if (draft.textContent !== text) draft.textContent = text;
    draft.hidden = !text;
    empty.hidden = lastRole === "reply" || lastRole === "partial";
    if (lastRole === "request") {
      empty.textContent = text ? provider + " is replying…" : activeJob(job) ? "Waiting for a reply…" : "No reply was recorded for the last request.";
    } else {
      empty.textContent = activeJob(job) ? "Waiting for the first review request…" : "No conversation was recorded for this run.";
    }
  }
  return {section, append, update};
}

function runActivityStream(run, modules, conversation) {
  const section = element("details", "run-activity");
  const summary = element("summary", "", "Activity stream");
  const status = element("span", "stream-status", "Live");
  summary.append(" ", status);
  const events = element("ol", "run-events");
  events.setAttribute("role", "log");
  events.setAttribute("aria-label", "Run activity");
  const diagnostic = element("p", "overview-summary");
  section.append(summary, events, diagnostic);
  const prefixes = modules.map(m => m.target + "/").sort((a, b) => b.length - a.length);
  const dayFormat = new Intl.DateTimeFormat(undefined, {dateStyle: "long"});
  let count = 0, links, label, previousDay;
  function row(at, content) {
    const item = element("li");
    const time = element("time", "", new Date(at).toLocaleTimeString());
    time.dateTime = at;
    item.append(time, content);
    events.append(item);
  }
  function update(record) {
    status.hidden = !activeJob(record.job);
    const offset = record.offset || 0;
    const incoming = record.events || [];
    diagnostic.textContent = runFailure(record.job) || "";
    diagnostic.hidden = !diagnostic.textContent;
    for (const event of incoming.slice(Math.max(0, count - offset))) {
      count++;
      if (event.role) {
        conversation.append(event);
        continue;
      }
      const day = dayFormat.format(new Date(event.at));
      if (day !== previousDay) {
        events.append(element("li", "run-event-day", day));
        previousDay = day;
        links = null;
      }
      if (!event.note) {
        links = null;
        row(event.at, element("span", "", event.text));
        continue;
      }
      if (!links) {
        const group = element("div");
        label = element("strong", "run-finding-count");
        links = element("ul", "run-finding-links");
        group.append(label, links);
        row(event.at, group);
      }
      const item = element("li");
      item.append(findingLocationLink(event, run, prefixes));
      links.append(item);
      label.textContent = numberOf(links.childElementCount, "finding") + " saved";
    }
  }
  // The API cursor counts individual events, including each link in a group.
  return {section, update, get offset() { return count; }};
}

async function showAgents(id, index) {
  if (!review || (index === undefined && !(await canLeave()))) return;
  recordRoute({panel: "agents", run: id}, index);
  ++loadNumber;
  selectPanel("agents");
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
  setWarning(review.warning);
  let entries,
    selected,
    signature,
    runs,
    latestKey,
    listedAt = 0,
    request = 0;
  let stream, conversation, continuing = false, state, meta, findingsCount, openFindings, stop, resume, progress, skips;
  const catalog = new Set(reviewModules().map((m) => m.name));
  function showDetail(record, local) {
    const job = record.job;
    if (selected !== job.id) {
      selected = job.id;
      const title = element("div", "review-heading");
      state = element("span");
      title.append(element("h2", "", runTitle(job)), state);
      meta = element("p", "overview-summary");
      const controls = element("div", "run-actions");
      findingsCount = element("span");
      openFindings = runLink("Open Findings", {panel: "findings"});
      openFindings.classList.add("action");
      stop = cancel();
      resume = button("", "action continue-run", async () => {
        continuing = resume.disabled = true;
        try {
          await api("ai-job/continue", {method:"POST", headers:{"Content-Type":"application/json"}, body:JSON.stringify({id:job.id})});
          runs = null;
          await refreshJobStatus();
        } catch (e) {
          setWarning(e.message);
        } finally {
          continuing = false;
          resume.disabled = activeJob(lastJob);
        }
      });
      controls.append(findingsCount, openFindings, stop, resume);
      conversation = runConversation(job.id, review.aiProviders.find(p => p.id === job.provider)?.name || job.provider);
      stream = runActivityStream(job.id, record.modules || [], conversation);
      const disclosure = element("details", "run-progress");
      disclosure.open = true;
      progress = element("div");
      disclosure.append(element("summary", "", "Module progress"), progress);
      skips = element("details", "ai-skips");
      skips.open = true;
      details.replaceChildren(title, meta, controls, disclosure, skips, stream.section, conversation.section);
    }
    const focused = document.activeElement?.dataset.runAction;
    state.className = "job-state " + job.state;
    state.textContent = reviewStates[job.state] || job.state;
    const provider = review.aiProviders.find((p) => p.id === job.provider)?.name || job.provider;
    meta.textContent = [
      runName(job.id),
      noteDate.format(new Date(job.started)),
      provider,
      job.model,
      job.ended && "Ended " + noteDate.format(new Date(job.ended)),
      job.reviewed.toLocaleString() + " of " + numberOf(job.total - job.skipped, "file") + " reviewed"
    ]
      .filter(Boolean)
      .join(" · ");
    findingsCount.hidden = openFindings.hidden = !job.added;
    if (job.added) findingsCount.textContent = numberOf(job.added, "finding") + " saved";
    function cancel(module) {
      const action = button(module ? "Cancel" : "Cancel run", module ? "quiet" : "action cancel-run", () => cancelReviewJob(job.id, module));
      action.dataset.runAction = module || "run";
      action.setAttribute("aria-label", module ? "Cancel review for " + module : "Cancel run");
      return action;
    }
    resume.textContent = record.retryModules ? "Retry unfinished modules" : "Continue run";
    resume.hidden = !resumableRun(job.state);
    stop.hidden = !local || !activeJob(job);
    stop.disabled = job.state === "canceling";
    const table = element("table", "agent-table job-modules");
    table.append(tableHeader(["Module", "Status", "Files reviewed", ""]));
    for (const m of record.modules || []) {
      const row = element("tr"),
        name = element("td"),
        actions = element("td");
      if (catalog.has(m.target)) name.append(modulePathLink(m.target));
      else name.textContent = m.target;
      if (local && ["running", "queued"].includes(m.state)) actions.append(cancel(m.target));
      row.append(
        name,
        element("td", "", reviewStates[m.state] || m.state),
        element("td", "numeric", m.reviewed + " / " + (m.total - m.skipped)),
        actions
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
      const watchReply = target === selected && conversation.section.open && activeJob(data.latest?.id === target ? data.latest : summary);
      const record = await api("ai-runs?id=" + encodeURIComponent(target) + (after ? "&after=" + after : "") + (watchReply ? "&conversation=1" : ""));
      if (seq !== request || !section.isConnected) return;
      details.dataset.finished = record.job.done ? record.job.state : "";
      const local = data.latest?.id === target && activeJob(data.latest);
      const key = JSON.stringify([record.job, record.modules, local]);
      if (key !== signature) {
        showDetail(record, local);
        signature = key;
      }
      resume.disabled = continuing || activeJob(data.latest);
      stream.update(record);
      conversation.update(record);
      error.textContent = record.warning || "";
    } catch (e) {
      if (seq === request && section.isConnected) statusError(e);
    }
  }
  function statusError(e) {
    error.replaceChildren(e.message + " ", button("Retry", "quiet", refreshJobStatus));
  }
  agentsView = {
    update,
    statusError,
    dispose() {
      request++;
    }
  };
}
