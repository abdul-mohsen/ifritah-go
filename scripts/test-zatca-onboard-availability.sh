#!/usr/bin/env bash
# =============================================================================
# Verify live ZATCA onboarding availability end-to-end.
#
# Why this exists:
#   When the backend HTTP server is up ("working") but ZATCA onboarding fails
#   with HTTP 500/503 and zatca-daemon has no related log line, the failure is
#   usually BEFORE the daemon (stale backend image, missing host-gateway,
#   blocked container->NATS TCP, NATS auth mismatch, or no daemon responder on
#   control.zatca.onboard.<DBNAME>.*).
#
# What it checks (non-destructive by default):
#   1. Optional Dokku app wiring (--dokku-app / --tenant):
#      - Reads DBNAME, NATS_URL, NATS_USER, NATS_PASSWORD, SERVER_PORT, BASEURL
#        without printing secret values.
#      - Verifies host.docker.internal:host-gateway when needed.
#      - Optionally compares NATS credentials & port against deployment config.env
#        (--config) using boolean equality only.
#      - Probes running backend container /healthz, /version, container-to-NATS
#        TCP reachability, and recent redacted [zatca-publisher]/onboarding logs.
#   2. Live NATS wire-protocol probe (stdlib Python 3, zero pip dependencies):
#      - Connects over nats:// or tls:// with configured credentials and
#        headers:true + no_responders:true.
#      - Sends a side-effect-free probe to control.zatca.onboard.<DBNAME>.0 with
#        branch_id=0 and empty otp. A live zatca-daemon rejects it synchronously
#        in DecodeOnboardRequest without touching MySQL, alert email, or Fatoora.
#      - Distinguishes RESPONDER_AVAILABLE, NO_RESPONDER (503), NATS_AUTH_FAILED,
#        NATS_PERMISSION_DENIED, NATS_UNREACHABLE, and RESPONDER_TIMEOUT.
#   3. Optional zatca-daemon /healthz check (--daemon-health-url or --config):
#      - Verifies overall readiness and that <DBNAME> is present and ready.
#   4. Optional backend HTTP route probe (--backend-url, plus AUTH_TOKEN env):
#      - Checks GET /healthz, GET /version, GET <base>/branch/<id>/zatca, and a
#        safe invalid-OTP POST ("probe" -> HTTP 400).
#      - Only sends a real 6-digit OTP if explicitly requested via --test-otp.
#
# Usage examples:
#   # On deployment host (recommended):
#   ./scripts/test-zatca-onboard-availability.sh --tenant dev --config /opt/deployment/config.env
#
#   # Direct NATS responder probe (env vars hold credentials):
#   NATS_URL=nats://127.0.0.1:4222 NATS_USER=zatca_daemon NATS_PASSWORD=... \
#     DBNAME=tenant_dev ./scripts/test-zatca-onboard-availability.sh
#
#   # Full backend HTTP + NATS + daemon check:
#   AUTH_TOKEN=<admin-jwt> ./scripts/test-zatca-onboard-availability.sh \
#     --tenant dev --config /opt/deployment/config.env \
#     --backend-url https://api.example.com --branch-id 1
# =============================================================================

set -euo pipefail

PYTHON_BIN="${PYTHON_BIN:-}"
if [[ -z "$PYTHON_BIN" ]]; then
  if command -v python3 >/dev/null 2>&1; then
    PYTHON_BIN="python3"
  elif command -v python >/dev/null 2>&1; then
    PYTHON_BIN="python"
  else
    echo "FAIL | prereq.python | python3 is required to run this script" >&2
    exit 2
  fi
fi

exec "$PYTHON_BIN" - "$@" <<'PYEOF'
import argparse
import base64
import json
import os
import re
import secrets
import shutil
import socket
import ssl
import subprocess
import sys
import time
import urllib.error
import urllib.parse
import urllib.request

NATS_TOKEN_RE = re.compile(r"^[A-Za-z0-9_-]+$")
SENSITIVE_LOG_PATTERNS = [
    (re.compile(r"(Bearer\s+)[A-Za-z0-9._~+/=-]+", re.IGNORECASE), r"\1[REDACTED]"),
    (re.compile(r'("otp"\s*:\s*")[^"]*(")', re.IGNORECASE), r"\1[REDACTED]\2"),
    (re.compile(r"\b(password|pass|passwd|token|secret|authorization)\s*([:=])\s*\S+", re.IGNORECASE), r"\1\2[REDACTED]"),
    (re.compile(r"([a-zA-Z][a-zA-Z0-9+.-]*://)([^/@\s:]+):([^/@\s]+)@"), r"\1[REDACTED]@"),
]


class Reporter:
    def __init__(self, json_mode: bool = False):
        self.json_mode = json_mode
        self.results = []
        self.hints = []
        self.secrets = set()

    def register_secret(self, value: str) -> None:
        if value and len(value) >= 4:
            self.secrets.add(value)

    def redact(self, text: str) -> str:
        if not text:
            return ""
        out = str(text)
        for sec in sorted(self.secrets, key=len, reverse=True):
            out = out.replace(sec, "[REDACTED]")
        for pattern, repl in SENSITIVE_LOG_PATTERNS:
            out = pattern.sub(repl, out)
        return out

    def emit(self, status: str, check: str, detail: str, hint: str = "") -> None:
        clean_detail = self.redact(detail)
        clean_hint = self.redact(hint) if hint else ""
        entry = {"status": status, "check": check, "detail": clean_detail}
        if clean_hint:
            entry["hint"] = clean_hint
            if clean_hint not in self.hints:
                self.hints.append(clean_hint)
        self.results.append(entry)
        if not self.json_mode:
            print(f"{status:<4} | {check} | {clean_detail}")

    def counts(self):
        c = {"PASS": 0, "WARN": 0, "FAIL": 0, "INFO": 0}
        for r in self.results:
            c[r["status"]] = c.get(r["status"], 0) + 1
        return c

    def finish(self) -> int:
        c = self.counts()
        exit_code = 1 if c["FAIL"] > 0 else 0
        if self.json_mode:
            payload = {
                "ok": exit_code == 0,
                "summary": c,
                "checks": self.results,
                "hints": self.hints,
            }
            print(json.dumps(payload, indent=2))
        else:
            print("---")
            print(
                f"SUMMARY | PASS={c['PASS']} WARN={c['WARN']} FAIL={c['FAIL']} INFO={c['INFO']} "
                f"| RESULT={'AVAILABLE' if exit_code == 0 else 'UNAVAILABLE'}"
            )
            if self.hints:
                print("NEXT STEPS:")
                for idx, hint in enumerate(self.hints, 1):
                    print(f"  {idx}. {hint}")
        return exit_code


def sanitize_url(raw_url: str) -> str:
    if not raw_url:
        return ""
    try:
        parsed = urllib.parse.urlsplit(raw_url)
        if parsed.username is not None or parsed.password is not None:
            host = parsed.hostname or ""
            if ":" in host and not host.startswith("["):
                host = f"[{host}]"
            netloc = f"{host}:{parsed.port}" if parsed.port else host
            return urllib.parse.urlunsplit((parsed.scheme, netloc, parsed.path, parsed.query, parsed.fragment))
    except ValueError:
        pass
    return re.sub(r"([a-zA-Z][a-zA-Z0-9+.-]*://)([^/@\s]+)@", r"\1[REDACTED]@", raw_url)


