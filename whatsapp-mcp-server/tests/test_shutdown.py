"""Stdio shutdown exits via os._exit(0); HTTP/SSE preserve uvicorn shutdown."""

import asyncio
import ctypes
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
LINUX = pytest.mark.skipif(not sys.platform.startswith("linux"), reason="Linux /proc and tgkill")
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


def test_run_stdio_handles_missing_loop_add_signal_handler(monkeypatch):
    called = []

    async def fake_run_stdio_async() -> None:
        called.append("served")

    def unsupported(self, *args, **kwargs):
        raise NotImplementedError

    monkeypatch.setattr(asyncio.AbstractEventLoop, "add_signal_handler", unsupported)
    monkeypatch.setattr(mcp_main.mcp, "run_stdio_async", fake_run_stdio_async)

    mcp_main._run_stdio()

    assert called == ["served"]


def test_stdio_entrypoint_installs_os_exit_handlers_and_wakeup_fd(tmp_path):
    script = """
import anyio, asyncio, os, runpy, signal, sys
from mcp.server.mcpserver import MCPServer

class _CapturedExit(BaseException):
    def __init__(self, code):
        self.code = code

events = []
real_anyio_run = anyio.run

def fake_os_exit(code):
    raise _CapturedExit(code)

def wrapped_anyio_run(func, *args, **kwargs):
    for sig in (signal.SIGINT, signal.SIGTERM):
        handler = signal.getsignal(sig)
        assert callable(handler), f'{sig.name} pre-loop handler not installed'
        try:
            handler(sig, None)
        except _CapturedExit as exc:
            events.append(('pre_loop', sig.name, exc.code))
        else:
            raise AssertionError(f'{sig.name} pre-loop handler did not call os._exit')
    return real_anyio_run(func, *args, **kwargs)

async def fake_run_stdio_async(self):
    if sys.platform != 'win32':
        wakeup_fd = signal.set_wakeup_fd(-1)
        signal.set_wakeup_fd(wakeup_fd)
        assert wakeup_fd >= 0, f'expected active wakeup fd, got {wakeup_fd}'
        events.append(('wakeup_fd', True))
    loop = asyncio.get_running_loop()
    assert loop.is_running()
    events.append(('served', True))

anyio.run = wrapped_anyio_run
MCPServer.run_stdio_async = fake_run_stdio_async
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
    assert "('pre_loop', 'SIGINT', 0)" in result.stdout
    assert "('pre_loop', 'SIGTERM', 0)" in result.stdout
    if sys.platform != "win32":
        assert "('wakeup_fd', True)" in result.stdout
    assert "('served', True)" in result.stdout
    assert "('return', 0)" in result.stdout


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


@LINUX
@pytest.mark.parametrize("signum", [signal.SIGTERM, signal.SIGINT])
def test_stdio_worker_thread_signal_wakes_event_loop(tmp_path, signum):
    """Delivering SIGTERM/SIGINT directly to a worker thread must wake epoll_wait."""
    libc = ctypes.CDLL(None, use_errno=True)
    tgkill = getattr(libc, "tgkill", None)
    if tgkill is None:
        pytest.skip("libc does not expose tgkill")
    tgkill.argtypes = [ctypes.c_int, ctypes.c_int, ctypes.c_int]
    tgkill.restype = ctypes.c_int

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
    try:
        assert proc.stdin is not None and proc.stdout is not None and proc.stderr is not None
        proc.stdin.write((json.dumps(INIT_REQUEST) + "\n").encode())
        proc.stdin.flush()
        line = proc.stdout.readline()
        assert line, proc.stderr.read().decode(errors="replace")
        assert "result" in json.loads(line)

        task_dir = Path(f"/proc/{proc.pid}/task")
        deadline = time.monotonic() + 5
        worker_tids: list[int] = []
        while time.monotonic() < deadline and not worker_tids:
            worker_tids = [int(entry.name) for entry in task_dir.iterdir() if int(entry.name) != proc.pid]
            if not worker_tids:
                time.sleep(0.02)
        assert worker_tids, "expected at least one worker thread (watchdog / AnyIO reader)"

        if tgkill(proc.pid, worker_tids[0], int(signum)) != 0:
            err = ctypes.get_errno()
            pytest.fail(f"tgkill({proc.pid}, {worker_tids[0]}, {signum.name}) failed with errno {err}")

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


@pytest.mark.parametrize("transport", ["http", "sse"])
def test_http_and_sse_install_graceful_handlers_before_admin_and_listeners(tmp_path, transport):
    script = """
import mcp_config, operator_admin, os, runpy, signal

os._exit = lambda code: (_ for _ in ()).throw(AssertionError(f'os._exit({code}) called on network transport'))

def assert_graceful(stage):
    for sig in (signal.SIGINT, signal.SIGTERM):
        handler = signal.getsignal(sig)
        assert callable(handler), f'{sig.name} handler not installed at {stage}'
        try:
            handler(sig, None)
        except SystemExit as exc:
            assert exc.code == 0, f'unexpected exit code {exc.code} at {stage}'
        else:
            raise AssertionError(f'{sig.name} handler did not raise SystemExit(0) at {stage}')
    print(f'GRACEFUL:{stage}', flush=True)

operator_admin.install_admin = lambda *a, **kw: assert_graceful('install_admin')
mcp_config.run_http_listeners = lambda *a, **kw: assert_graceful('run_http_listeners')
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
    assert "GRACEFUL:install_admin" in result.stdout
    assert "GRACEFUL:run_http_listeners" in result.stdout


@POSIX
@pytest.mark.parametrize("transport", ["http", "sse"])
@pytest.mark.parametrize("signum", [signal.SIGTERM, signal.SIGINT])
def test_http_and_sse_early_startup_signal_during_admin_exits_cleanly(tmp_path, transport, signum):
    script = """
import operator_admin, runpy, time

def slow_install_admin(*args, **kwargs):
    print('IN_INSTALL_ADMIN', flush=True)
    time.sleep(30)

operator_admin.install_admin = slow_install_admin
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
    proc = subprocess.Popen(
        [sys.executable, "-c", script],
        cwd=SERVER_DIR,
        env=env,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        text=True,
    )
    try:
        assert proc.stdout is not None and proc.stderr is not None
        ready = proc.stdout.readline().strip()
        assert ready == "IN_INSTALL_ADMIN", proc.stderr.read()
        proc.send_signal(signum)
        _, stderr = proc.communicate(timeout=10)
    finally:
        if proc.poll() is None:
            proc.kill()
            proc.wait()

    assert proc.returncode == 0, stderr
    assert "KeyboardInterrupt" not in stderr
    assert "Traceback" not in stderr
    assert "Fatal Python error" not in stderr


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
