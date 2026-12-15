"""Model load, unload, and runtime routes must reject a caller with no credentials.

The inference images install these routes with no authentication and publish
them through nginx. An unload of a loaded or failed model stops the model and
schedules SIGTERM. These tests fail while that request still does so. They
pass when the process refuses the request before it changes model state or
signals the process.

Not covered here, because they are not this shutdown path: POST /inference/predict,
the inactivity watchdog in each model's main.py, and the Go server in
inference-model-template (it does not register these routes). inference-model-template's Python
module is covered because the example images run that module.
"""

from __future__ import annotations

import asyncio
import importlib.util
import re
import shutil
import socket
import subprocess
import sys
import tempfile
import threading
import time
import unittest
from contextlib import contextmanager
from pathlib import Path

import httpx
import uvicorn

REPOSITORY_ROOT = Path(__file__).resolve().parents[2]
NGINX_LISTEN_PORT = 18080
PROCESS_SIGNAL_WAIT_SECONDS = 0.4
REFUSED = {401, 403, 404}
# Not a credential. A request carrying it must be refused like an anonymous one.
PLACEHOLDER_AUTHORIZATION = "Bearer placeholder-model-runtime-credential"
ANONYMOUS_CASES = {
    "no-credentials": {},
    "placeholder-authorization": {"Authorization": PLACEHOLDER_AUTHORIZATION},
}


class ModelService:
    def __init__(self, *, loaded=False):
        self.is_initialized = loaded
        self.load_calls = 0
        self.stop_calls = 0

    def load_model(self, _config):
        self.load_calls += 1
        self.is_initialized = True

    def stop_model(self):
        self.stop_calls += 1
        self.is_initialized = False


def model_roots():
    roots = sorted(
        path.parents[1]
        for path in (REPOSITORY_ROOT / "inference-models").glob("**/utils/model_lifecycle.py")
    )
    template = REPOSITORY_ROOT / "inference-model-template"
    if (template / "utils" / "model_lifecycle.py").is_file():
        roots.append(template)
    return roots


def relative_root(root: Path) -> str:
    return root.relative_to(REPOSITORY_ROOT).as_posix()


def load_lifecycle(root: Path):
    for name in list(sys.modules):
        if name == "utils" or name.startswith("utils."):
            del sys.modules[name]
    root_text = str(root)
    sys.path.insert(0, root_text)
    module_name = "model_lifecycle_" + re.sub(r"[^0-9A-Za-z_]", "_", relative_root(root))
    try:
        spec = importlib.util.spec_from_file_location(
            module_name, root / "utils" / "model_lifecycle.py"
        )
        if spec is None or spec.loader is None:
            raise RuntimeError(f"unable to load {root / 'utils' / 'model_lifecycle.py'}")
        module = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(module)
    finally:
        sys.path.remove(root_text)
    return module


def build_app(module, service, signals):
    app = module.FastAPI()
    lifecycle = module.ModelLifecycle(
        service,
        object(),
        asyncio.Semaphore(1),
        restart_delay_seconds=0,
        process_terminator=lambda pid, process_signal: signals.append((pid, process_signal)),
        pid_getter=lambda: 4242,
    )
    module.install_model_lifecycle_routes(app, lifecycle)
    return app, lifecycle


def process_bind(root: Path):
    text = (root / "supervisord.conf").read_text()
    match = re.search(r"uvicorn main:app --host (\S+) --port (\d+)", text)
    if match is None:
        return "0.0.0.0", 8000
    return match.group(1), int(match.group(2))


def nginx_prefixes(text: str):
    prefixes = []
    if re.search(r"location\s+/api/(?:inference/)?\s*\{", text):
        prefixes.append("/api")
    if re.search(r"location\s+/\s*\{", text):
        prefixes.append("")
    return prefixes


def port_open(host, port):
    with socket.socket() as sock:
        sock.settimeout(0.2)
        return sock.connect_ex((host, port)) == 0


def wait_until(predicate, timeout):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if predicate():
            return True
        time.sleep(0.02)
    return False


class QuietServer(uvicorn.Server):
    def install_signal_handlers(self):
        return


