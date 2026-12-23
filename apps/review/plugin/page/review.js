// The review page. It talks only to its own server, by relative URLs, so it works the same
// behind copilot's /proxy/<port>/: GET api/state and api/doc; POST api/comment, api/reply and
// api/resolve; and api/events, a stream of live updates (Claude's replies, edits to the docs).
"use strict";

const $ = (id) => document.getElementById(id);
const S = { docs: [], comments: [], name: null, mtime: 0, pending: null, composing: null, drafts: {}, showResolved: false };
const LATE_MS = 90_000;

function el(tag, cls, text) {
  const e = document.createElement(tag);
  if (cls) e.className = cls;
  if (text != null) e.textContent = text;
  return e;
}

async function api(path, body) {
  const r = await fetch(path, body === undefined ? { cache: "no-store" }
    : { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body) });
  const data = await r.json().catch(() => ({}));
  if (!r.ok) throw new Error(data.error || r.statusText);
  return data;
}

function report(err) {
  const t = $("toast");
  t.textContent = String(err.message || err);
  t.hidden = false;
  clearTimeout(report.timer);
  report.timer = setTimeout(() => { t.hidden = true; }, 5000);
}

const span = (l) => { const [a, b] = String(l || "0-0").split("-").map(Number); return [a, b || a]; };
const clip = (s, n) => (s.length > n ? s.slice(0, n - 1) + "…" : s);
const squash = (s) => s.replace(/\s+/g, " ").trim();

// ------------------------------------------------------------------------------------ docs
function fillDocs() {
  const sel = $("docs");
  sel.replaceChildren(...S.docs.map((d) => Object.assign(el("option", null, d.name), { value: d.name })));
  if (!S.docs.length) sel.append(el("option", null, "(no docs yet)"));
  if (S.name) sel.value = S.name;
}

async function openDoc(name, { lines = null, keep = false } = {}) {
  const doc = await api("api/doc?name=" + encodeURIComponent(name));
  const article = $("doc");
  const same = keep && S.name === name;
  const before = same ? new Set([...article.children].map((b) => squash(b.textContent))) : null;
  const top = article.scrollTop;
  article.innerHTML = doc.html;          // rendered by the server with raw HTML off: no markup of the doc's own
  S.name = name;
  S.mtime = doc.mtime;
  $("where").textContent = doc.path;
  $("docs").value = name;
  history.replaceState(null, "", "#" + encodeURIComponent(name));
  if (same) {
    article.scrollTop = top;
    for (const b of article.children) if (!before.has(squash(b.textContent))) flash(b, "changed");
  } else {
    article.scrollTop = 0;
  }
  markComments();
  renderThreads();
  if (lines) reveal({ lines });
}

function flash(node, cls) {
  node.classList.remove(cls);
  void node.offsetWidth;                 // restart the animation
  node.classList.add(cls);
  node.addEventListener("animationend", () => node.classList.remove(cls), { once: true });
}

/** The blocks a comment is about: where its quote is now (lines move as Claude edits). Once the
 *  quoted text is gone (rewritten), only the block at its first line: the old range may now span
 *  blocks that were never commented on. Without a quote (show_doc), every block in the range. */
function blocksFor(c) {
  const article = $("doc");
  const blocks = [...article.children];
  const [a, b] = span(c.lines);
  const q = squash(c.quote || "").slice(0, 60);
  if (q) {
    const hits = [...article.querySelectorAll("[data-l]")].filter((x) => squash(x.textContent).includes(q));
    if (hits.length) return [hits.reduce((x, y) => (y.textContent.length < x.textContent.length ? y : x))];
    const at = blocks.find((x) => span(x.dataset.l)[1] >= a);
    return at ? [at] : [];
  }
  return blocks.filter((x) => { const [s, e] = span(x.dataset.l); return s <= b && e >= a; });
}

function reveal(c) {
  const blocks = blocksFor(c);
  if (!blocks.length) return;
  blocks[0].scrollIntoView({ block: "center", behavior: "smooth" });
  blocks.forEach((b) => flash(b, "focus"));
}

function markComments() {
  for (const b of $("doc").querySelectorAll(".commented")) b.classList.remove("commented");
  for (const c of S.comments) {
    if (c.file === S.name && c.status === "open") blocksFor(c).forEach((b) => b.classList.add("commented"));
  }
}

