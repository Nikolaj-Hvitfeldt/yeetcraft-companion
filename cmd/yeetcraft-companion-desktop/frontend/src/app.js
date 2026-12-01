// Yeetcraft Companion dashboard. Every number and state shown here comes from
// the Go app service (SQLite); this file only renders it and forwards clicks.
(() => {
"use strict";

const api = () => window.go.main.App;
const main = document.getElementById("main");
const sidebar = document.getElementById("sidebar");

let screen = "home";
let refreshTimer = null;
let reviewScope = "attention";
let reviewSelected = new Set();
let reviewDetailId = null;

// ---------- tiny DOM helpers (textContent only, never innerHTML with data) ----------

function h(tag, attrs, ...children) {
  const el = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (v === undefined || v === null || v === false) continue;
    if (k === "class") el.className = v;
    else if (k.startsWith("on")) el.addEventListener(k.slice(2), v);
    else if (k === "dataset") Object.assign(el.dataset, v);
    else el.setAttribute(k, v === true ? "" : v);
  }
  for (const c of children.flat()) {
    if (c === undefined || c === null || c === false) continue;
    el.append(c instanceof Node ? c : document.createTextNode(String(c)));
  }
  return el;
}

// appendAll appends nodes, skipping null/false placeholders.
function appendAll(el, ...nodes) {
  el.append(...nodes.filter((n) => n !== null && n !== undefined && n !== false));
}

// shortTime turns 2025-06-15T17:55:00.000Z into 2025-06-15 17:55:00.
function shortTime(s) {
  return /^\d{4}-\d\d-\d\dT/.test(s || "") ? s.replace("T", " ").replace(/\.\d+Z$/, "") : s;
}

function clear(el) {
  while (el.firstChild) el.removeChild(el.firstChild);
}

function toast(message, kind = "info") {
  const t = document.getElementById("toast");
  t.textContent = message;
  t.className = kind;
  t.hidden = false;
  clearTimeout(toast.timer);
  toast.timer = setTimeout(() => (t.hidden = true), 5000);
}

function errText(e) {
  return typeof e === "string" ? e : (e && e.message) || String(e);
}

function fmtTime(iso) {
  if (!iso) return "never";
  const d = new Date(iso);
  if (isNaN(d)) return iso;
  return d.toLocaleString();
}

function kv(rows) {
  return h(
    "dl",
    { class: "kv" },
    rows
      .filter((r) => r)
      .flatMap(([k, v, cls]) => [h("dt", {}, k), h("dd", { class: cls || "" }, v === "" || v === undefined || v === null ? "–" : v)]),
  );
}

// ---------- boot and navigation ----------

// bindingsReady waits (briefly) for the Wails runtime to define window.go.
async function bindingsReady() {
  for (let i = 0; i < 50; i++) {
    if (window.go && window.go.main && window.go.main.App) return true;
    await new Promise((r) => setTimeout(r, 100));
  }
  return false;
}

async function boot() {
  if (!(await bindingsReady())) {
    return fatal(
`The desktop runtime did not load (bindings: ${Object.keys(window.go || {}).join(", ") || "none"}; runtime: ${window.wails ? "yes" : "no"}).`);
  }
  let state;
  try {
    state = await api().GetState();
  } catch (e) {
    return fatal(errText(e));
  }
  document.getElementById("version").textContent = `v${state.version} · ingest schema v${state.ingestSchemaVersion}`;
  if (state.fatalError) return fatal(state.fatalError);
  if (state.needsSetup) return showSetup(true);
  sidebar.hidden = false;
  navigate("home");
}

function fatal(message) {
  sidebar.hidden = true;
  clear(main);
  main.append(
    h(
      "section",
      { class: "panel error-panel" },
      h("h1", {}, "The companion could not start"),
      h("p", {}, message),
      h("p", { class: "muted" }, "Nothing was deleted. Close this window from the tray and start the companion again; if it keeps failing, export diagnostics from a working start or check the log folder."),
    ),
  );
}

function navigate(name) {
  screen = name;
  for (const b of document.querySelectorAll("button.nav")) b.classList.toggle("active", b.dataset.screen === name);
  clearInterval(refreshTimer);
  refreshTimer = null;
  if (name === "home") {
    renderHome();
    refreshTimer = setInterval(renderHome, 2000);
  } else if (name === "review") {
    renderReview();
    refreshTimer = setInterval(updateBadge, 5000);
  } else if (name === "diagnostics") {
    renderDiagnostics();
  } else if (name === "settings") {
    showSetup(false);
  }
}

for (const b of document.querySelectorAll("button.nav")) b.addEventListener("click", () => navigate(b.dataset.screen));
document.getElementById("hide-to-tray").addEventListener("click", () => api().HideWindow());

async function updateBadge(statusView) {
  try {
    const v = statusView || (await api().GetStatus());
    const badge = document.getElementById("review-badge");
    badge.hidden = !(v.review.needsReview > 0);
    badge.textContent = v.review.needsReview;
  } catch (_) {
    /* status errors show on Home */
  }
}

// ---------- Home ----------

async function renderHome() {
  let v;
  try {
    v = await api().GetStatus();
  } catch (e) {
    clear(main);
    main.append(h("section", { class: "panel error-panel" }, h("h2", {}, "Status unavailable"), h("p", {}, errText(e))));
    return;
  }
  if (screen !== "home") return;
  updateBadge(v);
  const monitoring = !v.paused;
  const head = h(
    "header",
    { class: "screen-head" },
    h("div", {}, h("h1", {}, "Home"), h("p", { class: "muted" }, "Capture health and sync health are separate: a reachable server is not the same as safely stored data.")),
    h(
      "div",
      { class: "actions" },
      h("span", { class: `pill ${monitoring ? "ok" : "warn"}` }, monitoring ? "Monitoring" : "Paused"),
      h("button", { onclick: () => togglePause(v.paused) }, monitoring ? "Pause" : "Resume"),
      h("button", { class: "primary", onclick: retryNow }, "Retry now"),
      v.websiteUrl ? h("button", { onclick: () => api().OpenWebsite().catch((e) => toast(errText(e), "error")) }, "Open Yeetcraft") : null,
    ),
  );

  const c = v.capture;
  const capture = card("Capture health", c, [
    ["Logs folder", c.logsDir],
    ["Current file", c.currentFile ? c.currentFile.split(/[\\/]/).pop() : ""],
    ["Current run", c.currentRun || "none"],
    ["Last event", c.lastEvent ? `${c.lastEvent} · ${c.lastEventAt}` : "none yet"],
    ["Last saved", fmtTime(c.lastCommitAt)],
    ["Captured", `${c.events} deaths (${c.held} held locally) in ${c.runs} runs`],
    ["Untracked party deaths", `${c.untrackedDeaths} (counted, not stored)`],
    ["Skipped lines", c.skippedLines],
  ]);

  const s = v.sync;
  const sync = card("Sync health", s, [
    ["Endpoint", s.endpoint || "upload off"],
    ["Waiting to upload", `${s.pending}${s.inFlight ? ` (${s.inFlight} in flight)` : ""}`],
    ["Acknowledged by Yeetcraft", s.uploaded],
    ["Last successful sync", fmtTime(s.lastSuccessAt)],
    s.nextAttemptAt && s.pending ? ["Next attempt", fmtTime(s.nextAttemptAt)] : null,
    s.lastError ? ["Last error", `${s.lastError} at ${fmtTime(s.lastErrorAt)}${s.lastSuccessAt && s.lastSuccessAt > s.lastErrorAt ? " (recovered since)" : ""}`, s.lastSuccessAt && s.lastSuccessAt > s.lastErrorAt ? "" : "warn-text"] : null,
    ["Needs review / failed / ignored", `${s.needsReview} / ${s.failed} / ${s.ignored}`],
  ]);

  const r = v.review;
  const reviewCard = h(
    "section",
    { class: `card level-${r.needsReview > 0 ? "warn" : "ok"}` },
    h("div", { class: "card-head" }, h("h2", {}, "Review"), h("span", { class: `pill ${r.needsReview > 0 ? "warn" : "ok"}` }, r.needsReview > 0 ? `${r.needsReview} waiting` : "Nothing waiting")),
    h("p", {}, r.needsReview > 0 ? `Items need a person: ${r.breakdown}.` : "No captured death is stuck."),
    kv([
      ["Ignored locally", r.ignored],
      ["Hints (local only)", `${r.lowConfidence} low confidence · ${r.possibleYeet} possible yeet`],
    ]),
    h("p", { class: "muted small" }, "Hints never change what is uploaded. The Yeetcraft website decides death / yeet / ignored."),
    h("button", { onclick: () => navigate("review") }, "Open review"),
  );

  clear(main);
  main.append(head, h("div", { class: "cards" }, capture, sync, reviewCard), h("p", { class: "muted small updated" }, `Updated ${fmtTime(v.updatedAt)}`));
}

function card(title, health, rows) {
  return h(
    "section",
    { class: `card level-${health.level}` },
    h("div", { class: "card-head" }, h("h2", {}, title), h("span", { class: `pill ${health.level}` }, health.label)),
    h("p", {}, health.detail),
    kv(rows),
  );
}

async function togglePause(paused) {
  try {
    if (paused) await api().Resume();
    else await api().Pause();
    toast(paused ? "Monitoring resumed." : "Monitoring paused. Nothing is lost; capture continues from the saved position.");
  } catch (e) {
    toast(errText(e), "error");
  }
  renderHome();
}

async function retryNow() {
  try {
    const r = await api().RetryNow();
    toast(r.message);
  } catch (e) {
    toast(errText(e), "error");
  }
  if (screen === "home") renderHome();
}

// ---------- Review ----------

const scopes = [
  ["attention", "Needs review"],
  ["hints", "Hints"],
  ["ignored", "Ignored"],
  ["all", "All"],
];

async function renderReview() {
  let items;
  try {
    items = await api().ListReview(reviewScope);
  } catch (e) {
    clear(main);
    main.append(h("section", { class: "panel error-panel" }, h("p", {}, errText(e))));
    return;
  }
  if (screen !== "review") return;
  updateBadge();
  reviewSelected = new Set([...reviewSelected].filter((id) => items.some((it) => it.id === id)));

  const tabs = h(
    "div",
    { class: "tabs" },
    scopes.map(([key, label]) =>
      h("button", { class: key === reviewScope ? "active" : "", onclick: () => ((reviewScope = key), (reviewSelected = new Set()), (reviewDetailId = null), renderReview()) }, label),
    ),
  );
  const selected = items.filter((it) => reviewSelected.has(it.id));
  const bulk = h(
    "div",
    { class: "actions" },
    h("span", { class: "muted small" }, `${selected.length} selected`),
    h("button", { disabled: !selected.length || !selected.every((i) => i.canRequeue), onclick: () => act("requeue", selected) }, "Requeue"),
    h("button", { disabled: !selected.length || !selected.every((i) => i.canIgnore), onclick: () => act("ignore", selected) }, "Ignore…"),
    h("button", { disabled: !selected.length || !selected.every((i) => i.canRestore), onclick: () => act("restore", selected) }, "Restore"),
  );

  const table = items.length
    ? h(
        "table",
        { class: "review" },
        h("thead", {}, h("tr", {}, h("th", {}, ""), h("th", {}, "#"), h("th", {}, "State"), h("th", {}, "Reason"), h("th", {}, "Died (UTC)"), h("th", {}, "Dungeon"), h("th", {}, "Player"), h("th", {}, "Hint"))),
        h(
          "tbody",
          {},
          items.map((it) =>
            h(
              "tr",
              { class: it.id === reviewDetailId ? "selected" : "", dataset: { id: String(it.id) }, onclick: (ev) => (ev.target.type !== "checkbox" ? showDetail(it.id) : null) },
              h("td", {}, h("input", { type: "checkbox", checked: reviewSelected.has(it.id), onchange: (ev) => (ev.target.checked ? reviewSelected.add(it.id) : reviewSelected.delete(it.id), renderReview()) })),
              // The click bubbles to the row's handler; the button makes the
              // row reachable by keyboard and accessibility tools.
              h("td", {}, h("button", { type: "button", class: "link id", title: "Show details" }, `#${it.id}`)),
              h("td", {}, h("span", { class: `pill state-${it.state}` }, it.state)),
              h("td", { class: "mono" }, it.code || "–"),
              h("td", {}, shortTime(it.diedAt)),
              h("td", {}, it.dungeon),
              h("td", { class: "mono small" }, it.player),
              h("td", {}, it.possibleYeet ? "possible yeet" : it.confidence === "low" ? "low confidence" : "–"),
            ),
          ),
        ),
      )
    : h("p", { class: "empty" }, reviewScope === "attention" ? "Nothing needs review. Every captured death is uploaded, waiting to upload, or deliberately ignored." : "No items.");

  const detail = h("aside", { id: "detail", class: "panel" }, h("p", { class: "muted" }, "Select an item to see why it is here and what to do."));

  clear(main);
  main.append(
    h("header", { class: "screen-head" }, h("div", {}, h("h1", {}, "Review"), h("p", { class: "muted" }, "Deaths that wait for a person. Actions are audited locally; ignore keeps the item and needs a reason.")), bulk),
    tabs,
    h("div", { class: "review-layout" }, h("div", { class: "table-wrap" }, table), detail),
  );
  if (reviewDetailId !== null && items.some((it) => it.id === reviewDetailId)) showDetail(reviewDetailId);
}

async function showDetail(id) {
  reviewDetailId = id;
  for (const tr of document.querySelectorAll("table.review tbody tr")) tr.classList.toggle("selected", tr.dataset.id === String(id));
  const panel = document.getElementById("detail");
  if (!panel) return;
  let it;
  try {
    it = await api().ReviewDetail(id);
  } catch (e) {
    clear(panel);
    panel.append(h("p", {}, errText(e)));
    return;
  }
  clear(panel);
  appendAll(
    panel,
    h("h2", {}, `Item ${it.id}`),
    h("p", { class: "mono small break" }, it.clientEventId),
    it.why ? h("p", {}, h("strong", {}, "Why: "), it.why) : null,
    it.next ? h("p", {}, h("strong", {}, "Next step: "), it.next) : null,
    it.serverHeldNote ? h("p", { class: "warn-text small" }, it.serverHeldNote) : null,
    kv([
      ["State", it.code ? `${it.state} (${it.code})` : it.state],
      ["Player", it.player],
      ["Died", it.diedAt],
      ["Run", `${it.dungeon} · ${it.runStatus}`],
      ["Encounter", it.encounter],
      ["Upload", it.upload],
      ["Confidence", `${it.confidence}: ${it.confidenceReason}`],
      ["Hint", it.possibleYeet ? `possible yeet: ${it.yeetReason}` : "none"],
    ]),
    h("h3", {}, "Causes (rank 1 = last damage before death)"),
    it.causes && it.causes.length ? h("ul", { class: "plain small" }, it.causes.map((c) => h("li", {}, c))) : h("p", { class: "muted small" }, "No damage seen before death."),
    h("h3", {}, "History"),
    it.history && it.history.length ? h("ul", { class: "plain small" }, it.history.map((c) => h("li", {}, c))) : h("p", { class: "muted small" }, "No operator actions."),
    h(
      "div",
      { class: "actions" },
      it.canRequeue ? h("button", { onclick: () => act("requeue", [it]) }, "Requeue") : null,
      it.canIgnore ? h("button", { onclick: () => act("ignore", [it]) }, "Ignore…") : null,
      it.canRestore ? h("button", { onclick: () => act("restore", [it]) }, "Restore") : null,
    ),
  );
}

async function act(action, items) {
  let reason = "";
  if (action === "ignore") {
    reason = await askReason(items.length);
    if (reason === null) return;
  }
  try {
    const res = await api().ReviewAction(action, items.map((i) => i.id), reason);
    toast(`${action}: ${res.changed.join(", ")}${res.note ? ". Note: " + res.note : ""}`);
    reviewSelected = new Set();
  } catch (e) {
    toast(`${action} failed, nothing changed: ${errText(e)}`, "error");
  }
  renderReview();
}

function askReason(count) {
  return new Promise((resolve) => {
    const input = h("input", { type: "text", maxlength: "200", placeholder: "for example: died in town, not a key" });
    const done = (value) => {
      dialog.remove();
      resolve(value);
    };
    const dialog = h(
      "div",
      { class: "modal" },
      h(
        "form",
        {
          class: "panel",
          onsubmit: (ev) => {
            ev.preventDefault();
            if (input.value.trim()) done(input.value.trim());
            else input.focus();
          },
        },
        h("h2", {}, `Ignore ${count} item${count === 1 ? "" : "s"}`),
        h("p", { class: "muted" }, "Ignored items are kept locally and never uploaded. The reason is stored in the audit log. Restore undoes it."),
        h("label", {}, "Reason", input),
        h("div", { class: "actions" }, h("button", { type: "button", onclick: () => done(null) }, "Cancel"), h("button", { type: "submit", class: "primary" }, "Ignore")),
      ),
    );
    document.body.append(dialog);
    input.focus();
  });
}

// ---------- Diagnostics ----------

async function renderDiagnostics() {
  let d;
  try {
    d = await api().GetDiagnostics();
  } catch (e) {
    clear(main);
    main.append(h("section", { class: "panel error-panel" }, h("p", {}, errText(e))));
    return;
  }
  const mb = (n) => (n / 1048576).toFixed(2) + " MB";
  clear(main);
  main.append(
    h(
      "header",
      { class: "screen-head" },
      h("div", {}, h("h1", {}, "Diagnostics"), h("p", { class: "muted" }, "Logs never contain the companion key, character GUIDs, or combat-log lines.")),
      h(
        "div",
        { class: "actions" },
        h("button", { onclick: exportDiagnostics }, "Export summary…"),
        h("button", { onclick: () => api().OpenDataFolder().catch((e) => toast(errText(e), "error")) }, "Open data folder"),
        h("button", { class: "danger", onclick: clearHistory }, "Clear diagnostic history…"),
      ),
    ),
    h(
      "div",
      { class: "cards two" },
      h(
        "section",
        { class: "card" },
        h("h2", {}, "Versions"),
        kv([
          ["Companion", `${d.appVersion}${d.commit ? " (" + d.commit.slice(0, 12) + ")" : ""}`],
          ["Ingest schema", `v${d.ingestSchemaVersion} · ${d.ingestRoute}`],
          ["Local database schema", `v${d.dbSchemaVersion}`],
          ["WebView2", d.webview2],
          ["Go / platform", `${d.goVersion} · ${d.platform}`],
        ]),
      ),
      h(
        "section",
        { class: "card" },
        h("h2", {}, "Data"),
        kv([
          ["Data folder", d.dataDir, "mono small break"],
          ["Database", `${d.dbPath} (${mb(d.dbSizeBytes)})`, "mono small break"],
          ["Settings", d.configPath, "mono small break"],
          ["Logs", d.logDir, "mono small break"],
          ["Upload endpoint", d.uploadEndpoint || "upload off"],
          ["Companion key", d.keyStored ? "stored in Windows Credential Manager" : "not stored"],
          ["Installation ID", d.installationId],
          ["Tracked characters", d.trackedCharacters],
          ["Log timezone", d.logTimezone],
          ["Retention", `acknowledged history kept ${d.retentionDays} days`],
        ]),
      ),
    ),
    h("section", { class: "panel" }, h("h2", {}, "Recent log (redacted)"), h("pre", { class: "log" }, (d.logLines || []).join("\n") || "(empty)")),
  );
  const pre = main.querySelector("pre.log");
  pre.scrollTop = pre.scrollHeight;
}

async function exportDiagnostics() {
  try {
    const path = await api().ExportDiagnostics();
    if (path) toast(`Saved ${path}`);
  } catch (e) {
    toast(errText(e), "error");
  }
}

async function clearHistory() {
  try {
    const res = await api().ClearDiagnosticHistory();
    if (res) toast(`Cleared the log and ${res.events} acknowledged deaths, ${res.batches} batch bodies, ${res.runs} finished runs.`);
  } catch (e) {
    toast(errText(e), "error");
  }
  renderDiagnostics();
}

// ---------- Setup / Settings ----------

const commonZones = ["Europe/Copenhagen", "Europe/London", "Europe/Berlin", "Europe/Stockholm", "Europe/Oslo", "Europe/Helsinki", "Europe/Paris", "America/New_York", "America/Chicago", "America/Denver", "America/Los_Angeles", "Australia/Sydney", "UTC"];

async function showSetup(firstRun) {
  let form;
  try {
    form = await api().GetSetupForm();
  } catch (e) {
    return fatal(errText(e));
  }
  sidebar.hidden = firstRun;
  const input = form.input;
  if (!input.logTimezone) {
    try {
      input.logTimezone = Intl.DateTimeFormat().resolvedOptions().timeZone || "";
    } catch (_) {
      /* leave empty */
    }
  }
  const fields = {};
  const errors = {};
  const field = (name, label, control, help) => {
    fields[name] = control;
    errors[name] = h("p", { class: "field-error", hidden: true });
    return h("label", { class: "field" }, h("span", { class: "label" }, label), control, help ? h("span", { class: "help" }, help) : null, errors[name]);
  };

  const logPath = h("input", { type: "text", value: input.logPath || "", placeholder: "C:\\Program Files (x86)\\World of Warcraft\\_retail_\\Logs" });
  const browse = h(
    "button",
    {
      type: "button",
      onclick: async () => {
        const dir = await api().BrowseLogsFolder(logPath.value);
        if (dir) logPath.value = dir;
      },
    },
    "Browse…",
  );
  const candidates = form.candidates && form.candidates.length
    ? h(
        "div",
        { class: "chips" },
        h("span", { class: "muted small" }, "Found:"),
        form.candidates.map((c) => h("button", { type: "button", class: "chip", title: c.newestLog ? `newest: ${c.newestLog}` : "no combat log yet", onclick: () => (logPath.value = c.dir) }, c.dir)),
      )
    : h("span", { class: "muted small" }, "No WoW Logs folder found automatically; browse to it.");

  const guids = h("textarea", { rows: "3", placeholder: "Player-1234-0ABCDEF0\nPlayer-1234-0ABCDEF1" });
  guids.value = input.trackedGuids || "";
  const tz = h("input", { type: "text", value: input.logTimezone || "", list: "zones" });
  const zones = h("datalist", { id: "zones" }, commonZones.map((z) => h("option", { value: z })));
  const apiUrl = h("input", { type: "url", value: input.apiBaseUrl || "", placeholder: "https://yeetcraft-api.example" });
  const key = h("input", { type: "password", autocomplete: "off", placeholder: form.keyStored ? "Stored in Windows Credential Manager – leave empty to keep" : "Paste the companion key" });
  const site = h("input", { type: "url", value: input.websiteUrl || "", placeholder: "https://yeetcraft.example" });
  const retention = h("input", { type: "number", min: "1", max: "3650", value: String(input.retentionDays || 90) });

  const save = h("button", { type: "submit", class: "primary" }, firstRun ? "Save and start monitoring" : "Save settings");
  const formEl = h(
    "form",
    { class: "panel setup", onsubmit: submit },
    h("h1", {}, firstRun ? "Set up Yeetcraft Companion" : "Settings"),
    form.warning ? h("p", { class: "warn-text" }, form.warning) : null,
    firstRun ? h("p", { class: "muted" }, "The companion reads your World of Warcraft combat log, keeps every death of your tracked characters in a local database, and uploads them to Yeetcraft. Raw combat logs never leave this PC.") : null,
    h("h2", {}, "1. Combat log"),
    field("logPath", "WoW Logs folder", h("div", { class: "row" }, logPath, browse), "Usually …\\World of Warcraft\\_retail_\\Logs. Enable Advanced Combat Logging in game and type /combatlog at the start of a key."),
    candidates,
    h("h2", {}, "2. Your characters"),
    field("trackedGuids", "Tracked character GUIDs", guids, "One per line. Track each character on one PC only, or its deaths count twice."),
    field("logTimezone", "Log timezone", h("div", {}, tz, zones), "The timezone this PC (and so WoW) uses, as an IANA name."),
    h("h2", {}, "3. Upload"),
    field("apiBaseUrl", "Yeetcraft API URL", apiUrl, "Leave empty to capture locally without uploading."),
    field("apiKey", "Companion key", key, "Stored in Windows Credential Manager, never in a file or log."),
    field("websiteUrl", "Yeetcraft website (optional)", site, "Opened by “Open Yeetcraft” in the tray."),
    firstRun ? null : field("retentionDays", "Keep acknowledged history (days)", retention, "Older deaths that Yeetcraft acknowledged are pruned locally. Pending and review items are always kept."),
    h("div", { class: "actions" }, firstRun ? null : h("button", { type: "button", onclick: () => navigate("home") }, "Cancel"), save),
  );

  async function submit(ev) {
    ev.preventDefault();
    save.disabled = true;
    for (const e of Object.values(errors)) e.hidden = true;
    try {
      const res = await api().SaveSetup({
        logPath: logPath.value,
        trackedGuids: guids.value,
        logTimezone: tz.value,
        apiBaseUrl: apiUrl.value,
        apiKey: key.value,
        websiteUrl: site.value,
        retentionDays: firstRun ? 0 : parseInt(retention.value, 10) || 0,
      });
      if (!res.saved) {
        for (const fe of res.errors || []) {
          const el = errors[fe.field];
          if (el) {
            el.textContent = fe.message;
            el.hidden = false;
          } else toast(fe.message, "error");
        }
        const first = (res.errors || [])[0];
        if (first && fields[first.field]) fields[first.field].scrollIntoView({ block: "center" });
        return;
      }
      key.value = "";
      toast(firstRun ? "Saved. Monitoring started." : "Settings saved.");
      sidebar.hidden = false;
      navigate("home");
    } catch (e) {
      toast(errText(e), "error");
    } finally {
      save.disabled = false;
    }
  }

  clear(main);
  main.append(formEl);
}

boot();
})();
