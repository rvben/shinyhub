"""Generate and publish a bounded history of synthetic daily reports."""
import json
import os
import tempfile
from datetime import date, datetime, timezone
from decimal import Decimal
from pathlib import Path

TARGETS = {"p95_latency_ms": 150, "error_rate_pct": 0.4}
HISTORY_LIMIT = 30
CAPTURE_NOTE = "The synthetic source does not supply a capture timestamp."
METADATA = {
    "p95_latency_ms": {"unit": "ms", "definition": "95th percentile request latency"},
    "error_rate_pct": {"unit": "%", "definition": "Percentage of requests returning an error"},
}


def report_path():
    return Path(os.environ["SHINYHUB_APP_DATA"]) / "operations-reports.json"


def read_history(path):
    try:
        history = json.loads(path.read_text())
    except FileNotFoundError:
        return []
    for report in history:
        if report.get("synthetic") is True and report.get("source_captured_at") is None:
            report.setdefault("source_captured_at", None)
            report.setdefault("source_capture_note", CAPTURE_NOTE)
    return history


def compare_dates(history, metric, start_date: date, end_date: date):
    if start_date > end_date:
        raise ValueError("start_date must be on or before end_date")

    reports = {report["report_date"]: report for report in history}

    def observation(day):
        day = day.isoformat()
        report = reports.get(day)
        if report is None:
            return {"report_date": day, "status": "report_unavailable", "value": None}
        value = report["checks"].get(metric, {}).get("value")
        return {
            "report_date": day,
            "status": "available" if value is not None else "value_unavailable",
            "value": value,
            "generated_at": report.get("generated_at"),
            "source_captured_at": report.get("source_captured_at"),
            "source_capture_note": report.get("source_capture_note"),
            "source": report.get("source"),
            "dashboard_path": report.get("dashboard_path"),
            "synthetic": report.get("synthetic"),
        }

    start, end = observation(start_date), observation(end_date)
    difference = None
    if start["value"] is not None and end["value"] is not None:
        difference = float(Decimal(str(end["value"])) - Decimal(str(start["value"])))
    return {
        "metric": metric, **METADATA[metric], "start": start, "end": end,
        "status": "available" if difference is not None else "unavailable",
        "difference": difference,
        "difference_unit": "percentage points" if metric == "error_rate_pct" else METADATA[metric]["unit"],
    }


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
        "source_capture_note": CAPTURE_NOTE,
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
