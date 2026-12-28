"""A minimal daemon.sock stand-in for the script-core launch test doubles.

The real launcher always asks the single daemon for an adapter lease. Script
test doubles used to be detected by `isScriptFile` and run as private adapters;
now they route the `daemon` subcommand here instead, and this server hands out
leases by starting the sibling fake core as an adapter. It speaks just enough
of the daemon HTTP protocol for launch tests: /health, /lease (streamed until
the client goes away), /sessions, /evict and /drain.
"""

import hashlib
import http.server
import json
import os
from pathlib import Path
import select
import signal
import socket
import socketserver
import subprocess
import sys
import tempfile
import threading
import time


def socket_paths(state_dir: str) -> list[str]:
    """Every socket path the Go client might compute for state_dir.

    daemonSocketPath resolves symlinks when the state dir exists and falls
    back to an absolute path when it does not; the launcher calls it before
    creating the dir. The fake binds both spellings so either wins.
    """
    paths = []
    for base in (os.path.abspath(state_dir), os.path.realpath(state_dir)):
        direct = os.path.join(base, 'run', 'daemon.sock')
        if len(direct.encode()) <= 95:
            paths.append(direct)
            continue
        tag = hashlib.sha256(base.encode()).hexdigest()[:16]
        in_tmp = os.path.join(tempfile.gettempdir(), f'ccmd-{tag}.sock')
        if len(in_tmp.encode()) <= 95:
            paths.append(in_tmp)
        else:
            paths.append(f'/tmp/ccmd-{tag}.sock')
    return list(dict.fromkeys(paths))


class Daemon:
    def __init__(self, state_dir: str, adapter: str):
        self.state_dir = state_dir
        self.adapter = adapter
        self.socks = socket_paths(state_dir)
        self.lock = threading.Lock()
        self.sessions = {}
        self.leases = 0
        self.draining = False
        self.log_path = os.path.join(state_dir, 'run', 'daemon.log')

    def log(self, text: str) -> None:
        try:
            with open(self.log_path, 'a') as fh:
                fh.write(text)
        except OSError:
            pass

    def lease(self, req: dict, conn: socket.socket):
        profile = req.get('profile', '')
        model = req.get('model', '')
        launcher_pid = int(req.get('launcher_pid') or 0)
        role = req.get('role') or 'subagent'
        argv = [self.adapter, 'adapter', profile, '--auto']
        if model:
            argv += ['--model', model]
        if launcher_pid > 0:
            argv += ['--parent-pid', str(launcher_pid)]
        logf = open(self.log_path, 'ab')
        try:
            proc = subprocess.Popen(argv, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE,
                                    stderr=logf, text=True)
        except OSError as exc:
            logf.close()
            return {'ok': False, 'error': f"'{profile}': adapter could not start: {exc}"}, None, None
        line = ''
        deadline = time.monotonic() + 600
        while time.monotonic() < deadline:
            ready, _, _ = select.select([proc.stdout], [], [], 0.05)
            if ready:
                line = proc.stdout.readline().rstrip('\n')
                break
            if proc.poll() is not None:
                line = proc.stdout.readline().rstrip('\n')
                break
        if not line:
            if proc.poll() is None:
                proc.terminate()
                try:
                    proc.wait(timeout=2)
                except subprocess.TimeoutExpired:
                    proc.kill()
            logf.close()
            return {'ok': False, 'error': f"'{profile}': adapter exited before readiness; session not started."}, None, None
        if line.startswith('EXIT='):
            proc.terminate()
            try:
                proc.wait(timeout=2)
            except subprocess.TimeoutExpired:
                proc.kill()
            logf.close()
            return {'ok': False, 'refused': True, 'error': line[len('EXIT='):]}, None, None
        if line.startswith('PORT='):
            port = line[len('PORT='):].strip()
            if not port.isdigit() or not (1 <= int(port) <= 65535):
                proc.terminate()
                logf.close()
                return {'ok': False, 'error': f"'{profile}': adapter did not report a usable port."}, None, None
            with self.lock:
                self.leases += 1
                if role == 'session' and launcher_pid > 0:
                    self.sessions[str(launcher_pid)] = profile
            return {'ok': True, 'pid': proc.pid, 'port': port}, proc, logf
        if line == 'NATIVE=1':
            with self.lock:
                self.leases += 1
                if role == 'session' and launcher_pid > 0:
                    self.sessions[str(launcher_pid)] = profile
            return {'ok': True, 'pid': proc.pid}, proc, logf
        proc.terminate()
        logf.close()
        return {'ok': False, 'error': f"'{profile}': adapter exited before readiness; session not started."}, None, None

    def hold(self, conn: socket.socket, proc: subprocess.Popen, logf, launcher_pid: int):
        try:
            while True:
                if proc.poll() is not None:
                    break
                readable, _, _ = select.select([conn], [], [], 0.1)
                if readable:
                    try:
                        data = conn.recv(1, socket.MSG_PEEK)
                    except OSError:
                        data = b''
                    if not data:
                        break
        finally:
            try:
                if proc.poll() is None:
                    proc.terminate()
                    try:
                        proc.wait(timeout=2)
                    except subprocess.TimeoutExpired:
                        proc.kill()
                        proc.wait(timeout=2)
            finally:
                logf.close()
                with self.lock:
                    self.leases = max(0, self.leases - 1)
                    if launcher_pid > 0:
                        self.sessions.pop(str(launcher_pid), None)


