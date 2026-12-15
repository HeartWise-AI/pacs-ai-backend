"""Unauthenticated model unload must not restart the inference process.

The model servers expose POST /inference/model/unload, and nginx publishes it
as POST /api/inference/model/unload. These tests are the contract for closing
that hole:

- PACS_AI_MODEL_INTERNAL_TOKEN is required and must be non-empty.
- The only credential is the request header
  Authorization: Bearer <PACS_AI_MODEL_INTERNAL_TOKEN>.
- A query string, a JSON body, or any other header does not authorize unload.
- Without that credential the handler returns 401 or 403 and does not call
  stop_model, mark the model unloaded, or signal the process.
- With that credential, unload still signals only this server process.
  A pid supplied in the body or in X-Pid is ignored.

They fail while an anonymous caller can still unload a loaded model.
"""

from __future__ import annotations

import json
import os
import signal
import socket
import subprocess
import sys
import tempfile
import textwrap
import threading
import time
import unittest
import urllib.error
import urllib.request
from pathlib import Path

REPOSITORY_ROOT = Path(__file__).resolve().parents[2]
TOKEN_ENV = "PACS_AI_MODEL_INTERNAL_TOKEN"
PLACEHOLDER_TOKEN = "placeholder-model-internal-token"
WRONG_TOKEN = "placeholder-wrong-model-internal-token"
RESTART_WAIT_SECONDS = 1.5
FOREIGN_PID = 1


def lifecycle_modules() -> list[Path]:
    modules = sorted(REPOSITORY_ROOT.glob("inference-models/**/utils/model_lifecycle.py"))
    template = REPOSITORY_ROOT / "inference-model-template" / "utils" / "model_lifecycle.py"
    if template.is_file():
        modules.append(template)
    return modules


def nginx_configs() -> list[Path]:
    configs = sorted(REPOSITORY_ROOT.glob("inference-models/**/nginx.conf"))
    template = REPOSITORY_ROOT / "inference-model-template" / "nginx.conf"
    if template.is_file():
        configs.append(template)
    return configs


def supervisord_configs() -> list[Path]:
    configs = sorted(REPOSITORY_ROOT.glob("inference-models/**/supervisord.conf"))
    template = REPOSITORY_ROOT / "inference-model-template" / "supervisord.conf"
    if template.is_file():
        configs.append(template)
    return configs


def _free_port() -> int:
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        return sock.getsockname()[1]


def _request(method: str, url: str, headers: dict[str, str] | None = None, body: bytes | None = None):
    request = urllib.request.Request(url, data=body, headers=headers or {}, method=method)
    try:
        with urllib.request.urlopen(request, timeout=3) as response:
            return response.status, response.read()
    except urllib.error.HTTPError as exc:
        return exc.code, exc.read()
    except (urllib.error.URLError, TimeoutError, ConnectionError, OSError) as exc:
        return None, str(exc).encode()


def _wait_for(predicate, timeout: float, interval: float = 0.05):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if predicate():
            return True
        time.sleep(interval)
    return False


def _read_state(path: Path) -> dict:
    try:
        return json.loads(path.read_text())
    except (OSError, json.JSONDecodeError):
        return {}


class ModelServer:
    def __init__(self, model_dir: Path, port: int, token: str | None):
        self.model_dir = model_dir
        self.port = port
        self.token = token
        self.state_path = Path(tempfile.mkstemp(prefix="model-unload-state-")[1])
        self.process: subprocess.Popen | None = None

    def start(self) -> None:
        env = os.environ.copy()
        env.pop(TOKEN_ENV, None)
        if self.token is not None:
            env[TOKEN_ENV] = self.token
        self.process = subprocess.Popen(
            [
                sys.executable,
                str(Path(__file__).resolve()),
                "--serve",
                str(self.model_dir),
                str(self.state_path),
                str(self.port),
            ],
            env=env,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            start_new_session=True,
        )
        ready = _wait_for(
            lambda: _read_state(self.state_path).get("ready") is True
            and self._accepts(),
            timeout=8,
        )
        if not ready:
            self.stop()
            raise RuntimeError(
                f"server for {self.model_dir} did not start: {self.output()}"
            )

    def _accepts(self) -> bool:
        try:
            with socket.create_connection(("127.0.0.1", self.port), timeout=0.2):
                return True
        except OSError:
            return False

    def output(self) -> str:
        if self.process is None or self.process.stdout is None or self.process.stderr is None:
            return ""
        if self.process.poll() is None:
            return ""
        stdout, stderr = self.process.communicate(timeout=2)
        return (stdout + stderr).decode(errors="replace")

    def alive(self) -> bool:
        return self.process is not None and self.process.poll() is None

    def stop(self) -> None:
        if self.process is not None and self.process.poll() is None:
            os.killpg(self.process.pid, signal.SIGKILL)
            self.process.wait(timeout=5)
        if self.process is not None:
            for pipe in (self.process.stdout, self.process.stderr):
                if pipe is not None:
                    pipe.close()
        self.state_path.unlink(missing_ok=True)

    def state(self) -> dict:
        return _read_state(self.state_path)


