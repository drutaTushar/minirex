# review: a two-way Claude Code channel for doc review

A Claude Code plugin whose MCP server is a **channel**. It serves a page that renders the
Markdown files in the project's `docs/`. You select text there and comment on it. The comment
reaches the running Claude session as a channel event, without anyone typing in the terminal.
Claude edits the doc and answers in the comment's thread with the plugin's `reply` tool. The
page re-renders as the file changes.

```
page ──POST api/comment, api/reply──► server.mjs ──notifications/claude/channel──► Claude
page ◄──────────── api/events (SSE)── server.mjs ◄──tools: reply, show_doc…─────── Claude
```

## Run it

In minirex copilot this is the `review` app, and copilot passes the flags below. On its own,
from the project directory (the one with `docs/`):

```bash
npm install --prefix plugin
claude --plugin-dir ./plugin --dangerously-load-development-channels plugin:review@inline
```

Claude Code asks you to confirm the development channel, then starts this server. The server
prints the page's address on stderr, and `/mcp` shows it as `plugin:review:review`. It listens on
a free port; set `REVIEW_PORT` to choose one.

Channels are a Claude Code research preview. They need a claude.ai or Console login. On Team and
Enterprise plans an admin has to enable them first. A plugin that isn't on Anthropic's channel
allowlist runs only with `--dangerously-load-development-channels`, and Claude asks for that
confirmation every time a session starts.

## What Claude sees

```
<channel source="plugin:review:review" kind="comment" comment_id="c3" file="docs/plan.md" lines="12-14">
> the selected text

the comment
</channel>
```

`kind="reply"` is a follow-up message in an existing thread.

| Tool | |
|---|---|
| `reply(comment_id, text, resolve?)` | Answer in the thread; `resolve: true` closes it |
| `list_comments(status?)` | The open threads (or `"all"`), for catching up after a restart |
| `show_doc(file, lines?)` | Open a doc in the page, scrolled to `lines` |

Threads are saved in `.review/comments.json`. Comments sent while no Claude session is
running are kept there but never delivered, so ask Claude to run `list_comments`.

## Safety

A channel event is a prompt, so the server accepts requests only when their `Host` and `Origin`
are its own `127.0.0.1`/`localhost` address. That rules out DNS rebinding and other web pages.
Copilot's proxy checks its own token first, then presents the page's requests with that address.
Docs render with raw HTML off, and the page has a strict Content-Security-Policy. The plugin
doesn't relay permission prompts: anyone who could reach it could approve tool use.
