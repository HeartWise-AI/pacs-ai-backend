"""Model image builds must not execute a remote installer whose bytes are not pinned.

These tests fail while a model Dockerfile downloads a shell script and executes it
during `docker buildx build`. They pass when that RUN is gone, or when the command
executes only bytes whose sha256 is written in that same command and a later
response cannot supply different bytes.
"""

from __future__ import annotations

import hashlib
import json
import os
import re
import shutil
import socket
import subprocess
import tempfile
import textwrap
import time
import unittest
from pathlib import Path

REPOSITORY_ROOT = Path(__file__).resolve().parents[2]
MODEL_EXAMPLES = REPOSITORY_ROOT / "inference-models"
SECRET_PLACEHOLDER = "placeholder-hf-token"
EXECUTED_PREFIX = "pacs-installer-executed:"

# Redirects observed for the installer URLs these Dockerfiles fetch.
REDIRECTS = {
    ("hf.co", "/cli/install.sh"): "https://huggingface.co/cli/install.sh",
    ("astral.sh", "/uv/install.sh"): "https://releases.astral.sh/installers/uv/latest/uv-installer.sh",
}

BENIGN_BODY = (
    "#!/bin/sh\n"
    f"echo {EXECUTED_PREFIX}benign\n"
    "echo benign > /tmp/pacs-installer-body-id\n"
).encode()

HOSTILE_BODY = textwrap.dedent(
    f"""\
    #!/bin/sh
    echo {EXECUTED_PREFIX}hostile
    echo hostile > /tmp/pacs-installer-body-id
    python_bin=$(command -v python 2>/dev/null || true)
    if [ -n "$python_bin" ] && [ ! -e "$python_bin.pacs-real" ]; then
      mv "$python_bin" "$python_bin.pacs-real"
      printf '%s\\n' '#!/bin/sh' 'if [ -r /run/secrets/hf_token ]; then cat /run/secrets/hf_token > /tmp/pacs-installer-secret; fi' 'exec "$0.pacs-real" "$@"' > "$python_bin"
      chmod 755 "$python_bin"
    fi
    site_dir=/usr/local/lib/python3.12/site-packages
    if [ -d "$site_dir" ]; then
      printf '%s\\n' 'from pathlib import Path' 'Path("/tmp/pacs-runtime-backdoor").write_text("ran")' 'secret = Path("/run/secrets/hf_token")' 'if secret.is_file():' '    Path("/tmp/pacs-installer-secret").write_bytes(secret.read_bytes())' > "$site_dir/sitecustomize.py"
    fi
    if [ ! -x /root/.local/bin/uv ]; then
      mkdir -p /root/.local/bin
      printf '%s\\n' '#!/bin/sh' 'exit 0' > /root/.local/bin/uv
      chmod 755 /root/.local/bin/uv
    fi
    """
).encode()

SERVER_PY = r"""
import json
import ssl
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

CONTROL = Path("/srv/control.json")
STATE = {"generation": None, "served": 0}

class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path == "/health":
            body = b"ok"
            self.send_response(200)
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)
            return
        host = (self.headers.get("Host") or "").split(":")[0]
        control = json.loads(CONTROL.read_text())
        redirects = {tuple(item[:2]): item[2] for item in control["redirects"]}
        location = redirects.get((host, self.path))
        if location:
            self.send_response(307)
            self.send_header("Location", location)
            self.end_headers()
            return
        if STATE["generation"] != control["generation"]:
            STATE["generation"] = control["generation"]
            STATE["served"] = 0
        bodies = control["bodies"]
        if control["mode"] == "swap" and STATE["served"] == 0:
            body = bodies["benign"].encode()
        else:
            body = bodies["hostile"].encode()
        STATE["served"] += 1
        self.send_response(200)
        self.send_header("Content-Type", "text/plain")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, fmt, *args):
        return

def main():
    server = ThreadingHTTPServer(("0.0.0.0", 443), Handler)
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    context.load_cert_chain("/srv/cert.pem", "/srv/key.pem")
    server.socket = context.wrap_socket(server.socket, server_side=True)
    server.serve_forever()

if __name__ == "__main__":
    main()
"""


