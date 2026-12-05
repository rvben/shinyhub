"""Synthetic metrics and reporting definitions shared by the UI and agent."""

VIEWS = {
    "This week": {"requests": 1_420_000, "p95_latency_ms": 148, "error_rate_pct": 0.3},
    "Last week": {"requests": 1_160_000, "p95_latency_ms": 164, "error_rate_pct": 0.5},
    "This year": {"requests": 54_800_000, "p95_latency_ms": 155, "error_rate_pct": 0.4},
}

METRIC_DEFINITIONS = {
    "requests": "Total requests in the selected illustrative period.",
    "p95_latency_ms": "95th percentile request latency, not mean latency.",
    "error_rate_pct": "Percentage of requests that returned an error.",
}
TARGETS = {"p95_latency_ms": 150, "error_rate_pct": 0.4}
LIMITATIONS = (
    "Static illustrative aggregates; no live data, incident history or causal evidence."
)


def report(period):
    values = VIEWS[period]
    checks = {}
    for metric, target in TARGETS.items():
        value = values.get(metric)
        checks[metric] = {
            "value": value,
            "maximum": target,
            "status": "unavailable"
            if value is None
            else ("above_target" if value > target else "within_target"),
        }
    return {
        "period": period,
        "synthetic": True,
        "metrics": {name: values.get(name) for name in METRIC_DEFINITIONS},
        "definitions": dict(METRIC_DEFINITIONS),
        "checks": checks,
        "limitations": LIMITATIONS,
    }


def compare_weeks():
    current, previous = report("This week"), report("Last week")
    return {
        "synthetic": True,
        "current": current,
        "previous": previous,
        "difference_this_minus_last": {
            name: round(current["metrics"][name] - previous["metrics"][name], 6)
            if current["metrics"].get(name) is not None
            and previous["metrics"].get(name) is not None
            else None
            for name in METRIC_DEFINITIONS
        },
    }


if __name__ == "__main__":
    import json

    print(json.dumps(report("This week"), indent=2))
