#!/usr/bin/env python3
"""The TLS proxy must keep serving after a client resets an HTTP/2 request.

nginx/Dockerfile builds the proxy from nginx:1.26-alpine3.20-perl. That image
is nginx 1.26.3 (nginx.org Alpine package nginx-1.26.3-r1). Its main config,
shipped in that package, sets worker_connections to 1024 and does not turn
HTTP/2 off. nginx/default.conf turns HTTP/2 on for the public 443 server and
proxies `/` with proxy_pass. On nginx 1.19.7 through 1.31.8 that combination
frees the request while the upstream connect is still using it, once the
worker is down to connection_n/16 free slots (nginx.org advisory
CVE-2026-123633). This drives that path against the rendered default.conf.

The harness lowers worker_connections so the same drain predicate
(free slots <= connection_n/16) is reached with fewer sockets. It expects the
worker that accepted the connection to still be alive afterwards and to answer
another request. A vulnerable build fails that check.
"""

import os
import re
import shutil
import signal
import socket
import ssl
import struct
import subprocess
import sys
import tempfile
import threading
import time
import urllib.request
from pathlib import Path

HERE = Path(__file__).resolve().parent
BUILD_ROOT = Path("/tmp/pacs-nginx-uaf-build")
# Registry image config for nginx:1.26-alpine3.20-perl, amd64 manifest
# sha256:a18b7925f470acba54b32d4c3cf48aefd1c638d0d2618785f8b257bf8512ded9
# (tag last pushed 2025-04-17): ENV NGINX_VERSION=1.26.3 PKG_RELEASE=1.
PINNED_IMAGE_VERSIONS = {
    "nginx:1.26-alpine3.20-perl": "1.26.3",
}
LISTEN_PORT = 18443
REMOTE_PORT = 18444
PLAIN_PORT = 18080
BACKEND_PORT = 18081
DNS_PORT = 15353
WORKER_CONNECTIONS = 64


def fail(message):
    print(message, file=sys.stderr)
    raise SystemExit(1)


def nginx_version():
    dockerfile = (HERE / "Dockerfile").read_text()
    match = re.search(r"^FROM\s+(\S+)", dockerfile, re.M)
    if not match:
        fail("nginx/Dockerfile has no FROM line")
    image = match.group(1)
    if image in PINNED_IMAGE_VERSIONS:
        return PINNED_IMAGE_VERSIONS[image]
    numbered = re.search(r"nginx:(\d+\.\d+\.\d+)", image)
    if not numbered:
        fail(f"cannot resolve an nginx release from FROM {image}")
    return numbered.group(1)


CONFIGURE_FLAGS = (
    "--with-http_ssl_module",
    "--with-http_v2_module",
    "--with-http_realip_module",
    "--with-cc-opt=-O1 -g",
)


def ensure_nginx(version):
    prefix = BUILD_ROOT / version
    binary = prefix / "sbin" / "nginx"
    stamp = prefix / "configure-flags"
    if binary.exists() and stamp.exists() and stamp.read_text() == "\n".join(CONFIGURE_FLAGS):
        proc = subprocess.run([str(binary), "-v"], capture_output=True, text=True)
        if version in (proc.stderr + proc.stdout):
            return binary
    src_root = BUILD_ROOT / "src"
    tarball = src_root / f"nginx-{version}.tar.gz"
    src_root.mkdir(parents=True, exist_ok=True)
    if not tarball.exists():
        url = f"https://nginx.org/download/nginx-{version}.tar.gz"
        urllib.request.urlretrieve(url, tarball)
    extract = src_root / f"nginx-{version}"
    if not extract.exists():
        subprocess.check_call(["tar", "-xzf", str(tarball), "-C", str(src_root)])
    if prefix.exists():
        shutil.rmtree(prefix)
    build_log = src_root / "build.log"
    with build_log.open("w") as log:
        configure = ["./configure", f"--prefix={prefix}", *CONFIGURE_FLAGS]
        for command in (configure, ["make", "-j4"], ["make", "install"]):
            proc = subprocess.run(command, cwd=extract, stdout=log, stderr=subprocess.STDOUT)
            if proc.returncode != 0:
                fail(f"{' '.join(command)} failed\n" + build_log.read_text()[-4000:])
    stamp.write_text("\n".join(CONFIGURE_FLAGS))
    return binary