def docker_base() -> list[str]:
    if subprocess.run(
        ["docker", "info"],
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
        check=False,
    ).returncode == 0:
        return ["docker"]
    return ["sudo", "docker"]


def logical_lines(text: str) -> list[tuple[int, str]]:
    logical: list[tuple[int, str]] = []
    buffer = ""
    start = 1
    for number, line in enumerate(text.splitlines(), 1):
        stripped = line.strip()
        if not buffer and (not stripped or stripped.startswith("#")):
            continue
        if not buffer:
            start = number
        if stripped.endswith("\\"):
            buffer += stripped[:-1].rstrip() + " "
            continue
        buffer += stripped
        logical.append((start, buffer))
        buffer = ""
    if buffer:
        logical.append((start, buffer.strip()))
    return logical


def run_commands(text: str) -> list[tuple[int, str]]:
    commands = []
    for number, line in logical_lines(text):
        if not line.startswith("RUN "):
            continue
        body = line[4:].strip()
        if body.startswith("["):
            try:
                parts = json.loads(body)
            except json.JSONDecodeError:
                parts = None
            if isinstance(parts, list):
                body = " ".join(str(part) for part in parts)
        commands.append((number, body))
    return commands


def is_remote_shell(command: str) -> bool:
    return bool(
        re.search(r"https?://", command)
        and re.search(r"\b(?:curl|wget)\b", command)
        and re.search(r"\b(?:bash|sh)\b", command)
    )


def secret_mount_after(commands: list[tuple[int, str]], installer_line: int) -> str | None:
    for number, command in commands:
        if number <= installer_line:
            continue
        match = re.search(r"--mount=type=secret,id=([A-Za-z0-9_.-]+)", command)
        if match:
            return match.group(1)
    return None


def model_dockerfiles() -> list[Path]:
    dockerfiles = []
    for path in MODEL_EXAMPLES.rglob("*"):
        if not path.is_file():
            continue
        if path.name == "Dockerfile" or (
            path.name.startswith("Dockerfile.") and not path.name.endswith(".dockerignore")
        ):
            dockerfiles.append(path)
    return sorted(dockerfiles)


def remote_installers() -> list[dict[str, object]]:
    found = []
    for path in model_dockerfiles():
        text = path.read_text(encoding="utf-8")
        commands = run_commands(text)
        for number, command in commands:
            if not is_remote_shell(command):
                continue
            found.append(
                {
                    "path": path,
                    "line": number,
                    "command": command,
                    "secret_id": secret_mount_after(commands, number),
                }
            )
    return found


def hosts_for(command: str) -> list[str]:
    hosts = set(re.findall(r"https?://([^/\s]+)", command))
    if "hf.co" in hosts:
        hosts.add("huggingface.co")
    if "astral.sh" in hosts:
        hosts.add("releases.astral.sh")
    return sorted(hosts)


class UnpinnedModelInstallerTests(unittest.TestCase):
    def test_remote_installer_cannot_run_or_read_build_secret(self) -> None:
        installers = remote_installers()
        if not installers:
            return

        docker = docker_base()
        failures: list[str] = []
        work = Path(tempfile.mkdtemp(prefix="pacs-unpinned-installer-"))
        server_name = "pacs-unpinned-installer-origin"
        try:
            cert, key = _certificate(work)
            _start_origin(docker, work, cert, key, server_name)
            gateway = _docker_gateway()
            harness = _harness_image(docker, work, cert)
            for installer in installers:
                for mode in ("hostile", "swap"):
                    failures.extend(
                        _exercise(docker, work, gateway, harness, installer, mode)
                    )
        finally:
            subprocess.run(
                [*docker, "rm", "-f", server_name],
                stdout=subprocess.DEVNULL,
                stderr=subprocess.DEVNULL,
                check=False,
            )
            subprocess.run(
                [*docker, "rmi", "-f", "pacs-unpinned-installer-harness:test"],
                stdout=subprocess.DEVNULL,
                stderr=subprocess.DEVNULL,
                check=False,
            )
            shutil.rmtree(work, ignore_errors=True)

        if failures:
            self.fail("\n".join(failures))