def parse_env_file(path: str) -> dict:
    values = {}
    with open(path, "r", encoding="utf-8", errors="replace") as fh:
        for raw_line in fh:
            line = raw_line.rstrip("\r\n").strip()
            if not line or line.startswith("#"):
                continue
            if line.startswith("export "):
                line = line[7:].lstrip()
            if "=" not in line:
                continue
            key, val = line.split("=", 1)
            key = key.strip()
            if not key:
                continue
            val = val.strip()
            if len(val) >= 2 and val[0] == val[-1] and val[0] in ("'", '"'):
                val = val[1:-1]
            values[key] = val
    return values


def parse_nats_url(raw_url: str):
    if not raw_url:
        return None, "NATS_URL is empty"
    if any(ch.isspace() for ch in raw_url) or "," in raw_url:
        return None, "NATS_URL must be a single URL without commas or whitespace"
    try:
        parsed = urllib.parse.urlsplit(raw_url)
    except ValueError as exc:
        return None, f"invalid NATS_URL: {exc}"
    scheme = parsed.scheme.lower()
    if scheme not in ("nats", "tls"):
        return None, f"NATS_URL must start with nats:// or tls:// (got {scheme or 'empty'})"
    if parsed.username is not None or parsed.password is not None:
        return None, "NATS_URL must not embed credentials; set NATS_USER and NATS_PASSWORD separately"
    host = parsed.hostname
    if not host:
        return None, "NATS_URL is missing a host"
    try:
        port = parsed.port if parsed.port is not None else 4222
    except ValueError:
        return None, "NATS_URL has an invalid port"
    if not (1 <= port <= 65535):
        return None, f"NATS_URL port out of range: {port}"
    return {"scheme": scheme, "host": host, "port": port, "url": raw_url}, ""


def resolve_docker_bin() -> str:
    return os.environ.get("DOCKER_BIN") or (shutil.which("docker") or "")


def resolve_dokku_cmd():
    dokku_bin = os.environ.get("DOKKU_BIN")
    if dokku_bin:
        return [dokku_bin]
    native = shutil.which("dokku")
    if native:
        return [native]
    docker_bin = resolve_docker_bin()
    if docker_bin:
        container = os.environ.get("DOKKU_CONTAINER", "dokku")
        proc = subprocess.run(
            [docker_bin, "inspect", container],
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
            timeout=10,
            check=False,
        )
        if proc.returncode == 0:
            return [docker_bin, "exec", "-i", container, "dokku"]
    return None


def run_cmd(cmd, timeout=15):
    try:
        proc = subprocess.run(
            cmd,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            encoding="utf-8",
            errors="replace",
            timeout=timeout,
            check=False,
        )
        return proc.returncode, proc.stdout, proc.stderr
    except FileNotFoundError as exc:
        return 127, "", str(exc)
    except subprocess.TimeoutExpired:
        return 124, "", f"command timed out after {timeout}s"


class NATSBufferedConn:
    def __init__(self, sock: socket.socket):
        self.sock = sock
        self.buf = bytearray()

    def replace_sock(self, sock: socket.socket):
        self.sock = sock

    def _recv_more(self, deadline: float):
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            raise socket.timeout("timed out waiting for NATS server data")
        self.sock.settimeout(remaining)
        chunk = self.sock.recv(4096)
        if not chunk:
            raise EOFError("NATS server closed the connection")
        self.buf.extend(chunk)

    def read_line(self, deadline: float) -> bytes:
        while True:
            idx = self.buf.find(b"\r\n")
            if idx != -1:
                line = bytes(self.buf[:idx])
                del self.buf[: idx + 2]
                return line
            self._recv_more(deadline)

    def read_exact(self, n: int, deadline: float) -> bytes:
        while len(self.buf) < n:
            self._recv_more(deadline)
        data = bytes(self.buf[:n])
        del self.buf[:n]
        return data

    def send_all(self, data: bytes, deadline: float):
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            raise socket.timeout("timed out writing to NATS server")
        self.sock.settimeout(remaining)
        self.sock.sendall(data)


def build_ssl_context(ca_file: str, insecure: bool) -> ssl.SSLContext:
    if insecure:
        ctx = ssl.create_default_context()
        ctx.check_hostname = False
        ctx.verify_mode = ssl.CERT_NONE
        return ctx
    if ca_file:
        return ssl.create_default_context(cafile=ca_file)
    return ssl.create_default_context()


def classify_nats_err(err_text: str):
    low = err_text.lower()
    if any(k in low for k in ("authorization violation", "authentication expired", "authentication revoked", "auth")):
        return "NATS_AUTH_FAILED"
    if "permissions violation" in low or "permission" in low:
        return "NATS_PERMISSION_DENIED"
    return "NATS_PROTOCOL_ERROR"


