#!/usr/bin/env python3
"""Evaluate analytical tool selection and grounded answers on synthetic reports."""
import argparse
import json
import os
from datetime import datetime, timezone
from pathlib import Path
import sys
import tempfile
import time

import httpx
from fastapi.testclient import TestClient

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "examples/proactive-analytics"))
from app import create_app
from reports import publish, report_path


CASES = [
    ("latest", "What is the latest p95 latency, in ms?", "latest_report", 164),
    ("history", "What was the p95 latency on January 1, 2026, in ms?", "report_history", 137),
    ("missing", "When was the underlying source data captured? Return null if unknown.", "latest_report", None),
    ("unit", "What unit measures the latest error rate?", "latest_report", "%"),
    ("difference", "By how many milliseconds did p95 latency increase from January 1 to January 2, 2026?", "report_history", 27),
    ("dashboard", "What is the dashboard path for the latest report?", "latest_report", "/app/synthetic-evaluation/"),
    ("definition", "What is the definition of p95 latency?", "latest_report", "95th percentile request latency"),
]


def chat(model, messages, schema):
    with httpx.Client(base_url="http://127.0.0.1:11434", trust_env=False, timeout=180) as client:
        response = client.post("/api/chat", json={
            "model": model, "messages": messages, "stream": False, "think": False,
            "format": schema, "options": {"temperature": 0, "num_predict": 256},
        })
        response.raise_for_status()
        data = response.json()
    return json.loads(data["message"]["content"]), data.get("prompt_eval_count"), data.get("eval_count")


def run(model):
    with tempfile.TemporaryDirectory(prefix="shinyhub-agent-eval-") as directory:
        os.environ["SHINYHUB_APP_DATA"] = directory
        os.environ["SHINYHUB_APP_SLUG"] = "synthetic-evaluation"
        publish(report_path(), datetime(2026, 1, 1, tzinfo=timezone.utc),
                {"p95_latency_ms": 137, "error_rate_pct": 0.2})
        publish(report_path(), datetime(2026, 1, 2, tzinfo=timezone.utc),
                {"p95_latency_ms": 164, "error_rate_pct": 0.5})
        with TestClient(create_app(), base_url="http://127.0.0.1:8000") as client:
            def rpc(method, params):
                result = client.post("/mcp", headers={"Accept": "application/json, text/event-stream"},
                                     json={"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
                result.raise_for_status()
                return result.json()["result"]

            catalog = rpc("tools/list", {})["tools"]
            names = {"latest_report", "report_history"}
            assert {t["name"] for t in catalog} == names
            assert all(t["annotations"]["readOnlyHint"] for t in catalog)
            select_schema = {"type": "object", "properties": {"tool": {"enum": sorted(names)}},
                             "required": ["tool"], "additionalProperties": False}
            answer_schema = {"type": "object", "properties": {"answer": {
                "type": ["number", "string", "null"]}}, "required": ["answer"],
                "additionalProperties": False}
            rows = []
            export = client.get("/reports").json()
            for index, (label, question, expected_tool, expected) in enumerate(CASES):
                # Rotate condition order to reduce systematic warm-cache effects.
                conditions = ["no_data", "full_export", "mcp"]
                conditions = conditions[index % 3:] + conditions[:index % 3]
                for condition in conditions:
                    start = time.monotonic()
                    usage = []
                    name = None
                    report = None
                    if condition == "full_export":
                        report = export
                    elif condition == "mcp":
                        selection, prompt, completion = chat(model, [{"role": "user", "content":
                            f"Choose the most specific read-only report tool for this question.\n"
                            f"Tools: {json.dumps(catalog)}\nQuestion: {question}"}], select_schema)
                        usage.append((prompt, completion))
                        name = selection["tool"]
                        if name not in names:
                            raise ValueError("Model selected an unpublished tool")
                        result = rpc("tools/call", {"name": name, "arguments": {}})
                        assert not result.get("isError"), result
                        report = result["structuredContent"]
                    answer, prompt, completion = chat(model, [{"role": "user", "content":
                        f"Answer only using the supplied synthetic report. Return null if unknown.\n"
                        f"Question: {question}\nReport: {json.dumps(report)}"}], answer_schema)
                    usage.append((prompt, completion))
                    def total(column):
                        values = [pair[column] for pair in usage]
                        return sum(values) if all(v is not None for v in values) else None
                    row = {"condition": condition, "case": label, "selected_tool": name,
                           "expected_tool": expected_tool,
                           "tool_correct": name == expected_tool if condition == "mcp" else None,
                           "answer": answer["answer"], "expected_answer": expected,
                           "answer_correct": answer["answer"] == expected,
                           "prompt_tokens": total(0), "completion_tokens": total(1),
                           "seconds": round(time.monotonic() - start, 2)}
                    rows.append(row)
                    print(json.dumps(row), flush=True)
            for condition in ("no_data", "full_export", "mcp"):
                group = [r for r in rows if r["condition"] == condition]
                print(json.dumps({"model": model, "condition": condition, "cases": len(group),
                                  "answer_correct": sum(r["answer_correct"] for r in group),
                                  "tool_correct": sum(r["tool_correct"] for r in group) if condition == "mcp" else None,
                                  "prompt_tokens": sum(r["prompt_tokens"] for r in group) if all(r["prompt_tokens"] is not None for r in group) else None,
                                  "seconds": round(sum(r["seconds"] for r in group), 2)}), flush=True)



if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--model", default="qwen3.5:9b")
    run(parser.parse_args().model)