@contextmanager
def served_app(app, host, port):
    config = uvicorn.Config(app, host=host, port=port, log_level="error")
    server = QuietServer(config)
    thread = threading.Thread(target=server.run, daemon=True)
    thread.start()
    if not wait_until(lambda: server.started and port_open("127.0.0.1", port), 5):
        server.should_exit = True
        thread.join(timeout=2)
        raise RuntimeError(f"inference process did not listen on {host}:{port}")
    try:
        yield
    finally:
        server.should_exit = True
        thread.join(timeout=5)
        wait_until(lambda: not port_open("127.0.0.1", port), 2)


@contextmanager
def nginx_publishing(root: Path):
    original = (root / "nginx.conf").read_text()
    if "listen 80;" not in original:
        raise AssertionError(f"{relative_root(root)} nginx.conf does not listen on port 80")
    work = Path(tempfile.mkdtemp(prefix="model-shutdown-nginx-"))
    for name in ("client", "proxy", "fastcgi", "uwsgi", "scgi"):
        (work / name).mkdir()
    temps = "\n".join(
        [
            f"access_log {work / 'access.log'};",
            f"client_body_temp_path {work / 'client'};",
            f"proxy_temp_path {work / 'proxy'};",
            f"fastcgi_temp_path {work / 'fastcgi'};",
            f"uwsgi_temp_path {work / 'uwsgi'};",
            f"scgi_temp_path {work / 'scgi'};",
        ]
    )
    rendered = (
        f"pid {work / 'nginx.pid'};\nerror_log {work / 'error.log'};\n"
        + original.replace("http {", "http {\n" + temps + "\n", 1).replace(
            "listen 80;", f"listen 127.0.0.1:{NGINX_LISTEN_PORT};", 1
        )
    )
    config_path = work / "nginx.conf"
    config_path.write_text(rendered)
    process = subprocess.Popen(
        ["nginx", "-c", str(config_path), "-g", "daemon off;"],
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
    )
    try:
        if not wait_until(lambda: port_open("127.0.0.1", NGINX_LISTEN_PORT), 3):
            stderr = process.stderr.read().decode() if process.stderr is not None else ""
            error_log = (work / "error.log").read_text() if (work / "error.log").is_file() else ""
            raise RuntimeError(
                f"nginx did not listen for {relative_root(root)}: {stderr}\n{error_log}"
            )
        yield original
    finally:
        process.terminate()
        try:
            process.wait(timeout=3)
        except subprocess.TimeoutExpired:
            process.kill()
            process.wait(timeout=3)
        shutil.rmtree(work, ignore_errors=True)