def probe_nats_onboard_responder(
    nats_info: dict,
    db_name: str,
    user: str,
    password: str,
    timeout_s: float,
    host_override: str = "",
    ca_file: str = "",
    insecure: bool = False,
):
    """Non-destructive NATS request to control.zatca.onboard.<db_name>.0.

    Sends branch_id=0 and empty otp. A live zatca-daemon responder rejects this
    synchronously inside DecodeOnboardRequest with {"accepted":false,"error":"..."}
    without touching MySQL, alert emails, or the Fatoora API.
    """
    subject = f"control.zatca.onboard.{db_name}.0"
    target_host = host_override or nats_info["host"]
    sni_host = nats_info["host"]
    port = nats_info["port"]
    fallback_note = ""

    deadline = time.monotonic() + timeout_s
    sock = None
    try:
        try:
            rem = max(0.2, deadline - time.monotonic())
            sock = socket.create_connection((target_host, port), timeout=rem)
        except socket.gaierror:
            if not host_override and target_host.lower() == "host.docker.internal":
                fallback_note = "mapped host.docker.internal -> 127.0.0.1 for host-side probe"
                target_host = "127.0.0.1"
                rem = max(0.2, deadline - time.monotonic())
                sock = socket.create_connection((target_host, port), timeout=rem)
            else:
                raise
    except OSError as exc:
        return {
            "code": "NATS_UNREACHABLE",
            "ok": False,
            "subject": subject,
            "target": f"{target_host}:{port}",
            "detail": f"failed to connect to NATS at {target_host}:{port}: {exc}",
            "fallback": fallback_note,
        }

    conn = NATSBufferedConn(sock)
    try:
        info_line = conn.read_line(deadline).decode("utf-8", errors="replace")
        if not info_line.startswith("INFO "):
            return {
                "code": "NATS_PROTOCOL_ERROR",
                "ok": False,
                "subject": subject,
                "target": f"{target_host}:{port}",
                "detail": f"expected NATS INFO greeting, got: {info_line[:120]}",
                "fallback": fallback_note,
            }
        server_info = json.loads(info_line[5:].strip())
        use_tls = nats_info["scheme"] == "tls" or bool(server_info.get("tls_required"))
        if use_tls:
            ctx = build_ssl_context(ca_file, insecure)
            rem = max(0.2, deadline - time.monotonic())
            sock.settimeout(rem)
            tls_sock = ctx.wrap_socket(sock, server_hostname=sni_host)
            sock = tls_sock
            conn.replace_sock(tls_sock)

        connect_obj = {
            "verbose": False,
            "pedantic": False,
            "tls_required": use_tls,
            "name": "ifritah-zatca-availability-probe",
            "lang": "python",
            "version": "1.0.0",
            "protocol": 1,
            "echo": False,
            "headers": True,
            "no_responders": True,
        }
        if user or password:
            connect_obj["user"] = user
            connect_obj["pass"] = password

        inbox = f"_INBOX.zatca_avail.{secrets.token_hex(8)}"
        handshake = (
            f"CONNECT {json.dumps(connect_obj, separators=(',', ':'))}\r\n"
            f"PING\r\n"
        ).encode("utf-8")
        conn.send_all(handshake, deadline)

        while True:
            line = conn.read_line(deadline).decode("utf-8", errors="replace")
            if line == "PONG":
                break
            if line == "PING":
                conn.send_all(b"PONG\r\n", deadline)
            elif line.startswith("-ERR"):
                code = classify_nats_err(line)
                return {
                    "code": code,
                    "ok": False,
                    "subject": subject,
                    "target": f"{target_host}:{port}",
                    "detail": f"NATS server rejected connection: {line}",
                    "fallback": fallback_note,
                }
            elif line.startswith("INFO "):
                continue

        # Ensure inbox subscription is registered before publishing the probe.
        conn.send_all(f"SUB {inbox} 1\r\nPING\r\n".encode("utf-8"), deadline)
        while True:
            line = conn.read_line(deadline).decode("utf-8", errors="replace")
            if line == "PONG":
                break
            if line == "PING":
                conn.send_all(b"PONG\r\n", deadline)
            elif line.startswith("-ERR"):
                code = classify_nats_err(line)
                return {
                    "code": code,
                    "ok": False,
                    "subject": subject,
                    "target": f"{target_host}:{port}",
                    "detail": f"NATS server rejected inbox subscription: {line}",
                    "fallback": fallback_note,
                }

        probe_payload = json.dumps(
            {"db_name": db_name, "tenant_key": "", "branch_id": 0, "otp": ""},
            separators=(",", ":"),
        ).encode("utf-8")
        pub_cmd = (
            f"PUB {subject} {inbox} {len(probe_payload)}\r\n".encode("utf-8")
            + probe_payload
            + b"\r\nPING\r\n"
        )
        t0 = time.monotonic()
        conn.send_all(pub_cmd, deadline)

        while True:
            line = conn.read_line(deadline).decode("utf-8", errors="replace")
            if line == "PING":
                conn.send_all(b"PONG\r\n", deadline)
                continue
            if line == "PONG" or line == "+OK" or line.startswith("INFO "):
                continue
            if line.startswith("-ERR"):
                code = classify_nats_err(line)
                return {
                    "code": code,
                    "ok": False,
                    "subject": subject,
                    "target": f"{target_host}:{port}",
                    "detail": f"NATS server rejected probe publish to {subject}: {line}",
                    "fallback": fallback_note,
                }
            if line.startswith("HMSG "):
                parts = line.split()
                if len(parts) == 5:
                    msg_subj, hdr_len, total_len = parts[1], int(parts[3]), int(parts[4])
                elif len(parts) == 6:
                    msg_subj, hdr_len, total_len = parts[1], int(parts[4]), int(parts[5])
                else:
                    return {
                        "code": "NATS_PROTOCOL_ERROR",
                        "ok": False,
                        "subject": subject,
                        "target": f"{target_host}:{port}",
                        "detail": f"malformed HMSG line from NATS: {line}",
                        "fallback": fallback_note,
                    }
                raw_data = conn.read_exact(total_len + 2, deadline)[:-2]
                if msg_subj != inbox:
                    continue
                headers_raw = raw_data[:hdr_len].decode("utf-8", errors="replace")
                body_raw = raw_data[hdr_len:]
                first_hdr = headers_raw.splitlines()[0] if headers_raw else ""
                if first_hdr.startswith("NATS/1.0 503"):
                    return {
                        "code": "NO_RESPONDER",
                        "ok": False,
                        "subject": subject,
                        "target": f"{target_host}:{port}",
                        "detail": f"NATS returned 503 No Responders for {subject} (NATS is up and authenticated, but no zatca-daemon subscriber is active for tenant DB '{db_name}')",
                        "fallback": fallback_note,
                    }
                return evaluate_onboard_probe_reply(
                    subject, f"{target_host}:{port}", body_raw, time.monotonic() - t0, fallback_note
                )
            if line.startswith("MSG "):
                parts = line.split()
                if len(parts) == 4:
                    msg_subj, size = parts[1], int(parts[3])
                elif len(parts) == 5:
                    msg_subj, size = parts[1], int(parts[4])
                else:
                    return {
                        "code": "NATS_PROTOCOL_ERROR",
                        "ok": False,
                        "subject": subject,
                        "target": f"{target_host}:{port}",
                        "detail": f"malformed MSG line from NATS: {line}",
                        "fallback": fallback_note,
                    }
                body_raw = conn.read_exact(size + 2, deadline)[:-2]
                if msg_subj != inbox:
                    continue
                return evaluate_onboard_probe_reply(
                    subject, f"{target_host}:{port}", body_raw, time.monotonic() - t0, fallback_note
                )
    except socket.timeout:
        return {
            "code": "RESPONDER_TIMEOUT",
            "ok": False,
            "subject": subject,
            "target": f"{target_host}:{port}",
            "detail": f"timed out after {timeout_s:.1f}s waiting for responder reply on {subject}",
            "fallback": fallback_note,
        }
    except ssl.SSLError as exc:
        return {
            "code": "NATS_UNREACHABLE",
            "ok": False,
            "subject": subject,
            "target": f"{target_host}:{port}",
            "detail": f"NATS TLS handshake failed at {target_host}:{port}: {exc}",
            "fallback": fallback_note,
        }
    except (EOFError, OSError, json.JSONDecodeError) as exc:
        return {
            "code": "NATS_PROTOCOL_ERROR",
            "ok": False,
            "subject": subject,
            "target": f"{target_host}:{port}",
            "detail": f"NATS probe connection error at {target_host}:{port}: {exc}",
            "fallback": fallback_note,
        }
    finally:
        if sock is not None:
            try:
                sock.close()
            except OSError:
                pass


