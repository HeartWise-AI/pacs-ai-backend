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


# --- the running loop, with the real lifecycle routes ----------------------------------------------------------

import asyncio
import importlib
import os
import signal
from types import SimpleNamespace

import httpx
from fastapi import FastAPI
from utils.idle_watchdog import restart_when_idle
from utils.model_lifecycle import ModelLifecycle, install_model_lifecycle_routes

TOKEN = {"Authorization": "Bearer secret"}


class Service:
    def __init__(self):
        self.is_initialized, self.stops = True, 0

    def load_model(self, _config):
        self.is_initialized = True

    def stop_model(self):
        self.stops += 1


def _server(clock, limit=600):
    service, kills = Service(), []
    lifecycle = ModelLifecycle(service, None, asyncio.Semaphore(1), process_terminator=lambda pid, sig: kills.append(sig),
                               restart_delay_seconds=0.01)
    app = FastAPI()
    install_model_lifecycle_routes(app, lifecycle, control_token="secret")
    client = httpx.AsyncClient(transport=httpx.ASGITransport(app=app), base_url="http://model", headers=TOKEN)
    return SimpleNamespace(service=service, kills=kills, lifecycle=lifecycle, client=client, watchdog=IdleWatchdog(limit, clock))


def test_idle_model_is_unloaded_and_the_process_signalled_once(clock):
    async def run():
        s = _server(clock)
        clock.now = 601
        await asyncio.wait_for(restart_when_idle(s.watchdog, s.lifecycle, 0.001), 5)  # it returns: no repeated signal
        assert s.kills == [signal.SIGTERM] and s.service.stops == 1
        assert (await s.lifecycle.runtime())["state"] == "UNLOADED"

    asyncio.run(run())


def test_no_restart_before_the_limit_or_without_a_model(clock):
    async def run():
        s = _server(clock)
        task = asyncio.create_task(restart_when_idle(s.watchdog, s.lifecycle, 0.001))
        await asyncio.sleep(0.02)
        s.service.is_initialized = False
        clock.now = 601
        await asyncio.sleep(0.02)
        assert not task.done() and s.kills == [] and s.service.stops == 0
        task.cancel()

    asyncio.run(run())


@pytest.mark.parametrize("gateway_first", [True, False])
def test_idle_timer_and_gateway_unload_at_the_same_moment(clock, gateway_first):
    """Both reach the limit together: the gateway gets a 200 and UNLOADED, and the process is signalled once."""

    async def run():
        s = _server(clock)
        clock.now = 601
        jobs = [lambda: s.client.post("/inference/model/unload"), lambda: restart_when_idle(s.watchdog, s.lifecycle, 0)]
        tasks = [asyncio.create_task(job()) for job in (jobs if gateway_first else jobs[::-1])]
        response = await asyncio.wait_for(tasks[0 if gateway_first else 1], 5)
        await asyncio.sleep(0.05)
        assert response.status_code == 200 and response.json()["data"]["state"] == "UNLOADED"
        assert s.kills == [signal.SIGTERM] and s.service.stops == 1
        for task in tasks:
            task.cancel()

    asyncio.run(run())


def test_runtime_is_never_ready_once_the_restart_has_started(clock):
    async def run():
        s = _server(clock)
        s.lifecycle._restart_delay_seconds = 0.05
        clock.now = 601
        task = asyncio.create_task(restart_when_idle(s.watchdog, s.lifecycle, 0))
        while s.service.stops == 0:
            await asyncio.sleep(0)
        assert s.kills == []
        assert (await s.client.get("/inference/model/runtime")).json()["data"]["state"] == "UNLOADED"
        await task

    asyncio.run(run())


@pytest.fixture
def main_module(monkeypatch):
    """main.py without weights: only the check of the packaged artifacts is replaced."""
    monkeypatch.chdir(Path(__file__).resolve().parents[1])
    for name in ("PACS_AI_MODEL_VERSION", "PACS_AI_SOURCE_REVISION"):
        monkeypatch.delenv(name, raising=False)  # set in a release image
    import utils.diagnostic_contract as contract

    monkeypatch.setattr(contract, "verified_preprocessing_contract", lambda _root, declared, *_: dict(declared))
    monkeypatch.setenv("PACS_AI_MODEL_CONTROL_TOKEN", "secret")
    sys.modules.pop("main", None)
    yield importlib.import_module("main")
    sys.modules.pop("main", None)


def test_main_uses_the_declared_idle_timeout_and_keeps_the_task(main_module, monkeypatch):
    assert main_module.idle_watchdog._limit == main_module.model_info.resources.idleTimeoutSeconds == 600

    async def run():
        await main_module.startup_event()
        task = main_module.app.state.inactivity_task
        assert not task.done()
        task.cancel()

    asyncio.run(run())