class ModelShutdownAuthenticationTests(unittest.TestCase):
    def assert_refused(self, response, service, signals, *, stop_calls, load_calls, loaded, label):
        detail = (
            f"{label}: status={response.status_code} body={response.text} "
            f"stop_calls={service.stop_calls} load_calls={service.load_calls} "
            f"loaded={service.is_initialized} signals={signals}"
        )
        self.assertIn(response.status_code, REFUSED, detail)
        self.assertEqual(stop_calls, service.stop_calls, detail)
        self.assertEqual(load_calls, service.load_calls, detail)
        self.assertEqual(loaded, service.is_initialized, detail)
        self.assertEqual([], list(signals), detail)

    def request_app(self, app, method, path, headers):
        async def exercise():
            transport = httpx.ASGITransport(app=app)
            async with httpx.AsyncClient(transport=transport, base_url="http://model") as client:
                return await client.request(method, path, headers=headers)

        return asyncio.run(exercise())

    def test_process_routes_reject_callers_without_credentials(self):
        for root in model_roots():
            module = load_lifecycle(root)
            name = relative_root(root)
            for case, headers in ANONYMOUS_CASES.items():
                with self.subTest(model=name, route="runtime", case=case):
                    service = ModelService(loaded=True)
                    signals = []
                    app, _lifecycle = build_app(module, service, signals)
                    response = self.request_app(app, "GET", "/inference/model/runtime", headers)
                    self.assert_refused(
                        response,
                        service,
                        signals,
                        stop_calls=0,
                        load_calls=0,
                        loaded=True,
                        label=f"{name} runtime {case}",
                    )

                with self.subTest(model=name, route="load", case=case):
                    service = ModelService(loaded=False)
                    signals = []
                    app, _lifecycle = build_app(module, service, signals)
                    response = self.request_app(app, "POST", "/inference/model/load", headers)
                    self.assert_refused(
                        response,
                        service,
                        signals,
                        stop_calls=0,
                        load_calls=0,
                        loaded=False,
                        label=f"{name} load {case}",
                    )

                with self.subTest(model=name, route="unload-loaded", case=case):
                    service = ModelService(loaded=True)
                    signals = []
                    app, _lifecycle = build_app(module, service, signals)
                    response = self.request_app(app, "POST", "/inference/model/unload", headers)
                    self.assert_refused(
                        response,
                        service,
                        signals,
                        stop_calls=0,
                        load_calls=0,
                        loaded=True,
                        label=f"{name} unload loaded {case}",
                    )

                with self.subTest(model=name, route="unload-error", case=case):
                    service = ModelService(loaded=False)
                    signals = []
                    app, lifecycle = build_app(module, service, signals)

                    async def mark_failed():
                        async with lifecycle.inference():
                            return

                    asyncio.run(mark_failed())
                    self.assertEqual([], signals)
                    response = self.request_app(app, "POST", "/inference/model/unload", headers)
                    self.assert_refused(
                        response,
                        service,
                        signals,
                        stop_calls=0,
                        load_calls=0,
                        loaded=False,
                        label=f"{name} unload error {case}",
                    )

    def test_nginx_and_process_port_reject_callers_without_credentials(self):
        for root in model_roots():
            module = load_lifecycle(root)
            name = relative_root(root)
            host, port = process_bind(root)
            service = ModelService(loaded=True)
            signals = []
            app, _lifecycle = build_app(module, service, signals)
            with served_app(app, host, port), nginx_publishing(root) as nginx_text:
                prefixes = nginx_prefixes(nginx_text)
                self.assertTrue(prefixes, f"{name} nginx.conf does not publish the inference routes")
                targets = [(f"http://127.0.0.1:{port}", "")]
                targets.extend(
                    (f"http://127.0.0.1:{NGINX_LISTEN_PORT}", prefix) for prefix in prefixes
                )
                for base, prefix in targets:
                    for case, headers in ANONYMOUS_CASES.items():
                        with self.subTest(model=name, via=base, route="runtime", case=case):
                            before_stop = service.stop_calls
                            before_load = service.load_calls
                            loaded = service.is_initialized
                            del signals[:]
                            response = httpx.get(
                                base + prefix + "/inference/model/runtime",
                                headers=headers,
                                timeout=5,
                            )
                            self.assert_refused(
                                response,
                                service,
                                signals,
                                stop_calls=before_stop,
                                load_calls=before_load,
                                loaded=loaded,
                                label=f"{name} {base}{prefix} runtime {case}",
                            )
                        with self.subTest(model=name, via=base, route="load", case=case):
                            before_stop = service.stop_calls
                            before_load = service.load_calls
                            loaded = service.is_initialized
                            del signals[:]
                            response = httpx.post(
                                base + prefix + "/inference/model/load",
                                headers=headers,
                                timeout=5,
                            )
                            self.assert_refused(
                                response,
                                service,
                                signals,
                                stop_calls=before_stop,
                                load_calls=before_load,
                                loaded=loaded,
                                label=f"{name} {base}{prefix} load {case}",
                            )
                        with self.subTest(model=name, via=base, route="unload", case=case):
                            before_stop = service.stop_calls
                            before_load = service.load_calls
                            loaded = service.is_initialized
                            del signals[:]
                            response = httpx.post(
                                base + prefix + "/inference/model/unload",
                                headers=headers,
                                timeout=5,
                            )
                            time.sleep(PROCESS_SIGNAL_WAIT_SECONDS)
                            self.assert_refused(
                                response,
                                service,
                                signals,
                                stop_calls=before_stop,
                                load_calls=before_load,
                                loaded=loaded,
                                label=f"{name} {base}{prefix} unload {case}",
                            )


if __name__ == "__main__":
    unittest.main()
