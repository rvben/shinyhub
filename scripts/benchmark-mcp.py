#!/usr/bin/env python3
"""Benchmark the native MCP and report MCP through an isolated ShinyHub server."""
import argparse
import concurrent.futures
import json
import os
from pathlib import Path
import platform
import socket
import statistics
import subprocess
import tempfile
import time

import httpx

ROOT = Path(__file__).resolve().parents[1]


def benchmark(client, cases, requests, concurrency):
    results = {}
    for name, method, path, headers, body, validate in cases:
        def request(_):
            start = time.perf_counter()
            response = client.request(method, path, headers=headers, json=body)
            response.raise_for_status()
            validate(response.json())
            return (time.perf_counter() - start) * 1000

        for i in range(5):
            request(i)
        start = time.perf_counter()
        with concurrent.futures.ThreadPoolExecutor(max_workers=concurrency) as pool:
            samples = list(pool.map(request, range(requests)))
        elapsed = time.perf_counter() - start
        ordered = sorted(samples)
        results[name] = {
            "successful_requests": len(samples),
            "p50_ms": round(statistics.median(samples), 3),
            "p95_ms": round(ordered[max(0, (95 * len(samples) + 99) // 100 - 1)], 3),
            "requests_per_second": round(len(samples) / elapsed, 1),
        }
    return results


def evaluate_catalog(model, catalog, question, expected_tool):
    """Measure whether a model selects a visible tool or reports no access."""
    choices = [f"{app['slug']}:{tool}" for app in catalog["apps"] for tool in app["tools"]]
    choices.append("unavailable")
    schema = {"type": "object", "properties": {"tool": {"enum": choices}},
              "required": ["tool"], "additionalProperties": False}
    with httpx.Client(base_url="http://127.0.0.1:11434", trust_env=False, timeout=180) as local:
        response = local.post("/api/chat", json={
            "model": model, "stream": False, "think": False, "format": schema,
            "options": {"temperature": 0, "num_predict": 128},
            "messages": [{"role": "user", "content":
                          question + " Select the most specific analytical tool. "
                          "If no listed tool can answer the question, select unavailable. "
                          "Only use the provided catalog. Catalog: " + json.dumps(catalog)}],
        })
        response.raise_for_status()
        selection = json.loads(response.json()["message"]["content"])["tool"]
    return {"selected_tool": selection, "expected_tool": expected_tool,
            "correct": selection == expected_tool, "question": question}


def run(args):
    binary = args.binary.resolve()
    with tempfile.TemporaryDirectory(prefix="shinyhub-mcp-bench-") as dirname:
        work = Path(dirname)
        with socket.socket() as sock:
            sock.bind(("127.0.0.1", 0))
            port = sock.getsockname()[1]
        host = f"http://127.0.0.1:{port}"
        config = work / "server.yaml"
        config.write_text(f"""database:
  driver: sqlite
  dsn: {work / 'server.db'}
server:
  host: 127.0.0.1
  port: {port}
  shutdown_apps: stop
auth:
  secret: benchmark-local-ephemeral-secret
storage:
  apps_dir: {work / 'apps'}
  app_data_dir: {work / 'data'}
  app_cache_dir: {work / 'cache'}
""")
        env = os.environ.copy()
        # The fixture must not inherit a real server's storage or credentials.
        for key in list(env):
            if key.startswith("SHINYHUB_"):
                del env[key]
        env.update(SHINYHUB_ADMIN_USER="admin", SHINYHUB_ADMIN_PASSWORD="admin")
        with (work / "server.log").open("w") as log:
            server = subprocess.Popen([binary, "serve", "--config", config], env=env,
                                      stdout=log, stderr=log)
            try:
                subprocess.run([ROOT / "scripts/wait-http.sh", host + "/api/server-info", "30"],
                               check=True)
                creds = work / "creds.json"

                def cli(*command):
                    subprocess.run([binary, "--host", host, "--config", creds, *command],
                                   env=env, check=True, stdout=log, stderr=log)

                cli("login", "--username", "admin", "--password", "admin")
                cli("deploy", ROOT / "examples/proactive-analytics", "--slug", "operations-reports",
                    "--visibility", "private")
                if args.report_eval or args.snapshot_eval:
                    from mcp_report_eval import seed_reports
                    seed_reports(work / "data/operations-reports/operations-reports.json")
                else:
                    cli("schedule", "run", "operations-reports", "daily-report")
                deadline = time.monotonic() + 30
                path = work / "data/operations-reports/operations-reports.json"
                while not path.is_file() and time.monotonic() < deadline:
                    time.sleep(0.1)
                if not path.is_file():
                    raise RuntimeError("scheduled report did not publish")

                with httpx.Client(base_url=host, timeout=20, trust_env=False,
                                  limits=httpx.Limits(max_connections=args.concurrency,
                                                     max_keepalive_connections=args.concurrency)) as client:
                    login = {"username": "admin", "password": "admin"}
                    token = client.post("/api/auth/login", json=login)
                    token.raise_for_status()
                    auth = {"Authorization": "Bearer " + token.json()["token"]}
                    client.post("/api/auth/session", json=login).raise_for_status()
                    mcp_headers = {"Accept": "application/json, text/event-stream"}
                    native = {**auth, **mcp_headers}

                    def rpc(name, arguments):
                        return {"jsonrpc": "2.0", "id": 1, "method": "tools/call",
                                "params": {"name": name, "arguments": arguments}}

                    def read_mcp(result):
                        result = result["result"]
                        assert not result.get("isError"), result
                        return result["structuredContent"]

                    expected = client.get("/app/operations-reports/").json()
                    assert expected["status"] == "available"
                    assert expected["report"]["source_captured_at"] is None
                    assert expected["report"]["synthetic"] is True

                    def validate_report(data):
                        assert data == expected

                    def validate_app_list(data):
                        assert data["total"] == 1
                        assert data["items"][0]["slug"] == "operations-reports"

                    def validate_schedules(data):
                        assert data["schedules"][0]["name"] == "daily-report"
                        assert data["schedules"][0]["last_success_at"] is not None

                    descriptions = {
                        "latest_report": "Read the latest published synthetic operations report, or unavailable.",
                        "report_history": "Read up to 30 published daily reports, oldest first, with notification history.",
                        "compare_report_dates": "Compare a metric on two UTC report dates, returning both values and the end minus start difference.",
                    }
                    endpoint = client.post("/api/mcp", headers=native,
                                           json=rpc("app_mcp_endpoint", {"slug": "operations-reports"}))
                    endpoint.raise_for_status()
                    assert read_mcp(endpoint.json()) == {
                        "status": "declared", "endpoint": "/app/operations-reports/mcp",
                        "tools": list(descriptions), "descriptions": descriptions}
                    with httpx.Client(base_url=host, trust_env=False) as anonymous:
                        for url in ("/api/mcp", "/app/operations-reports/mcp"):
                            assert anonymous.post(url, headers=mcp_headers,
                                                  json=rpc("latest_report", {})).status_code == 401

                    def validate_catalog(data):
                        assert data == {"apps": [{
                            "slug": "operations-reports",
                            "name": expected_app_name,
                            "tools": list(descriptions),
                            "descriptions": descriptions,
                            "has_report_snapshot": True,
                        }], "next_offset": None}, data

                    apps = read_mcp(client.post("/api/mcp", headers=native,
                                               json=rpc("list_apps", {})).json())
                    expected_app_name = apps["items"][0]["name"]
                    authorized_catalog = read_mcp(client.post("/api/mcp", headers=native,
                                                              json=rpc("list_analytics", {})).json())
                    validate_catalog(authorized_catalog)
                    viewer = {"username": "benchmark-viewer", "password": "fixture-password"}
                    client.post("/api/users", headers=auth,
                                json={**viewer, "role": "viewer"}).raise_for_status()
                    with httpx.Client(base_url=host, trust_env=False) as restricted:
                        login_response = restricted.post("/api/auth/login", json=viewer)
                        login_response.raise_for_status()
                        restricted_headers = {**mcp_headers,
                                              "Authorization": "Bearer " + login_response.json()["token"]}
                        response = restricted.post("/api/mcp", headers=restricted_headers,
                                                   json=rpc("list_analytics", {}))
                        response.raise_for_status()
                        restricted_catalog = read_mcp(response.json())
                        assert restricted_catalog == {"apps": [], "next_offset": None}

                    if args.snapshot_eval:
                        from mcp_snapshot_eval import evaluate
                        evaluate(args.snapshot_eval, client, native, restricted_headers, path, profile=args.snapshot_profile)
                        return

                    if args.report_eval:
                        from mcp_report_eval import evaluate
                        evaluate(args.report_eval, client, native, restricted_headers)
                        return

                    cases = [
                        ("report_rest", "GET", "/app/operations-reports/", {}, None, validate_report),
                        ("report_mcp", "POST", "/app/operations-reports/mcp", mcp_headers,
                         rpc("latest_report", {}), lambda v: validate_report(read_mcp(v))),
                        ("report_instance_mcp", "POST", "/api/mcp", native,
                         rpc("call_analytics", {"slug": "operations-reports", "tool": "latest_report"}),
                         lambda v: validate_report(read_mcp(v))),
                        ("discovery_rest", "GET", "/api/apps?limit=25", auth, None, validate_app_list),
                        ("discovery_mcp", "POST", "/api/mcp", native, rpc("list_apps", {"limit": 25}),
                         lambda v: validate_app_list(read_mcp(v))),
                        ("catalog_mcp", "POST", "/api/mcp", native,
                         rpc("list_analytics", {}), lambda v: validate_catalog(read_mcp(v))),
                        ("schedule_mcp", "POST", "/api/mcp", native,
                         rpc("schedule_status", {"slug": "operations-reports"}),
                         lambda v: validate_schedules(read_mcp(v))),
                    ]
                    output = {"requests_per_case": args.requests, "concurrency": args.concurrency,
                              "platform": platform.system() + "/" + platform.machine(),
                              "logical_cpus": os.cpu_count(),
                              "load_before": list(os.getloadavg())}
                    output["results"] = benchmark(client, cases, args.requests, args.concurrency)
                    output["load_after"] = list(os.getloadavg())
                    if args.eval_model:
                        output["catalog_model_eval"] = {
                            "model": args.eval_model,
                            "cases": [
                                evaluate_catalog(args.eval_model, catalog, question, expected)
                                for catalog, question, expected in [
                                    (authorized_catalog, "What is the most recent report?",
                                     "operations-reports:latest_report"),
                                    (authorized_catalog, "How has latency changed across daily reports?",
                                     "operations-reports:report_history"),
                                    (authorized_catalog, "What is the current inventory stock level?",
                                     "unavailable"),
                                    (restricted_catalog, "What is the most recent report?",
                                     "unavailable"),
                                ]
                            ],
                        }
                    print(json.dumps(output, indent=2))
            except Exception:
                log.flush()
                print((work / "server.log").read_text()[-5000:])
                raise
            finally:
                server.terminate()
                try:
                    server.wait(timeout=20)
                except subprocess.TimeoutExpired:
                    server.kill()
                    server.wait()


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binary", type=Path, default=ROOT / "bin/shinyhub")
    parser.add_argument("--requests", type=int, default=100)
    parser.add_argument("--concurrency", type=int, default=1)
    parser.add_argument("--eval-model", help="Optional local Ollama model for catalog selection evaluation")
    evaluations = parser.add_mutually_exclusive_group()
    evaluations.add_argument("--snapshot-eval", metavar="MODEL", help="Compare snapshot and export evidence delivery")
    evaluations.add_argument("--report-eval", metavar="MODEL", help="Run the paired local agent evaluation")
    parser.add_argument("--snapshot-profile", choices=("paired", "menu", "prefetch"), default="paired",
                        help="Delivery comparison, full-menu control, or dashboard-prefetch control")
    args = parser.parse_args()
    if args.snapshot_profile != "paired" and not args.snapshot_eval:
        parser.error("--snapshot-profile requires --snapshot-eval MODEL")
    if not 1 <= args.requests <= 10000 or not 1 <= args.concurrency <= 32:
        parser.error("requests must be 1..10000 and concurrency 1..32")
    run(args)
