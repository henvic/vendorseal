import {api} from "./api.js";
import {byId, element, setPressed, switcher} from "./dom.js";

const exportSectionOrder = ["redFlags", "vulns", "openNotes", "caps", "changes", "resolved"];

function appendSpans(parent, spans) {
  for (const span of spans || []) {
    if (span.code) parent.append(element("code", "", span.text));
    else if (span.strong) parent.append(element("strong", "", span.text));
    else parent.append(span.text);
  }
}

function exportChoices(data) {
  const byKey = new Map((data.scans?.choices || []).map(c => [c.key, c]));
  return (data.choices || []).map(c => byKey.get(c.key) || c);
}

// Render Go-prepared redacted sections as safe textContent-only DOM and join
// their pre-rendered Markdown blocks without re-implementing escaping in JS.
export function exportReport(data, include) {
  const rendered = document.createDocumentFragment();
  rendered.append(element("h2", "", "Dependency review"));
  const comp = element("p");
  appendSpans(comp, data.comparison);
  rendered.append(comp);

  rendered.append(element("h3", "", "Review coverage"));
  const list = element("ul");
  for (const spans of [...(data.coverage || []), ...(data.scans?.coverage || [])]) {
    const item = element("li");
    appendSpans(item, spans);
    list.append(item);
  }
  rendered.append(list);

  const byID = new Map();
  for (const s of data.sections || []) byID.set(s.id, s);
  for (const s of data.scans?.sections || []) byID.set(s.id, s);

  const coverageMD = [data.coverageMarkdown, data.scans?.coverageMarkdown].filter(Boolean).join("\n");
  const blocks = ["## Dependency review", data.comparisonMarkdown || "", "### Review coverage\n\n" + coverageMD];

  for (const id of exportSectionOrder) {
    const s = byID.get(id);
    if (!s || !include[s.key]) continue;
    blocks.push(s.markdown);
    const label = s.title + " (" + s.count + ")";
    let parent = rendered;
    if (s.collapse) {
      const details = element("details");
      details.dataset.section = s.title;
      details.append(element("summary", "", label));
      rendered.append(details);
      parent = details;
    } else {
      rendered.append(element("h3", "", label));
    }
    if (s.columns?.length) {
      const asCode = new Set(s.codeCols || []);
      const tbl = element("table");
      const header = element("tr");
      for (const col of s.columns) header.append(element("th", "", col));
      tbl.append(header);
      for (const cells of s.rows || []) {
        const tr = element("tr");
        cells.forEach((val, i) => {
          const td = element("td");
          if (asCode.has(i) && val !== "" && val !== "—") {
            const code = element("code", "", val);
            const at = val.lastIndexOf("@");
            if (s.columns[i] === "Dependency" && at > 0) {
              code.replaceChildren(val.slice(0, at), element("wbr"), val.slice(at));
            }
            td.append(code);
          } else {
            td.textContent = val;
          }
          tr.append(td);
        });
        tbl.append(tr);
      }
      const wrap = element("div", "export-table");
      wrap.append(tbl);
      parent.append(wrap);
    } else {
      for (const n of s.notes || []) {
        const p = element("p");
        p.append(element("code", "", n.location), " · " + n.author);
        parent.append(p, element("blockquote", "", n.text));
      }
    }
  }
  return {rendered, markdown: blocks.join("\n\n") + "\n"};
}

