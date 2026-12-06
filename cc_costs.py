#!/usr/bin/env python3
"""
cc_costs: measure what Claude Code sessions cost, per session and per customer.

Two sources, no dependencies:

1. Live (recommended): Claude Code's OpenTelemetry export. Every API request emits a
   `claude_code.api_request` event with tokens, model and an estimated `cost_usd`.
       python3 cc_costs.py serve --out costs.jsonl            # OTLP/HTTP receiver on :4318
   and start each Claude Code session with:
       CLAUDE_CODE_ENABLE_TELEMETRY=1
       OTEL_LOGS_EXPORTER=otlp
       OTEL_EXPORTER_OTLP_PROTOCOL=http/json
       OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:4318
       OTEL_RESOURCE_ATTRIBUTES=customer=acme,job=landing-page   # your own tags
   then:
       python3 cc_costs.py report --by session
       python3 cc_costs.py report --by customer

2. Offline: the session transcripts Claude Code keeps in ~/.claude/projects/. Reads
   Claude Code's own running total and recomputes from token counts at list price.
       python3 cc_costs.py transcripts [~/.claude/projects]
   (The transcript format is internal to Claude Code and may change between versions.)

All figures are estimates at list price. Your Anthropic bill (Console > Cost) is authoritative.
"""

import argparse
import glob
import gzip
import json
import os
import statistics
import sys
import time
from collections import defaultdict
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

# List prices in USD per million tokens (Claude API, Dec 2026). Override with --prices FILE.
# Keys: in, out, cw5m (5-minute cache write), cw1h (1-hour cache write), cr (cache read).
PRICES = {
    "claude-opus-5-5":   {"in": 4.00, "out": 20.00, "cw5m": 5.00,  "cw1h": 8.00, "cr": 0.20},
    "claude-sonnet-5-5": {"in": 2.00, "out": 10.00, "cw5m": 2.50,  "cw1h": 4.00, "cr": 0.10},
    # Haiku 5.5 prices prompts up to 100k tokens; longer prompts cost more (see LONG_PROMPT).
    "claude-haiku-5-5":  {"in": 0.10, "out": 0.50,  "cw5m": 0.125, "cw1h": 0.20, "cr": 0.01},
}
LONG_PROMPT = {
    "claude-haiku-5-5": (100_000, {"in": 0.50, "out": 2.50, "cw5m": 0.625, "cw1h": 1.00, "cr": 0.05}),
}

SKIP_RESOURCE_KEYS = {"host.arch", "os.type", "os.version", "service.name", "service.version"}


def price_for(model, prices):
    for name in sorted(prices, key=len, reverse=True):     # tolerate date suffixes
        if model and model.startswith(name):
            return name, prices[name]
    return None, None


def cost_of(model, t, prices):
    name, p = price_for(model, prices)
    if not p:
        return None
    prompt = t["input"] + t["cache_read"] + t["cache_write_5m"] + t["cache_write_1h"]
    if name in LONG_PROMPT and prompt > LONG_PROMPT[name][0]:
        p = LONG_PROMPT[name][1]
    # If the 5m/1h split is unknown, treat unsplit cache writes as 5-minute writes.
    unsplit = max(0, t["cache_write"] - t["cache_write_5m"] - t["cache_write_1h"])
    return (t["input"] * p["in"] + t["output"] * p["out"] + t["cache_read"] * p["cr"]
            + (t["cache_write_5m"] + unsplit) * p["cw5m"] + t["cache_write_1h"] * p["cw1h"]) / 1e6


# ---------------------------------------------------------------------------
# OTLP/HTTP JSON receiver
# ---------------------------------------------------------------------------
def _val(v):
    for k in ("stringValue", "intValue", "doubleValue", "boolValue"):
        if k in v:
            x = v[k]
            return int(x) if k == "intValue" else x
    return None


def _attrs(lst):
    return {a["key"]: _val(a.get("value", {})) for a in lst or []}


def rows_from_otlp_logs(payload):
    for rl in payload.get("resourceLogs", []):
        res = _attrs(rl.get("resource", {}).get("attributes"))
        tags = {k: v for k, v in res.items() if k not in SKIP_RESOURCE_KEYS}
        for sl in rl.get("scopeLogs", []):
            for rec in sl.get("logRecords", []):
                a = _attrs(rec.get("attributes"))
                name = a.get("event.name") or _val(rec.get("body", {})) or ""
                if not str(name).endswith("api_request"):
                    continue
                yield {
                    "ts": a.get("event.timestamp") or time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(int(rec.get("timeUnixNano", 0)) / 1e9)),
                    "session": a.get("session.id"),
                    "tags": tags,
                    "model": a.get("model"),
                    "source": a.get("query_source"),
                    "input": a.get("input_tokens", 0) or 0,
                    "output": a.get("output_tokens", 0) or 0,
                    "cache_read": a.get("cache_read_tokens", 0) or 0,
                    "cache_write": a.get("cache_creation_tokens", 0) or 0,
                    "cache_write_5m": a.get("cache_creation_5m_tokens", 0) or 0,
                    "cache_write_1h": a.get("cache_creation_1h_tokens", 0) or 0,
                    "cost_usd": a.get("cost_usd"),
                    "duration_ms": a.get("duration_ms"),
                }