def substitute(text, values):
    for key, value in values.items():
        text = text.replace("${" + key + "}", value)
    return text


def render_config(runtime):
    values = {
        "SERVER_NAME": "localhost",
        "NGINX_FRONTEND_MAX_BODY_SIZE": "1m",
        "NGINX_API_MAX_BODY_SIZE": "16m",
        "NGINX_DICOMWEB_MAX_BODY_SIZE": "6g",
        "NGINX_HANDOFF_ALLOWED_IP": "127.0.0.1",
        "NGINX_STUDY_SERVICE_ALLOWED_IP": "127.0.0.1",
    }
    snippet = substitute((HERE / "study-service-location.conf.template").read_text(), values)
    snippet_path = runtime / "study-service-location.conf"
    snippet_path.write_text(snippet)
    conf = substitute((HERE / "default.conf").read_text(), values)
    conf = conf.replace("listen 80;", f"listen 127.0.0.1:{PLAIN_PORT};")
    conf = conf.replace("listen 443 ssl;", f"listen 127.0.0.1:{LISTEN_PORT} ssl;")
    conf = conf.replace(
        "resolver 127.0.0.11 valid=10s ipv6=off;",
        f"resolver 127.0.0.1:{DNS_PORT} valid=30s ipv6=off;",
    )
    conf = conf.replace("/etc/nginx/ssl/nginx.crt", str(runtime / "nginx.crt"))
    conf = conf.replace("/etc/nginx/ssl/nginx.key", str(runtime / "nginx.key"))
    conf = conf.replace("/var/log/nginx/access.log", str(runtime / "access.log"))
    conf = conf.replace(
        "include /etc/nginx/snippets/study-service-location.conf;",
        f"include {snippet_path};",
    )
    # Port 80 is privileged here. The host:port still goes through the
    # variable proxy_pass lines in default.conf.
    conf = conf.replace("set $frontend_upstream pacs-ai;", f"set $frontend_upstream pacs-ai:{BACKEND_PORT};")
    conf = conf.replace("set $api_upstream api-pacs:8000;", f"set $api_upstream pacs-ai:{BACKEND_PORT};")
    conf = conf.replace(
        "set $study_service_upstream study-service:8600;",
        f"set $study_service_upstream pacs-ai:{BACKEND_PORT};",
    )
    # Drop the keepalive linger so a closed warmup connection does not stay
    # the oldest reusable slot. The drain predicate does not depend on it.
    conf = conf.replace("server_name localhost;", "server_name localhost;\n    lingering_close off;")
    included = runtime / "default.conf"
    included.write_text(conf)
    remote = substitute((HERE / "remote-study-service.conf.template").read_text(), values)
    remote = remote.replace("listen 8443 ssl;", f"listen 127.0.0.1:{REMOTE_PORT} ssl;")
    remote = remote.replace("/etc/nginx/remote-tls/server.crt", str(runtime / "nginx.crt"))
    remote = remote.replace("/etc/nginx/remote-tls/server.key", str(runtime / "nginx.key"))
    remote = remote.replace("/var/log/nginx/access.log", str(runtime / "access.log"))
    remote = remote.replace(
        "include /etc/nginx/snippets/study-service-location.conf;",
        f"include {snippet_path};",
    )
    remote = remote.replace(
        "set $study_service_upstream study-service:8600;",
        f"set $study_service_upstream pacs-ai:{BACKEND_PORT};",
    )
    remote = remote.replace("server_name localhost;", "server_name localhost;\n    lingering_close off;")
    remote_path = runtime / "remote.conf"
    remote_path.write_text(remote)
    main = runtime / "nginx.conf"
    main.write_text(
        f"""
worker_processes 1;
error_log {runtime / "error.log"} info;
pid {runtime / "nginx.pid"};
events {{
    worker_connections {WORKER_CONNECTIONS};
}}
http {{
    access_log off;
    include {included};
    include {remote_path};
}}
"""
    )
    return main


