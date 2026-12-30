import {access, actions, state} from "./state.js";

export async function apiResponse(path, options) {
  if (!access?.token) throw new Error("Open the launch link printed by vendorseal, then reload this tab.");
  const headers = {...options?.headers, Authorization: "Bearer " + access.token};
  if (state.session.comparison && !headers["X-Vendorseal-Comparison"] && options?.method === "POST" &&
      (path === "reviewed" || path === "notes" || path === "ai-review")) {
    headers["X-Vendorseal-Comparison"] = state.session.comparison;
  }
  const response = await fetch("/_vendorseal/api/" + path, {
    ...options, headers,
    credentials: "omit", mode: "same-origin", redirect: "error"
  });
  const rev = response.headers?.get?.("X-Vendorseal-Revision") || "";
  // Responses from requests that started before a switch can arrive late.
  if (response.status !== 401 && !options?.skipRevisionSync && state.session.revision &&
      Number(rev) > Number(state.session.revision) &&
      path !== "review" && path !== "reload" && path !== "target") {
    actions.syncReloadedReview(rev, response.headers.get("X-Vendorseal-Comparison") || "");
  }
  if (!response.ok) {
    const body = await response.json().catch(() => ({}));
    throw new Error(body.error || "Request failed (" + response.status + ").", {cause: response});
  }
  return response;
}

export async function api(path, options) {
  return (await apiResponse(path, options)).json();
}
