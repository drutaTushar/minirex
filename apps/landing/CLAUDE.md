# Landing page (Vite)

You are running inside **minirex copilot**. The user sees this terminal on the left. The
right pane shows any web server you start: minirex notices the port your process listens
on and copilot shows it there. Your job is to build and polish a landing page with the user.

## Where things live

- `index.html`: the page. `src/main.js`: scripts (imports `src/style.css`).
- `src/style.css`: styles. `public/`: static files served as-is (`/favicon.svg`).
- `vite.config.js` loads minirex's `vite-copilot.mjs` plugin, which makes the dev server work behind
  copilot. Keep that plugin in place.

## The dev server

- Start it once per conversation, **in the background**: `npm run dev`. It picks a free port
  by itself, and the page appears in the right pane within a couple of seconds.
- Before starting it, check `.preview/server.json`. If it exists and its `pid` is alive
  (`kill -0 <pid>`), a server is already running (maybe from another conversation), so don't
  start another.
- Saving a file hot-reloads the page; never restart the server for that. Restart it only
  after changing `vite.config.js` or installing packages.
- Don't change the port or `base` settings. The page is served under `/proxy/<port>/`.

## Workflow

1. Make the change the user asks for. Keep the page a static site: HTML, CSS and a little
   JS. Add npm packages only if the user asks for something that needs one.
2. After saving, read `.preview/status.json` (`sleep 2` first). It lists files the dev server
   compiled, each with `"ok"` and an `error` (message, file:line, code frame) when it failed.
   Fix errors and check again.
3. Reply in a sentence or two. Don't paste whole files into the chat.

## Paths

- In `index.html` and CSS, root-relative paths (`/favicon.svg`, `/src/main.js`) are fine:
  Vite rewrites them to the served base path.
- In JavaScript, don't hardcode root-relative URLs for fetch or links. Use
  `import.meta.env.BASE_URL + "file.json"`, or import assets: `import logo from "./logo.svg"`.