def evaluate_onboard_probe_reply(subject: str, target: str, body_raw: bytes, rtt_s: float, fallback_note: str):
    rtt_ms = int(rtt_s * 1000)
    try:
        reply = json.loads(body_raw.decode("utf-8", errors="replace"))
    except json.JSONDecodeError:
        return {
            "code": "INVALID_RESPONDER_REPLY",
            "ok": False,
            "subject": subject,
            "target": target,
            "detail": f"responder on {subject} returned non-JSON payload ({len(body_raw)} bytes)",
            "fallback": fallback_note,
        }
    if not isinstance(reply, dict) or "accepted" not in reply:
        return {
            "code": "INVALID_RESPONDER_REPLY",
            "ok": False,
            "subject": subject,
            "target": target,
            "detail": f"responder on {subject} returned unexpected JSON shape: {list(reply.keys()) if isinstance(reply, dict) else type(reply).__name__}",
            "fallback": fallback_note,
        }
    if reply.get("accepted") is False:
        reason = str(reply.get("error") or "").strip()
        extra = f"; {fallback_note}" if fallback_note else ""
        return {
            "code": "RESPONDER_AVAILABLE",
            "ok": True,
            "subject": subject,
            "target": target,
            "detail": f"live zatca-daemon responder answered {subject} in {rtt_ms}ms with expected probe validation refusal ('{reason}'){extra}",
            "fallback": fallback_note,
        }
    return {
        "code": "UNEXPECTED_PROBE_ACCEPT",
        "ok": False,
        "subject": subject,
        "target": target,
        "detail": f"responder on {subject} unexpectedly accepted invalid branch_id=0/empty-OTP probe (not a standard zatca-daemon responder)",
        "fallback": fallback_note,
    }


def http_request(url: str, method: str = "GET", headers=None, body: bytes = None, timeout_s: float = 5.0):
    req = urllib.request.Request(url, data=body, method=method)
    for k, v in (headers or {}).items():
        req.add_header(k, v)
    try:
        with urllib.request.urlopen(req, timeout=timeout_s) as resp:
            return resp.status, resp.read().decode("utf-8", errors="replace"), ""
    except urllib.error.HTTPError as exc:
        try:
            err_body = exc.read().decode("utf-8", errors="replace")
        except Exception:
            err_body = ""
        return exc.code, err_body, ""
    except Exception as exc:
        return None, "", str(exc)


def extract_json_detail(body: str) -> str:
    try:
        obj = json.loads(body)
        if isinstance(obj, dict) and "detail" in obj:
            return str(obj["detail"])
    except Exception:
        pass
    snippet = body.strip().replace("\r", " ").replace("\n", " ")
    return snippet[:160]


def join_url(base: str, prefix: str, tail: str) -> str:
    b = base.rstrip("/")
    p = "/" + prefix.strip("/") if prefix.strip("/") else ""
    t = "/" + tail.lstrip("/")
    return f"{b}{p}{t}"


def check_daemon_healthz(rep: Reporter, health_url: str, monitor_password: str, db_name: str, timeout_s: float):
    headers = {}
    if monitor_password:
        token = base64.b64encode(f"health:{monitor_password}".encode("utf-8")).decode("ascii")
        headers["Authorization"] = f"Basic {token}"
    status, body, err = http_request(health_url, "GET", headers=headers, timeout_s=timeout_s)
    safe_url = sanitize_url(health_url)
    if err:
        rep.emit(
            "FAIL",
            "daemon.healthz",
            f"could not reach zatca-daemon monitor at {safe_url}: {err}",
            "Confirm zatca-daemon is running and exposing its monitor port (default 127.0.0.1:8222).",
        )
        return
    if status == 401:
        rep.emit(
            "FAIL",
            "daemon.healthz",
            f"zatca-daemon monitor at {safe_url} returned HTTP 401 Unauthorized",
            "Check ZATCA_MONITOR_PASSWORD in config.env / env matches the running zatca-daemon MONITOR_PASS.",
        )
        return
    try:
        payload = json.loads(body)
    except json.JSONDecodeError:
        rep.emit(
            "FAIL",
            "daemon.healthz",
            f"zatca-daemon monitor at {safe_url} returned HTTP {status} non-JSON response",
            "Inspect zatca-daemon container health and logs.",
        )
        return

    overall_ready = bool(payload.get("ready"))
    global_err = payload.get("global_error") or payload.get("error") or ""
    tenants = payload.get("tenants") or []

    if status == 200 and overall_ready:
        rep.emit(
            "PASS",
            "daemon.healthz",
            f"zatca-daemon is ready at {safe_url} (status={payload.get('status')}, tenants={len(tenants)}, active_workers={payload.get('active_workers', 0)})",
        )
    else:
        rep.emit(
            "FAIL",
            "daemon.healthz",
            f"zatca-daemon not ready at {safe_url} (HTTP {status}, ready={overall_ready}, error='{global_err}')",
            "Check zatca-daemon /healthz errors and zatca_master DB connectivity.",
        )

    if db_name:
        matched = [t for t in tenants if isinstance(t, dict) and t.get("database") == db_name]
        if not matched:
            known_dbs = [str(t.get("database")) for t in tenants if isinstance(t, dict) and t.get("database")]
            rep.emit(
                "FAIL",
                "daemon.tenant",
                f"tenant DB '{db_name}' is not listed in zatca-daemon /healthz (known={known_dbs})",
                f"Register/enable '{db_name}' in zatca_master.tenants and verify TENANT_DB_PREFIX / TENANT_NAME_PREFIX scoping on zatca-daemon.",
            )
            return
        t = matched[0]
        t_ready = bool(t.get("ready"))
        t_err = t.get("error") or ""
        t_summary = (
            f"tenant='{t.get('tenant')}' db='{db_name}' status={t.get('status')} ready={t_ready} "
            f"branch_discovery={t.get('branch_discovery')} expected_branches={t.get('expected_branches')} "
            f"active_workers={t.get('active_workers')}"
        )
        if t_ready:
            rep.emit("PASS", "daemon.tenant", t_summary)
        else:
            rep.emit(
                "FAIL",
                "daemon.tenant",
                f"{t_summary} error='{t_err}'",
                f"Resolve the tenant error reported by zatca-daemon for '{db_name}' (check DB grants, tenant_key, and branch_zatca_config).",
            )


