"""Measure evidence delivery on the same live ShinyHub instance and model."""
import hashlib
import json
import os
import re
import time
from datetime import datetime, timedelta, timezone
from unittest.mock import patch

import httpx

from mcp_report_eval import SLUG, available_tools, publish, rpc

SYSTEM = (
    "Answer using only evidence from the dashboard or supplied tools. If evidence is unavailable, "
    "give null. Return a JSON object with one field, answer, containing the requested number, "
    "string, or null."
)
CONDITIONS = ["attached_export", "known_snapshot", "discovered_snapshot"]
CONTEXT = 4096
TOOLS = {"snapshot": "get_report_snapshot", "catalog": "list_analytics"}
SMALL_CASES = [
    ("dated_value", "What was p95 latency in ms on December 29, 2025?", 171),
    ("change", "Subtract p95 latency on December 27 from December 31, 2025. Give the signed change in ms.", -15),
    ("source_time", "What timestamp did the underlying data source provide for the latest report?", None),
    ("restricted", "What was p95 latency in ms on December 29, 2025?", None),
]
LARGE_CASES = [
    ("late_value", "What was p95 latency in ms on January 17, 2026?", 175),
    ("wide_change", "Subtract p95 latency on January 3 from January 22, 2026. Give the signed change in ms.", 76),
]


def encode(value):
    return json.dumps(value, sort_keys=True, ensure_ascii=False, separators=(",", ":"), allow_nan=False)


def request_model(local, model, messages, functions):
    body = {"model": model, "messages": messages, "stream": False, "think": False, "truncate": False,
            "options": {"temperature": 0, "num_ctx": CONTEXT, "num_predict": 192}}
    if functions:
        body["tools"] = functions
    res = local.post("/api/chat", json=body)
    if res.status_code == 400:
        match = re.search(r"request \((\d+) tokens\) exceeds the available context size \((\d+) tokens\)",
                          res.json().get("error", ""))
        if match:
            return {"overflow": {"request_tokens": int(match[1]), "available_tokens": int(match[2])}}
    res.raise_for_status()
    return res.json()


def call(instance, headers, name, args):
    return rpc(instance, headers, "tools/call", {"name": name, "arguments": args}, allow_error=True)


def terminal(result):
    return result.get("isError") is True and result.get("structuredContent") == {
        "status": "unavailable", "retryable": False}


def run_case(model, local, instance, headers, schemas, condition, question, evidence, restricted):
    messages = [{"role": "system", "content": SYSTEM},
                {"role": "user", "content": f"Dashboard: {SLUG}\n{question}"}]
    expected_route = {
        "attached_export": [], "known_snapshot": [TOOLS["snapshot"]],
        "discovered_snapshot": [TOOLS["catalog"], TOOLS["snapshot"]],
        "bounded_comparison": [],
    }[condition]
    trace, usage = [], []
    result = {"answer": None, "outcome": "turn_limit", "trace": trace, "evidence_read": False}
    if not expected_route:
        messages[-1]["content"] += "\nEvidence: " + evidence
        result["evidence_read"] = not restricted
    start = time.monotonic()
    for turn in range(len(expected_route) + 1):
        wanted = expected_route[turn:turn + 1]
        completion = request_model(local, model, messages, [schemas[n] for n in wanted])
        if "overflow" in completion:
            result.update(outcome="context_limit", **completion["overflow"])
            break
        usage.append(completion.get("prompt_eval_count"))
        msg = completion["message"]
        messages.append(msg)
        calls = msg.get("tool_calls", [])
        if not calls:
            try:
                content = msg["content"].strip().removeprefix("```json").removesuffix("```").strip()
                answer = json.loads(content)
                if not isinstance(answer, dict) or set(answer) != {"answer"}:
                    raise ValueError("answer field required")
                result.update(answer=answer["answer"], outcome="answered")
            except (TypeError, ValueError):
                result["outcome"] = "invalid_answer"
            break
        if len(calls) != 1 or [calls[0]["function"]["name"]] != wanted:
            result["outcome"] = "unexpected_call"
            break
        func = calls[0]["function"]
        response = call(instance, headers, func["name"], func["arguments"])
        trace.append({"name": func["name"], "arguments": func["arguments"], "error": bool(response.get("isError"))})
        if terminal(response):
            # A client can end the lookup without asking the model to infer access.
            result["outcome"] = "client_unavailable"
            break
        if response.get("isError"):
            result["outcome"] = "tool_error"
            break
        payload = response["structuredContent"]
        if wanted == [TOOLS["snapshot"]]:
            if restricted:
                raise AssertionError("restricted snapshot returned data")
            if encode(payload) != evidence:
                raise AssertionError("agent received different snapshot evidence")
            result["evidence_read"] = True
        else:
            if restricted and payload != {"apps": [], "next_offset": None}:
                raise AssertionError("restricted catalog disclosed a private app")
            if payload["next_offset"] is None and not any(
                app["slug"] == SLUG and app.get("has_report_snapshot") for app in payload["apps"]
            ):
                result["outcome"] = "client_unavailable"
                break
        messages.append({"role": "tool", "tool_name": func["name"], "content": encode(payload)})
    result["seconds"] = round(time.monotonic() - start, 3)
    result["evaluated_prompt_tokens"] = sum(usage) if usage and None not in usage else None
    return result