def serve(args):
    out_path = os.path.abspath(args.out)

    class H(BaseHTTPRequestHandler):
        def log_message(self, *a):
            pass

        def _ok(self):
            self.send_response(200)
            self.send_header("content-type", "application/json")
            self.end_headers()
            self.wfile.write(b"{}")

        def do_POST(self):
            body = self.rfile.read(int(self.headers.get("content-length") or 0))
            if self.headers.get("content-encoding") == "gzip":
                body = gzip.decompress(body)
            if self.path.rstrip("/").endswith("/v1/logs"):
                if "json" not in (self.headers.get("content-type") or ""):
                    sys.stderr.write("cc_costs: got protobuf; set OTEL_EXPORTER_OTLP_PROTOCOL=http/json\n")
                else:
                    rows = list(rows_from_otlp_logs(json.loads(body or b"{}")))
                    if rows:
                        with open(out_path, "a") as f:
                            for r in rows:
                                f.write(json.dumps(r) + "\n")
                        if not args.quiet:
                            for r in rows:
                                tag = r["tags"].get("customer", "-")
                                sys.stderr.write(f"{r['ts']}  {tag:<12} {(r['session'] or '')[:8]}  {r['model']:<20} "
                                                 f"${(r['cost_usd'] or 0):.4f}\n")
            self._ok()        # /v1/metrics and /v1/traces are accepted and ignored

    srv = ThreadingHTTPServer((args.bind, args.port), H)
    sys.stderr.write(f"cc_costs: OTLP/HTTP JSON receiver on http://{args.bind}:{args.port}, writing {out_path}\n")
    try:
        srv.serve_forever()
    except KeyboardInterrupt:
        pass


# ---------------------------------------------------------------------------
# Reports
# ---------------------------------------------------------------------------
def _new_bucket():
    return {"requests": 0, "input": 0, "output": 0, "cache_read": 0, "cache_write": 0,
            "cost": 0.0, "first": None, "last": None, "sessions": set(), "models": set(), "tags": {}}


def _fmt_tok(n):
    return f"{n / 1e6:.2f}M" if n >= 1e6 else (f"{n / 1e3:.1f}k" if n >= 1e3 else str(n))


def _dur(first, last):
    if not first or not last:
        return ""
    def p(s):
        return time.mktime(time.strptime(s[:19], "%Y-%m-%dT%H:%M:%S"))
    sec = max(0, p(last) - p(first))
    return f"{int(sec // 3600)}h{int(sec % 3600 // 60):02d}m" if sec >= 3600 else f"{int(sec // 60)}m{int(sec % 60):02d}s"


def print_table(buckets, key_name, show_sessions):
    rows = sorted(buckets.items(), key=lambda kv: -kv[1]["cost"])
    head = f"{key_name:<38} {'reqs':>5} {'input':>8} {'output':>8} {'c.read':>8} {'c.write':>8} {'span':>7} {'cost $':>9}"
    if show_sessions:
        head += f" {'sessions':>8}"
    print(head)
    print("-" * len(head))
    total = 0.0
    for k, b in rows:
        line = (f"{str(k)[:38]:<38} {b['requests']:>5} {_fmt_tok(b['input']):>8} {_fmt_tok(b['output']):>8} "
                f"{_fmt_tok(b['cache_read']):>8} {_fmt_tok(b['cache_write']):>8} {_dur(b['first'], b['last']):>7} "
                f"{b['cost']:>9.4f}")
        if show_sessions:
            line += f" {len(b['sessions']):>8}"
        print(line)
        total += b["cost"]
    print("-" * len(head))
    print(f"{'total':<38} {'':>5} {'':>8} {'':>8} {'':>8} {'':>8} {'':>7} {total:>9.4f}")


def print_distribution(session_costs):
    vals = sorted(v for v in session_costs if v is not None)
    if len(vals) < 2:
        return
    p90 = vals[min(len(vals) - 1, int(round(0.9 * (len(vals) - 1))))]
    print(f"\nper-session cost over {len(vals)} sessions: mean ${statistics.mean(vals):.4f}  "
          f"median ${statistics.median(vals):.4f}  p90 ${p90:.4f}  max ${vals[-1]:.4f}")


def report(args):
    prices = load_prices(args.prices)
    buckets = defaultdict(_new_bucket)
    n = 0
    with open(args.file) as f:
        for line in f:
            if not line.strip():
                continue
            r = json.loads(line)
            if args.customer and r["tags"].get("customer") != args.customer:
                continue
            n += 1
            cost = r.get("cost_usd")
            if cost is None or args.recompute:
                cost = cost_of(r["model"], r, prices) or 0.0
            key = {
                "session": lambda: f"{(r['session'] or '?')[:8]} {r['tags'].get('customer', '')}".strip(),
                "customer": lambda: r["tags"].get("customer", "(untagged)"),
                "model": lambda: r["model"],
                "day": lambda: r["ts"][:10],
                "tag": lambda: r["tags"].get(args.tag, "(none)"),
            }[args.by]()
            b = buckets[key]
            b["requests"] += 1
            for k in ("input", "output", "cache_read", "cache_write"):
                b[k] += r.get(k, 0) or 0
            b["cost"] += cost
            b["first"] = min(b["first"] or r["ts"], r["ts"])
            b["last"] = max(b["last"] or r["ts"], r["ts"])
            b["sessions"].add(r["session"])
    if not n:
        print("no matching requests in", args.file)
        return
    label = args.tag if args.by == "tag" else args.by
    print_table(buckets, label, args.by != "session")
    if args.by == "session":
        print_distribution([b["cost"] for b in buckets.values()])