def test_main_check_inactivity_stops_the_model_and_signals_its_own_process(main_module, monkeypatch, clock):
    service = main_module.CustomPredictionService
    monkeypatch.setattr(service, "models", {"procedure_view": object()})
    monkeypatch.setattr(service, "is_initialized", True)
    kills = []
    monkeypatch.setattr(main_module.model_lifecycle, "_process_terminator", lambda pid, sig: kills.append((pid, sig)))
    monkeypatch.setattr(main_module, "idle_watchdog", IdleWatchdog(-1, clock))
    asyncio.run(asyncio.wait_for(main_module.check_inactivity(), 5))
    assert kills == [(os.getpid(), signal.SIGTERM)]
    assert service.models == {} and service.is_initialized is False


@pytest.mark.parametrize("body", [{}, {"seriesInstanceImages": None}, {"seriesInstanceImages": {}}, {"seriesInstanceImages": {"0": {}}}])
def test_a_request_without_images_is_a_client_error_and_loads_nothing(main_module, monkeypatch, body):
    monkeypatch.setattr(main_module.PredictionService, "load_model", lambda _config: pytest.fail("the model was loaded"))

    async def run():
        async with httpx.AsyncClient(transport=httpx.ASGITransport(app=main_module.app), base_url="http://model") as client:
            return await client.post("/inference/predict", json={**body, "outputMode": "JSON"})

    response = asyncio.run(run())
    assert response.status_code == 400 and response.json()["errorCode"] == "INVALID_REQUEST"
    assert asyncio.run(main_module.model_lifecycle.runtime())["state"] == "UNLOADED"


@pytest.fixture
def dying(main_module, monkeypatch):
    """The real app with a loaded model whose idle limit has passed; SIGTERM is recorded instead of sent."""
    service = main_module.CustomPredictionService
    monkeypatch.setattr(service, "models", {"procedure_view": object()})
    monkeypatch.setattr(service, "is_initialized", True)
    loads, kills = [], []
    monkeypatch.setattr(service, "load_model", lambda _self, _config: loads.append(1))
    monkeypatch.setattr(main_module.model_lifecycle, "_process_terminator", lambda _pid, sig: kills.append(sig))
    monkeypatch.setattr(main_module.model_lifecycle, "_restart_delay_seconds", 0.2)
    monkeypatch.setattr(main_module.idle_watchdog, "_limit", -1)
    client = httpx.AsyncClient(transport=httpx.ASGITransport(app=main_module.app), base_url="http://model", headers=TOKEN)
    return SimpleNamespace(main=main_module, service=service, loads=loads, kills=kills, client=client)


def test_between_unload_and_exit_the_gateway_is_told_to_wait(dying):
    """api-pacs reads /runtime first: UNLOADED would make it release the memory of a process that is still alive."""

    async def run():
        restart = asyncio.create_task(dying.main.check_inactivity())
        while dying.service.is_initialized:
            await asyncio.sleep(0.01)
        image = {"seriesInstanceImages": {"0": {"0": "x"}}, "outputMode": "JSON"}
        answers = [await dying.client.get("/inference/model/runtime"), await dying.client.post("/inference/model/load"),
                   await dying.client.post("/inference/predict", json=image)]
        unload = await dying.client.post("/inference/model/unload")
        assert dying.kills == []  # all of this happened before the signal
        assert [a.status_code for a in answers] == [503] * 3 and dying.loads == []
        assert unload.status_code == 200 and unload.json()["data"]["state"] == "UNLOADED"
        await restart
        assert dying.kills == [signal.SIGTERM]
        assert (await dying.client.get("/inference/model/runtime")).status_code == 503  # until the process is gone

    asyncio.run(run())


def test_a_runtime_request_overtaken_by_the_restart_does_not_report_unloaded(dying, monkeypatch):
    lifecycle = dying.main.model_lifecycle
    runtime = lifecycle.runtime

    async def slow_runtime():
        while dying.service.is_initialized:  # it entered before the unload and is answered after it
            await asyncio.sleep(0)
        return await runtime()

    monkeypatch.setattr(lifecycle, "runtime", slow_runtime)

    async def run():
        request = asyncio.create_task(dying.client.get("/inference/model/runtime"))
        await asyncio.sleep(0.01)
        restart = asyncio.create_task(dying.main.check_inactivity())
        assert (await request).status_code == 503
        await restart

    asyncio.run(run())


def test_a_request_in_progress_keeps_the_process_and_is_answered(dying, monkeypatch):
    async def run():
        entered, finish = asyncio.Event(), asyncio.Event()

        async def predict(_request):
            entered.set()
            await finish.wait()
            return True, {"predictions": []}

        monkeypatch.setattr(dying.main.PredictionService, "predict", predict)
        body = {"seriesInstanceImages": {"0": {"0": "x"}}, "outputMode": "JSON"}
        request = asyncio.create_task(dying.client.post("/inference/predict", json=body))
        await entered.wait()
        restart = asyncio.create_task(dying.main.check_inactivity())
        await asyncio.sleep(1.1)  # past one check of the timer
        assert dying.kills == [] and not dying.main.idle_watchdog.restarting
        finish.set()
        assert (await request).status_code == 200
        restart.cancel()

    asyncio.run(run())
