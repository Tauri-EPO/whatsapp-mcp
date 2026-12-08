"""Stdio shutdown exits via os._exit(0); HTTP/SSE preserve uvicorn shutdown."""

import json
import os
import signal
import socket
import subprocess
import sys
import time
from pathlib import Path

import httpx
import pytest

import main as mcp_main

SERVER_DIR = Path(__file__).resolve().parent.parent
POSIX = pytest.mark.skipif(sys.platform == "win32", reason="POSIX signals")
INIT_REQUEST = {
    "jsonrpc": "2.0",
    "id": 1,
    "method": "initialize",
    "params": {
        "protocolVersion": "2025-06-18",
        "capabilities": {},
        "clientInfo": {"name": "test", "version": "0"},
    },
}


class _ExitCalled(BaseException):
    def __init__(self, code: int) -> None:
        self.code = code


@pytest.mark.parametrize("signum", [signal.SIGTERM, signal.SIGINT])
def test_shutdown_handler_exits_via_os_exit(monkeypatch, signum):
    def fake_exit(code: int) -> None:
        raise _ExitCalled(code)

    monkeypatch.setattr(mcp_main.os, "_exit", fake_exit)

    with pytest.raises(_ExitCalled) as exc:
        mcp_main.shutdown_handler(signum, None)

    assert exc.value.code == 0


def test_stdio_entrypoint_installs_os_exit_handlers_and_exits_via_os_exit(tmp_path):
    script = """
import os, runpy, signal
from mcp.server.mcpserver import MCPServer

class _CapturedExit(BaseException):
    def __init__(self, code):
        self.code = code

events = []

def fake_os_exit(code):
    raise _CapturedExit(code)

def fake_run(self, *, transport='stdio', **kwargs):
    assert transport == 'stdio', transport
    for sig in (signal.SIGINT, signal.SIGTERM):
        handler = signal.getsignal(sig)
        assert callable(handler), f'{sig.name} handler not installed'
        try:
            handler(sig, None)
        except _CapturedExit as exc:
            events.append((sig.name, exc.code))
        else:
            raise AssertionError(f'{sig.name} handler did not call os._exit')

MCPServer.run = fake_run
os._exit = fake_os_exit
try:
    runpy.run_path('main.py', run_name='__main__')
except _CapturedExit as exc:
    events.append(('return', exc.code))
else:
    raise AssertionError('stdio return did not call os._exit')

print(events, flush=True)
"""
    env = dict(
        os.environ,
        WHATSAPP_MCP_TRANSPORT="stdio",
        WHATSAPP_STORE_DIR=str(tmp_path),
        WHATSAPP_DB_PATH=str(tmp_path / "messages.db"),
        WHATSMEOW_DB_PATH=str(tmp_path / "whatsapp.db"),
        WHATSAPP_PARENT_WATCHDOG_S="0",
        TRANSCRIBE_ON_INGEST="0",
    )
    result = subprocess.run(
        [sys.executable, "-c", script],
        cwd=SERVER_DIR,
        env=env,
        capture_output=True,
        text=True,
        timeout=30,
    )
    assert result.returncode == 0, result.stderr
    assert "[('SIGINT', 0), ('SIGTERM', 0), ('return', 0)]" in result.stdout


def test_stdio_eof_returns_response_and_exits_cleanly(tmp_path):
    env = dict(
        os.environ,
        WHATSAPP_MCP_TRANSPORT="stdio",
        WHATSAPP_STORE_DIR=str(tmp_path),
        WHATSAPP_DB_PATH=str(tmp_path / "messages.db"),
        WHATSMEOW_DB_PATH=str(tmp_path / "whatsapp.db"),
        TRANSCRIBE_ON_INGEST="0",
    )
    result = subprocess.run(
        [sys.executable, "main.py"],
        cwd=SERVER_DIR,
        env=env,
        input=json.dumps(INIT_REQUEST) + "\n",
        capture_output=True,
        text=True,
        timeout=30,
    )
    assert result.returncode == 0, result.stderr
    assert "Fatal Python error" not in result.stderr
    assert "Traceback" not in result.stderr
    reply = json.loads(result.stdout.splitlines()[0])
    assert "result" in reply and "protocolVersion" in reply["result"]


@POSIX
@pytest.mark.parametrize("signum", [signal.SIGTERM, signal.SIGINT])
def test_stdio_signal_with_open_stdin_exits_cleanly(tmp_path, signum):
    env = dict(
        os.environ,
        WHATSAPP_MCP_TRANSPORT="stdio",
        WHATSAPP_STORE_DIR=str(tmp_path),
        WHATSAPP_DB_PATH=str(tmp_path / "messages.db"),
        WHATSMEOW_DB_PATH=str(tmp_path / "whatsapp.db"),
        TRANSCRIBE_ON_INGEST="0",
    )
    proc = subprocess.Popen(
        [sys.executable, "main.py"],
        cwd=SERVER_DIR,
        env=env,
        stdin=subprocess.PIPE,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
    )
    exited_on_first = True
    try:
        assert proc.stdin is not None and proc.stdout is not None and proc.stderr is not None
        proc.stdin.write((json.dumps(INIT_REQUEST) + "\n").encode())
        proc.stdin.flush()
        line = proc.stdout.readline()
        assert line, proc.stderr.read().decode(errors="replace")
        reply = json.loads(line)
        assert "result" in reply

        proc.send_signal(signum)
        try:
            returncode = proc.wait(timeout=10)
        except subprocess.TimeoutExpired:
            exited_on_first = False
            proc.send_signal(signum)
            returncode = proc.wait(timeout=10)
        stderr = proc.stderr.read()
    finally:
        if proc.stdin is not None:
            proc.stdin.close()
        if proc.poll() is None:
            proc.kill()
            proc.wait()

    assert b"Fatal Python error" not in stderr
    assert b"Traceback" not in stderr
    assert returncode == 0, stderr.decode(errors="replace")
    assert exited_on_first, f"server did not exit on first signal {signum.name}"


