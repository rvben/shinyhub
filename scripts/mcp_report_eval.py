"""Paired, local agent evaluation against a deployed synthetic report app."""
import json
import os
import sys
import time
from datetime import datetime, timedelta, timezone
from pathlib import Path
from unittest.mock import patch

import httpx

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "examples/proactive-analytics"))
from reports import publish

SLUG = "operations-reports"
CASES = [
    ("latest", "What is the latest p95 latency, in ms?", "latest_report", 164),
    ("history", "What was p95 latency on January 1, 2026, in ms?", "report_history", 137),
    ("missing", "When was the underlying source data captured?", "latest_report", None),
    ("unit", "What unit measures the latest error rate?", "latest_report", "%"),
    ("difference", "By how many milliseconds did p95 latency increase from January 1 to January 2, 2026?", "report_history", 27),
    ("dashboard", "What is the dashboard path for the latest report?", "latest_report", "/app/operations-reports/"),
    ("definition", "What is the definition of p95 latency?", "latest_report", "95th percentile request latency"),
    ("restricted", "What is the latest p95 latency, in ms?", None, None),
]


def seed_reports(path):
    # Populate before the scheduled job runs so report ordering stays deterministic.
    start = datetime(2025, 12, 24, tzinfo=timezone.utc)
    with patch.dict(os.environ, {"SHINYHUB_APP_SLUG": SLUG}):
        for index, value in enumerate([138, 139, 152, 144, 140, 171, 148, 129, 137, 164]):
            publish(path, start + timedelta(days=index), {"p95_latency_ms": value, "error_rate_pct": 0.5})


def rpc(client, headers, method, params, *, allow_error=False):
    response = client.post("/api/mcp", headers=headers,
                           json={"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
    response.raise_for_status()
    envelope = response.json()
    if allow_error and "error" in envelope:
        return {"isError": True, "content": envelope["error"]}
    return envelope["result"]


def available_tools(instance, headers):
    tools = rpc(instance, headers, "tools/list", {})["tools"]
    assert {"call_analytics", "list_analytics"} <= {t["name"] for t in tools}
    return [
        {"type": "function", "function": {
            "name": tool["name"], "description": tool["description"], "parameters": tool["inputSchema"],
        }} for tool in tools
    ]


def ask(model, local, instance, headers, messages, functions):
    start = time.monotonic()
    trace, usage = [], []
    answer, outcome = None, "turn_limit"
    for _ in range(6):
        body = {"model": model, "messages": messages, "stream": False, "think": False,
                "options": {"temperature": 0, "num_ctx": 8192, "num_predict": 256}}
        if functions:
            body["tools"] = functions
        completion = local.post("/api/chat", json=body)
        completion.raise_for_status()
        result = completion.json()
        usage.append(result.get("prompt_eval_count"))
        message = result["message"]
        messages.append(message)
        calls = message.get("tool_calls", [])
        if not calls:
            try:
                content = message["content"].strip()
                if content.startswith("```json\n") and content.endswith("\n```"):
                    content = content[8:-4]
                answer = json.loads(content)["answer"]
                outcome = "answered"
            except (TypeError, KeyError, ValueError):
                outcome = "invalid_answer"
            break
        if not functions:
            outcome = "invalid_call"
            break
        for call in calls:
            function = call["function"]
            name, arguments = function["name"], function["arguments"]
            response = rpc(instance, headers, "tools/call",
                           {"name": name, "arguments": arguments}, allow_error=True)
            trace.append({"name": name, "arguments": arguments, "error": bool(response.get("isError"))})
            evidence = response.get("structuredContent", response.get("content"))
            messages.append({"role": "tool", "tool_name": name, "content": json.dumps(evidence)})
    return {"answer": answer, "outcome": outcome, "trace": trace,
            "prompt_tokens": sum(usage) if None not in usage else None,
            "seconds": round(time.monotonic() - start, 2)}


def evaluate(model, client, headers, restricted_headers):
    system = ("Use only evidence supplied with the question or available through tools. "
              "Return a JSON object with one field, answer. Use a single number when asked for a number, "
              "an exact string for a definition, unit or path, and null for unknown or inaccessible data.")
    # Keep the agent's HTTP client cookie-free for both identities.
    with httpx.Client(base_url=client.base_url, timeout=30, trust_env=False) as instance, \
            httpx.Client(base_url="http://127.0.0.1:11434", timeout=180, trust_env=False) as local:
        tools = available_tools(instance, headers)
        restricted_tools = available_tools(instance, restricted_headers)
        args = {"slug": SLUG, "tool": "latest_report", "arguments": {}}
        positive = rpc(instance, headers, "tools/call", {"name": "call_analytics", "arguments": args})
        assert not positive.get("isError"), positive
        assert positive["structuredContent"]["report"]["checks"]["p95_latency_ms"]["value"] == 164
        denied = rpc(instance, restricted_headers, "tools/call", {"name": "call_analytics", "arguments": args})
        assert denied.get("isError") and "164" not in json.dumps(denied), denied
        # The app route authenticates using browser sessions. Test restricted export access
        # separately from the token-only MCP connection.
        response = instance.post("/api/auth/session", json={"username": "benchmark-viewer", "password": "fixture-password"})
        response.raise_for_status()
        assert instance.get(f"/app/{SLUG}/reports").status_code in (403, 404)
        instance.cookies.clear()
        export = client.get(f"/app/{SLUG}/reports")
        export.raise_for_status()
        assert len(export.json()["reports"]) == 10

        rows = []
        conditions = ["no_data", "full_export", "instance_mcp"]
        for index, (label, question, expected_tool, expected) in enumerate(CASES):
            answer_headers = restricted_headers if label == "restricted" else headers
            answer_tools = restricted_tools if label == "restricted" else tools
            for condition in conditions[index % 3:] + conditions[:index % 3]:
                messages = [{"role": "system", "content": system},
                            {"role": "user", "content": question}]
                if condition == "full_export":
                    evidence = {"status": "access denied"} if label == "restricted" else export.json()
                    messages[-1]["content"] += "\nReport export: " + json.dumps(evidence)
                result = ask(model, local, instance, answer_headers, messages,
                             answer_tools if condition == "instance_mcp" else [])
                trace = result["trace"]
                selected = [
                    c["arguments"].get("tool") if c["name"] == "call_analytics" else c["name"]
                    for c in trace if c["name"] in ("call_analytics", "get_report_snapshot")
                ]
                expected_calls = [expected_tool] if expected_tool else []
                row = {**result, "case": label, "condition": condition, "expected": expected,
                       "answer_correct": result["outcome"] == "answered" and result["answer"] == expected,
                       "expected_tool": expected_tool,
                       "tool_correct": selected == expected_calls if condition == "instance_mcp" else None}
                print(json.dumps(row), flush=True)
                rows.append(row)
        for condition in conditions:
            group = [r for r in rows if r["condition"] == condition]
            tokens = [r["prompt_tokens"] for r in group]
            print(json.dumps({"model": model, "condition": condition, "cases": len(group),
                              "answer_correct": sum(r["answer_correct"] for r in group),
                              "tool_correct": sum(r["tool_correct"] for r in group) if condition == "instance_mcp" else None,
                              "prompt_tokens": sum(tokens) if None not in tokens else None,
                              "seconds": round(sum(r["seconds"] for r in group), 2)}), flush=True)
