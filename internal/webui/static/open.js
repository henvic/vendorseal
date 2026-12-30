"use strict";

const statusLine = document.getElementById("launch-status");
const project = document.getElementById("launch-project");
const steps = document.getElementById("launch-steps");
const recovery = document.getElementById("launch-recovery");
const retry = document.getElementById("launch-retry");
const copy = document.getElementById("launch-copy");
const code = document.getElementById("launch-code");
let attempt = 0;

function showProgress(data) {
  project.textContent = decodeURIComponent(data.project.slice(1));
  steps.hidden = false;
  let complete = true;
  for (const step of steps.children) {
    if (step.dataset.stage === "working") {
      step.textContent = data.rangeMode ? "Preparing target dependencies" : "Preparing working dependencies";
    }
    const current = step.dataset.stage === data.stage;
    if (current) complete = false;
    step.className = complete ? "done" : current && data.issue ? "failed" : "";
    if (current && !data.issue) {
      step.setAttribute("aria-current", "step");
      statusLine.textContent = step.textContent;
    } else {
      step.removeAttribute("aria-current");
    }
  }
}

function showIssue(issue, ticket) {
  statusLine.className = "problem";
  statusLine.textContent = issue.title;
  document.getElementById("launch-hint").textContent = issue.hint || "";
  document.getElementById("launch-command").hidden = !issue.command;
  code.textContent = issue.command || "";
  copy.textContent = "Copy";
  document.getElementById("launch-output").textContent = issue.details;
  document.getElementById("launch-details").open = !issue.hint;
  retry.onclick = () => openReview(ticket, issue.retry);
  recovery.hidden = false;
}

copy.onclick = async () => {
  const request = attempt;
  try {
    await navigator.clipboard.writeText(code.textContent);
    if (request === attempt) copy.textContent = "Copied";
  } catch {
    if (request !== attempt) return;
    window.getSelection().selectAllChildren(code);
    copy.textContent = "Copy manually";
  }
};

async function openReview(ticket = location.hash.slice(1), retryID = "") {
  const request = ++attempt;
  history.replaceState(null, "", "/_open");
  recovery.hidden = true;
  retry.onclick = null;
  if (!retryID) {
    steps.hidden = true;
    project.textContent = "";
  }
  statusLine.className = "";
  statusLine.textContent = "Opening your local review…";
  if (!ticket) {
    statusLine.textContent = "Open the full launch link printed by vendorseal.";
    return;
  }
  let stage;
  try {
    while (request === attempt) {
      const path = "/_vendorseal/open" + (retryID ? "?retry=" + encodeURIComponent(retryID) : "");
      retryID = "";
      const response = await fetch(path, {
        method:"POST", headers:{Authorization:"Bearer " + ticket}, credentials:"omit", mode:"same-origin", redirect:"error"
      });
      let data, parsed = false;
      try {
        data = await response.json();
        parsed = Boolean(data && typeof data === "object");
      } catch {}
      if (request !== attempt) return;
      if (!response.ok) throw new Error((parsed && data.error) || ("Unexpected server response (HTTP " + response.status + ")."));
      if (!parsed) throw new Error("Received an invalid response from Vendorseal.");
      if (data.stage) {
        if (stage !== data.stage || data.issue) showProgress(data);
        stage = data.stage;
        if (data.issue) {
          showIssue(data.issue, ticket);
          return;
        }
        await new Promise(resolve => setTimeout(resolve, 300));
        continue;
      }
      if (typeof data.token !== "string" || !data.token || typeof data.project !== "string" || !data.project.startsWith("/")) {
        throw new Error("Received an invalid response from Vendorseal.");
      }
      let previous;
      try { previous = JSON.parse(localStorage.getItem("vendorseal.access")); } catch {}
      if (previous?.token !== data.token || previous?.project !== data.project || !previous?.draftID) {
        localStorage.setItem("vendorseal.access", JSON.stringify({...data, draftID:crypto.randomUUID()}));
      }
      location.replace(data.project + "/modules");
      return;
    }
  } catch (error) {
    if (request !== attempt) return;
    steps.hidden = true;
    statusLine.className = "problem";
    statusLine.textContent = stage ? "Lost contact with Vendorseal. Check the terminal and reopen the launch link." :
      "Could not open this review. " + error.message;
  }
}
// A valid link pasted after an invalid one can be a same-document navigation.
window.addEventListener("hashchange", () => { if (location.hash) openReview(); });
openReview();