@pytest.mark.parametrize("transport", ["http", "sse"])
def test_http_and_sse_do_not_install_os_exit_signal_handler(tmp_path, transport):
    script = """
import mcp_config, operator_admin, os, runpy, signal

operator_admin.install_admin = lambda *a, **kw: None
os._exit = lambda code: (_ for _ in ()).throw(AssertionError(f'os._exit({code}) called on network transport'))

def fake_run_http_listeners(*args, **kwargs):
    for sig in (signal.SIGINT, signal.SIGTERM):
        handler = signal.getsignal(sig)
        assert callable(handler), f'{sig.name} handler not installed'
        try:
            handler(sig, None)
        except SystemExit as exc:
            assert exc.code == 0, f'unexpected exit code {exc.code}'
        else:
            raise AssertionError(f'{sig.name} handler did not raise SystemExit(0)')
    print('GRACEFUL_HANDLERS_INSTALLED', flush=True)

mcp_config.run_http_listeners = fake_run_http_listeners
runpy.run_path('main.py', run_name='__main__')
"""
    env = dict(
        os.environ,
        WHATSAPP_MCP_TRANSPORT=transport,
        WHATSAPP_STORE_DIR=str(tmp_path),
        WHATSAPP_DB_PATH=str(tmp_path / "messages.db"),
        WHATSMEOW_DB_PATH=str(tmp_path / "whatsapp.db"),
        TRANSCRIBE_ON_INGEST="0",
    )
    result = subprocess.run(
        [sys.executable, "-c", script],
        cwd=SERVER_DIR,
        env=env,
        capture_output=True,
        text=True,
        timeout=30,
    )
    assert result.returncode == 0, result.stderr
    assert "GRACEFUL_HANDLERS_INSTALLED" in result.stdout


@POSIX
def test_http_sigterm_runs_graceful_shutdown_and_cleans_unix_socket(tmp_path, tmp_path_factory, paired_store):
    sock_path = tmp_path_factory.mktemp("mcp-sock") / "mcp.sock"
    token = "synthetic-shutdown-token-0123456789"
    with socket.socket() as reserve:
        reserve.bind(("127.0.0.1", 0))
        port = reserve.getsockname()[1]
    env = dict(
        os.environ,
        WHATSAPP_MCP_TRANSPORT="http",
        WHATSAPP_MCP_HOST="localhost",
        WHATSAPP_MCP_PORT=str(port),
        WHATSAPP_MCP_SOCKET=str(sock_path),
        WHATSAPP_MCP_ALLOWED_HOSTS="localhost",
        WHATSAPP_MCP_TOKEN=token,
        WHATSAPP_STORE_DIR=str(tmp_path / "store"),
        WHATSAPP_DB_PATH=str(paired_store.messages_db),
        WHATSMEOW_DB_PATH=str(paired_store.whatsmeow_db),
        TRANSCRIBE_ON_INGEST="0",
    )
    proc = subprocess.Popen(
        [sys.executable, "main.py"],
        cwd=SERVER_DIR,
        env=env,
        stdout=subprocess.DEVNULL,
        stderr=subprocess.PIPE,
    )
    try:
        headers = {
            "Authorization": f"Bearer {token}",
            "Accept": "application/json, text/event-stream",
        }
        deadline = time.monotonic() + 15
        with httpx.Client(
            transport=httpx.HTTPTransport(uds=str(sock_path)), base_url="http://localhost", timeout=5
        ) as client:
            while time.monotonic() < deadline:
                if proc.poll() is not None:
                    assert proc.stderr is not None
                    pytest.fail(proc.stderr.read().decode(errors="replace"))
                if sock_path.exists():
                    try:
                        response = client.post("/mcp", json=INIT_REQUEST, headers=headers)
                        assert response.status_code == 200, response.text
                        break
                    except httpx.ConnectError:
                        pass
                time.sleep(0.05)
            else:
                pytest.fail("HTTP server did not become ready within startup budget")

        proc.send_signal(signal.SIGTERM)
        _, stderr = proc.communicate(timeout=15)
    finally:
        if proc.poll() is None:
            proc.kill()
            proc.wait()

    text = stderr.decode(errors="replace")
    assert proc.returncode == 0, text
    assert "Application shutdown complete" in text
    assert "Fatal Python error" not in text
    assert "Traceback" not in text
    assert not sock_path.exists(), "graceful shutdown should remove owned Unix socket"
