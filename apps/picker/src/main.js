import "./style.css";

// The page talks to server.mjs over Vite's own HMR WebSocket: import.meta.hot.send() goes up,
// "picker:state" events come down whenever the board changes (from here, or from Claude).
const $ = (id) => document.getElementById(id);
const esc = (s) => String(s).replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c]));
let state = null;
let prevIds = null;

// Light Markdown for Claude's messages: headings, lists, paragraphs, bold, italic, code.
function md(text) {
  const inline = (s) => esc(s).replace(/`([^`]+)`/g, "<code>$1</code>").replace(/\*\*([^*]+)\*\*/g, "<b>$1</b>").replace(/\*([^*]+)\*/g, "<i>$1</i>");
  const out = [];
  let list = null;
  const flush = () => { if (list) { out.push(`</${list}>`); list = null; } };
  for (const line of String(text).split(/\r?\n/)) {
    let m;
    if ((m = line.match(/^#{1,3}\s+(.*)/))) { flush(); out.push(`<h3>${inline(m[1])}</h3>`); }
    else if ((m = line.match(/^\s*[-*]\s+(.*)/))) { if (list !== "ul") { flush(); out.push("<ul>"); list = "ul"; } out.push(`<li>${inline(m[1])}</li>`); }
    else if ((m = line.match(/^\s*\d+[.)]\s+(.*)/))) { if (list !== "ol") { flush(); out.push("<ol>"); list = "ol"; } out.push(`<li>${inline(m[1])}</li>`); }
    else if (!line.trim()) flush();
    else { flush(); out.push(`<p>${inline(line)}</p>`); }
  }
  flush();
  return out.join("");
}

function render() {
  if (!state) return;
  $("title").textContent = state.title;
  document.title = state.title + " · Picker";
  const n = state.picked.length;
  $("count").textContent = `${n} picked`;
  $("count").classList.toggle("on", n > 0);
  $("clear").disabled = !n;

  const groups = new Map();
  for (const it of state.items) {
    const g = it.group || "";
    if (!groups.has(g)) groups.set(g, []);
    groups.get(g).push(it);
  }
  const fresh = (id) => prevIds && !prevIds.has(id);
  $("board").innerHTML = [...groups].map(([g, items]) => `
    <section>
      ${g ? `<h2>${esc(g)}</h2>` : ""}
      <div class="grid">${items.map((it) => {
        const order = state.picked.indexOf(it.id);
        return `<button class="card${order >= 0 ? " picked" : ""}${fresh(it.id) ? " fresh" : ""}" data-id="${esc(it.id)}">
          ${order >= 0 ? `<span class="order">${order + 1}</span>` : ""}
          ${it.emoji ? `<span class="emoji">${esc(it.emoji)}</span>` : ""}
          <span class="label">${esc(it.label)}</span>
          ${it.note ? `<span class="note">${esc(it.note)}</span>` : ""}
        </button>`;
      }).join("")}</div>
    </section>`).join("") || `<p class="empty">The board is empty. Ask Claude to fill it.</p>`;
  prevIds = new Set(state.items.map((it) => it.id));

  $("message").hidden = !state.message;
  if (state.message) {
    $("msg-title").textContent = state.message.title;
    $("msg-body").innerHTML = md(state.message.body);
  }
}

$("board").addEventListener("click", (e) => {
  const card = e.target.closest(".card");
  if (!card || !state) return;
  const id = card.dataset.id;
  // Optimistic: flip it now, the server's broadcast confirms it.
  state.picked = state.picked.includes(id) ? state.picked.filter((p) => p !== id) : [...state.picked, id];
  render();
  import.meta.hot.send("picker:toggle", { id });
});
$("clear").onclick = () => import.meta.hot.send("picker:clear");
$("dismiss").onclick = () => import.meta.hot.send("picker:dismiss");

if (import.meta.hot) {
  import.meta.hot.on("picker:state", (s) => { state = s; render(); });
  import.meta.hot.on("vite:ws:connect", () => { $("conn").className = "conn on"; import.meta.hot.send("picker:hello"); });
  import.meta.hot.on("vite:ws:disconnect", () => { $("conn").className = "conn off"; });
  import.meta.hot.send("picker:hello");
} else {
  $("board").innerHTML = '<p class="empty">This page needs the picker server (node server.mjs).</p>';
}
