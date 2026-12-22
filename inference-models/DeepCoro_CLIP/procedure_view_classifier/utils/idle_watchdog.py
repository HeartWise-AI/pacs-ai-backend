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
        self.restarting = False  # the model is unloaded and this process is about to exit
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

    Until the process exits, ``restarting`` makes the server answer 503 (main.py). api-pacs reads that as a restart
    and waits for the new process; UNLOADED would let it release the GPU memory this process still holds, or send it
    a model load. No request can start between the idle check and the flag: ``unload`` does not yield to the event
    loop when nothing else holds its locks, and only a request (then not idle) or another unload can hold them.
    """
    while True:
        await asyncio.sleep(poll_seconds)
        if not (watchdog.expired() and lifecycle.service.is_initialized):  # nothing to free before a model is loaded
            continue
        _, restart_required = await lifecycle.unload()
        if restart_required:
            watchdog.restarting = True
            print("The model was idle for its whole idle timeout. Restarting the server...")
            await lifecycle.restart_process()
            return
