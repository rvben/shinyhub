from metrics import TARGETS, VIEWS, compare_weeks, report


def test_current_and_previous_week_have_distinct_target_results():
    current = report("This week")
    previous = report("Last week")
    assert current["synthetic"] is True
    assert current["checks"]["p95_latency_ms"]["status"] == "within_target"
    assert previous["checks"]["p95_latency_ms"]["status"] == "above_target"
    assert previous["checks"]["error_rate_pct"]["status"] == "above_target"


def test_exact_threshold_and_missing_value(monkeypatch):
    monkeypatch.setitem(VIEWS["This week"], "p95_latency_ms", TARGETS["p95_latency_ms"])
    assert report("This week")["checks"]["p95_latency_ms"]["status"] == "within_target"
    monkeypatch.delitem(VIEWS["This week"], "p95_latency_ms")
    assert report("This week")["checks"]["p95_latency_ms"] == {
        "value": None,
        "maximum": 150,
        "status": "unavailable",
    }
    assert report("This week")["metrics"]["p95_latency_ms"] is None
    assert compare_weeks()["difference_this_minus_last"]["p95_latency_ms"] is None


def test_week_comparison_uses_percentage_points_not_percent_change():
    comparison = compare_weeks()
    assert comparison["difference_this_minus_last"] == {
        "requests": 260_000,
        "p95_latency_ms": -16,
        "error_rate_pct": -0.2,
    }
    assert comparison["current"]["period"] == "This week"
    assert comparison["previous"]["period"] == "Last week"
