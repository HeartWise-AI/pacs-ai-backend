"""Long reports must not be cut off or reset by the container itself.

Observed at MHI (4B int8 on an RTX 3090): a report that ran 620 s was followed by 7 "connection reset"
failures. The idle watchdog in main.py counted 600 s from the *start* of the last request and, since
generation blocked the event loop, fired as soon as that request returned, killing uvicorn with the
next requests queued. nginx also used its 60 s default proxy_read_timeout.

Note: generation still runs on the event loop (as in the other model containers); the watchdog now
counts from the end of the request, so a blocked loop no longer triggers it.
"""
import re
import sys
from datetime import datetime, timedelta, timezone
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))

from utils.idle_watchdog import ModelActivity  # noqa: E402
from utils.resource_config import load_model_info  # noqa: E402

IDLE_TIMEOUT = load_model_info(ROOT / "data" / "model_info.json").resources.idleTimeoutSeconds


class Clock:
    def __init__(self):
        self.now = datetime(2026, 12, 4, tzinfo=timezone.utc)

    def __call__(self):
        return self.now

    def advance(self, seconds: float):
        self.now += timedelta(seconds=seconds)


def test_no_idle_restart_during_or_right_after_a_long_request():
    clock = Clock()
    activity = ModelActivity(now=clock)
    activity.started()
    clock.advance(IDLE_TIMEOUT + 20)  # a 620 s report
    assert not activity.idle_restart_due(IDLE_TIMEOUT)  # still running
    activity.finished()
    clock.advance(1)
    assert not activity.idle_restart_due(IDLE_TIMEOUT)  # master restarted here
    clock.advance(IDLE_TIMEOUT)
    assert activity.idle_restart_due(IDLE_TIMEOUT)


def test_idle_restart_waits_for_every_concurrent_request():
    clock = Clock()
    activity = ModelActivity(now=clock)
    activity.started()
    activity.started()
    activity.finished()
    clock.advance(IDLE_TIMEOUT * 3)
    assert not activity.idle_restart_due(IDLE_TIMEOUT)
    activity.finished()
    assert not activity.idle_restart_due(IDLE_TIMEOUT)


def test_main_uses_the_activity_tracker_and_model_info_timeout():
    source = (ROOT / "main.py").read_text(encoding="utf-8")
    assert "model_activity.idle_restart_due(idle_timeout)" in source
    assert "time_difference > 600" not in source


def test_nginx_waits_as_long_as_a_full_length_report():
    conf = (ROOT / "nginx.conf").read_text(encoding="utf-8")
    for directive in ("proxy_read_timeout", "proxy_send_timeout"):
        match = re.search(rf"{directive}\s+(\d+)s;", conf)
        assert match, f"{directive} missing: nginx would cut reports off after its 60 s default"
        assert int(match.group(1)) >= 1800