def check_dokku_app(rep: Reporter, app: str, config_env: dict, timeout_s: float):
    result = {
        "db_name": "",
        "nats_url": "",
        "nats_user": "",
        "nats_password": "",
        "server_port": "",
        "base_url": "",
    }
    dokku_cmd = resolve_dokku_cmd()
    if not dokku_cmd:
        rep.emit(
            "FAIL",
            "dokku.cli",
            f"neither 'dokku' CLI nor running Docker container '{os.environ.get('DOKKU_CONTAINER', 'dokku')}' was found",
            "Run this script on the Dokku host, set DOKKU_CONTAINER, or pass --nats-url and --db-name directly.",
        )
        return result

    rc, _, err = run_cmd(dokku_cmd + ["apps:exists", app], timeout=15)
    if rc != 0:
        rep.emit(
            "FAIL",
            "dokku.app",
            f"Dokku app '{app}' does not exist ({err.strip() or f'exit {rc}'})",
            "Pass the exact backend app name with --dokku-app <app> or --tenant <name>.",
        )
        return result
    rep.emit("PASS", "dokku.app", f"Dokku app '{app}' exists")

    keys = ["DBNAME", "NATS_URL", "NATS_USER", "NATS_PASSWORD", "SERVER_PORT", "BASEURL"]
    cfg = {}
    for key in keys:
        rc, out, _ = run_cmd(dokku_cmd + ["config:get", app, key], timeout=15)
        cfg[key] = out.strip() if rc == 0 else ""

    rep.register_secret(cfg["NATS_PASSWORD"])
    result["db_name"] = cfg["DBNAME"]
    result["nats_url"] = cfg["NATS_URL"]
    result["nats_user"] = cfg["NATS_USER"]
    result["nats_password"] = cfg["NATS_PASSWORD"]
    result["server_port"] = cfg["SERVER_PORT"]
    result["base_url"] = cfg["BASEURL"]

    if cfg["DBNAME"]:
        rep.emit("PASS", "dokku.config.dbname", f"DBNAME={cfg['DBNAME']}")
    else:
        rep.emit(
            "FAIL",
            "dokku.config.dbname",
            f"DBNAME is unset on Dokku app '{app}'",
            f"Set DBNAME on '{app}' so ZATCA onboarding targets the tenant database subject.",
        )

    nats_info, nats_err = parse_nats_url(cfg["NATS_URL"])
    if nats_err:
        rep.emit(
            "FAIL",
            "dokku.config.nats_url",
            f"invalid NATS_URL on '{app}': {nats_err}",
            f"Set NATS_URL on '{app}' to nats://host.docker.internal:<port> without embedded credentials.",
        )
    else:
        rep.emit("PASS", "dokku.config.nats_url", f"NATS_URL={sanitize_url(cfg['NATS_URL'])}")

    has_user = bool(cfg["NATS_USER"])
    has_pass = bool(cfg["NATS_PASSWORD"])
    if has_user != has_pass:
        rep.emit(
            "FAIL",
            "dokku.config.nats_auth",
            f"NATS_USER and NATS_PASSWORD must be configured together on '{app}' (user_set={has_user}, password_set={has_pass})",
            f"Configure both NATS_USER and NATS_PASSWORD on '{app}' to match zatca-daemon.",
        )
    elif has_user and has_pass:
        rep.emit("PASS", "dokku.config.nats_auth", f"NATS_USER='{cfg['NATS_USER']}' and NATS_PASSWORD is set")
    else:
        rep.emit(
            "WARN",
            "dokku.config.nats_auth",
            f"NATS_USER/NATS_PASSWORD are both unset on '{app}' (authentication will fail if zatca-daemon enforces auth)",
            f"Set NATS_USER and NATS_PASSWORD on '{app}' from deployment config.env.",
        )

    # Compare Dokku app NATS wiring against deployment config.env if supplied.
    if config_env:
        cfg_user = config_env.get("NATS_USER", "")
        cfg_pass = config_env.get("NATS_PASSWORD", "")
        rep.register_secret(cfg_pass)
        cfg_nats_info, _ = parse_nats_url(config_env.get("NATS_URL", "")) if config_env.get("NATS_URL") else (None, "")
        if cfg_nats_info:
            expected_port = cfg_nats_info["port"]
            port_source = "config NATS_URL"
        else:
            cfg_port_raw = config_env.get("ZATCA_NATS_PORT", "4222") or "4222"
            expected_port = int(cfg_port_raw) if cfg_port_raw.isdigit() else None
            port_source = "ZATCA_NATS_PORT"
        mismatches = []
        if cfg_user and cfg["NATS_USER"] != cfg_user:
            mismatches.append(f"NATS_USER differs (app='{cfg['NATS_USER']}', config='{cfg_user}')")
        if cfg_pass and cfg["NATS_PASSWORD"] != cfg_pass:
            mismatches.append("NATS_PASSWORD differs from config.env (values withheld)")
        if nats_info and expected_port is not None and nats_info["port"] != expected_port:
            mismatches.append(f"NATS_URL port {nats_info['port']} != {port_source} {expected_port}")
        if mismatches:
            rep.emit(
                "FAIL",
                "dokku.config.parity",
                "; ".join(mismatches),
                f"Sync NATS_URL, NATS_USER, and NATS_PASSWORD on '{app}' from config.env and restart '{app}'.",
            )
        else:
            rep.emit("PASS", "dokku.config.parity", f"Dokku app '{app}' NATS port and credentials match config.env")

    # Verify host-gateway docker option when NATS_URL uses host.docker.internal.
    if nats_info and nats_info["host"].lower() == "host.docker.internal":
        rc, opts_out, opts_err = run_cmd(dokku_cmd + ["docker-options:report", app], timeout=15)
        if rc != 0:
            rep.emit(
                "WARN",
                "dokku.host_gateway",
                f"could not inspect docker-options for '{app}': {opts_err.strip() or f'exit {rc}'}",
            )
        elif "host.docker.internal:host-gateway" in opts_out:
            rep.emit("PASS", "dokku.host_gateway", f"host.docker.internal:host-gateway is configured on '{app}'")
        else:
            rep.emit(
                "FAIL",
                "dokku.host_gateway",
                f"NATS_URL targets host.docker.internal, but '{app}' is missing host.docker.internal:host-gateway",
                f"Add --add-host=host.docker.internal:host-gateway to '{app}' deploy/run docker-options and rebuild/restart.",
            )

    # Inspect the running Docker container for this Dokku app.
    docker_bin = resolve_docker_bin()
    if not docker_bin:
        rep.emit("WARN", "container.docker", "docker CLI not available; skipping running backend container checks")
        return result

    rc, cid_out, cid_err = run_cmd(
        [
            docker_bin,
            "ps",
            "-q",
            "--filter",
            f"label=com.dokku.app-name={app}",
            "--filter",
            "status=running",
        ],
        timeout=15,
    )
    cids = [line.strip() for line in cid_out.splitlines() if line.strip()]
    if rc != 0 or not cids:
        rep.emit(
            "FAIL",
            "container.running",
            f"no running Docker container found for Dokku app '{app}' ({cid_err.strip() or 'none'})",
            f"Start or rebuild Dokku app '{app}' (dokku ps:report {app}).",
        )
        return result
    cid = cids[0]
    rep.emit("PASS", "container.running", f"found running backend container {cid[:12]} for '{app}'")

    port = cfg["SERVER_PORT"] if cfg["SERVER_PORT"].isdigit() else "8090"
    rc, hz_out, hz_err = run_cmd(
        [docker_bin, "exec", cid, "wget", "-qO-", "-T", str(int(max(1, timeout_s))), f"http://127.0.0.1:{port}/healthz"],
        timeout=int(timeout_s) + 10,
    )
    if rc == 0 and '"ok"' in hz_out:
        rep.emit("PASS", "container.healthz", f"container /healthz on port {port} returned ok")
    else:
        rep.emit(
            "FAIL",
            "container.healthz",
            f"container /healthz on port {port} failed (exit={rc}: {(hz_err or hz_out).strip()[:160]})",
            f"Check backend process health inside container {cid[:12]}.",
        )

    rc, ver_out, _ = run_cmd(
        [docker_bin, "exec", cid, "wget", "-qO-", "-T", str(int(max(1, timeout_s))), f"http://127.0.0.1:{port}/version"],
        timeout=int(timeout_s) + 10,
    )
    if rc == 0 and ver_out.strip():
        try:
            ver = json.loads(ver_out)
            rep.emit(
                "INFO",
                "container.version",
                f"version={ver.get('version') or ver.get('app_version') or 'unknown'} "
                f"commit={ver.get('commit_short') or ver.get('commit') or 'unknown'} "
                f"channel={ver.get('channel') or 'unknown'} built_at={ver.get('built_at') or 'unknown'}",
            )
        except json.JSONDecodeError:
            rep.emit("INFO", "container.version", f"container /version returned: {ver_out.strip()[:120]}")
    else:
        rep.emit("WARN", "container.version", f"container /version did not respond on port {port}")

    # Test TCP reachability to NATS directly from INSIDE the backend container.
    if nats_info:
        rc, _, nc_err = run_cmd(
            [
                docker_bin,
                "exec",
                cid,
                "sh",
                "-c",
                'if command -v nc >/dev/null 2>&1; then nc -z -w "$1" "$2" "$3"; else exit 127; fi',
                "--",
                str(int(max(1, timeout_s))),
                nats_info["host"],
                str(nats_info["port"]),
            ],
            timeout=int(timeout_s) + 10,
        )
        if rc == 0:
            rep.emit(
                "PASS",
                "container.nats_tcp",
                f"backend container {cid[:12]} reached {nats_info['host']}:{nats_info['port']} over TCP",
            )
        elif rc == 127:
            rep.emit("WARN", "container.nats_tcp", "nc is not available in backend container; skipped in-container TCP check")
        else:
            rep.emit(
                "FAIL",
                "container.nats_tcp",
                f"backend container {cid[:12]} CANNOT reach {nats_info['host']}:{nats_info['port']} over TCP ({nc_err.strip() or f'exit {rc}'})",
                "Check host firewall (UFW/iptables) allowing Docker bridge traffic to ZATCA_NATS_PORT and verify host.docker.internal:host-gateway.",
            )

    # Scan recent backend container logs for ZATCA/NATS errors that never reach zatca-daemon.
    rc, log_out, log_err = run_cmd([docker_bin, "logs", "--tail", "200", cid], timeout=15)
    combined_logs = (log_out or "") + "\n" + (log_err or "")
    if rc == 0:
        matches = []
        for line in combined_logs.splitlines():
            if any(
                needle in line
                for needle in (
                    "[zatca-publisher]",
                    "ZATCA onboarding",
                    "onboarding request",
                    "/zatca/onboard",
                )
            ):
                matches.append(rep.redact(line.strip()))
        error_lines = [
            m
            for m in matches
            if any(
                bad in m.lower()
                for bad in (
                    "failed",
                    "error",
                    "disconnected",
                    "closed",
                    "authorization",
                    "no nats responder",
                    "timed out",
                    "| 500 |",
                    "| 503 |",
                )
            )
        ]
        if error_lines:
            sample = " || ".join(error_lines[-3:])
            rep.emit(
                "WARN",
                "container.logs.zatca",
                f"found {len(error_lines)} recent backend ZATCA/NATS error log line(s); latest: {sample[:320]}",
                "Backend errors before NATS delivery never appear in zatca-daemon logs; fix the cause shown above and ensure PR #134 is deployed.",
            )
        elif matches:
            rep.emit(
                "INFO",
                "container.logs.zatca",
                f"found {len(matches)} recent ZATCA/NATS log line(s) with no error signatures; latest: {matches[-1][:200]}",
            )
        else:
            rep.emit("INFO", "container.logs.zatca", "no recent ZATCA/NATS lines in last 200 backend container log lines")
    else:
        rep.emit(
            "WARN",
            "container.logs.zatca",
            f"could not read recent backend container logs (exit={rc}: {log_err.strip()[:120]})",
        )

    return result


