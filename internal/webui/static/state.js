import {routePath} from "./routes.js";

// Keep this document bound to the review it opened, even if a different tab
// authorizes a new listener on the same origin.
export const access = (() => {
  try { return JSON.parse(localStorage.getItem("vendorseal.access")); } catch { return null; }
})();

export function routeURL(route) {
  return access.project + routePath(route);
}

export function currentRoutePath() {
  const {pathname, search} = window.location;
  if (!access || !pathname.startsWith(access.project + "/")) return null;
  return pathname.slice(access.project.length) + search;
}

export function activeJob(job) {
  return job?.state === "running" || job?.state === "canceling";
}

// Consolidated client-side state, grouped by lifecycle and concern.
export const state = {
  session: {
    review: undefined,
    revision: "",
    comparison: "",
    pendingSync: null,
    updating: false,
    epoch: 0,
    controller: new AbortController(),
    treeFiles: undefined,
    fileByPath: undefined
  },
  nav: {
    panel: "findings",
    fileScope: "changed",
    mode: "diff",
    fileLinkView: "diff",
    loadNumber: 0,
    displayedEntry: undefined,
    browserEntry: undefined,
    checkingHistory: false,
    expanded: new Set(),
    scopeModules: new Map(), // All files in the sidebar scope, including search-hidden files.
    listedFiles: [], // Search matches in sidebar order, including collapsed modules.
    populateTreeGroup: new WeakMap()
  },
  file: {
    current: undefined,
    detail: undefined,
    draft: undefined,
    notesVersion: 0,
    pendingNotes: new Map(),
    pendingMarks: new Set(),
    noticeTimer: undefined,
    sourceWindow: undefined,
    headerObserver: undefined
  },
  scans: {
    capabilities: undefined,
    vulnerabilities: undefined,
    vulnerabilityReport: undefined,
    vulnerabilityCount: undefined,
    errors: new Map(),
    // Each page belongs to one immutable review. Entries are in-flight requests or resolved paths.
    chains: new Map(),
    moduleName: undefined,
    moduleScan: undefined,
    moduleVulns: undefined,
    fullFileCapsOpen: false,
    collapsedCapFiles: new Set()
  },
  notes: {
    request: 0,
    openCount: undefined,
    scope: "all",
    module: "",
    status: "open",
    author: "all",
    findingsPanel: undefined
  },
  jobs: {
    timer: undefined,
    request: 0,
    last: undefined,
    known: false,
    aiReview: undefined,
    preferredProvider: undefined,
    agentsView: undefined,
    updateModuleToolbar: undefined,
    refreshModuleProgress: undefined,
    refreshModuleFlags: undefined,
    analyzedModules: new Set(),
    coverageError: "",
    moduleLaunchPending: false,
    redFlagsByModule: new Map()
  },
  stale: {
    files: [],
    key: "",
    dismissedKey: "",
    timer: undefined,
    request: 0,
    lastCheck: 0
  },
  modules: {
    catalog: undefined,
    lineCounts: undefined,
    lineRequest: undefined,
    pathRequests: new Map(),
    selected: undefined,
    scope: "changed",
    filter: "",
    sort: "Module",
    descending: false
  }
};

// Navigation and session orchestration callbacks populated once by app.js.
export const actions = {};