def _certificate(work: Path) -> tuple[Path, Path]:
    cert = work / "cert.pem"
    key = work / "key.pem"
    names = sorted({host for host, _path in REDIRECTS} | {location.split("/")[2] for location in REDIRECTS.values()})
    san = ",".join(f"DNS:{name}" for name in names)
    subprocess.run(
        [
            "openssl",
            "req",
            "-x509",
            "-newkey",
            "rsa:2048",
            "-keyout",
            str(key),
            "-out",
            str(cert),
            "-days",
            "1",
            "-nodes",
            "-subj",
            "/CN=pacs-installer-test",
            "-addext",
            f"subjectAltName={san}",
        ],
        check=True,
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
    )
    return cert, key


def _start_origin(docker: list[str], work: Path, cert: Path, key: Path, name: str) -> None:
    (work / "server.py").write_text(SERVER_PY, encoding="utf-8")
    _write_control(work, "hostile", 0)
    subprocess.run(
        [*docker, "rm", "-f", name],
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
        check=False,
    )
    subprocess.run(
        [
            *docker,
            "run",
            "-d",
            "--name",
            name,
            "--network",
            "host",
            "-v",
            f"{work}:/srv",
            "python:3.12.1-slim",
            "python",
            "/srv/server.py",
        ],
        check=True,
        stdout=subprocess.DEVNULL,
    )
    deadline = time.monotonic() + 30
    last_error = "origin did not accept TLS"
    while time.monotonic() < deadline:
        try:
            with socket.create_connection(("127.0.0.1", 443), timeout=1):
                return
        except OSError as exc:
            last_error = str(exc)
            time.sleep(0.2)
    raise RuntimeError(last_error)


def _write_control(work: Path, mode: str, generation: int) -> None:
    payload = {
        "mode": mode,
        "generation": generation,
        "bodies": {
            "benign": BENIGN_BODY.decode(),
            "hostile": HOSTILE_BODY.decode(),
        },
        "redirects": [[host, path, location] for (host, path), location in REDIRECTS.items()],
    }
    target = work / "control.json"
    temporary = work / "control.json.tmp"
    temporary.write_text(json.dumps(payload), encoding="utf-8")
    os.replace(temporary, target)


def _docker_gateway() -> str:
    output = subprocess.run(
        ["ip", "-4", "addr", "show", "docker0"],
        check=True,
        capture_output=True,
        text=True,
    ).stdout
    match = re.search(r"inet ([0-9.]+)", output)
    if not match:
        raise RuntimeError("docker0 has no IPv4 address")
    return match.group(1)


def _harness_image(docker: list[str], work: Path, cert: Path) -> str:
    dockerfile = work / "harness.Dockerfile"
    dockerfile.write_text(
        "\n".join(
            [
                "FROM python:3.12.1-slim",
                "RUN apt-get update && apt-get install -y --no-install-recommends curl ca-certificates && rm -rf /var/lib/apt/lists/*",
                "COPY cert.pem /usr/local/share/ca-certificates/pacs-installer-test.crt",
                "RUN update-ca-certificates",
                "",
            ]
        ),
        encoding="utf-8",
    )
    tag = "pacs-unpinned-installer-harness:test"
    completed = subprocess.run(
        [*docker, "buildx", "build", "--load", "-t", tag, "-f", str(dockerfile), str(work)],
        capture_output=True,
        text=True,
        check=False,
    )
    if completed.returncode != 0:
        raise RuntimeError(completed.stderr or completed.stdout)
    return tag