// ------------------------------------------------------------------------------- comments
function pickSelection() {
  const add = $("add");
  const sel = getSelection();
  add.hidden = true;
  if (!sel.rangeCount || sel.isCollapsed || !S.name) return;
  const range = sel.getRangeAt(0);
  if (!$("doc").contains(range.commonAncestorContainer)) return;
  const quote = sel.toString().trim();
  const at = (node) => (node.nodeType === 1 ? node : node.parentElement)?.closest("[data-l]");
  const first = at(range.startContainer) || at(range.endContainer);
  const last = at(range.endContainer) || first;
  if (!quote || !first) return;
  const [a1, b1] = span(first.dataset.l), [a2, b2] = span(last.dataset.l);
  S.pending = { file: S.name, lines: `${Math.min(a1, a2)}-${Math.max(b1, b2)}`, quote };
  const r = range.getBoundingClientRect();
  add.style.left = Math.max(8, Math.min(r.right - 40, innerWidth - 110)) + "px";
  add.style.top = Math.min(r.bottom + 6, innerHeight - 40) + "px";
  add.hidden = false;
}

function openComposer() {
  const p = S.pending;
  if (!p) return;
  S.composing = p;                       // what this comment is about, even if the user selects something else now
  $("add").hidden = true;
  $("c-lines").textContent = p.lines;
  $("c-quote").textContent = clip(p.quote, 400);
  $("composer").hidden = false;
  $("side").scrollTop = 0;
  $("c-text").focus();
}

function closeComposer() {
  $("composer").hidden = true;
  $("c-text").value = "";
  S.composing = null;
}

async function sendComment(e) {
  e.preventDefault();
  const text = $("c-text").value.trim();
  if (!text || !S.composing) return;
  const button = $("composer").querySelector(".primary");
  button.disabled = true;
  try {
    const { comment } = await api("api/comment", { ...S.composing, text });
    upsert(comment);
    closeComposer();
    getSelection().removeAllRanges();
  } catch (err) {
    report(err);
  } finally {
    button.disabled = false;
  }
}

function upsert(c) {
  const i = S.comments.findIndex((x) => x.id === c.id);
  if (i < 0) S.comments.push(c); else S.comments[i] = c;
  markComments();
  renderThreads();
}

function badge(c) {
  if (c.status !== "open") return "Resolved";
  return c.waiting ? "Waiting for Claude…" : "Answered";
}

function thread(c) {
  const t = el("section", `thread ${c.status}${c.waiting && c.status === "open" ? " waiting" : ""}`);
  t.dataset.id = c.id;
  const head = el("div", "head");
  const where = el("button", "where", `lines ${c.lines}`);
  where.type = "button";
  where.title = "Show it in the doc";
  where.onclick = () => reveal(c);
  head.append(where, el("span", "grow"), el("span", "badge", badge(c)));
  t.append(head);
  if (c.quote) t.append(el("blockquote", null, clip(c.quote, 280)));
  for (const m of c.messages) {
    const row = el("div", "msg " + m.from);
    row.append(el("b", null, m.from === "claude" ? "Claude" : "You"), el("span", null, m.text));
    t.append(row);
  }
  const late = el("p", "late", "No answer yet. Claude may still be busy. If it wasn't started with this channel "
    + "(copilot does that for this app), the comment never reached it: ask Claude to run list_comments.");
  late.hidden = true;
  t.append(late);

  const form = el("form", "reply");
  const box = el("textarea");
  box.rows = 1;
  box.placeholder = c.status === "open" ? "Reply…" : "Reply to reopen…";
  box.value = S.drafts[c.id] || "";
  box.oninput = () => { S.drafts[c.id] = box.value; };
  box.onkeydown = (e) => { if (e.key === "Enter" && (e.ctrlKey || e.metaKey)) form.requestSubmit(); };
  const resolve = el("button", null, c.status === "open" ? "Resolve" : "Reopen");
  resolve.type = "button";
  resolve.onclick = () => api("api/resolve", { comment_id: c.id, resolved: c.status === "open" }).catch(report);
  const send = el("button", "primary", "Send");
  send.type = "submit";
  const row = el("div", "row");
  row.append(resolve, send);
  form.append(box, row);
  form.onsubmit = async (e) => {
    e.preventDefault();
    const text = box.value.trim();
    if (!text) return;
    send.disabled = true;
    try {
      await api("api/reply", { comment_id: c.id, text });
      delete S.drafts[c.id];
      box.value = "";
    } catch (err) {
      report(err);
    } finally {
      send.disabled = false;
    }
  };
  t.append(form);
  return t;
}