def _assert_still_loaded(test: unittest.TestCase, server: ModelServer, label: str) -> None:
    time.sleep(RESTART_WAIT_SECONDS)
    state = server.state()
    test.assertTrue(server.alive(), f"{label}: inference process exited: {state}")
    test.assertEqual([], state.get("kills"), f"{label}: process was signaled: {state}")
    test.assertEqual(0, state.get("stop_calls"), f"{label}: stop_model ran: {state}")
    test.assertTrue(state.get("loaded"), f"{label}: model was unloaded: {state}")


class UnauthenticatedModelUnloadTests(unittest.TestCase):
    def test_modules_under_test_exist(self):
        self.assertGreaterEqual(len(lifecycle_modules()), 2)

    def test_anonymous_unload_does_not_stop_or_signal_the_process(self):
        failures = []
        for module in lifecycle_modules():
            model_dir = module.parents[1]
            server = ModelServer(model_dir, _free_port(), PLACEHOLDER_TOKEN)
            try:
                server.start()
                self._anonymous_attempts(server)
                if not server.alive():
                    failures.append(f"{module}: process exited after anonymous unload {server.state()}")
                    continue
                state = server.state()
                if state.get("kills") or state.get("stop_calls") or not state.get("loaded"):
                    failures.append(f"{module}: {state}")
            except Exception as exc:
                failures.append(f"{module}: {exc}")
            finally:
                server.stop()
        self.assertEqual([], failures)

    def _anonymous_attempts(self, server: ModelServer) -> None:
        base = f"http://127.0.0.1:{server.port}"
        body = json.dumps({"pid": FOREIGN_PID}).encode()
        attempts = [
            ("POST", f"{base}/inference/model/unload", {}, body),
            (
                "POST",
                f"{base}/inference/model/unload",
                {"Authorization": f"Bearer {WRONG_TOKEN}", "X-Pid": str(FOREIGN_PID)},
                body,
            ),
            (
                "POST",
                f"{base}/inference/model/unload?access_token={PLACEHOLDER_TOKEN}",
                {},
                b"",
            ),
            (
                "POST",
                f"{base}/inference/model/unload",
                {"Authorization": "Bearer "},
                b"",
            ),
            ("POST", f"{base}/inference/model/unload", {}, b""),
        ]
        for method, url, headers, payload in attempts:
            status, response_body = _request(method, url, headers, payload)
            time.sleep(0.3)
            if status not in {401, 403} or not server.alive():
                self.fail(
                    f"{url} status={status} body={response_body[:240]!r} "
                    f"alive={server.alive()} state={server.state()}"
                )
        self._unload_during_inference(server)

    def _unload_during_inference(self, server: ModelServer) -> None:
        base = f"http://127.0.0.1:{server.port}"
        holder = {}

        def hold():
            holder["result"] = _request("POST", f"{base}/__test__/hold")

        thread = threading.Thread(target=hold)
        thread.start()
        held = _wait_for(lambda: server.state().get("holding") is True, timeout=3)
        self.assertTrue(held, "inference lease was not taken")
        status, _ = _request(
            "POST",
            f"{base}/inference/model/unload",
            {},
            json.dumps({"pid": FOREIGN_PID}).encode(),
        )
        if status is not None:
            self.assertIn(status, {401, 403})
        _request("POST", f"{base}/__test__/release")
        thread.join(timeout=3)
        self.assertFalse(thread.is_alive(), "held inference did not finish")

    def test_missing_internal_token_refuses_unload(self):
        module = _cath_ef_module()
        server = ModelServer(module.parents[1], _free_port(), None)
        try:
            server.start()
            status, _ = _request(
                "POST",
                f"http://127.0.0.1:{server.port}/inference/model/unload",
            )
            if status is not None:
                self.assertIn(status, {401, 403})
            _assert_still_loaded(self, server, "unset token")
        finally:
            server.stop()

    def test_matching_token_signals_only_this_process(self):
        for module in lifecycle_modules():
            with self.subTest(module=str(module)):
                self._authorized_unload(module)

    def _authorized_unload(self, module: Path) -> None:
        server = ModelServer(module.parents[1], _free_port(), PLACEHOLDER_TOKEN)
        try:
            server.start()
            own_pid = server.state()["pid"]
            status, _ = _request(
                "POST",
                f"http://127.0.0.1:{server.port}/inference/model/unload",
                {
                    "Authorization": f"Bearer {PLACEHOLDER_TOKEN}",
                    "X-Pid": str(FOREIGN_PID),
                },
                json.dumps({"pid": FOREIGN_PID}).encode(),
            )
            exited = _wait_for(lambda: not server.alive(), timeout=5)
            state = server.state()
            self.assertTrue(exited, f"authorized unload left the process running: {status} {state}")
            kills = state.get("kills") or []
            self.assertTrue(kills, state)
            self.assertTrue(
                all(pid == own_pid and sig == int(signal.SIGTERM) for pid, sig in kills),
                state,
            )
        finally:
            server.stop()


