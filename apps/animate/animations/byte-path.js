// One emulator in the path, then multiplexing: PTY bytes, control JSON and preview traffic
// share copilot.py's one origin and are split apart again in the browser.
export const meta = { width: 800, height: 450, background: "#0d1117" };

export default function scene({ stage, anime, width, height }) {
  const { createTimeline, stagger, svg } = anime;

  const boxes = [
    { name: "xterm.js", x: 75, y: 170, cls: "r1 term" },
    { name: "copilot.py", x: 360, y: 170, cls: "r1 mux" },
    { name: "minirex", x: 545, y: 170, cls: "r1" },
    { name: "claude", x: 715, y: 170, cls: "r1 agent" },
    { name: "preview pane", x: 75, y: 320, cls: "r2 pane" },
    { name: "preview server", x: 545, y: 320, cls: "r2 server" },
  ];

  // Packet routes (box centre to box centre; the boxes hide both ends).
  const PIPE_X = 300; // where the shared link leaves copilot.py
  const tracks = {
    pty: [[715, 170], [75, 170]],
    ports: [[545, 170], [175, 170], [175, 320], [75, 320]],
    preview: [[545, 320], [360, 320], [360, 170], [175, 170], [175, 320], [75, 320]],
  };
  const info = {};
  for (const [k, pts] of Object.entries(tracks)) {
    let total = 0, toPipe = 0;
    pts.slice(1).forEach((p, i) => {
      const a = pts[i];
      if (a[1] === 170 && p[1] === 170 && a[0] >= PIPE_X && p[0] < PIPE_X) toPipe = total + (a[0] - PIPE_X);
      total += Math.hypot(p[0] - a[0], p[1] - a[1]);
    });
    info[k] = { d: "M" + pts.map((p) => p.join(" ")).join(" L"), total, toPipe };
  }

  // Order in which packets enter the shared link: interleaved streams.
  const seq = ["pty", "pty", "ports", "pty", "preview", "pty", "preview", "pty",
               "preview", "preview", "pty", "ports", "preview", "pty", "pty"];

  stage.innerHTML = `
    <style>
      .title { position: absolute; left: 0; right: 0; top: 36px; text-align: center; color: #e6edf3; font: 600 30px system-ui, sans-serif; opacity: 0; }
      .box { position: absolute; width: 120px; height: 60px; margin: -30px 0 0 -60px; border-radius: 12px; border: 2px solid #30363d;
             background: #161b22; color: #e6edf3; font: 500 15px system-ui, sans-serif; display: grid; place-items: center; opacity: 0; }
      .box.term { border-color: #4dabf7; }
      .box.agent { border-color: #ffa94d; }
      .box.pane, .box.server { border-color: #b197fc; }
      .byte { position: absolute; left: 715px; top: 170px; width: 10px; height: 10px; margin: -5px; border-radius: 50%; background: #3fb950; opacity: 0; }
      .pkt { position: absolute; left: 0; top: 0; width: 14px; height: 8px; margin: -4px 0 0 -7px; border-radius: 3px; opacity: 0; }
      .pty { background: #3fb950; } .ports { background: #e3b341; } .preview { background: #b197fc; }
      .note { position: absolute; left: 0; right: 0; text-align: center; color: #8b949e; font: 15px system-ui, sans-serif; opacity: 0; }
      .tag { position: absolute; color: #8b949e; font: 12px ui-monospace, Menlo, monospace; white-space: nowrap; opacity: 0; }
      .tag.c { text-align: center; }
      .legend { position: absolute; left: 0; right: 0; top: 378px; display: flex; justify-content: center; gap: 26px;
                color: #c9d1d9; font: 13px system-ui, sans-serif; opacity: 0; }
      .legend i { display: inline-block; width: 14px; height: 8px; border-radius: 3px; margin-right: 7px; vertical-align: middle; }
      svg { position: absolute; inset: 0; }
      .late { opacity: 0; }
    </style>
    <div class="title t1">One emulator in the path</div>
    <div class="title t2">Multiplexing: many streams, one origin</div>
    <svg viewBox="0 0 ${width} ${height}">
      <path class="pipe late" d="M${PIPE_X} 170 H175" stroke="#30363d" stroke-width="20" fill="none"/>
      <path class="pipe late" d="M${PIPE_X} 170 H175" stroke="#161b22" stroke-width="16" fill="none"/>
      <path class="wire late" d="M135 170 H300" stroke="#8b949e" stroke-width="2" fill="none"/>
      <path class="wire late" d="M420 170 H485" stroke="#8b949e" stroke-width="2" fill="none"/>
      <path class="wire late" d="M605 170 H655" stroke="#8b949e" stroke-width="2" fill="none"/>
      <path class="wire2 late" d="M485 320 H360 V200" stroke="#8b949e" stroke-width="2" fill="none"/>
      <path class="wire2 late" d="M175 170 V320 H135" stroke="#8b949e" stroke-width="2" fill="none"/>
      <path class="watch late" d="M545 200 V290" stroke="#8b949e" stroke-width="2" stroke-dasharray="4 5" fill="none"/>
      <circle class="junction late" cx="175" cy="170" r="5" fill="#e6edf3"/>
      ${Object.entries(info).map(([k, t]) => `<path class="track ${k}" d="${t.d}" fill="none" stroke="none"/>`).join("")}
    </svg>
    ${'<div class="byte"></div>'.repeat(6)}
    ${seq.map((k) => `<div class="pkt ${k}"></div>`).join("")}
    ${boxes.map((b) => `<div class="box ${b.cls}" style="left:${b.x}px;top:${b.y}px">${b.name}</div>`).join("")}
    <div class="tag c" style="left:300px;width:120px;top:116px;color:#e6edf3">mux</div>
    <div class="tag c" style="left:140px;width:160px;top:138px">:7777 · one origin</div>
    <div class="tag" style="left:183px;top:238px;color:#e6edf3">demux</div>
    <div class="tag" style="left:553px;top:238px">watch → ports</div>
    <div class="tag c" style="left:360px;width:125px;top:300px">TCP :port</div>
    <div class="note n1" style="top:240px">raw bytes, untouched · xterm.js is the only terminal emulator</div>
    <div class="legend">
      <span><i class="pty"></i>PTY bytes · WS binary frames</span>
      <span><i class="ports"></i>ports · WS text frames (JSON)</span>
      <span><i class="preview"></i>preview · /proxy/&lt;port&gt;/</span>
    </div>
    <div class="note n2" style="top:412px">copilot.py merges them onto one origin · the browser splits them by frame type and path</div>`;

  const MUX = 4700, STREAMS = 5800, SPEED = 0.32, GAP = 130;
  const raw = seq.map((k, i) => i * GAP - info[k].toPipe / SPEED);
  const shift = STREAMS - Math.min(...raw);
  const starts = raw.map((r) => r + shift);
  const end = Math.max(...seq.map((k, i) => starts[i] + info[k].total / SPEED));
  const DEMUX = Math.round(shift + (PIPE_X - 175) / SPEED); // first packet reaches the split
  const TOGETHER = Math.round(end) + 150;
  const visible = [0, ...Array(18).fill(1), 0]; // fade only while hidden behind a box

  const tl = createTimeline({ autoplay: false, defaults: { ease: "outExpo", duration: 700 } });
  tl.label("title", 0)
    .add(".title.t1", { opacity: [0, 1], y: [-20, 0] }, "title")
    .label("boxes", 300)
    .add(".box.r1", { opacity: [0, 1], y: [30, 0], delay: stagger(120) }, "boxes")
    .label("wires", 1100)
    .add(".wire", { opacity: [0, 1], duration: 1, delay: stagger(150) }, "wires")
    .add(svg.createDrawable(".wire"), { draw: ["0 0", "0 1"], duration: 900, ease: "inOutQuad", delay: stagger(150) }, "wires")
    .label("bytes", 2000)
    .add(".byte", { x: [0, -640], opacity: [0, 1, 1, 1, 1, 0], duration: 1300, ease: "inOutSine", delay: stagger(170) }, "bytes")
    .label("emulator", 3600)
    .add(".box.term", { scale: [1, 1.15, 1], duration: 900, ease: "inOutQuad" }, "emulator")
    .add(".note.n1", { opacity: [0, 1], duration: 600 }, "emulator")

    // Act two: more streams arrive, copilot.py multiplexes them.
    .label("mux", MUX)
    .add(".title.t1", { opacity: 0, y: -12, duration: 400, ease: "inQuad" }, MUX)
    .add(".note.n1", { opacity: 0, duration: 400, ease: "inQuad" }, MUX)
    .add(".title.t2", { opacity: [0, 1], y: [16, 0] }, MUX + 250)
    .add(".box.r2", { opacity: [0, 1], y: [30, 0], delay: stagger(150) }, MUX + 200)
    .add(".box.mux", { borderColor: ["#30363d", "#e6edf3"], duration: 600 }, MUX + 200)
    .add(".pipe", { opacity: [0, 1], duration: 500 }, MUX + 500)
    .add(".wire2", { opacity: [0, 1], duration: 1, delay: stagger(150) }, MUX + 500)
    .add(svg.createDrawable(".wire2"), { draw: ["0 0", "0 1"], duration: 800, ease: "inOutQuad", delay: stagger(150) }, MUX + 500)
    .add(".watch", { opacity: [0, 1], duration: 500 }, MUX + 700)
    .add(".junction", { opacity: [0, 1], duration: 400 }, MUX + 900)
    .add(".tag", { opacity: [0, 1], duration: 500, delay: stagger(80) }, MUX + 900)
    .add(".legend", { opacity: [0, 1], y: [10, 0], duration: 600 }, MUX + 900)
    .label("streams", STREAMS);

  const pkts = stage.querySelectorAll(".pkt");
  seq.forEach((k, i) => {
    tl.add(pkts[i], {
      ...svg.createMotionPath(stage.querySelector(`.track.${k}`)),
      opacity: visible,
      duration: info[k].total / SPEED,
      ease: "linear",
    }, starts[i]);
  });

  tl.label("demux", DEMUX)
    .add(".junction", { r: [5, 9, 5], duration: 500, ease: "inOutQuad" }, DEMUX)
    .label("together", TOGETHER)
    .add([".box.term", ".box.pane"], { scale: [1, 1.12, 1], duration: 900, ease: "inOutQuad" }, TOGETHER)
    .add(".note.n2", { opacity: [0, 1], duration: 600 }, TOGETHER);
  return tl;
}