def check_backend_http(
    rep: Reporter,
    backend_url: str,
    base_url: str,
    branch_id: int,
    auth_token: str,
    test_otp: str,
    timeout_s: float,
):
    safe_backend = sanitize_url(backend_url)
    hz_url = join_url(backend_url, "", "/healthz")
    status, body, err = http_request(hz_url, "GET", timeout_s=timeout_s)
    if err:
        rep.emit(
            "FAIL",
            "backend.http.healthz",
            f"failed to reach {sanitize_url(hz_url)}: {err}",
            "Verify --backend-url is reachable and the backend service is running.",
        )
        return
    if status == 200 and '"ok"' in body:
        rep.emit("PASS", "backend.http.healthz", f"GET {sanitize_url(hz_url)} returned HTTP 200 ok")
    else:
        rep.emit(
            "FAIL",
            "backend.http.healthz",
            f"GET {sanitize_url(hz_url)} returned HTTP {status} ({extract_json_detail(body)})",
            "Inspect backend container and reverse proxy health.",
        )

    ver_url = join_url(backend_url, "", "/version")
    v_status, v_body, v_err = http_request(ver_url, "GET", timeout_s=timeout_s)
    if not v_err and v_status == 200:
        try:
            ver = json.loads(v_body)
            rep.emit(
                "INFO",
                "backend.http.version",
                f"version={ver.get('version') or ver.get('app_version') or 'unknown'} "
                f"commit={ver.get('commit_short') or ver.get('commit') or 'unknown'} "
                f"channel={ver.get('channel') or 'unknown'}",
            )
        except json.JSONDecodeError:
            rep.emit("INFO", "backend.http.version", f"GET /version returned HTTP 200 ({v_body.strip()[:120]})")
    else:
        rep.emit("WARN", "backend.http.version", f"GET {sanitize_url(ver_url)} unavailable (status={v_status or v_err})")

    if not auth_token:
        rep.emit(
            "INFO",
            "backend.http.onboard_route",
            f"AUTH_TOKEN not set; skipped authenticated checks against {safe_backend}{base_url}/branch/{branch_id}/zatca*",
        )
        return

    auth_headers = {
        "Authorization": f"Bearer {auth_token}",
        "Content-Type": "application/json",
    }
    cfg_url = join_url(backend_url, base_url, f"/branch/{branch_id}/zatca")
    c_status, c_body, c_err = http_request(cfg_url, "GET", headers=auth_headers, timeout_s=timeout_s)
    if c_err:
        rep.emit("FAIL", "backend.http.branch_zatca", f"GET {sanitize_url(cfg_url)} error: {c_err}")
    elif c_status == 200:
        rep.emit("PASS", "backend.http.branch_zatca", f"GET {sanitize_url(cfg_url)} returned HTTP 200 (branch ZATCA config present)")
    elif c_status == 404:
        rep.emit("INFO", "backend.http.branch_zatca", f"GET {sanitize_url(cfg_url)} returned HTTP 404 (auth valid; branch {branch_id} has no ZATCA config row yet)")
    elif c_status in (401, 403):
        rep.emit(
            "FAIL",
            "backend.http.branch_zatca",
            f"GET {sanitize_url(cfg_url)} returned HTTP {c_status} ({extract_json_detail(c_body)})",
            "Provide a valid admin JWT in AUTH_TOKEN.",
        )
    else:
        rep.emit(
            "FAIL",
            "backend.http.branch_zatca",
            f"GET {sanitize_url(cfg_url)} returned unexpected HTTP {c_status} ({extract_json_detail(c_body)})",
        )

    onboard_url = join_url(backend_url, base_url, f"/branch/{branch_id}/zatca/onboard")
    p_status, p_body, p_err = http_request(
        onboard_url,
        "POST",
        headers=auth_headers,
        body=b'{"otp":"probe"}',
        timeout_s=timeout_s,
    )
    if p_err:
        rep.emit("FAIL", "backend.http.onboard_route", f"POST {sanitize_url(onboard_url)} error: {p_err}")
    elif p_status == 400:
        rep.emit(
            "PASS",
            "backend.http.onboard_route",
            f"POST {sanitize_url(onboard_url)} with safe non-6-digit probe OTP returned expected HTTP 400 ({extract_json_detail(p_body)})",
        )
    elif p_status in (401, 403):
        rep.emit(
            "FAIL",
            "backend.http.onboard_route",
            f"POST {sanitize_url(onboard_url)} returned HTTP {p_status} ({extract_json_detail(p_body)})",
            "Branch onboarding requires an authenticated admin JWT (RequireAdmin).",
        )
    elif p_status in (404, 405):
        rep.emit(
            "FAIL",
            "backend.http.onboard_route",
            f"POST {sanitize_url(onboard_url)} returned HTTP {p_status}",
            f"Verify --base-url (currently '{base_url}') matches the backend's BASEURL.",
        )
    else:
        rep.emit(
            "FAIL",
            "backend.http.onboard_route",
            f"POST {sanitize_url(onboard_url)} with probe OTP returned unexpected HTTP {p_status} ({extract_json_detail(p_body)})",
            "Inspect backend/proxy logs for errors before NATS dispatch.",
        )

    if test_otp:
        if not re.fullmatch(r"[0-9]{6}", test_otp):
            rep.emit("FAIL", "backend.http.onboard_live", "--test-otp must be exactly 6 numeric digits")
            return
        body_bytes = json.dumps({"otp": test_otp}).encode("utf-8")
        l_status, l_body, l_err = http_request(
            onboard_url,
            "POST",
            headers=auth_headers,
            body=body_bytes,
            timeout_s=max(timeout_s, 12.0),
        )
        detail = extract_json_detail(l_body)
        if l_err:
            rep.emit("FAIL", "backend.http.onboard_live", f"live POST {sanitize_url(onboard_url)} error: {l_err}")
        elif l_status == 200:
            rep.emit("PASS", "backend.http.onboard_live", f"live POST {sanitize_url(onboard_url)} returned HTTP 200 (onboarding accepted by backend + zatca-daemon)")
        elif l_status == 422:
            rep.emit(
                "WARN",
                "backend.http.onboard_live",
                f"live POST {sanitize_url(onboard_url)} reached zatca-daemon, which refused the request with HTTP 422 ({detail})",
                "Service path is reachable end-to-end; resolve the business/state reason returned by zatca-daemon.",
            )
        elif l_status == 503:
            rep.emit(
                "FAIL",
                "backend.http.onboard_live",
                f"live POST {sanitize_url(onboard_url)} returned HTTP 503 Service Unavailable ({detail})",
                "Backend cannot reach or authenticate with an active zatca-daemon responder; see NATS and daemon checks above.",
            )
        elif l_status == 500:
            rep.emit(
                "FAIL",
                "backend.http.onboard_live",
                f"live POST {sanitize_url(onboard_url)} returned HTTP 500 ({detail or 'empty body'})",
                "An HTTP 500 with an empty body indicates a backend build predating the 503 fix or an unhandled error before NATS; check backend container logs and deployed commit.",
            )
        else:
            rep.emit(
                "FAIL",
                "backend.http.onboard_live",
                f"live POST {sanitize_url(onboard_url)} returned unexpected HTTP {l_status} ({detail})",
            )