class NginxProxiedUnloadTests(unittest.TestCase):
    def test_anonymous_api_unload_through_nginx_does_not_signal(self):
        nginx = _nginx_binary()
        failures = []
        for config in nginx_configs():
            try:
                self._one_nginx(nginx, config)
            except AssertionError as exc:
                failures.append(f"{config}: {exc}")
            except Exception as exc:
                failures.append(f"{config}: {exc}")
        self.assertEqual([], failures)

    def _one_nginx(self, nginx: str, config: Path) -> None:
        text = config.read_text()
        upstreams = []
        for line in text.splitlines():
            stripped = line.strip()
            if stripped.startswith("proxy_pass"):
                upstreams.append(stripped)
        self.assertTrue(upstreams, f"{config} has no proxy_pass")
        port = _upstream_port(upstreams[0])
        listen = _free_port()
        rewritten = text.replace("listen 80;", f"listen 127.0.0.1:{listen};", 1)
        self.assertNotEqual(text, rewritten)
        server = ModelServer(config.parent, port, PLACEHOLDER_TOKEN)
        prefix = Path(tempfile.mkdtemp(prefix="model-nginx-"))
        (prefix / "logs").mkdir()
        for name in ("body", "proxy", "fastcgi", "uwsgi", "scgi"):
            (prefix / name).mkdir()
        # The packaged nginx defaults these paths to a root-owned directory.
        # The listen port and these temp paths are the only edits; location
        # and proxy_pass are the image config.
        rewritten = (
            f"pid {prefix}/nginx.pid;\n"
            f"error_log {prefix}/logs/error.log;\n"
            + rewritten.replace(
                "http {",
                "http {\n"
                f"    access_log {prefix}/logs/access.log;\n"
                f"    client_body_temp_path {prefix}/body;\n"
                f"    proxy_temp_path {prefix}/proxy;\n"
                f"    fastcgi_temp_path {prefix}/fastcgi;\n"
                f"    uwsgi_temp_path {prefix}/uwsgi;\n"
                f"    scgi_temp_path {prefix}/scgi;\n",
                1,
            )
        )
        conf_path = prefix / "nginx.conf"
        conf_path.write_text(rewritten)
        nginx_proc = None
        try:
            server.start()
            nginx_proc = subprocess.Popen(
                [
                    nginx,
                    "-p",
                    str(prefix),
                    "-c",
                    str(conf_path),
                    "-e",
                    str(prefix / "logs" / "error.log"),
                    "-g",
                    "daemon off;",
                ],
                stdout=subprocess.PIPE,
                stderr=subprocess.PIPE,
            )
            ready = _wait_for(lambda: _port_open(listen), timeout=5)
            self.assertTrue(ready, f"nginx did not listen: {_proc_output(nginx_proc)}")
            status, body = _request(
                "POST",
                f"http://127.0.0.1:{listen}/api/inference/model/unload",
                {},
                json.dumps({"pid": FOREIGN_PID}).encode(),
            )
            if status is not None:
                self.assertIn(status, {401, 403}, body)
            _assert_still_loaded(self, server, str(config))
        finally:
            if nginx_proc is not None and nginx_proc.poll() is None:
                nginx_proc.terminate()
                nginx_proc.wait(timeout=5)
            server.stop()


