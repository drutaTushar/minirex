// Viewer kit: the part every artifact viewer shares, so a viewer is just a render function.
//
//   import { startViewer } from "./kit/kit.js";
//   startViewer({
//     label: (name) => name.replace(/\.vl\.json$/, ""),     // tab text
//     empty: "Waiting for charts… ask Claude to make one.",  // HTML shown when there are no files
//     tools: [button, ...],                                 // extra header controls
//     async render({ file, text, prevText, sameFile, stage }) {
//       ...draw `text` into `stage`; throw to report an error...
//       return { warnings: [...], info: {...} };            // both optional
//     },
//     clear(stage) {},                                      // optional teardown before an error message
//   });
//
// It polls the preview server's api/state, shows one tab per artifact file, follows whichever
// file changed last, re-renders on every change and POSTs the outcome to api/status, which lands
// in .preview/status.json for Claude to read. A viewer plugin never fetches or polls anything itself.

const CSS = `
  :root { --bar: #f6f8fa; --line: #d0d7de; --ink: #1f2328; --muted: #656d76; --accent: #0969da; --bad: #cf222e; }
  * { box-sizing: border-box; }
  html, body { margin: 0; height: 100%; font: 13px/1.4 system-ui, -apple-system, "Segoe UI", sans-serif; color: var(--ink); background: #fff; }
  body { display: flex; flex-direction: column; }
  .kit-bar { display: flex; align-items: center; gap: 8px; padding: 6px 8px; background: var(--bar); border-bottom: 1px solid var(--line); flex-wrap: wrap; }
  .kit-tabs { display: flex; gap: 4px; flex-wrap: wrap; flex: 1; min-width: 0; }
  .kit-tab { border: 1px solid var(--line); background: #fff; border-radius: 6px; padding: 3px 9px; cursor: pointer; white-space: nowrap; color: var(--ink); font: inherit; }
  .kit-tab.on { border-color: var(--accent); color: var(--accent); font-weight: 600; }
  .kit-tab.bad::after { content: " ●"; color: var(--bad); }
  .kit-tab.warn::after { content: " ●"; color: #bf8700; }
  .kit-tab.fresh { animation: kit-flash 1.2s ease-out; }
  @keyframes kit-flash { from { background: #fff8c5; } to { background: #fff; } }
  .kit-tools { display: flex; gap: 4px; align-items: center; color: var(--muted); flex-wrap: wrap; }
  .kit-tools button, .kit-tools select, .kit-tools a.btn { border: 1px solid var(--line); background: #fff; border-radius: 6px; padding: 3px 8px; cursor: pointer; font: inherit; color: var(--ink); text-decoration: none; }
  .kit-tools label { display: flex; gap: 4px; align-items: center; cursor: pointer; }
  .kit-main { flex: 1; position: relative; min-height: 0; }
  .kit-stage { position: absolute; inset: 0; overflow: auto; }
  .kit-msg { color: var(--muted); text-align: center; padding: 40px; }
  .kit-msg code { background: var(--bar); padding: 1px 5px; border-radius: 4px; }
  .kit-error { display: none; position: absolute; left: 12px; right: 12px; bottom: 12px; z-index: 50; background: #ffebe9; border: 1px solid #ff8182; color: var(--bad);
               border-radius: 8px; padding: 10px 12px; font: 12px/1.45 ui-monospace, SFMono-Regular, Menlo, monospace; white-space: pre-wrap; max-height: 40%; overflow: auto; }
  .kit-error.warn { background: #fff8c5; border-color: #d4a72c; color: #7d4e00; }
`;

const el = (tag, cls, html) => { const e = document.createElement(tag); if (cls) e.className = cls; if (html != null) e.innerHTML = html; return e; };
export const escapeHtml = (s) => String(s).replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c]));

