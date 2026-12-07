---
theme: black
transition: slide
---

# Copilot mode

Claude on the left · the artifact on the right

minirex · one Python file, standard library only

---

## The idea

- Claude edits files in an app directory
- A viewer renders them live, next to the terminal
- You point at things on the right and talk on the left <!-- .element: class="fragment" -->

Note:
Same pattern as artifacts in the Claude apps, but it's your own server and any file format.

---

## One emulator in the path

![Terminal bytes from claude to xterm.js](assets/one-emulator.svg)

copilot never parses the terminal stream

---

## Finding the preview

```python [1-3|5-6]
# minirex walks each session's process tree in /proc,
# collects socket inodes from /proc/<pid>/fd and matches
# them against LISTEN entries in /proc/net/tcp*
ports = scan_ports(roots)
# copilot gets changes from the `watch` request and
# serves them at /proxy/<port>/
```

---

## Apps

--

### Mermaid · Excalidraw

Diagrams and whiteboards

--

### Slides · Charts · Animations

Markdown decks, Vega-Lite, anime.js

--

### Vite · MCP

Dev servers Claude starts itself, and two-way tools

---

# Thanks

`python3 copilot.py`
