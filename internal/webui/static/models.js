import {api} from "./api.js";
import {button, byId, confirmDialog, element, numberOf} from "./dom.js";
import {state} from "./state.js";

export function preference(key, value) {
  try {
    if (value !== undefined) localStorage.setItem("vendorseal.ai." + key, value);
    return localStorage.getItem("vendorseal.ai." + key) ?? null;
  } catch { return null; }
}

// Share in-flight and successful catalog requests across review forms.
const modelCatalogs = new Map();
export function modelsForProvider(id, refresh = false) {
  const cached = modelCatalogs.get(id);
  if (cached && (!refresh || !cached.settled)) return cached.promise;
  const entry = {settled: false};
  entry.promise = api("ai-models?" + new URLSearchParams({provider: id})).then(models => {
    if (!models?.length) {
      const err = new Error("No models found. Check that the server is running and has a chat model installed.");
      err.emptyCatalog = true;
      throw err;
    }
    entry.settled = true;
    return models;
  }).catch(error => {
    if (modelCatalogs.get(id) === entry) modelCatalogs.delete(id);
    throw error;
  });
  modelCatalogs.set(id, entry);
  return entry.promise;
}

// Each tier tries families in order, then prefers the newest matching version.
// Antigravity's CLI includes the reasoning level in the ID. The direct Gemini
// API lists base IDs instead. Only offer the exact IDs returned by the account.
const modelFamilies = {
  codex: [
    [/^gpt-(?:6(?:\.\d+)?-sol|5\.6-sol|5(?:\.\d+)?-mini)$/, /^gpt-4\.1-mini$/],
    [/^gpt-(?:6(?:\.\d+)?-astra|5(?:\.\d+)?)$/, /^gpt-5(?:\.\d+)?-codex$/, /^gpt-4\.1$/]
  ],
  claude: [
    [/^sonnet$/, /^claude-sonnet-\d+-\d{1,2}$/],
    [/^opus$/, /^claude-opus-\d+-\d{1,2}$/]
  ],
  agy: [
    [/^gemini-helium(?:-high)?$/, /^gemini-4-hydrogen(?:-high)?$/, /^gemini-\d+(?:\.\d+)?-flash$/],
    [/^gemini-4-neon-xhigh$/, /^gemini-4-neon(?:-high)?$/, /^gemini-4-carbon(?:-high)?$/,
      /^gemini-helium-xhigh$/, /^gemini-4-hydrogen-xhigh$/, /^gemini-\d+(?:\.\d+)?-pro$/]
  ],
  agent: [
    [/^composer(?:-\d+(?:\.\d+)?)?$/],
    [/^(?:(?:claude-)?opus-\d+[.-]\d{1,2}|claude-\d+\.\d+-opus)$/]
  ]
};
const modelTiers = ["Recommended", "Highest quality"];

function compareModelsByVersion(a, b) {
  const av = a.id.match(/\d+/g)?.map(Number) || [];
  const bv = b.id.match(/\d+/g)?.map(Number) || [];
  for (let i = 0, len = Math.max(av.length, bv.length); i < len; i++) {
    const diff = (bv[i] ?? 0) - (av[i] ?? 0);
    if (diff) return diff;
  }
  return b.id.localeCompare(a.id, "en", {numeric: true});
}

export function modelShortlist(provider, models) {
  const picks = new Map();
  modelFamilies[provider]?.forEach((patterns, i) => {
    for (const pattern of patterns) {
      const matches = models.filter(m => pattern.test(m.id));
      if (!matches.length) continue;
      matches.sort(compareModelsByVersion);
      picks.set(matches[0], modelTiers[i]);
      break;
    }
  });
  return picks;
}

function modelPrefKey(provider) {
  const api = provider.auth === "API key" || provider.auth === "Local server";
  return "model." + provider.id + (api ? ".api" : ".cli");
}

function legacyModelPref(provider, saved) {
  if (saved != null) return null;
  const legacy = preference("model." + provider.id);
  if (legacy == null || (legacy === "" && provider.auth === "API key")) return null;
  return legacy;
}