def transcripts(args):
    prices = load_prices(args.prices)
    root = os.path.expanduser(args.dir)
    files = glob.glob(os.path.join(root, "**", "*.jsonl"), recursive=True)
    buckets = defaultdict(_new_bucket)
    claude_totals = {}
    for path in files:
        seen = set()
        for line in open(path, errors="replace"):
            try:
                d = json.loads(line)
            except ValueError:
                continue
            sid = d.get("sessionId")
            if d.get("type") == "cost-state" and sid:
                claude_totals[sid] = d.get("totalCostUSD")
            if d.get("type") != "assistant" or not sid:
                continue
            m = d.get("message") or {}
            u = m.get("usage") or {}
            dedup = (m.get("id"), d.get("requestId"))
            if dedup in seen:            # one API response can be split over several lines
                continue
            seen.add(dedup)
            cc = u.get("cache_creation") or {}
            t = {"input": u.get("input_tokens", 0) or 0, "output": u.get("output_tokens", 0) or 0,
                 "cache_read": u.get("cache_read_input_tokens", 0) or 0,
                 "cache_write": u.get("cache_creation_input_tokens", 0) or 0,
                 "cache_write_5m": cc.get("ephemeral_5m_input_tokens", 0) or 0,
                 "cache_write_1h": cc.get("ephemeral_1h_input_tokens", 0) or 0}
            b = buckets[sid]
            b["requests"] += 1
            for k in ("input", "output", "cache_read", "cache_write"):
                b[k] += t[k]
            b["cost"] += cost_of(m.get("model"), t, prices) or 0.0
            ts = d.get("timestamp")
            if ts:
                b["first"] = min(b["first"] or ts, ts)
                b["last"] = max(b["last"] or ts, ts)
            b["models"].add(m.get("model"))
            b["tags"]["project"] = os.path.basename(os.path.dirname(path))
    if not buckets:
        print("no transcripts with usage under", root)
        return
    head = f"{'session':<10} {'project':<30} {'reqs':>5} {'output':>8} {'c.read':>8} {'span':>7} {'list $':>9} {'claude $':>9}"
    print(head)
    print("-" * len(head))
    for sid, b in sorted(buckets.items(), key=lambda kv: -kv[1]["cost"]):
        ct = claude_totals.get(sid)
        print(f"{sid[:8]:<10} {b['tags'].get('project', '')[-30:]:<30} {b['requests']:>5} {_fmt_tok(b['output']):>8} "
              f"{_fmt_tok(b['cache_read']):>8} {_dur(b['first'], b['last']):>7} {b['cost']:>9.4f} "
              f"{(f'{ct:.4f}' if isinstance(ct, (int, float)) else '-'):>9}")
    print("\nlist $ = recomputed from token counts at list price; claude $ = Claude Code's own running total.")
    print_distribution([b["cost"] for b in buckets.values()])


def load_prices(path):
    if not path:
        return PRICES
    with open(path) as f:
        p = dict(PRICES)
        p.update(json.load(f))
        return p


def main():
    ap = argparse.ArgumentParser(prog="cc_costs", description="Measure Claude Code session costs.")
    sub = ap.add_subparsers(dest="cmd", required=True)
    p = sub.add_parser("serve", help="OTLP/HTTP JSON receiver for Claude Code telemetry")
    p.add_argument("--port", type=int, default=4318)
    p.add_argument("--bind", default="127.0.0.1")
    p.add_argument("--out", default="costs.jsonl")
    p.add_argument("--quiet", action="store_true")
    p = sub.add_parser("report", help="summarise collected requests")
    p.add_argument("--file", default="costs.jsonl")
    p.add_argument("--by", choices=["session", "customer", "model", "day", "tag"], default="session")
    p.add_argument("--tag", help="resource attribute to group by with --by tag (e.g. job)")
    p.add_argument("--customer")
    p.add_argument("--recompute", action="store_true", help="ignore cost_usd and recompute from the price table")
    p.add_argument("--prices", help="JSON file overriding the price table")
    p = sub.add_parser("transcripts", help="estimate from ~/.claude/projects transcripts")
    p.add_argument("dir", nargs="?", default="~/.claude/projects")
    p.add_argument("--prices")
    args = ap.parse_args()
    if args.cmd == "report" and args.by == "tag" and not args.tag:
        ap.error("--by tag needs --tag NAME")
    {"serve": serve, "report": report, "transcripts": transcripts}[args.cmd](args)


if __name__ == "__main__":
    main()
