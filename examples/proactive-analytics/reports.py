"""Generate and publish a bounded history of synthetic daily reports."""
import json
import os
import tempfile
from datetime import datetime, timezone
from pathlib import Path

TARGETS = {"p95_latency_ms": 150, "error_rate_pct": 0.4}
HISTORY_LIMIT = 30
METADATA = {
    "p95_latency_ms": {"unit": "ms", "definition": "95th percentile request latency"},
    "error_rate_pct": {"unit": "%", "definition": "Percentage of requests returning an error"},
}


def report_path():
    return Path(os.environ["SHINYHUB_APP_DATA"]) / "operations-reports.json"


def read_history(path):
    try:
        return json.loads(path.read_text())
    except FileNotFoundError:
        return []


def publish(path, now, metrics):
    day = now.astimezone(timezone.utc).date().isoformat()
    history = read_history(path)
    if history and history[-1]["report_date"] >= day:
        return history[-1], False
    checks = {
        name: {
            "value": metrics.get(name),
            **METADATA[name],
            "maximum": target,
            "status": "unavailable" if metrics.get(name) is None
            else "above_target" if metrics[name] > target else "within_target",
        }
        for name, target in TARGETS.items()
    }
    exceptions = sorted(name for name, check in checks.items()
                        if check["status"] != "within_target")
    previous = history[-1]["exceptions"] if history else []
    new_exceptions = sorted(set(exceptions) - set(previous))
    report = {
        "report_date": day,
        "generated_at": now.astimezone(timezone.utc).isoformat(),
        "source_captured_at": None,
        "source": {"kind": "synthetic", "reference": "reports.py daily fixture"},
        "dashboard_path": (
            "/app/" + os.environ["SHINYHUB_APP_SLUG"] + "/"
            if os.environ.get("SHINYHUB_APP_SLUG") else None
        ),
        "synthetic": True,
        "limitations": "Illustrative metrics generated locally, not live observations.",
        "checks": checks,
        "exceptions": exceptions,
        "notification": {"new_exceptions": new_exceptions,
                         "delivery": "report_inbox"} if new_exceptions else None,
    }
    path.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.NamedTemporaryFile(mode="w", dir=path.parent, delete=False) as file:
        temp = Path(file.name)
        try:
            json.dump((history + [report])[-HISTORY_LIMIT:], file, allow_nan=False)
            file.flush()
            os.fsync(file.fileno())
            os.replace(temp, path)
        finally:
            temp.unlink(missing_ok=True)
    return report, True


if __name__ == "__main__":
    now = datetime.now(timezone.utc)
    # Alternate synthetic normal and abnormal scenarios; no network or live data.
    abnormal = now.date().toordinal() % 2 == 0
    metrics = {"p95_latency_ms": 164 if abnormal else 148,
               "error_rate_pct": 0.5 if abnormal else 0.3}
    report, created = publish(report_path(), now, metrics)
    print(json.dumps({"published": created, "report_date": report["report_date"],
                      "notification": report["notification"] if created else None}))