function savedModelID(saved) {
  return saved?.startsWith("custom ") ? saved.slice(7) : saved || "";
}

// Same syntax as review.ValidModel. The server validates every submitted ID.
function validModelID(id) {
  return /^[A-Za-z0-9][A-Za-z0-9._:/@+=,\[\]-]{0,127}$/.test(id);
}

export function canRunProvider(provider, model) {
  return Boolean(provider && !provider.unavailable && (!provider.requiresModel || model));
}

// Keep the stored authentication values stable across saved and resumed runs.
export function authLabel(auth) {
  if (auth === "CLI sign-in") return "via CLI";
  if (auth === "API key") return "via API key";
  return auth;
}

const cliAcknowledged = new Set();

function externalLink(href, label) {
  const link = element("a", "", label + " ↗");
  link.href = href;
  link.target = "_blank";
  link.rel = "noopener noreferrer";
  return link;
}

function cliWarningCopy(id) {
  const code = key => element("code", "", key);
  switch (id) {
    case "claude":
      return {
        company: "Anthropic",
        usage: "Large reviews can quickly use up your plan’s allowance. Anthropic restricts how third-party tools handle subscription credentials and OAuth tokens.",
        api: ["For direct API billing, restart Vendorseal with ", code("ANTHROPIC_API_KEY"), " set."],
        terms: externalLink("https://code.claude.com/docs/en/legal-and-compliance", "Legal guidance")
      };
    case "codex":
      return {
        company: "OpenAI",
        usage: "Depending on how you signed in to Codex, this review may use your ChatGPT plan allowance or incur API charges.",
        api: ["To use the API directly, restart Vendorseal with ", code("CODEX_API_KEY"), " or ", code("OPENAI_API_KEY"), " set."],
        terms: externalLink("https://openai.com/policies/terms-of-use/", "OpenAI terms")
      };
    case "agy":
      return {
        company: "Google",
        usage: "This review counts toward your Antigravity usage limits. Your Antigravity account’s telemetry setting applies to every review.",
        api: ["To use the Gemini API directly, restart Vendorseal with ", code("GEMINI_API_KEY"), " set."],
        terms: externalLink("https://antigravity.google/terms", "Antigravity terms")
      };
    case "agent":
      return {
        company: "Cursor",
        usage: "This review counts toward your Cursor plan limits. Your settings or your team’s policy determine whether Privacy Mode is on.",
        api: ["For automation, set ", code("CURSOR_API_KEY"), " before starting Vendorseal. Cursor still uses the CLI."],
        terms: externalLink("https://cursor.com/terms-of-service", "Cursor terms")
      };
    default:
      return {usage: "Your plan’s usage limits and terms of service apply.", api: [], terms: ""};
  }
}

export function acknowledgeCLI(provider) {
  if (!provider) return;
  cliAcknowledged.add(provider.id);
  preference("cliAck." + provider.id, "1");
}

export function needsCLIConfirmation(provider) {
  if (!provider || provider.auth !== "CLI sign-in") return false;
  if (cliAcknowledged.has(provider.id) || preference("cliAck." + provider.id) === "1") {
    cliAcknowledged.add(provider.id);
    return false;
  }
  return Boolean(byId("cli-review-dialog"));
}

