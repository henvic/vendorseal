"use strict";

function validRoutePart(part) {
  return part !== "" && part !== "." && part !== ".." && !/[/\p{Cc}\p{Cs}]/u.test(part);
}

function validRouteNote(id) {
  return typeof id === "string" && /^[A-Za-z0-9_-]{1,64}$/u.test(id);
}

// Paths beneath the project root identify entries in the review index. Encode each
// component separately so slashes stay readable and filename punctuation is data.
const runIDPattern = /^[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}$/u;

function routePath(route) {
  const {panel, path, view, note, line, old} = route ?? {};
  if (route?.redFlags !== undefined) {
    if (panel !== "findings" || [route.run, path, view, note, line, old].some(value => value !== undefined) ||
        typeof route.redFlags !== "string" || !route.redFlags.split("/").every(validRoutePart)) return null;
    return "/findings?redFlags=" + encodeURIComponent(route.redFlags);
  }
  if (route?.run !== undefined) {
    if (!runIDPattern.test(route.run) || path !== undefined || view !== undefined || line !== undefined || old !== undefined) return null;
    if (panel === "agents" && note === undefined) return "/agents/" + route.run;
    if (panel !== "findings" || note !== undefined && !validRouteNote(note)) return null;
    return "/findings?" + (route.filtered ? "run=" : "from=") + route.run + (note ? "&note="+note : "");
  }
  let target = "";
  if (line !== undefined || old !== undefined) {
    if (note !== undefined || !Number.isSafeInteger(line) || line < 1 ||
        (old !== undefined && typeof old !== "boolean")) return null;
    target = "&line=" + (old ? "base-" : "working-") + line;
  } else if (note !== undefined) {
    if (!validRouteNote(note)) return null;
    target = "&note=" + note;
  }
  if (target && (panel !== "file" || view === undefined)) return null;
  if (["modules", "agents", "findings", "files"].includes(panel)) {
    return path === undefined && view === undefined ? "/" + panel : null;
  }
  if (panel !== "file" && panel !== "module" || typeof path !== "string") return null;
  if (view !== undefined && (panel !== "file" || view !== "diff" && view !== "full")) return null;
  const parts = path.split("/");
  if (!parts.every(validRoutePart)) return null;
  return (panel === "file" ? "/files/" : "/modules/") + parts.map(encodeURIComponent).join("/") +
    (view === undefined ? "" : "?view=" + view + target);
}

function parseRoute(pathAndQuery) {
  if (pathAndQuery === "" || pathAndQuery === "/modules") return {panel: "modules"};
  if (pathAndQuery === "/agents") return {panel: "agents"};
  if (pathAndQuery === "/findings") return {panel: "findings"};
  if (pathAndQuery === "/files") return {panel: "files"};
  if (typeof pathAndQuery !== "string") return null;
  const run = /^\/agents\/([a-f0-9-]+)$/u.exec(pathAndQuery);
  if (run && runIDPattern.test(run[1])) return {panel:"agents",run:run[1]};
  const flagged = /^\/findings\?redFlags=([^&#?]+)$/u.exec(pathAndQuery);
  if (flagged) {
    try {
      const route = {panel: "findings", redFlags: decodeURIComponent(flagged[1])};
      return routePath(route) ? route : null;
    } catch { return null; }
  }
  const from = /^\/findings\?(from|run)=([a-f0-9-]+)(?:&note=([A-Za-z0-9_-]{1,64}))?$/u.exec(pathAndQuery);
  if (from && runIDPattern.test(from[2])) {
    const route = {panel:"findings",run:from[2]};
    if (from[1] === "run") route.filtered = true;
    if (from[3]) route.note = from[3];
    return route;
  }
  const match = /^\/(files|modules)\/([^?#]+)(?:\?view=(diff|full)(?:&(note|line)=([^&#?]+))?)?$/u.exec(pathAndQuery);
  if (!match) return null;
  const [, collection, path, view, kind, value] = match;
  if (collection === "modules" && view) return null;
  try {
    const parts = path.split("/").map(decodeURIComponent);
    if (!parts.every(validRoutePart)) return null;
    const route = {panel: collection === "files" ? "file" : "module", path: parts.join("/")};
    if (view) route.view = view;
    if (kind === "note") {
      if (!validRouteNote(value)) return null;
      route.note = value;
    } else if (kind === "line") {
      const position = /^(base|working)-([1-9][0-9]*)$/u.exec(value);
      if (!position || !Number.isSafeInteger(Number(position[2]))) return null;
      route.line = Number(position[2]);
      if (position[1] === "base") route.old = true;
    }
    return route;
  } catch {
    return null; // Invalid percent escape or UTF-8.
  }
}