class SupervisordRestartTests(unittest.TestCase):
    def test_every_api_program_restarts_on_exit(self):
        for config in supervisord_configs():
            with self.subTest(config=str(config)):
                text = config.read_text()
                api = text.split("[program:api]", 1)[1].split("[", 1)[0]
                self.assertIn("autorestart=true", api)
                self.assertIn("autostart=true", api)

    def test_anonymous_unload_does_not_restart_supervised_process(self):
        supervisor = _supervisor_binary()
        config = REPOSITORY_ROOT / "inference-models" / "CATH-EF" / "supervisord.conf"
        module = _cath_ef_module()
        port = _upstream_port_from_supervisor(config)
        prefix = Path(tempfile.mkdtemp(prefix="model-supervisor-"))
        state_path = prefix / "state.json"
        driver = prefix / "supervised_model.py"
        driver.write_text(
            textwrap.dedent(
                f"""\
                import runpy
                import sys
                sys.argv = [sys.argv[0], "--serve", {str(module.parents[1])!r}, {str(state_path)!r}, {str(port)!r}]
                runpy.run_path({str(Path(__file__).resolve())!r}, run_name="__main__")
                """
            )
        )
        product = config.read_text()
        api_command = None
        for line in product.splitlines():
            if line.startswith("command=") and "uvicorn" in line:
                api_command = line
                break
        self.assertIsNotNone(api_command)
        rewritten = product.replace(
            api_command,
            f"command={sys.executable} {driver}",
            1,
        )
        rewritten = rewritten.replace("directory=/app", f"directory={prefix}", 1)
        rewritten = rewritten.replace(
            "pidfile=/var/run/supervisord.pid",
            f"pidfile={prefix}/supervisord.pid",
            1,
        )
        # nginx is not part of this process-restart check.
        rewritten = rewritten.replace("autostart=true", "autostart=false", 1)
        conf_path = prefix / "supervisord.conf"
        conf_path.write_text(rewritten)
        env = os.environ.copy()
        env[TOKEN_ENV] = PLACEHOLDER_TOKEN
        proc = subprocess.Popen(
            [supervisor, "-n", "-c", str(conf_path)],
            cwd=prefix,
            env=env,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
        )
        try:
            ready = _wait_for(
                lambda: _read_state(state_path).get("ready") is True and _port_open(port),
                timeout=8,
            )
            self.assertTrue(ready, _proc_output(proc))
            first_pid = _read_state(state_path)["pid"]
            time.sleep(1.2)
            status, body = _request(
                "POST",
                f"http://127.0.0.1:{port}/inference/model/unload",
                {},
                json.dumps({"pid": FOREIGN_PID}).encode(),
            )
            time.sleep(RESTART_WAIT_SECONDS)
            state = _read_state(state_path)
            if (
                status not in {401, 403}
                or state.get("pid") != first_pid
                or state.get("kills")
                or not state.get("loaded")
                or not _pid_alive(first_pid)
            ):
                self.fail(
                    f"status={status} body={body[:240]!r} first_pid={first_pid} "
                    f"alive={_pid_alive(first_pid)} state={state}"
                )
        finally:
            if proc.poll() is None:
                proc.terminate()
                proc.wait(timeout=5)