def make_cert(runtime):
    subprocess.check_call(
        [
            "openssl", "req", "-x509", "-nodes", "-days", "1",
            "-newkey", "rsa:2048",
            "-keyout", str(runtime / "nginx.key"),
            "-out", str(runtime / "nginx.crt"),
            "-subj", "/CN=localhost",
        ],
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
    )


def frame(ftype, flags, sid, payload=b""):
    header = struct.pack(">I", len(payload))[1:] + bytes((ftype, flags)) + struct.pack(">I", sid)
    return header + payload


def request_frame(path=b"/"):
    authority = b"localhost"
    if path == b"/":
        path_bytes = bytes((0x84,))
    else:
        path_bytes = bytes((0x04, len(path))) + path
    payload = bytes((0x82,)) + path_bytes + bytes((0x87, 0x01, len(authority))) + authority
    return frame(0x01, 0x05, 1, payload)


def dns_reply(query):
    tid = query[:2]
    header = tid + b"\x81\x80\x00\x01\x00\x01\x00\x00\x00\x00"
    question = query[12:]
    answer = b"\xc0\x0c\x00\x01\x00\x01\x00\x00\x00\x3c\x00\x04" + socket.inet_aton("127.0.0.1")
    return header + question + answer


class Services:
    def __init__(self):
        self.stop = threading.Event()
        self.dns = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
        self.dns.bind(("127.0.0.1", DNS_PORT))
        self.dns.settimeout(0.2)
        self.backend = socket.socket()
        self.backend.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        self.backend.bind(("127.0.0.1", BACKEND_PORT))
        self.backend.listen(64)
        self.backend.settimeout(0.2)
        self.threads = [
            threading.Thread(target=self._dns, daemon=True),
            threading.Thread(target=self._backend, daemon=True),
        ]

    def start(self):
        for thread in self.threads:
            thread.start()

    def close(self):
        self.stop.set()
        self.dns.close()
        self.backend.close()

    def _dns(self):
        while not self.stop.is_set():
            try:
                data, addr = self.dns.recvfrom(512)
            except OSError:
                continue
            try:
                self.dns.sendto(dns_reply(data), addr)
            except OSError:
                return

    def _backend(self):
        body = b"HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok"
        while not self.stop.is_set():
            try:
                conn, _ = self.backend.accept()
            except OSError:
                continue
            try:
                conn.settimeout(0.5)
                try:
                    conn.recv(65535)
                except OSError:
                    pass
                conn.sendall(body)
            except OSError:
                pass
            finally:
                conn.close()


def client_context(h2):
    ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
    ctx.check_hostname = False
    ctx.verify_mode = ssl.CERT_NONE
    ctx.set_alpn_protocols(["h2"] if h2 else ["http/1.1"])
    return ctx


def connect(h2, port=LISTEN_PORT):
    raw = socket.create_connection(("127.0.0.1", port), timeout=3)
    try:
        return client_context(h2).wrap_socket(raw, server_hostname="localhost")
    except ssl.SSLError:
        raw.close()
        return None


def worker_pid(runtime):
    master = int((runtime / "nginx.pid").read_text())
    out = subprocess.check_output(["ps", "-o", "pid=", "--ppid", str(master)], text=True)
    pids = [int(part) for part in out.split()]
    if len(pids) != 1:
        fail(f"expected one nginx worker, found {pids or 'none'}")
    return pids[0]


def reset_proxied_request(runtime, port, path):
    attack = connect(True, port)
    if attack is None:
        return False
    preface(attack)
    attack.settimeout(0.3)
    time.sleep(0.1)
    try:
        attack.recv(65535)
    except OSError:
        pass
    full = request_frame(path)
    attack.sendall(full[:1])
    time.sleep(0.3)
    pid = worker_pid(runtime)
    os.kill(pid, signal.SIGSTOP)
    try:
        attack.sendall(full[1:])
        attack.setsockopt(socket.SOL_SOCKET, socket.SO_LINGER, struct.pack("ii", 1, 0))
    finally:
        attack.close()
        os.kill(pid, signal.SIGCONT)
    return True


