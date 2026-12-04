"use strict";

async function openReview() {
  const ticket = location.hash.slice(1);
  history.replaceState(null, "", "/_open");
  const status = document.getElementById("launch-status");
  if (!ticket) {
    status.textContent = "Open the full launch link printed by vendorseal web.";
    return;
  }
  try {
    const response = await fetch("/_vendorseal/open", {
      method:"POST", headers:{Authorization:"Bearer " + ticket}, credentials:"omit", mode:"same-origin", redirect:"error"
    });
    const data = await response.json();
    if (!response.ok) throw new Error(data.error || "Could not open this review.");
    let previous;
    try { previous = JSON.parse(localStorage.getItem("vendorseal.access")); } catch {}
    if (previous?.token !== data.token || previous?.project !== data.project || !previous?.draftID) {
      localStorage.setItem("vendorseal.access", JSON.stringify({...data, draftID:crypto.randomUUID()}));
    }
    location.replace(data.project + "/modules");
  } catch (error) {
    status.textContent = "Could not authorize this browser. " + error.message;
  }
}
// A valid link pasted after an invalid one can be a same-document navigation.
window.addEventListener("hashchange", () => { if (location.hash) openReview(); });
openReview();
