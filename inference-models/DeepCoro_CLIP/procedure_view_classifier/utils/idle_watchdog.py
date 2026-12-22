"""When to restart an idle inference process to free its GPU memory."""

from __future__ import annotations

import time
from collections.abc import Callable
from contextlib import contextmanager

IDLE_SECONDS = 600


class IdleWatchdog:
    """Idle time counts from the end of the last request, never while one is in progress.

    Counting from the start restarted the server right after any request longer than the limit, so the next
    request was refused.
    """

    def __init__(self, limit_seconds: float = IDLE_SECONDS, clock: Callable[[], float] = time.monotonic):
        self._limit = limit_seconds
        self._clock = clock
        self._active = 0
        self._last_used = clock()

    @contextmanager
    def request(self):
        self._active += 1
        try:
            yield
        finally:
            self._active -= 1
            self._last_used = self._clock()

    def expired(self) -> bool:
        return self._active == 0 and self._clock() - self._last_used > self._limit
