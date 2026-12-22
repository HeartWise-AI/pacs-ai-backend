"""When to restart an idle inference process to free its GPU memory."""

from __future__ import annotations

import asyncio
import time
from collections.abc import Callable
from contextlib import contextmanager
from typing import Any


class IdleWatchdog:
    """Idle time counts from the end of the last request, never while one is in progress.

    Counting from the start restarted the server right after any request longer than the limit, so the next
    request was refused.
    """

    def __init__(self, limit_seconds: float, clock: Callable[[], float] = time.monotonic):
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


async def restart_when_idle(watchdog: IdleWatchdog, lifecycle: Any, poll_seconds: float = 1.0) -> None:
    """Unload the idle model and restart the process, once.

    It uses the unload of the lifecycle routes, so api-pacs never sees a READY model whose process is about to exit:
    an unload it sends at the same moment waits for this one and is answered "already unloaded".
    """
    while True:
        await asyncio.sleep(poll_seconds)
        if not (watchdog.expired() and lifecycle.service.is_initialized):  # nothing to free before a model is loaded
            continue
        _, restart_required = await lifecycle.unload()
        if restart_required:
            print("The model was idle for its whole idle timeout. Restarting the server...")
            await lifecycle.restart_process()
            return
