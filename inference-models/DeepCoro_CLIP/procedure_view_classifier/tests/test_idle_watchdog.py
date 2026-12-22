"""The idle restart must never follow a long request or interrupt one in progress."""
import sys
from pathlib import Path

import pytest

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from utils.idle_watchdog import IdleWatchdog


@pytest.fixture
def clock():
    class Clock:
        now = 0.0

        def __call__(self):
            return self.now

    return Clock()


def test_a_request_longer_than_the_limit_does_not_trigger_a_restart(clock):
    watchdog = IdleWatchdog(600, clock)
    with watchdog.request():
        clock.now = 1286
        assert not watchdog.expired()
    assert not watchdog.expired()
    clock.now = 1286 + 600
    assert not watchdog.expired()
    clock.now += 1
    assert watchdog.expired()


def test_overlapping_requests_all_have_to_end(clock):
    watchdog = IdleWatchdog(600, clock)
    with watchdog.request():
        with watchdog.request():
            clock.now = 700
        clock.now = 1400
        assert not watchdog.expired()


def test_a_failed_request_also_ends(clock):
    watchdog = IdleWatchdog(600, clock)
    with pytest.raises(ValueError), watchdog.request():
        raise ValueError
    clock.now = 601
    assert watchdog.expired()
