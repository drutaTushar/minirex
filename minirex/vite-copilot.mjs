// Vite plugin for apps that run behind minirex copilot.
//
//   cp "$(minirex assets)/vite-copilot.mjs" .        # copy it into your app; no dependencies
//
//   // vite.config.js
//   import copilot from "./vite-copilot.mjs";
//   export default { plugins: [copilot()] };
//
// 1. Port and base path. copilot shows a dev server at /proxy/<port>/ and strips that prefix
//    before forwarding. Vite's dev server emits absolute URLs (/@vite/client, /src/main.js), so
//    it must know the prefix up front: the plugin picks a free port (or $PORT), sets
//    base = /proxy/<port>/, and puts the prefix back on requests that arrive without it
//    (HTTP and the HMR WebSocket). The page then works both through copilot and directly.
// 2. Host check. Behind copilot (and a Cloudflare tunnel) the Host header is copilot's public
//    hostname, which nobody knows in advance, so allowedHosts is opened. The server still
//    binds to 127.0.0.1 only.
// 3. Feedback for Claude. Like the other apps' viewers, it writes .preview/status.json:
//    every changed file is compiled right away, so syntax and import errors show up there
//    even when no browser is open. .preview/server.json says where the server is running.

import fs from "node:fs";
import net from "node:net";
import path from "node:path";

function freePort() {
  return new Promise((resolve, reject) => {
    const s = net.createServer();
    s.unref();
    s.on("error", reject);
    s.listen(0, "127.0.0.1", () => {
      const { port } = s.address();
      s.close(() => resolve(port));
    });
  });
}

function writeJson(file, obj) {
  fs.mkdirSync(path.dirname(file), { recursive: true });
  const tmp = `${file}.tmp${process.pid}`;
  fs.writeFileSync(tmp, JSON.stringify(obj, null, 2) + "\n");
  fs.renameSync(tmp, file);
}

const stripAnsi = (s) => String(s).replace(/\x1b\[[0-9;]*m/g, "");
// Local time, like the other apps' status files: 2026-12-07T11:05:02
const stamp = () => { const d = new Date(); return new Date(d - d.getTimezoneOffset() * 60e3).toISOString().slice(0, 19); };

export default function copilot() {
  let base = null, root = process.cwd(), port = 0;

  const statusFile = () => path.join(root, ".preview", "status.json");
  function setStatus(file, ok, error) {
    let status = {};
    try { status = JSON.parse(fs.readFileSync(statusFile(), "utf8")); } catch {}
    status[file] = { ok, error: error ? stripAnsi(error) : null, checked: stamp() };
    try { writeJson(statusFile(), status); } catch {}
  }
  const errorText = (err) => [err.message, err.id && `File: ${path.relative(root, err.id)}${err.loc ? `:${err.loc.line}:${err.loc.column}` : ""}`, err.frame].filter(Boolean).join("\n");

  return {
    name: "minirex-copilot",
    apply: "serve",

    async config(config) {
      root = path.resolve(config.root || process.cwd());
      port = Number(process.env.PORT) || config.server?.port || (await freePort());
      base = `/proxy/${port}/`;
      return { base, server: { host: "127.0.0.1", port, strictPort: true, allowedHosts: true } };
    },

    configureServer(server) {
      const prefix = base.slice(0, -1);
      const addPrefix = (req) => {
        if (req.url !== prefix && !req.url.startsWith(base)) req.url = prefix + req.url;
      };
      // Registered here, these run before Vite's own middlewares and upgrade listener.
      server.middlewares.use((req, _res, next) => { addPrefix(req); next(); });
      server.httpServer?.prependListener("upgrade", addPrefix);

      const info = path.join(root, ".preview", "server.json");
      server.httpServer?.once("listening", () => {
        writeJson(info, { pid: process.pid, port, url: `http://127.0.0.1:${port}${base}`, started: stamp() });
      });
      const cleanup = () => { try { if (JSON.parse(fs.readFileSync(info, "utf8")).pid === process.pid) fs.unlinkSync(info); } catch {} };
      process.once("exit", cleanup);
      server.httpServer?.once("close", cleanup);

      // Errors the browser would see as Vite's red overlay also go to .preview/status.json.
      const hot = server.environments?.client?.hot;
      if (hot && typeof hot.send === "function") {
        const send = hot.send.bind(hot);
        hot.send = (payload, ...rest) => {
          if (payload && payload.type === "error" && payload.err) {
            const id = payload.err.id ? path.relative(root, payload.err.id) : "(dev server)";
            setStatus(id, false, errorText(payload.err));
          }
          return send(payload, ...rest);
        };
      }
    },

    // Compile each changed module now, so errors are reported without waiting for a browser.
    async hotUpdate({ file, server }) {
      if (this.environment.name !== "client") return;
      const rel = path.relative(root, file);
      if (rel.startsWith("..") || rel.startsWith(".preview") || !/\.(m?[jt]sx?|css|vue|svelte)$/.test(file)) return;
      try {
        await server.environments.client.transformRequest("/" + rel.split(path.sep).join("/"));
        setStatus(rel, true, null);
      } catch (err) {
        setStatus(rel, false, errorText(err));
      }
    },
  };
}