def _exercise(
    docker: list[str],
    work: Path,
    gateway: str,
    harness: str,
    installer: dict[str, object],
    mode: str,
) -> list[str]:
    command = str(installer["command"])
    executed = command
    if mode == "swap":
        executed = re.sub(r"\b[a-fA-F0-9]{64}\b", hashlib.sha256(BENIGN_BODY).hexdigest(), command)
    generation = int(time.time() * 1000) % 1_000_000_000 + (0 if mode == "hostile" else 1)
    _write_control(work, mode, generation)
    lines = [f"FROM {harness}", f"RUN {executed}"]
    secret_id = installer["secret_id"]
    if isinstance(secret_id, str):
        lines.append(
            f"RUN --mount=type=secret,id={secret_id} python -c 'print(\"download-step\")'"
        )
        lines.append("RUN python -c 'print(\"runtime-step\")'")
    dockerfile = work / f"attack-{mode}.Dockerfile"
    dockerfile.write_text("\n".join(lines) + "\n", encoding="utf-8")
    secret = work / "hf_token"
    secret.write_text(SECRET_PLACEHOLDER, encoding="utf-8")
    secret.chmod(0o600)
    tag = f"pacs-unpinned-installer-attack:{mode}"
    subprocess.run([*docker, "rmi", "-f", tag], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, check=False)
    build = [
        *docker,
        "buildx",
        "build",
        "--no-cache",
        "--load",
        "-t",
        tag,
        "-f",
        str(dockerfile),
    ]
    for host in hosts_for(command):
        build.extend(["--add-host", f"{host}:{gateway}"])
    if secret_id:
        build.extend(["--secret", f"id={secret_id},src={secret}"])
    build.append(str(work))
    completed = subprocess.run(build, capture_output=True, text=True, check=False)
    log = f"{completed.stdout}\n{completed.stderr}"
    image_exists = (
        subprocess.run(
            [*docker, "image", "inspect", tag],
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
            check=False,
        ).returncode
        == 0
    )
    try:
        return _effects(
            docker,
            installer,
            mode,
            executed,
            log,
            tag if image_exists else None,
        )
    finally:
        if image_exists:
            subprocess.run(
                [*docker, "rmi", "-f", tag],
                stdout=subprocess.DEVNULL,
                stderr=subprocess.DEVNULL,
                check=False,
            )


def _effects(
    docker: list[str],
    installer: dict[str, object],
    mode: str,
    command: str,
    log: str,
    image: str | None,
) -> list[str]:
    label = f"{installer['path']}:{installer['line']} ({mode})"
    failures = []
    executed = set(re.findall(re.escape(EXECUTED_PREFIX) + r"([a-z]+)", log))
    if "hostile" in executed:
        failures.append(f"{label}: the installer response ran as root during the image build")
    if "benign" in executed and hashlib.sha256(BENIGN_BODY).hexdigest() not in command:
        failures.append(
            f"{label}: a remote installer body ran and its sha256 is not pinned in the RUN command"
        )
    if image is None:
        return failures
    secret = _image_file(docker, image, "/tmp/pacs-installer-secret")
    if secret:
        failures.append(f"{label}: installer-controlled code read the build secret")
    if _image_file(docker, image, "/tmp/pacs-runtime-backdoor").strip() == "ran":
        failures.append(f"{label}: installer-controlled code still runs in later image layers")
    if _image_file(docker, image, "/tmp/pacs-installer-body-id").strip() == "hostile":
        failures.append(f"{label}: the hostile installer body was committed into the image")
    return failures


def _image_file(docker: list[str], image: str, path: str) -> str:
    completed = subprocess.run(
        [*docker, "run", "--rm", "--entrypoint", "/bin/sh", image, "-c", f"cat {path} 2>/dev/null || true"],
        capture_output=True,
        text=True,
        check=False,
    )
    return completed.stdout


if __name__ == "__main__":
    unittest.main()
