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
    completion = res.json()
    completion["request_sha256"] = hashlib.sha256(encode(body).encode()).hexdigest()
    return completion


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
    }.get(condition)
    full_menu = condition == "full_menu"
    assert full_menu or expected_route is not None
    trace, usage, hashes = [], [], []
    result = {"answer": None, "outcome": "turn_limit", "trace": trace, "evidence_read": False, "model_requests": hashes}
    if expected_route == []:
        messages[-1]["content"] += "\nEvidence: " + evidence
        result["evidence_read"] = not restricted
    start = time.monotonic()
    for turn in range(6 if full_menu else len(expected_route) + 1):
        wanted = list(schemas) if full_menu else expected_route[turn:turn + 1]
        completion = request_model(local, model, messages, [schemas[n] for n in wanted])
        if "overflow" in completion:
            result.update(outcome="context_limit", **completion["overflow"])
            break
        hashes.append(completion["request_sha256"])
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
        names = [item["function"]["name"] for item in calls]
        if (not full_menu and names != wanted) or any(name not in wanted for name in names):
            result["outcome"] = "unexpected_call"
            break
        for item in calls:
            func = item["function"]
            name, args = func["name"], func["arguments"]
            response = call(instance, headers, name, args)
            trace.append({"name": name, "arguments": args, "error": bool(response.get("isError"))})
            if terminal(response):
                # Stop a terminal miss regardless of the identity or expected answer.
                result["outcome"] = "client_unavailable"
                break
            if response.get("isError"):
                if not full_menu:
                    result["outcome"] = "tool_error"
                    break
                payload = response["content"]
            else:
                payload = response["structuredContent"]
                if name == TOOLS["snapshot"]:
                    if restricted or encode(payload) != evidence:
                        raise AssertionError("snapshot permission or evidence mismatch")
                    result["evidence_read"] = True
                elif name == TOOLS["catalog"]:
                    if restricted and payload != {"apps": [], "next_offset": None}:
                        raise AssertionError("restricted catalog disclosed a private app")
                    if not full_menu and payload["next_offset"] is None and not any(
                        app["slug"] == SLUG and app.get("has_report_snapshot") for app in payload["apps"]
                    ):
                        result["outcome"] = "client_unavailable"
                        break
                elif name == "call_analytics":
                    if restricted:
                        raise AssertionError("restricted viewer received an analytical result")
                    result["evidence_read"] = True
            messages.append({"role": "tool", "tool_name": name, "content": encode(payload)})
        if result["outcome"] in ("client_unavailable", "tool_error"):
            break
    result["seconds"] = round(time.monotonic() - start, 3)
    result["evaluated_prompt_tokens"] = sum(usage) if usage and None not in usage else None
    return result


def prefetched_control(model, local, instance, headers, viewer_headers, evidence, rows):
    for index, (label, question, expected) in enumerate(SMALL_CASES):
        denied = label == "restricted"
        paired = {}
        order = ["attached_export", "dashboard_prefetch"]
        for condition in (order if index % 2 == 0 else reversed(order)):
            start = time.monotonic()
            trace = []
            text = encode({"status": "unavailable", "retryable": False}) if denied else evidence
            stopped = False
            if condition == "dashboard_prefetch":
                result = call(instance, viewer_headers if denied else headers, TOOLS["snapshot"], {"slug": SLUG})
                trace.append({"name": TOOLS["snapshot"], "arguments": {"slug": SLUG}, "client_selected": True,
                              "error": bool(result.get("isError"))})
                stopped = terminal(result)
                if stopped != denied:
                    raise AssertionError("snapshot permission mismatch")
                if not stopped:
                    assert not result.get("isError")
                    text = encode(result["structuredContent"])
                    assert text == evidence
            if stopped:
                row = {"answer": None, "outcome": "client_unavailable", "model_requests": [],
                       "evidence_read": False, "trace": [], "evaluated_prompt_tokens": None}
            else:
                row = run_case(model, local, instance, headers, {}, "attached_export", question, text, denied)
            row["trace"] = trace + row["trace"]
            row["seconds"] = round(time.monotonic() - start, 3)
            paired[condition] = row["model_requests"]
            publish_row(rows, row, 10, condition, label, expected, denied)
        if not denied:
            assert len(paired["attached_export"]) == 1
            assert paired["dashboard_prefetch"] == paired["attached_export"]


def evaluate(model, owner, headers, viewer_headers, path, *, profile="paired"):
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
        fixtures = [(10, SMALL_CASES), (30, LARGE_CASES)]
        if profile == "menu":
            fixtures = [(10, [c for c in SMALL_CASES if c[0] in ("change", "source_time", "restricted")])]
        if profile == "prefetch":
            fixtures = [(10, SMALL_CASES)]
        for size, cases in fixtures:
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
            if profile == "prefetch":
                prefetched_control(model, local, instance, headers, viewer_headers, evidence, rows)
                continue
            for index, (label, question, expected) in enumerate(cases):
                denied = label == "restricted"
                order = CONDITIONS[index % 3:] + CONDITIONS[:index % 3]
                if profile == "menu":
                    order = ["full_menu"]
                for condition in order:
                    row = run_case(model, local, instance, viewer_headers if denied else headers,
                                   schemas["viewer" if denied else "owner"], condition, question,
                                   encode({"retryable": False, "status": "unavailable"}) if denied else evidence, denied)
                    publish_row(rows, row, size, condition, label, expected, denied)
        if profile == "paired":
            # A dashboard that knows its selected dates and metric can request a bounded comparison.
            label, question, expected = LARGE_CASES[-1]
            start = time.monotonic()
            arguments = {"metric": "p95_latency_ms", "start_date": "2026-01-03", "end_date": "2026-01-22"}
            compared = call(instance, headers, "call_analytics",
                            {"slug": SLUG, "tool": "compare_report_dates", "arguments": arguments})
            assert not compared.get("isError"), compared
            value = compared["structuredContent"]
            assert (value["start"]["value"], value["end"]["value"], value["difference"]) == (119, 195, expected)
            row = run_case(model, local, instance, headers, {}, "bounded_comparison", question, encode(value), False)
            row["trace"].append({"name": "call_analytics", "tool": "compare_report_dates", "client_selected": True,
                                 "arguments": arguments, "start": value["start"]["value"],
                                 "end": value["end"]["value"], "difference": value["difference"]})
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