export async function confirmCLIReview(provider, model, scope) {
  if (!needsCLIConfirmation(provider)) return true;
  const dialog = byId("cli-review-dialog");
  if (dialog.open) return false;
  const name = provider.name || provider.id;
  const copy = cliWarningCopy(provider.id);
  const title = byId("cli-review-title");
  title.textContent = "Review via " + name + " CLI?";
  const summary = byId("cli-review-scope");
  summary.replaceChildren(element("strong", "", model || "Provider default"), " · ", element("span", "", scope));
  summary.title = summary.textContent;
  const sending = element("p");
  sending.append("Your local ", element("code", "", provider.id), " CLI will send the selected code to " + (copy.company || name) + ".");
  byId("cli-review-description").replaceChildren(sending, element("p", "", copy.usage));
  byId("cli-review-key").hidden = !copy.api.length;
  byId("cli-review-api").replaceChildren(...copy.api);
  byId("cli-review-terms").replaceChildren(copy.terms);
  const decision = confirmDialog("cli-review-dialog", "cancel-cli-review", "confirm-cli-review");
  // When the whole dialog scrolls, autofocus on Cancel would skip the warning.
  if (dialog.scrollHeight - dialog.clientHeight > 1) {
    title.focus({preventScroll: true});
    dialog.scrollTop = 0;
  }
  const body = byId("cli-review-body");
  body.scrollTop = 0;
  const syncScrollTabIndex = () => {
    if (body.scrollHeight - body.clientHeight > 1) body.setAttribute("tabindex", "0");
    else body.removeAttribute("tabindex");
  };
  syncScrollTabIndex();
  const observer = new ResizeObserver(syncScrollTabIndex);
  observer.observe(body);
  const confirmed = await decision;
  observer.disconnect();
  body.removeAttribute("tabindex");
  return confirmed;
}