export function openExport() {
  const dialog = byId("export-dialog");
  const status = byId("export-status"), preview = byId("export-preview");
  const rendered = byId("export-rendered"), raw = byId("export-markdown");
  const copy = byId("copy-md"), toggle = byId("export-toggle"), options = byId("export-options");
  const controller = new AbortController();
  const {signal} = controller;
  if (!CSS.supports("position-area", "top span-left")) {
    const position = () => {
      const rect = copy.getBoundingClientRect();
      options.style.right = (document.documentElement.clientWidth - rect.right) + "px";
      options.style.bottom = (window.innerHeight - rect.top) + "px";
    };
    options.addEventListener("beforetoggle", position, {signal});
    window.addEventListener("resize", position, {signal});
  }
  const include = {open: true, vulns: true, caps: true, changes: true, resolved: false};
  let data, timer;
  const format = switcher("Preview format", [["rendered", "Rendered"], ["markdown", "Markdown"]], "rendered", show);
  function show(mode) {
    setPressed(format, mode);
    raw.hidden = mode !== "markdown";
    rendered.hidden = !raw.hidden;
    preview.scrollTop = 0;
  }
  function scanning() {
    return Boolean(data.scans?.scanning);
  }
  function update(notice = "") {
    const expanded = new Set([...rendered.querySelectorAll("details[open]")].map(d => d.dataset.section));
    const report = exportReport(data, include);
    rendered.replaceChildren(report.rendered);
    for (const d of rendered.querySelectorAll("details")) d.open = expanded.has(d.dataset.section);
    raw.textContent = report.markdown;
    status.textContent = scanning() ? "Scanning… Results update automatically." : notice;
  }
  function refresh(notice = "") {
    let first = true;
    for (const {key, label, count, attention, disabled} of exportChoices(data)) {
      const id = "export-" + key;
      let input = byId(id), meta = byId(id + "-count");
      if (!input) {
        input = element("input");
        input.type = "checkbox";
        input.id = id;
        input.onchange = () => {
          include[key] = input.checked;
          update();
        };
        meta = element("span");
        meta.id = input.id + "-count";
        const option = element("label");
        option.append(input, label, meta);
        byId("export-sections").append(option);
      }
      input.disabled = Boolean(disabled);
      input.checked = !disabled && include[key];
      input.autofocus = first && !disabled;
      if (!disabled) first = false;
      meta.textContent = count;
      meta.classList.toggle("attention", Boolean(attention));
    }
    update(notice);
  }
  async function load() {
    try {
      const result = await api(data ? "summary?scans=1" : "summary", {signal});
      if (signal.aborted || !dialog.open) return;
      if (!data) {
        data = result;
        byId("export-context").textContent = data.module
          ? "Includes " + data.module + " only, regardless of Findings filters."
          : "Includes the entire comparison, regardless of Findings filters.";
        refresh();
      } else if (result.capslock !== data.scans.capslock || result.govulncheck !== data.scans.govulncheck) {
        data.scans = result;
        refresh("Preview updated with latest scan results.");
      }
      if (scanning()) timer = setTimeout(load, 2000);
      toggle.disabled = copy.disabled = false;
    } catch (error) {
      if (signal.aborted) return;
      options.hidePopover();
      byId("export-context").textContent = "Review unavailable";
      byId("export-sections").replaceChildren();
      rendered.replaceChildren();
      raw.textContent = "";
      toggle.disabled = copy.disabled = true;
      status.textContent = error.cause?.status === 409
        ? "Files changed on disk. Reload the comparison before exporting."
        : "Could not load the review. Reopen this dialog to retry.";
    }
  }

  byId("export-format").replaceChildren(format);
  show("rendered");
  byId("export-context").textContent = "Preparing review…";
  byId("export-sections").replaceChildren();
  rendered.replaceChildren();
  raw.textContent = status.textContent = "";
  toggle.disabled = copy.disabled = true;
  copy.onclick = async () => {
    const markdown = raw.textContent;
    try {
      await navigator.clipboard.writeText(markdown);
      if (!signal.aborted && markdown === raw.textContent) status.textContent = "Markdown copied.";
    } catch {
      if (signal.aborted) return;
      show("markdown");
      preview.focus();
      window.getSelection()?.selectAllChildren(raw);
      status.textContent = "Clipboard unavailable. Copy the selected Markdown.";
    }
  };
  dialog.onclose = () => {
    controller.abort();
    clearTimeout(timer);
    options.hidePopover();
    copy.onclick = dialog.onclose = null;
    byId("export-sections").replaceChildren();
    byId("export-format").replaceChildren();
    rendered.replaceChildren();
    raw.textContent = "";
  };
  dialog.showModal();
  load();
}