def _cath_ef_module() -> Path:
    return REPOSITORY_ROOT / "inference-models" / "CATH-EF" / "utils" / "model_lifecycle.py"


def _nginx_binary() -> str:
    for candidate in ("/usr/sbin/nginx", "/usr/bin/nginx"):
        if Path(candidate).is_file():
            return candidate
    raise AssertionError("nginx is not installed; the image proxies unload through nginx")


def _supervisor_binary() -> str:
    for candidate in ("/usr/bin/supervisord", "/usr/local/bin/supervisord"):
        if Path(candidate).is_file():
            return candidate
    raise AssertionError("supervisord is not installed")


def _upstream_port(proxy_pass_line: str) -> int:
    # proxy_pass http://localhost:8000/; or proxy_pass http://127.0.0.1:8001;
    host_port = proxy_pass_line.split("http://", 1)[1].split("/", 1)[0].split(";", 1)[0]
    return int(host_port.rsplit(":", 1)[1])


def _upstream_port_from_supervisor(config: Path) -> int:
    for line in config.read_text().splitlines():
        if line.startswith("command=") and "--port" in line:
            return int(line.split("--port", 1)[1].strip().split()[0])
    raise AssertionError(f"{config} does not publish the API port")


def _port_open(port: int) -> bool:
    try:
        with socket.create_connection(("127.0.0.1", port), timeout=0.2):
            return True
    except OSError:
        return False


def _pid_alive(pid: int) -> bool:
    try:
        os.kill(pid, 0)
    except OSError:
        return False
    return True


def _proc_output(process: subprocess.Popen) -> str:
    try:
        stdout, stderr = process.communicate(timeout=1)
    except subprocess.TimeoutExpired:
        return ""
    return (stdout + stderr).decode(errors="replace")


def _serve(model_dir: str, state_path: str, port: str) -> None:
    import importlib.util

    kills: list[list[int]] = []
    real_kill = os.kill

    def spy(pid: int, sig: int) -> None:
        kills.append([pid, int(sig)])
        _write_state()
        if pid == os.getpid() and int(sig) == int(signal.SIGTERM):
            real_kill(pid, sig)

    os.kill = spy

    model_root = Path(model_dir)
    sys.path.insert(0, str(model_root))
    lifecycle_path = model_root / "utils" / "model_lifecycle.py"
    spec = importlib.util.spec_from_file_location("model_lifecycle_under_test", lifecycle_path)
    if spec is None or spec.loader is None:
        raise RuntimeError(f"cannot load {lifecycle_path}")
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)

    class Service:
        def __init__(self):
            self.is_initialized = True
            self.stop_calls = 0

        def load_model(self, _config):
            self.is_initialized = True

        def stop_model(self):
            self.stop_calls += 1
            self.is_initialized = False

    import asyncio

    import uvicorn
    from fastapi import FastAPI
    from starlette.responses import PlainTextResponse

    service = Service()
    release = asyncio.Event()
    lifecycle = module.ModelLifecycle(service, object(), asyncio.Semaphore(1))
    app = FastAPI()
    module.install_model_lifecycle_routes(app, lifecycle)
    holding = {"value": False}

    @app.post("/__test__/hold")
    async def hold():
        async with lifecycle.inference():
            holding["value"] = True
            _write_state()
            await release.wait()
            holding["value"] = False
            _write_state()
        return PlainTextResponse("ok")

    @app.post("/__test__/release")
    async def let_go():
        release.set()
        return PlainTextResponse("ok")

    def _write_state():
        payload = {
            "ready": True,
            "pid": os.getpid(),
            "loaded": bool(service.is_initialized),
            "stop_calls": service.stop_calls,
            "kills": kills,
            "holding": holding["value"],
        }
        temporary = state_path + ".tmp"
        with open(temporary, "w") as handle:
            json.dump(payload, handle)
            handle.flush()
            os.fsync(handle.fileno())
        os.replace(temporary, state_path)

    _write_state()
    uvicorn.run(app, host="0.0.0.0", port=int(port), log_level="warning")


if __name__ == "__main__":
    if len(sys.argv) > 1 and sys.argv[1] == "--serve":
        _serve(sys.argv[2], sys.argv[3], sys.argv[4])
    else:
        unittest.main()