function renderThreads() {
  const box = $("threads");
  const focused = document.activeElement?.closest?.(".thread")?.dataset.id;
  const mine = S.comments.filter((c) => c.file === S.name);
  const byLine = (a, b) => span(a.lines)[0] - span(b.lines)[0];
  const open = mine.filter((c) => c.status === "open").sort(byLine);
  const done = mine.filter((c) => c.status !== "open").sort(byLine);
  box.replaceChildren();
  if (!mine.length) {
    box.append(el("p", "empty", "No comments on this doc yet. Select some text and press Comment: "
      + "Claude gets it straight away, makes the change and answers here."));
  }
  open.forEach((c) => box.append(thread(c)));
  if (done.length) {
    const more = el("button", "more", `${S.showResolved ? "Hide" : "Show"} resolved (${done.length})`);
    more.type = "button";
    more.onclick = () => { S.showResolved = !S.showResolved; renderThreads(); };
    box.append(more);
    if (S.showResolved) done.forEach((c) => box.append(thread(c)));
  }
  const elsewhere = S.comments.filter((c) => c.file !== S.name && c.status === "open").length;
  const waiting = open.filter((c) => c.waiting).length;
  $("hint").textContent = [open.length ? `${open.length} open` : "", waiting ? `${waiting} waiting for Claude` : "",
    elsewhere ? `${elsewhere} open in other docs` : ""].filter(Boolean).join(" · ") || "Select text in the doc to comment on it";
  if (focused) box.querySelector(`.thread[data-id="${focused}"] textarea`)?.focus();
  updateLate();
}

function updateLate() {
  for (const t of document.querySelectorAll(".thread.waiting")) {
    const c = S.comments.find((x) => x.id === t.dataset.id);
    const last = c?.messages[c.messages.length - 1];
    t.querySelector(".late").hidden = !(last && Date.now() - last.ts > LATE_MS);
  }
}

// ---------------------------------------------------------------------------- live updates
async function refresh() {
  const st = await api("api/state");
  S.docs = st.docs;
  S.comments = st.comments;
  fillDocs();
  const want = decodeURIComponent(location.hash.slice(1));
  const has = (n) => n && S.docs.some((d) => d.name === n);
  const name = has(S.name) ? S.name : has(want) ? want : S.docs[0]?.name;
  if (name) return openDoc(name, { keep: name === S.name });
  $("doc").replaceChildren(el("p", "empty", `No docs yet. Ask Claude to write one in ${st.docsDir}/.`));
  renderThreads();
}

function listen() {
  const events = new EventSource("api/events");
  events.onopen = () => { $("live").classList.add("on"); refresh().catch(report); };   // catch up on anything missed
  events.onerror = () => $("live").classList.remove("on");
  events.onmessage = (e) => {
    const ev = JSON.parse(e.data);
    if (ev.type === "comments") {
      S.comments = ev.comments;
      markComments();
      renderThreads();
    } else if (ev.type === "docs") {
      S.docs = ev.docs;
      fillDocs();
      const cur = S.docs.find((d) => d.name === S.name);
      if (cur && cur.mtime !== S.mtime) openDoc(S.name, { keep: true }).catch(report);
      else if (!cur && S.docs.length) openDoc(S.docs[0].name).catch(report);
    } else if (ev.type === "show") {
      openDoc(ev.name, { lines: ev.lines, keep: ev.name === S.name }).catch(report);
    }
  };
}

$("docs").onchange = () => openDoc($("docs").value).catch(report);
$("add").onmousedown = (e) => e.preventDefault();        // keep the selection while clicking
$("add").onclick = openComposer;
$("composer").onsubmit = sendComment;
$("c-cancel").onclick = closeComposer;
$("c-text").onkeydown = (e) => { if (e.key === "Enter" && (e.ctrlKey || e.metaKey)) $("composer").requestSubmit(); };
document.addEventListener("mouseup", (e) => { if (!e.target.closest?.("#add")) setTimeout(pickSelection, 0); });
document.addEventListener("keyup", (e) => { if (e.shiftKey || e.key === "Shift") pickSelection(); });
document.addEventListener("keydown", (e) => { if (e.key === "Escape") { closeComposer(); $("add").hidden = true; } });
$("doc").addEventListener("scroll", () => { $("add").hidden = true; });
setInterval(updateLate, 10_000);
listen();