export function aiProviderFields(updateProvider) {
  const controls = element("div", "ai-controls");
  const feedback = element("p");
  feedback.setAttribute("aria-live", "polite");
  const field = element("div", "model-field");
  const model = element("button", "model-toggle");
  model.type = "button";
  model.setAttribute("aria-label", "Model");
  model.setAttribute("aria-expanded", "false");
  model.setAttribute("aria-haspopup", "dialog");
  const menu = element("div", "model-menu");
  menu.popover = "auto";
  menu.setAttribute("role", "dialog");
  menu.setAttribute("aria-label", "Choose model");
  model.popoverTargetElement = menu;
  field.append(element("span", "", "Model"), model, menu);
  controls.append(field);

  const providers = state.session.review.aiProviders.map(p => {
    const saved = preference(modelPrefKey(p));
    return {...p, models: [], picks: new Map(), saved, legacy: legacyModelPref(p, saved)};
  });
  const available = providers.filter(p => !p.unavailable);
  const probes = available.filter(p => p.autoDiscover);
  const invalidLocal = providers.find(p => p.id === "local" && p.unavailable);
  const preferred = preference("provider") || state.jobs.preferredProvider;
  let provider = available.find(p => p.id === preferred) || available[0];
  let selected, back, refreshPanel, chosen = false;
  // An empty ID deliberately omits --model. A missing selection blocks submission.
  const cliDefault = {id: "", name: "Provider default"};

  function syncSaved(p) {
    const saved = preference(modelPrefKey(p));
    if (saved != null) {
      p.saved = saved;
      p.legacy = null;
    } else if (p.saved == null) {
      p.legacy = legacyModelPref(p, null);
    }
  }

  function syncActiveProvider() {
    if (chosen || model.disabled) return false;
    let changed = false;
    const storedProvider = preference("provider");
    if (storedProvider && storedProvider !== provider?.id) {
      const next = available.find(item => item.id === storedProvider);
      if (next) {
        provider = next;
        state.jobs.preferredProvider = next.id;
        changed = true;
      }
    }
    for (const item of available) {
      const beforeSaved = item.saved, beforeLegacy = item.legacy;
      syncSaved(item);
      if (item === provider && (item.saved !== beforeSaved || item.legacy !== beforeLegacy)) changed = true;
    }
    return changed;
  }

  function selection() {
    const {saved, legacy, models, picks} = provider;
    const fallback = provider.requiresModel ? null : cliDefault;
    if (saved === "" && fallback) return fallback;
    if (!saved) {
      if (legacy === "" && fallback) return fallback;
      if (legacy) {
        const id = savedModelID(legacy);
        if (models.length) feedback.textContent = "Saved model “" + id + "” isn’t listed. Choose a model or enter its ID.";
        return null;
      }
      return picks.keys().next().value || (models.length === 1 ? models[0] : fallback);
    }
    // Spaces cannot occur in a valid ID. Preserve existing bare preferences
    // and distinguish a deliberate override from a retired catalog entry.
    const custom = saved.startsWith("custom ");
    const id = savedModelID(saved);
    const listed = models.find(m => m.id === id);
    if (listed) return listed;
    if (custom && validModelID(id)) return {id, name: id, custom: true};
    if (models.length) feedback.textContent = "Saved model “" + id + "” isn’t listed. Choose a model or enter its ID.";
    return null;
  }

  function source(p) {
    const label = element("span", "model-source", p.name);
    if (p.auth === "API key") label.append(element("span", "model-tag", "API key"));
    return label;
  }

  function renderSelection() {
    feedback.textContent = "";
    if (!provider) {
      model.disabled = true;
      model.textContent = "Unavailable";
      feedback.textContent = ["No AI provider is available.", ...providers.map(p => p.unavailable)].join(" ");
      return;
    }
    const probing = Boolean(provider.autoDiscover && !provider.models.length && probes.some(p => p.loading));
    if (probing) {
      feedback.textContent = "Looking for local models…";
    } else if (provider.autoDiscover && probes.every(p => p.error)) {
      const hint = probes.find(p => !p.emptyCatalog)?.error || invalidLocal?.unavailable ||
        "No local chat models found. Start Ollama or LM Studio and install a chat model.";
      feedback.replaceChildren(hint + " ", button("Retry", "quiet", () => {
        for (const p of probes) {
          p.error = "";
          p.emptyCatalog = false;
        }
        discover();
      }));
    } else if (provider.loading && !provider.models.length) {
      feedback.textContent = "Loading models from " + provider.name + "…";
    } else if (provider.error) {
      showError(feedback, provider);
    }
    selected = selection();
    const name = selected?.name || "Choose a model";
    model.value = selected?.id || "";
    model.title = (model.value || name) + " · " + provider.name;
    model.setAttribute("aria-busy", String(Boolean((provider.loading && !provider.models.length) || probing)));
    const description = [name, provider.name, authLabel(provider.auth), provider.picks.get(selected)];
    model.setAttribute("aria-description", description.filter(Boolean).join(" · "));
    model.replaceChildren(element("span", "model-name", name), source(provider));
  }

  // Browsing, searching, and editing a custom ID never change the review target.
  function choose(p, item) {
    chosen = true;
    provider = p;
    state.jobs.preferredProvider = p.id;
    preference("provider", p.id);
    p.legacy = null;
    p.saved = item.custom ? "custom " + item.id : item.id;
    preference(modelPrefKey(p), p.saved);
    renderSelection();
    dismiss();
    updateProvider();
  }

  function dismiss() {
    menu.hidePopover();
    model.focus({preventScroll: true});
  }

  function showError(container, p) {
    container.replaceChildren(p.error + " ", button("Retry", "quiet", () => {
      p.error = "";
      p.emptyCatalog = false;
      discover(p);
    }));
  }

  // Load the active tool with the form. When a local server is the default,
  // probe both in parallel so a missing Ollama installation can't hide LM Studio.
  // Opening the picker requests all other catalogs independently.
  async function discover(target, refresh = false) {
    if (!state.session.review) return;
    if (!target && syncActiveProvider()) {
      renderSelection();
      updateProvider();
    }
    if (!target && provider?.autoDiscover) {
      for (const candidate of probes) if (candidate !== provider) discover(candidate, refresh);
    }
    const p = target || provider;
    if (!p || p.unavailable || p.loading || ((p.models.length || p.error) && !refresh)) return;
    const epoch = state.session.epoch;
    p.loading = true;
    if ((p === provider && !p.models.length) || (p.autoDiscover && provider?.autoDiscover && !provider.models.length)) renderSelection();
    refreshPanel?.(p);
    try {
      const models = await modelsForProvider(p.id, refresh);
      if (epoch !== state.session.epoch || !state.session.review) return;
      if (model.disabled) {
        if (p === provider) {
          model.setAttribute("aria-busy", "false");
          feedback.textContent = "";
        }
        return;
      }
      p.error = "";
      p.emptyCatalog = false;
      p.models = models;
      p.picks = modelShortlist(p.id, models);
      if (!chosen) {
        if (!target && p === provider && controls.isConnected) syncActiveProvider();
        else syncSaved(p);
      }
      if (p.saved == null && p.legacy != null) {
        const key = modelPrefKey(p);
        const current = preference(key);
        if (current != null) {
          p.saved = current;
          p.legacy = null;
        } else if (p.legacy === "" && !p.requiresModel) {
          p.saved = "";
          p.legacy = null;
          if (controls.isConnected) preference(key, "");
        } else {
          const listed = models.find(m => m.id === savedModelID(p.legacy));
          if (listed) {
            p.saved = listed.id;
            p.legacy = null;
            if (controls.isConnected) preference(key, p.saved);
          }
        }
      }
    } catch (error) {
      if (epoch !== state.session.epoch || !state.session.review) return;
      if (model.disabled) {
        if (p === provider) {
          model.setAttribute("aria-busy", "false");
          feedback.textContent = "";
        }
        return;
      }
      p.models = [];
      p.picks = new Map();
      p.emptyCatalog = Boolean(error.emptyCatalog);
      p.error = "Couldn’t load the model list.";
      if (p.auth === "Local server") {
        p.error = error.message;
      } else if (error.message.includes("authentication failed")) {
        p.error = p.auth === "API key" ? "Check your API key and model access." : "Sign in to " + p.name + " to see its models.";
      } else if (/sign in|login|OPENAI_API_KEY|ANTHROPIC_API_KEY|GEMINI_API_KEY|CURSOR_API_KEY|CODEX_HOME/i.test(error.message)) {
        p.error = error.message;
      }
      if (!chosen) {
        if (!target && p === provider && controls.isConnected) syncActiveProvider();
        else syncSaved(p);
      }
    } finally {
      p.loading = false;
    }
    // A user-selected server stays selected even if its catalog is offline.
    // Only an implicit default may switch to a different detected local server.
    if (p.autoDiscover && provider?.autoDiscover && provider.error && !chosen &&
        provider.id !== preferred && !provider.saved && !provider.legacy) {
      provider = probes.find(item => item.models.length) || provider;
    }
    if (p === provider || (p.autoDiscover && provider?.autoDiscover)) {
      renderSelection();
      updateProvider();
    } else if (!target && !chosen && provider && controls.isConnected) {
      renderSelection();
      updateProvider();
      discover(provider);
    }
    refreshPanel?.(p);
  }

  function option(p, item, full = false) {
    const row = button("", "model-option", () => choose(p, item));
    row.value = item.id;
    row.dataset.provider = p.id;
    row.title = item.id || item.name;
    row.setAttribute("aria-pressed", String(p === provider && item.id === selected?.id));
    const copy = element("span", "model-copy");
    const title = element("span", "model-title");
    title.append(element("span", "", item.name));
    copy.append(title);
    row.append(copy);
    if (full) {
      const tier = p.picks.get(item);
      if (tier) title.append(element("span", tier === modelTiers[0] ? "model-tag recommended" : "model-tag", tier));
      if (item.id) copy.append(element("span", "model-id", item.id));
    } else {
      row.append(source(p));
    }
    return row;
  }

  function customButton(p, search) {
    return button("Custom model ID…", "model-link model-custom", () => showCustom(p || provider, search?.value));
  }

  function directCatalog(target = provider) {
    return target === provider && provider.models.length && !provider.picks.size &&
      available.every(p => p === provider || (p.autoDiscover && p.error));
  }

  function showChoices() {
    if (directCatalog()) return showCatalog(provider);
    back = null;
    const groups = element("div", "model-groups");
    const browse = button("Browse by provider", "model-link model-browse", () => showProviders(provider));
    menu.replaceChildren(groups, browse, customButton());
    function group(label, rows) {
      if (!rows.length) return;
      const section = element("div", "model-group");
      section.setAttribute("role", "group");
      section.setAttribute("aria-label", label);
      section.append(element("div", "model-heading", label), ...rows);
      groups.append(section);
    }
    refreshPanel = () => {
      if (directCatalog() && !groups.querySelector(".model-option")) return showCatalog(provider);
      const focus = document.activeElement;
      const restore = groups.contains(focus);
      groups.replaceChildren();
      const hasPicks = available.some(p => p.picks.size);
      const loading = available.some(p => p.loading && !p.error && !p.models.length);
      const fallback = [];
      for (const p of available) {
        if (p.auth === "Local server") {
          for (const item of p.models) fallback.push([p, item]);
        } else if (!hasPicks && !loading && p.models.length) {
          fallback.push([p, p.models[0]]);
        }
      }
      const inFallback = selected && fallback.some(([p, item]) => p === provider && item === selected);
      if (selected && !provider.picks.has(selected) && !inFallback) group("Selected", [option(provider, selected)]);
      if (hasPicks) {
        for (const tier of modelTiers) {
          const rows = [];
          for (const p of available) {
            for (const [item, kind] of p.picks) if (kind === tier) rows.push(option(p, item));
          }
          group(tier, rows);
        }
      }
      if (fallback.length) {
        group("Available", fallback.map(([p, item]) => option(p, item)));
      }
      if (loading) groups.append(element("div", "model-heading", "Loading models…"));
      if (restore) {
        const row = [...groups.querySelectorAll("button")].find(b => b.dataset.provider === focus.dataset.provider && b.value === focus.value);
        (row || firstChoice()).focus({preventScroll: true});
      }
    };
    refreshPanel();
  }

  function showPanel(title, goBack) {
    back = goBack;
    refreshPanel = null;
    const link = button(title, "model-back", back);
    link.setAttribute("aria-label", "Back · " + title);
    menu.replaceChildren(link);
  }

  function returnToChoices(selector) {
    showChoices();
    menu.querySelector(selector)?.focus({preventScroll: true});
  }

  function showProviders(focus, query) {
    showPanel("Browse by provider", () => {
      if (query !== undefined && directCatalog(focus)) {
        showCatalog(focus, query);
        menu.querySelector(".model-browse")?.focus({preventScroll: true});
      } else {
        returnToChoices(".model-browse");
      }
    });
    const rows = new Map();
    refreshPanel = p => {
      const count = p.loading && !p.models.length ? "Loading models…" : p.error ? "Models unavailable" : numberOf(p.models.length, "model");
      const entry = rows.get(p);
      if (entry) entry.detail.textContent = p.unavailable || [count, authLabel(p.auth)].filter(Boolean).join(" · ");
      for (const [item, {row}] of rows) row.setAttribute("aria-current", String(item === provider));
    };
    for (const p of providers) {
      const row = button("", "model-option model-provider", () => showCatalog(p, p === focus ? query : ""));
      row.value = p.id;
      row.disabled = Boolean(p.unavailable);
      const copy = element("span", "model-copy");
      const detail = element("span", "model-detail");
      copy.append(element("span", "model-title", p.name), detail);
      row.append(copy);
      menu.append(row);
      rows.set(p, {row, detail});
      refreshPanel(p);
      if (p === focus) row.focus({preventScroll: true});
    }
  }

  function showCatalog(p, query = "") {
    const direct = directCatalog(p);
    if (direct) {
      back = null;
      menu.replaceChildren();
    } else {
      showPanel(p.name, () => showProviders(p));
      if (p.auth === "API key") menu.querySelector(".model-back").append(element("span", "model-tag", "API key"));
    }
    const search = element("input");
    search.type = "search";
    search.placeholder = "Search by name or model ID";
    search.setAttribute("aria-label", "Search models");
    search.autocomplete = "off";
    search.spellcheck = false;
    search.value = query;
    const wrapper = element("div", "model-search");
    wrapper.append(search);
    const list = element("div", "model-results");
    const status = element("div", "model-status");
    function filter(resetScroll) {
      const focus = document.activeElement;
      const restore = list.contains(focus);
      const entries = [...p.models];
      if (!p.requiresModel && !entries.some(m => m.id === "default")) entries.push(cliDefault);
      const q = search.value.trim().toLowerCase();
      const matches = entries.filter(m => m.id.toLowerCase().includes(q) || m.name.toLowerCase().includes(q));
      list.replaceChildren(...matches.map(m => option(p, m, true)));
      if (p.models.length && !matches.length) list.append(element("p", "model-empty", "No matching models. Try a custom model ID."));
      if (resetScroll) list.scrollTop = 0;
      if (restore) {
        const row = [...list.querySelectorAll("button")].find(b => b.value === focus.value);
        (row || search).focus({preventScroll: true});
      }
    }
    search.addEventListener("input", () => refreshCatalog(p, true));
    search.addEventListener("keydown", e => {
      if (e.key === "Enter" && !e.isComposing) {
        e.preventDefault();
        list.querySelector("button")?.click();
      }
    });
    function refreshCatalog(changed, resetScroll = false) {
      // A second server may have come online while the user was searching.
      if (direct && (provider !== p || (!search.value.trim() && available.some(other => other !== p && other.models.length)))) {
        const active = document.activeElement;
        const restore = menu.contains(active);
        showChoices();
        if (restore) {
          const row = active?.dataset?.provider
            ? [...menu.querySelectorAll(".model-option")].find(b => b.dataset.provider === active.dataset.provider && b.value === active.value)
            : null;
          (row || firstChoice())?.focus({preventScroll: true});
        }
        return;
      }
      if (changed !== p) {
        for (const row of list.querySelectorAll(".model-option")) {
          row.setAttribute("aria-pressed", String(p === provider && row.value === selected?.id));
        }
        return;
      }
      if (p.loading && !p.models.length) status.textContent = "Loading models…";
      else if (p.error) showError(status, p);
      else status.textContent = "";
      filter(resetScroll);
    }
    refreshPanel = refreshCatalog;
    refreshPanel(p);
    const footer = [element("div", "model-rule")];
    if (direct && providers.length > 1) {
      footer.push(button("Browse by provider", "model-link model-browse", () => showProviders(p, search.value)));
    }
    footer.push(customButton(p, search));
    menu.append(wrapper, status, list, ...footer);
    search.focus({preventScroll: true});
  }

  function savedCustomDraft(item) {
    const raw = item.saved ?? item.legacy;
    if (!raw) return "";
    if (raw.startsWith("custom ") || item.legacy) return savedModelID(raw);
    if (item.models.length && !item.models.some(m => m.id === raw)) return raw;
    if (item === provider && !selected) return raw;
    return "";
  }

  function showCustom(origin, query) {
    let p = origin;
    const drafts = new Map(available.map(item => [item.id, savedCustomDraft(item)]));
    let autofilled = null;
    showPanel("Custom model ID", () => {
      if (query !== undefined) showCatalog(origin, query);
      else returnToChoices(".model-custom");
    });
    const form = element("form", "model-entry");
    const tool = element("label", "", "Provider");
    const select = element("select");
    for (const item of available) {
      const choice = element("option", "", [item.name, authLabel(item.auth)].filter(Boolean).join(" · "));
      choice.value = item.id;
      select.append(choice);
    }
    select.value = p.id;
    tool.append(select);
    const label = element("label", "", "Model ID");
    const input = element("input");
    input.type = "text";
    input.autocomplete = "off";
    input.autocapitalize = "off";
    input.spellcheck = false;
    input.value = query?.trim() || "";
    const hint = element("p");
    hint.id = "model-hint";
    hint.setAttribute("role", "status");
    input.setAttribute("aria-describedby", hint.id);
    const use = element("button", "action", "Use model");
    use.type = "submit";
    function validate() {
      const id = input.value.trim();
      use.disabled = !validModelID(id);
      const invalid = Boolean(id && use.disabled);
      input.setAttribute("aria-invalid", String(invalid));
      hint.classList.toggle("problem", invalid);
      hint.textContent = invalid ? (id.length > 128 ? "Use up to 128 characters." :
        "Start with a letter or digit. Check for spaces or unsupported characters.") :
        "Enter the exact ID accepted by " + p.name + ".";
    }
    function updateHint() {
      if (!input.value) {
        const saved = drafts.get(p.id);
        if (saved) {
          input.value = saved;
          autofilled = saved;
        }
      }
      input.placeholder = p.models.length ? "e.g. " + p.models[0].id : "";
      validate();
    }
    select.addEventListener("change", () => {
      if (autofilled !== null && input.value === autofilled) {
        input.value = "";
        autofilled = null;
      }
      p = available.find(item => item.id === select.value);
      updateHint();
    });
    input.addEventListener("input", () => {
      autofilled = null;
      validate();
    });
    form.addEventListener("submit", e => {
      e.preventDefault();
      const id = input.value.trim();
      if (validModelID(id)) choose(p, p.models.find(m => m.id === id) || {id, name: id, custom: true});
    });
    updateHint();
    label.append(input);
    form.append(tool, label, hint, use);
    menu.append(form);
    input.focus({preventScroll: true});
    input.select();
  }

  function firstChoice() {
    return menu.querySelector("input") || menu.querySelector('[aria-pressed="true"]') || menu.querySelector("button");
  }

  menu.addEventListener("beforetoggle", e => {
    const open = e.newState === "open";
    model.setAttribute("aria-expanded", String(open));
    if (!open) {
      refreshPanel = null;
      menu.replaceChildren();
      return;
    }
    if (syncActiveProvider()) {
      renderSelection();
      updateProvider();
    }
    for (const p of available) {
      // Local servers can start after the review form was opened. Keep prior
      // errors while re-probing so the open picker does not flicker or steal focus.
      discover(p, p.auth === "Local server");
    }
    showChoices();
    firstChoice().autofocus = true;
    if (!CSS.supports("position-area", "bottom span-right")) {
      const rect = model.getBoundingClientRect();
      const above = rect.top > window.innerHeight - rect.bottom;
      menu.style.left = Math.max(12, Math.min(rect.left, document.documentElement.clientWidth - 393)) + "px";
      menu.style.top = above ? "auto" : rect.bottom + "px";
      menu.style.bottom = above ? window.innerHeight - rect.top + "px" : "auto";
      menu.style.maxHeight = Math.max(80, (above ? rect.top : window.innerHeight - rect.bottom) - 16) + "px";
    }
  });
  model.addEventListener("keydown", e => {
    if (e.key === "ArrowDown" || e.key === "ArrowUp") {
      e.preventDefault();
      model.click();
    }
  });
  menu.addEventListener("keydown", e => {
    if (e.isComposing) return;
    if (e.key === "Escape") {
      e.preventDefault();
      if (e.target.type === "search" && e.target.value) {
        e.target.value = "";
        e.target.dispatchEvent(new Event("input"));
      } else if (back) back();
      else dismiss();
      return;
    }
    if (e.target.type === "text" || e.target.tagName === "SELECT" || !["ArrowDown", "ArrowUp"].includes(e.key)) return;
    e.preventDefault();
    const items = [...menu.querySelectorAll("button,input,select")].filter(item => !item.disabled);
    const index = items.indexOf(e.target) + (e.key === "ArrowDown" ? 1 : -1);
    items[(index + items.length) % items.length]?.focus();
  });
  menu.addEventListener("focusout", e => {
    if (e.relatedTarget && !field.contains(e.relatedTarget)) menu.hidePopover();
  });
  renderSelection();
  return {
    controls, feedback, model, discover,
    get provider() { return provider; },
    get modelName() { return selected?.name || model.value; },
    canRun: () => Boolean(selected) && canRunProvider(provider, model.value)
  };
}