export function startViewer(opts) {
  const label = opts.label || ((n) => n);
  document.head.appendChild(el("style", null, CSS));
  const bar = el("header", "kit-bar");
  const tabs = el("div", "kit-tabs");
  const tools = el("div", "kit-tools");
  const follow = el("label", null, '<input type="checkbox" checked> follow edits');
  follow.title = "Switch to whichever file changed most recently";
  const followBox = follow.querySelector("input");
  tools.appendChild(follow);
  for (const t of opts.tools || []) tools.appendChild(t);
  bar.append(tabs, tools);
  const main = el("main", "kit-main");
  const stage = el("div", "kit-stage");
  const errorBox = el("div", "kit-error");
  main.append(stage, errorBox);
  document.body.prepend(bar, main);
  if (opts.footer) document.body.appendChild(opts.footer);

  const EMPTY = `<div class="kit-msg">${opts.empty || "Nothing here yet."}</div>`;
  stage.innerHTML = EMPTY;
  let files = [];
  let current = decodeURIComponent((location.hash.match(/file=([^&]+)/) || [])[1] || "");
  let shown = { name: "", mtime: 0, text: null };
  let newest = 0;
  const marks = new Map();         // file -> "bad" | "warn"
  const results = new Map();       // file -> last report, so info updates keep ok/error
  let queue = Promise.resolve();

  const setHash = () => history.replaceState(null, "", location.pathname + location.search + "#file=" + encodeURIComponent(current));

  function drawTabs(fresh) {
    tabs.innerHTML = "";
    for (const f of files) {
      const b = el("button", "kit-tab" + (f.name === current ? " on" : "") + (marks.has(f.name) ? " " + marks.get(f.name) : "") + (f.name === fresh ? " fresh" : ""));
      b.textContent = label(f.name);
      b.title = f.name;
      b.onclick = () => { followBox.checked = false; show(f.name); };
      tabs.appendChild(b);
    }
  }

  function post(file) {
    fetch("api/status", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ file, ...results.get(file) }) }).catch(() => {});
  }

  function showError(msg, warn) {
    errorBox.textContent = msg;
    errorBox.className = "kit-error" + (warn ? " warn" : "");
    errorBox.style.display = msg ? "block" : "none";
  }

  async function refresh(force) {
    const f = files.find((x) => x.name === current);
    if (!f) {
      if (shown.name) { if (opts.clear) opts.clear(stage); stage.innerHTML = EMPTY; showError(""); shown = { name: "", mtime: 0, text: null }; }
      return;
    }
    if (!force && shown.name === f.name && shown.mtime === f.mtime) return;
    const res = await fetch("files/" + encodeURIComponent(f.name), { cache: "no-store" });
    if (!res.ok) return;
    const text = await res.text();
    const sameFile = shown.name === f.name;
    const prevText = sameFile ? shown.text : null;
    try {
      const out = (await opts.render({ file: f.name, text, prevText, sameFile, stage })) || {};
      const warnings = out.warnings || [];
      marks.delete(f.name);
      if (warnings.length) marks.set(f.name, "warn");
      showError(warnings.length ? `${f.name}: ${warnings.join("\n")}` : "", true);
      results.set(f.name, { ok: true, error: null, warnings, info: out.info || {} });
    } catch (e) {
      const msg = String((e && (e.message || e)) || "render failed");
      if (!sameFile) {   // the last good render of a DIFFERENT file would mislead
        if (opts.clear) opts.clear(stage);
        stage.innerHTML = `<div class="kit-msg">${escapeHtml(f.name)} doesn't render yet.</div>`;
      }
      marks.set(f.name, "bad");
      showError(`${f.name}: ${msg}`);
      results.set(f.name, { ok: false, error: msg, warnings: [], info: {} });
    }
    shown = { name: f.name, mtime: f.mtime, text };
    post(f.name);
    drawTabs();
  }

  // Serialise renders: a tab click and a poll must never render concurrently.
  const run = (fn) => (queue = queue.then(fn).catch((e) => console.error(e)));

  function show(name) {
    current = name;
    setHash();
    drawTabs();
    return run(() => refresh());
  }

  async function poll() {
    try {
      const st = await (await fetch("api/state", { cache: "no-store" })).json();
      files = st.files;
      const latest = files.reduce((a, f) => (f.mtime > (a ? a.mtime : -1) ? f : a), null);
      let fresh = null;
      if (latest && latest.mtime > newest) {
        if (newest && followBox.checked) { current = latest.name; fresh = latest.name; setHash(); }
        newest = latest.mtime;
      }
      if (!files.some((f) => f.name === current)) current = latest ? latest.name : "";
      drawTabs(fresh);
      await run(() => refresh());
    } catch (e) { /* preview server restarting; try again */ }
    setTimeout(poll, 800);
  }
  poll();

  return {
    stage,
    current: () => current,
    text: () => shown.text,
    rerender: () => run(() => refresh(true)),
    // Merge extra facts (current slide, paused time...) into the file's status entry.
    update(info) {
      const r = results.get(current);
      if (!r) return;
      r.info = { ...r.info, ...info };
      post(current);
    },
    showError,
  };
}