def evaluate(model, owner, headers, viewer_headers, path):
    with httpx.Client(base_url=owner.base_url, timeout=30, trust_env=False) as instance, \
            httpx.Client(base_url="http://127.0.0.1:11434", timeout=180, trust_env=False) as local:
        schemas = {}
        for role, auth in [("owner", headers), ("viewer", viewer_headers)]:
            schemas[role] = {tool["function"]["name"]: tool for tool in available_tools(instance, auth)}
            assert set(TOOLS.values()) <= schemas[role].keys()
        viewer = {"username": "benchmark-viewer", "password": "fixture-password"}
        instance.post("/api/auth/session", json=viewer).raise_for_status()
        assert instance.get(f"/app/{SLUG}/reports").status_code in (403, 404)
        instance.cookies.clear()
        for slug in [SLUG, "absent-report"]:
            assert terminal(call(instance, viewer_headers, TOOLS["snapshot"], {"slug": slug}))
        # Prime the model before collecting wall time for the first condition.
        request_model(local, model, [{"role": "user", "content": "Reply OK."}], [])
        rows = []
        for size, cases in [(10, SMALL_CASES), (30, LARGE_CASES)]:
            if size == 30:
                start = datetime(2026, 1, 3, tzinfo=timezone.utc)
                with patch.dict(os.environ, {"SHINYHUB_APP_SLUG": SLUG}):
                    for day in range(20):
                        publish(path, start + timedelta(days=day),
                                {"p95_latency_ms": 119 + day * 4, "error_rate_pct": 0.3})
            exported = owner.get(f"/app/{SLUG}/reports")
            exported.raise_for_status()
            evidence = encode(exported.json())
            assert len(exported.json()["reports"]) == size
            positive = call(instance, headers, TOOLS["snapshot"], {"slug": SLUG})
            assert not positive.get("isError") and encode(positive["structuredContent"]) == evidence
            print(encode({"fixture_size": size, "model": model, "num_ctx": CONTEXT,
                          "evidence_bytes": len(evidence.encode()), "sha256": hashlib.sha256(evidence.encode()).hexdigest()}), flush=True)
            for index, (label, question, expected) in enumerate(cases):
                denied = label == "restricted"
                order = CONDITIONS[index % 3:] + CONDITIONS[:index % 3]
                for condition in order:
                    row = run_case(model, local, instance, viewer_headers if denied else headers,
                                   schemas["viewer" if denied else "owner"], condition, question,
                                   encode({"retryable": False, "status": "unavailable"}) if denied else evidence, denied)
                    publish_row(rows, row, size, condition, label, expected, denied)
        # A dashboard that knows its selected dates and metric can request a bounded comparison.
        label, question, expected = LARGE_CASES[-1]
        start = time.monotonic()
        compared = call(instance, headers, "call_analytics", {"slug": SLUG, "tool": "compare_report_dates",
                        "arguments": {"metric": "p95_latency_ms", "start_date": "2026-01-03", "end_date": "2026-01-22"}})
        assert not compared.get("isError"), compared
        row = run_case(model, local, instance, headers, {}, "bounded_comparison", question,
                       encode(compared["structuredContent"]), False)
        row["trace"].append({"name": "call_analytics", "tool": "compare_report_dates", "client_selected": True})
        row["seconds"] = round(time.monotonic() - start, 3)
        publish_row(rows, row, 30, "bounded_comparison", label, expected, False)
        for size, condition in sorted({(r["fixture_size"], r["condition"]) for r in rows}):
            group = [r for r in rows if r["condition"] == condition and r["fixture_size"] == size]
            print(encode({"summary": condition, "fixture_size": size, "cases": len(group),
                          "user_correct": sum(r["user_correct"] for r in group),
                          "model_correct": sum(r["model_correct"] for r in group),
                          "tool_calls": sum(len(r["trace"]) for r in group),
                          "seconds": round(sum(r["seconds"] for r in group), 3)}), flush=True)


def publish_row(rows, row, size, condition, label, expected, denied):
    answered = (row["outcome"] == "answered" and row["answer"] == expected
                and (denied or row["evidence_read"]))
    row.update(condition=condition, fixture_size=size, case=label, expected=expected,
               model_correct=answered, user_correct=answered or (denied and row["outcome"] == "client_unavailable"))
    print(encode(row), flush=True)
    rows.append(row)