def expect_follow_up(runtime, pid, log, port=LISTEN_PORT):
    time.sleep(0.2)
    if "exited on signal" in log or worker_pid(runtime) != pid:
        fail("worker handling the proxied HTTP/2 request did not survive\n" + log)
    follow = connect(False, port)
    if follow is None:
        fail("follow-up connection was refused\n" + log)
    follow.sendall(b"GET /health HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n")
    follow.settimeout(2)
    data = b""
    try:
        while True:
            chunk = follow.recv(65535)
            if not chunk:
                break
            data += chunk
    except OSError:
        pass
    follow.close()
    if b"HTTP/1.1" not in data:
        fail("follow-up request was not proxied\n" + log + data.decode("latin1", "replace"))


def preface(sock):
    sock.sendall(b"PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n" + frame(0x04, 0x00, 0) + frame(0x04, 0x01, 0))


def main():
    version = nginx_version()
    binary = ensure_nginx(version)
    runtime = Path(tempfile.mkdtemp(prefix="pacs-nginx-uaf-"))
    (runtime / "logs").mkdir()
    make_cert(runtime)
    main_conf = render_config(runtime)
    (runtime / "error.log").write_text("")
    services = Services()
    fillers = []
    nginx = None
    try:
        services.start()
        nginx_err = runtime / "nginx.stderr"
        nginx = subprocess.Popen(
            [str(binary), "-p", str(runtime), "-c", str(main_conf), "-g", "daemon off;"],
            stdout=subprocess.DEVNULL,
            stderr=open(nginx_err, "w"),
        )
        deadline = time.time() + 3
        while time.time() < deadline and not (runtime / "nginx.pid").exists():
            if nginx.poll() is not None:
                fail(
                    "nginx exited during startup\n"
                    + (runtime / "error.log").read_text()
                    + (runtime / "nginx.stderr").read_text()
                )
            time.sleep(0.05)
        if not (runtime / "nginx.pid").exists():
            fail("nginx did not write a pid file\n" + (runtime / "error.log").read_text())

        warm = connect(True)
        if warm is None:
            warm = connect(False)
            if warm is None:
                fail("warmup connection was refused\n" + (runtime / "error.log").read_text())
            warm.sendall(b"GET / HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n")
        else:
            preface(warm)
            time.sleep(0.05)
            warm.sendall(request_frame())
        warm.settimeout(2)
        try:
            warm.recv(65535)
        except OSError:
            pass
        warm.close()
        time.sleep(0.2)

        # Listeners plus this connection must leave at most connection_n/16
        # free slots, which is when ngx_drain_connections runs.
        for _ in range(WORKER_CONNECTIONS - 8):
            held = connect(False)
            if held is None:
                fail("filler connection was refused\n" + (runtime / "error.log").read_text())
            held.sendall(b"POST /hold HTTP/1.1\r\nHost: localhost\r\nContent-Length: 1000000\r\n")
            fillers.append(held)

        pid = worker_pid(runtime)
        log = (runtime / "error.log").read_text()
        for port, path in ((LISTEN_PORT, b"/"), (REMOTE_PORT, b"/study-service/x")):
            if not reset_proxied_request(runtime, port, path):
                continue
            time.sleep(0.5)
            log = (runtime / "error.log").read_text()
            if nginx.poll() is not None:
                fail("nginx master exited\n" + log)
            try:
                still = worker_pid(runtime)
            except SystemExit:
                fail("nginx worker did not stay up\n" + log)
            if still != pid or "exited on signal" in log:
                fail("worker handling the proxied HTTP/2 request did not survive\n" + log)
            pid = still

        for held in fillers:
            held.close()
        fillers.clear()
        expect_follow_up(runtime, pid, log)
    finally:
        for held in fillers:
            try:
                held.close()
            except OSError:
                pass
        if nginx is not None and nginx.poll() is None:
            nginx.send_signal(signal.SIGTERM)
            try:
                nginx.wait(timeout=3)
            except subprocess.TimeoutExpired:
                nginx.kill()
        services.close()
        shutil.rmtree(runtime, ignore_errors=True)


if __name__ == "__main__":
    main()