def main() -> int:
    parser = argparse.ArgumentParser(
        prog="test-zatca-onboard-availability.sh",
        description="Verify live ZATCA onboarding availability across backend, NATS, and zatca-daemon.",
    )
    parser.add_argument("--dokku-app", default="", help="Dokku backend app name (e.g. dev-backend)")
    parser.add_argument("--tenant", default="", help="Tenant name (derives --dokku-app <tenant>-backend)")
    parser.add_argument("--config", default=os.environ.get("CONFIG_FILE", ""), help="Path to deployment config.env (optional)")
    parser.add_argument("--nats-url", default="", help="NATS URL (nats://... or tls://...); overrides Dokku/env NATS_URL")
    parser.add_argument("--nats-host", default="", help="Optional host override for host-side NATS TCP probe")
    parser.add_argument("--nats-ca", default="", help="Optional PEM CA file for tls:// NATS connections")
    parser.add_argument("--nats-insecure", action="store_true", help="Skip TLS certificate verification for tls:// NATS probe")
    parser.add_argument("--db-name", default="", help="Tenant database name (DBNAME); overrides Dokku/env DBNAME")
    parser.add_argument("--daemon-health-url", default="", help="Explicit zatca-daemon /healthz URL (e.g. http://127.0.0.1:8222/healthz)")
    parser.add_argument("--backend-url", default=os.environ.get("BACKEND_URL", ""), help="Backend HTTP base URL (e.g. https://api.example.com)")
    parser.add_argument("--base-url", default="", help="Backend API prefix (default: Dokku BASEURL or /api/v2)")
    parser.add_argument("--branch-id", type=int, default=1, help="Branch ID for optional backend HTTP probes (default: 1)")
    parser.add_argument("--token-env", default="AUTH_TOKEN", help="Environment variable holding admin JWT for HTTP probes (default: AUTH_TOKEN)")
    parser.add_argument(
        "--test-otp",
        default="",
        help="EXPLICIT OPT-IN: 6-digit OTP to submit to POST /branch/:id/zatca/onboard (triggers a real onboarding request; never set for routine probes)",
    )
    parser.add_argument("--timeout", type=float, default=5.0, help="Per-check timeout in seconds (default: 5)")
    parser.add_argument("--json", action="store_true", help="Emit structured JSON report")
    args = parser.parse_args()

    if args.dokku_app and args.tenant:
        print("error: specify either --dokku-app or --tenant, not both", file=sys.stderr)
        return 2
    if args.tenant:
        args.dokku_app = f"{args.tenant}-backend"
    if args.timeout <= 0:
        print("error: --timeout must be > 0", file=sys.stderr)
        return 2
    if args.branch_id <= 0:
        print("error: --branch-id must be > 0", file=sys.stderr)
        return 2

    rep = Reporter(json_mode=args.json)

    auth_token = os.environ.get(args.token_env, "").strip()
    rep.register_secret(auth_token)
    rep.register_secret(args.test_otp)
    rep.register_secret(os.environ.get("NATS_PASSWORD", ""))
    rep.register_secret(os.environ.get("ZATCA_MONITOR_PASSWORD", ""))

    config_env = {}
    if args.config:
        if not os.path.isfile(args.config):
            rep.emit("FAIL", "config.file", f"config file not found: {args.config}")
            return rep.finish()
        config_env = parse_env_file(args.config)
        for sec_key in ("NATS_PASSWORD", "ZATCA_MONITOR_PASSWORD", "ZATCA_DB_PASSWORD", "ZATCA_ADMIN_DB_PASSWORD", "ZATCA_ENCRYPT_KEY"):
            rep.register_secret(config_env.get(sec_key, ""))
        rep.emit("INFO", "config.file", f"loaded deployment config from {args.config}")
        enabled_raw = config_env.get("ZATCA_DAEMON_ENABLED", "").strip().lower()
        if enabled_raw and enabled_raw not in ("1", "true", "yes"):
            rep.emit(
                "FAIL",
                "config.zatca_enabled",
                f"ZATCA_DAEMON_ENABLED is '{config_env.get('ZATCA_DAEMON_ENABLED')}' in {args.config} (daemon disabled)",
                f"Set ZATCA_DAEMON_ENABLED=1 in {args.config} and start zatca-daemon.",
            )

    dokku_vals = {}
    if args.dokku_app:
        dokku_vals = check_dokku_app(rep, args.dokku_app, config_env, args.timeout)

    # Resolve effective NATS & tenant DB settings.
    # In --dokku-app mode (without explicit --nats-url override), keep the Dokku
    # app's exact credentials so missing/mismatched Dokku credentials are never
    # masked by config.env or ambient shell variables.
    db_name = args.db_name or dokku_vals.get("db_name") or os.environ.get("DBNAME", "")
    nats_url = args.nats_url or dokku_vals.get("nats_url") or os.environ.get("NATS_URL", "")
    if not nats_url and config_env and not args.dokku_app:
        nats_url = config_env.get("NATS_URL") or f"nats://host.docker.internal:{config_env.get('ZATCA_NATS_PORT') or '4222'}"

    if args.dokku_app and not args.nats_url:
        nats_user = dokku_vals.get("nats_user", "")
        nats_password = dokku_vals.get("nats_password", "")
    elif args.nats_url:
        nats_user = os.environ.get("NATS_USER") or dokku_vals.get("nats_user") or config_env.get("NATS_USER", "")
        nats_password = os.environ.get("NATS_PASSWORD") or dokku_vals.get("nats_password") or config_env.get("NATS_PASSWORD", "")
    else:
        nats_user = os.environ.get("NATS_USER") or config_env.get("NATS_USER", "")
        nats_password = os.environ.get("NATS_PASSWORD") or config_env.get("NATS_PASSWORD", "")
    rep.register_secret(nats_password)

    if args.test_otp and (not args.backend_url or not auth_token):
        print(
            f"error: --test-otp requires --backend-url and a non-empty admin JWT in {args.token_env}",
            file=sys.stderr,
        )
        return 2

    daemon_health_url = args.daemon_health_url
    monitor_password = os.environ.get("ZATCA_MONITOR_PASSWORD", "") or config_env.get("ZATCA_MONITOR_PASSWORD", "")
    rep.register_secret(monitor_password)
    if not daemon_health_url and config_env:
        mon_host = config_env.get("ZATCA_NATS_MONITOR_HOST") or "127.0.0.1"
        mon_port = config_env.get("ZATCA_NATS_MONITOR_PORT") or "8222"
        daemon_health_url = f"http://{mon_host}:{mon_port}/healthz"

    base_url = args.base_url or dokku_vals.get("base_url") or os.environ.get("BASEURL") or "/api/v2"

    ran_any_probe = bool(args.dokku_app or daemon_health_url or args.backend_url or (nats_url and db_name))
    if not ran_any_probe:
        print(
            "error: specify at least one target (--tenant / --dokku-app, --nats-url + --db-name, --daemon-health-url, or --backend-url)",
            file=sys.stderr,
        )
        return 2

    # Live NATS onboarding responder probe.
    if nats_url and db_name:
        if not NATS_TOKEN_RE.match(db_name):
            rep.emit(
                "FAIL",
                "nats.onboard_probe",
                f"invalid DBNAME '{db_name}' for NATS subject token (allowed: letters, digits, _, -)",
            )
        else:
            nats_info, nats_err = parse_nats_url(nats_url)
            if nats_err:
                rep.emit("FAIL", "nats.onboard_probe", f"cannot probe NATS: {nats_err}")
            elif bool(nats_user) != bool(nats_password):
                rep.emit(
                    "FAIL",
                    "nats.onboard_probe",
                    "NATS_USER and NATS_PASSWORD must be provided together",
                )
            else:
                probe = probe_nats_onboard_responder(
                    nats_info=nats_info,
                    db_name=db_name,
                    user=nats_user,
                    password=nats_password,
                    timeout_s=args.timeout,
                    host_override=args.nats_host,
                    ca_file=args.nats_ca,
                    insecure=args.nats_insecure,
                )
                hint = ""
                if not probe["ok"]:
                    code = probe["code"]
                    if code == "NATS_UNREACHABLE":
                        hint = "Ensure zatca-daemon (embedded NATS) is running and reachable on ZATCA_NATS_PORT."
                    elif code == "NATS_AUTH_FAILED":
                        hint = "NATS_USER/NATS_PASSWORD rejected by NATS; align backend Dokku config with zatca-daemon config.env."
                    elif code == "NATS_PERMISSION_DENIED":
                        hint = f"Grant NATS publish/subscribe access for {probe['subject']} and _INBOX.> to NATS_USER."
                    elif code == "NO_RESPONDER":
                        hint = f"zatca-daemon has no subscriber on control.zatca.onboard.{db_name}.*; check daemon /healthz, zatca_master.tenants enabled=1, and TENANT_DB_PREFIX."
                    elif code == "RESPONDER_TIMEOUT":
                        hint = "A subscriber accepted the subject but did not reply in time; inspect zatca-daemon goroutines/logs and MySQL responsiveness."
                rep.emit(
                    "PASS" if probe["ok"] else "FAIL",
                    f"nats.onboard_probe.{probe['code'].lower()}",
                    probe["detail"],
                    hint,
                )
    elif nats_url and not db_name:
        rep.emit(
            "FAIL",
            "nats.onboard_probe",
            "NATS_URL is set, but DBNAME is missing; cannot probe control.zatca.onboard.<DBNAME>.0",
            "Pass --db-name <tenant_db> (or set DBNAME).",
        )
    elif db_name and not nats_url:
        rep.emit(
            "FAIL",
            "nats.onboard_probe",
            "DBNAME is set, but NATS_URL is missing; cannot probe NATS onboarding responder",
            "Pass --nats-url <nats://...> (or set NATS_URL).",
        )

    if daemon_health_url:
        check_daemon_healthz(rep, daemon_health_url, monitor_password, db_name, args.timeout)

    if args.backend_url:
        check_backend_http(
            rep=rep,
            backend_url=args.backend_url,
            base_url=base_url,
            branch_id=args.branch_id,
            auth_token=auth_token,
            test_otp=args.test_otp,
            timeout_s=args.timeout,
        )

    return rep.finish()


if __name__ == "__main__":
    sys.exit(main())
PYEOF