class Handler(http.server.BaseHTTPRequestHandler):
    protocol_version = 'HTTP/1.1'
    daemon: Daemon = None

    def log_message(self, fmt, *args):
        pass

    def _json(self, doc: dict) -> None:
        body = (json.dumps(doc) + '\n').encode()
        self.send_response(200)
        self.send_header('Content-Type', 'application/json')
        self.send_header('Content-Length', str(len(body)))
        self.end_headers()
        self.wfile.write(body)
        self.wfile.flush()

    def do_GET(self):
        if self.path == '/health':
            self._json({'pid': os.getpid(), 'binary': '', 'version': '',
                        'supervised': True, 'draining': False,
                        'leases': self.daemon.leases, 'profiles': []})
            return
        if self.path == '/sessions':
            with self.daemon.lock:
                sessions = dict(self.daemon.sessions)
            self._json({'sessions': sessions})
            return
        self.send_error(404)

    def do_POST(self):
        length = int(self.headers.get('Content-Length') or 0)
        raw = self.rfile.read(length) if length else b''
        if self.path == '/drain':
            with self.daemon.lock:
                self.daemon.draining = True
            self._json({'ok': True})
            self.close_connection = True
            return
        if self.path == '/evict':
            self._json({'ok': True})
            return
        if self.path != '/lease':
            self.send_error(404)
            return
        try:
            req = json.loads(raw or b'{}')
        except json.JSONDecodeError:
            self.send_error(400)
            return
        launcher_pid = int(req.get('launcher_pid') or 0)
        resp, proc, logf = self.daemon.lease(req, self.connection)
        body = (json.dumps(resp) + '\n').encode()
        self.send_response(200)
        self.send_header('Content-Type', 'application/x-ndjson')
        self.end_headers()
        try:
            self.wfile.write(body)
            self.wfile.flush()
        except OSError:
            pass
        if proc is not None:
            self.daemon.hold(self.connection, proc, logf, launcher_pid)
        self.close_connection = True


class Server(socketserver.ThreadingMixIn, socketserver.UnixStreamServer):
    daemon_threads = True
    allow_reuse_address = True


def main(argv):
    args = argv[1:]
    if args and args[0] == 'daemon':
        args = args[1:]
    state_dir = ''
    i = 0
    while i < len(args):
        arg = args[i]
        if arg == '--state-dir' and i + 1 < len(args):
            state_dir = args[i + 1]
            i += 2
            continue
        if arg.startswith('--state-dir='):
            state_dir = arg.split('=', 1)[1]
        i += 1
    if not state_dir:
        print('fake_daemon: --state-dir is required', file=sys.stderr)
        return 2
    adapter = os.environ.get('CCMORPH_FAKE_ADAPTER') or os.path.join(
        os.path.dirname(os.path.realpath(__file__)), 'ccmorph-core')
    daemon = Daemon(state_dir, adapter)
    os.makedirs(os.path.join(state_dir, 'run'), exist_ok=True)
    handler = type('BoundHandler', (Handler,), {'daemon': daemon})
    servers = []
    for sock in daemon.socks:
        try:
            os.unlink(sock)
        except FileNotFoundError:
            pass
        server = Server(sock, handler)
        try:
            os.chmod(sock, 0o600)
        except OSError:
            pass
        servers.append((server, sock))

    def stop(_signum, _frame):
        raise SystemExit(0)

    signal.signal(signal.SIGTERM, stop)
    signal.signal(signal.SIGINT, stop)
    threads = []
    for server, _ in servers:
        t = threading.Thread(target=server.serve_forever, kwargs={'poll_interval': 0.1}, daemon=True)
        t.start()
        threads.append(t)
    try:
        # Tests remove their scratch state dir on teardown; a daemon left
        # behind by a detached launch then exits instead of outliving the test.
        idle_since = None
        while os.path.isdir(state_dir):
            with daemon.lock:
                leases, draining = daemon.leases, daemon.draining
            if leases > 0:
                idle_since = None
            elif draining:
                break
            elif idle_since is None:
                idle_since = time.monotonic()
            elif time.monotonic() - idle_since >= 5:
                break
            time.sleep(0.2)
    except (KeyboardInterrupt, SystemExit):
        pass
    finally:
        for server, sock in servers:
            server.shutdown()
            server.server_close()
            try:
                os.unlink(sock)
            except FileNotFoundError:
                pass
    return 0


if __name__ == '__main__':
    raise SystemExit(main(sys.argv))
