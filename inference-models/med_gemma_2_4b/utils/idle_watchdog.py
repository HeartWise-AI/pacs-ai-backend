"""Idle restart rule for the inference process (main.py ``check_inactivity``)."""
from __future__ import annotations

from collections.abc import Callable
from datetime import datetime, timezone


class ModelActivity:
    """When the last model request ended, and how many are still running.

    The idle restart must count from the end of the last request and never fire while one is running:
    counting from its start restarted the process right after any request longer than the idle
    timeout (a 2,000-token MedGemma report can take over 10 minutes), resetting the connections of
    the requests queued behind it.
    """

    def __init__(self, now: Callable[[], datetime] | None = None):
        self._now = now or (lambda: datetime.now(tz=timezone.utc))
        self.active = 0
        self.last_activity = self._now()

    def started(self) -> None:
        self.active += 1
        self.last_activity = self._now()

    def finished(self) -> None:
        self.active = max(self.active - 1, 0)
        self.last_activity = self._now()

    def touch(self) -> None:
        self.last_activity = self._now()

    def idle_restart_due(self, idle_timeout_seconds: float) -> bool:
        if self.active > 0:
            return False
        return (self._now() - self.last_activity).total_seconds() > idle_timeout_seconds
