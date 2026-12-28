"""One loopback HTTP/TLS stub for the tests: an origin server and a forward
proxy in one, driven by a small JSON rule file so a zsh fixture and an
in-process pytest fixture can both program it.

The native Go client speaks real HTTP and HTTPS (util/nativehttp.go), so a
test's endpoint must be a real server: this one accepts CONNECT, terminates TLS
with a certificate its own CA signed, records every request, and answers from
the rules. Standard library only: cli_picker_test.py imports it under
`python3 -S`.

CLI:
  python3 tests/httpstub.py serve --portfile P --rules R --log L [--pidfile F]
      [--tls [--tls-dir D]] [--port N] [--host 127.0.0.1]
  python3 tests/httpstub.py tls --dir D   # writes ca.pem, leaf.pem, leaf.key

Rules file (JSON, re-read on every request):
  {
    "default": {"status": 200, "body": "{\"data\":[]}", "content_type": "application/json"},
    "hosts": {"gw.invalid": {"status": 401, "body": "{}"}},
    "paths": [{"host": "gw.invalid", "prefix": "/v1/models", "status": 404}],
    "connect_status": 403,           # answer every CONNECT with this status
    "delay": 0.0,                    # seconds before answering
    "hang": false,                   # accept and never answer
    "truncate": false,               # declare a longer body than sent
    "close": false,                  # close the connection without an answer
    "header_order": [...]            # unused; headers are recorded as received
  }
Each reply may override any of status/body/content_type/headers/delay/hang/
truncate/close. `paths` rules are checked in order after `hosts`; a host entry
may itself carry `"paths": [...]`. Every request is appended to the log as one
JSON line: {"method","url","host","path","headers":[[name,value],...],"body"}.
"""
import argparse
import json
import os
import socket
import ssl
import subprocess
import sys
import tempfile
import threading
import time

HERE = os.path.dirname(os.path.abspath(__file__))

# Every fake host the suites reach, plus loopback. A wildcard covers exactly
# one label, so the two- and three-label names are spelled out as wildcards of
# their own.
_SANS = [
    "DNS:api.anthropic.com",
    "DNS:api.deepseek.com",
    "DNS:models.dev",
    "DNS:localhost",
    "DNS:*.invalid",
    "DNS:*.test",
    "DNS:*.example",
    "DNS:*.example.invalid",
    "DNS:*.example.test",
    "DNS:*.example.com",
    "DNS:*.example.internal",
    "DNS:*.internal",
    "DNS:*.anthropic.com",
    "DNS:*.dev",
    "IP:127.0.0.1",
    "IP:::1",
]

# One certificate per process is enough: every test in a worker shares the CA
# and the leaf, so generating them costs one openssl call per worker, not one
# per test.
_TLS_LOCK = threading.Lock()
_TLS_CACHE = {}


def make_tls(directory, sans=None):
    """Write ca.pem, leaf.pem, leaf.key into directory (reusing what is there).

    Returns (ca_path, cert_path, key_path)."""
    directory = str(directory)
    ca, cert, key = (os.path.join(directory, n) for n in ("ca.pem", "leaf.pem", "leaf.key"))
    if os.path.exists(ca) and os.path.exists(cert) and os.path.exists(key) and sans is None:
        return ca, cert, key
    os.makedirs(directory, exist_ok=True)
    ca_key = os.path.join(directory, "ca.key")
    csr = os.path.join(directory, "leaf.csr")
    ext = os.path.join(directory, "leaf.ext")
    openssl = "/usr/bin/openssl" if os.path.exists("/usr/bin/openssl") else "openssl"
    if not os.path.exists(ca):
        subprocess.run([openssl, "req", "-x509", "-newkey", "rsa:2048", "-nodes",
                        "-keyout", ca_key, "-out", ca, "-days", "2",
                        "-subj", "/CN=ccmorph test CA",
                        "-addext", "basicConstraints=critical,CA:TRUE",
                        "-addext", "keyUsage=critical,keyCertSign,cRLSign"],
                       check=True, capture_output=True)
    names = sans if sans is not None else _SANS
    with open(ext, "w") as handle:
        handle.write("subjectAltName=" + ",".join(names) + "\n"
                     "basicConstraints=CA:FALSE\n"
                     "keyUsage=digitalSignature,keyEncipherment\n"
                     "extendedKeyUsage=serverAuth\n")
    subprocess.run([openssl, "req", "-newkey", "rsa:2048", "-nodes",
                    "-keyout", key, "-out", csr, "-subj", "/CN=ccmorph test"],
                   check=True, capture_output=True)
    subprocess.run([openssl, "x509", "-req", "-in", csr, "-CA", ca, "-CAkey", ca_key,
                    "-CAcreateserial", "-out", cert, "-days", "2", "-extfile", ext],
                   check=True, capture_output=True)
    return ca, cert, key


def shared_tls():
    """(ca_path, cert_path, key_path) for this process, generated once."""
    with _TLS_LOCK:
        if "tls" not in _TLS_CACHE:
            directory = tempfile.mkdtemp(prefix="ccmorph-httpstub-tls-")
            _TLS_CACHE["dir"] = directory
            _TLS_CACHE["tls"] = make_tls(directory)
        return _TLS_CACHE["tls"]


def default_rules():
    return {"default": {"status": 200, "body": '{"data":[]}',
                        "content_type": "application/json"}}


def _load_rules(path):
    try:
        with open(path) as handle:
            return json.load(handle)
    except (OSError, ValueError):
        return default_rules()


def _matches(rule, headers, body):
    """A rule's optional `match`: every listed header must contain its text and
    every listed body text must appear, so one stub can answer a refused key
    differently from an accepted one."""
    match = rule.get("match")
    if not match:
        return True
    lowered = {name.lower(): value for name, value in headers}
    for name, want in (match.get("headers") or {}).items():
        if want not in lowered.get(name.lower(), ""):
            return False
    for want in match.get("body_contains") or []:
        if want not in body.decode("utf-8", "replace"):
            return False
    return True


def _pick_rule(rules, host, path, headers, body):
    host = host.split(":")[0].lower()

    def candidates(entries):
        for entry in entries:
            if entry.get("host") is not None and entry.get("host", "").lower() != host:
                continue
            if entry.get("prefix") is not None and not path.startswith(entry["prefix"]):
                continue
            if _matches(entry, headers, body):
                yield entry

    for entry in candidates(rules.get("paths", []) or []):
        return entry
    hosts = rules.get("hosts", {}) or {}
    for key, entry in hosts.items():
        if key.lower() == host:
            if "paths" in entry:
                for sub in candidates([dict(s, host=host) for s in entry["paths"]]):
                    return sub
                if "default" in entry:
                    return entry["default"]
            if _matches(entry, headers, body):
                return entry
    for entry in candidates([dict(rules.get("default", {}), host=None)]):
        return entry
    return default_rules()["default"]


def _reply_for(rules, host, path, headers=(), body=b""):
    """Merge rule layers: top-level flags apply unless the matched rule sets them."""
    base = {k: rules[k] for k in ("delay", "hang", "truncate", "close", "headers") if k in rules}
    rule = dict(base)
    rule.update(_pick_rule(rules, host, path, list(headers), body))
    if "status" not in rule:
        rule["status"] = 200
    if "body" not in rule:
        rule["body"] = ""
    if "content_type" not in rule:
        rule["content_type"] = "application/json"
    return rule


def _read_request(conn, initial=b""):
    """Read one HTTP/1.x request from conn; returns (method, target, version,
    headers list of (name, value), body bytes) or None at a clean EOF."""
    buf = bytearray(initial)
    while b"\r\n\r\n" not in buf:
        if len(buf) >= 3 and buf[0] == 0x16 and buf[1] == 0x03:
            # A TLS ClientHello on a plain listener: answer as a plain HTTP
            # server does, so the client's handshake fails at once ("first
            # record does not look like a TLS handshake") instead of waiting
            # out its deadline.
            try:
                conn.sendall(b"HTTP/1.1 400 Bad Request\r\ncontent-length: 0\r\nconnection: close\r\n\r\n")
            except OSError:
                pass
            return None
        try:
            chunk = conn.recv(65536)
        except (OSError, ssl.SSLError):
            return None
        if not chunk:
            return None
        buf.extend(chunk)
        if len(buf) > 1024 * 1024:
            return None
    head, _, rest = bytes(buf).partition(b"\r\n\r\n")
    lines = head.split(b"\r\n")
    try:
        parts = lines[0].decode("latin-1").split(" ")
        method, target = parts[0], parts[1]
        version = parts[2] if len(parts) > 2 else "HTTP/1.1"
    except IndexError:
        return None
    headers = []
    for line in lines[1:]:
        name, sep, value = line.decode("latin-1").partition(":")
        if sep:
            headers.append((name, value.strip()))
    length = 0
    for name, value in headers:
        if name.lower() == "content-length":
            try:
                length = int(value)
            except ValueError:
                length = 0
    body = bytearray(rest)
    while len(body) < length:
        try:
            chunk = conn.recv(65536)
        except (OSError, ssl.SSLError):
            break
        if not chunk:
            break
        body.extend(chunk)
    return method, target, version, headers, bytes(body[:length])


def _split_host(target, default_host):
    if target.startswith(("http://", "https://")):
        rest = target.split("://", 1)[1]
        authority = rest.split("/", 1)[0]
        path = "/" + rest.split("/", 1)[1] if "/" in rest else "/"
        return authority, path, target
    return default_host, target, "http://" + default_host + target


def _send_reply(conn, rule, log_body=None):
    if rule.get("hang"):
        # Hold the socket open until the client gives up; a daemon thread
        # reaps it when the process exits.
        while True:
            time.sleep(3600)
    wait_file = rule.get("wait_file")
    if wait_file:
        deadline = time.monotonic() + 60.0
        while not os.path.exists(wait_file) and time.monotonic() < deadline:
            time.sleep(0.02)
    delay = float(rule.get("delay", 0) or 0)
    if delay > 0:
        time.sleep(delay)
    if rule.get("close"):
        try:
            conn.shutdown(socket.SHUT_RDWR)
        except OSError:
            pass
        conn.close()
        return
    body = rule.get("body", "")
    if not isinstance(body, str):
        body = json.dumps(body)
    payload = body.encode("utf-8")
    status = int(rule.get("status", 200))
    reason = {200: "OK", 201: "Created", 204: "No Content", 301: "Moved Permanently",
              302: "Found", 400: "Bad Request", 401: "Unauthorized", 403: "Forbidden",
              404: "Not Found", 405: "Method Not Allowed", 429: "Too Many Requests",
              500: "Internal Server Error", 502: "Bad Gateway", 503: "Service Unavailable"}.get(status, "Status")
    declared = len(payload)
    if rule.get("truncate"):
        declared = len(payload) + 42
    lines = [f"HTTP/1.1 {status} {reason}"]
    if rule.get("content_type"):
        lines.append("content-type: " + str(rule["content_type"]))
    lines.append(f"content-length: {declared}")
    for name, value in (rule.get("headers") or {}).items():
        lines.append(f"{name}: {value}")
    lines.append("connection: close")
    head = ("\r\n".join(lines) + "\r\n\r\n").encode("latin-1")
    try:
        conn.sendall(head + (payload if status != 204 else b""))
    except OSError:
        pass
    try:
        conn.shutdown(socket.SHUT_WR)
    except OSError:
        pass
    conn.close()


class _Server:
    def __init__(self, rules_path, log_path, host="127.0.0.1", port=0, tls=None, pidfile=None):
        self.rules_path = rules_path
        self.log_path = log_path
        self.tls = tls
        self._log_lock = threading.Lock()
        self.sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        self.sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        self.sock.bind((host, port))
        self.sock.listen(128)
        self.host = host
        self.port = self.sock.getsockname()[1]
        self.proxy_url = f"http://{host}:{self.port}"
        self.ssl_ctx = None
        if tls:
            ca, cert, key = tls
            self.ssl_ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
            self.ssl_ctx.load_cert_chain(cert, key)
        self.running = True
        if pidfile:
            with open(pidfile, "w") as handle:
                handle.write(str(os.getpid()))

    def log(self, entry):
        with self._log_lock:
            with open(self.log_path, "a") as handle:
                handle.write(json.dumps(entry) + "\n")
            text_path = self.log_path + ".txt"
            with open(text_path, "a") as handle:
                handle.write(entry["method"] + " " + entry["url"] + "\n")
                for name, value in entry["headers"]:
                    handle.write(f"{name}: {value}\n")
                handle.write("\n")

    def serve_forever(self):
        while self.running:
            try:
                conn, _ = self.sock.accept()
            except OSError:
                break
            threading.Thread(target=self._handle, args=(conn,), daemon=True).start()

    def _handle(self, conn):
        try:
            conn.settimeout(120)
            req = _read_request(conn)
            if req is None:
                conn.close()
                return
            method, target, version, headers, body = req
            if method == "CONNECT":
                rules = _load_rules(self.rules_path)
                status = int(rules.get("connect_status", 200) or 200)
                if status != 200:
                    shown = target[:-4] if target.endswith(":443") else target
                    self.log({"method": "CONNECT", "url": "https://" + shown, "host": target,
                              "path": "", "headers": [], "proxy": self.proxy_url,
                              "body": ""})
                    conn.sendall(f"HTTP/1.1 {status} Refused\r\ncontent-length: 0\r\nconnection: close\r\n\r\n".encode())
                    conn.close()
                    return
                conn.sendall(b"HTTP/1.1 200 Connection Established\r\n\r\n")
                scheme = "http"
                if self.ssl_ctx is not None:
                    try:
                        first = conn.recv(1, socket.MSG_PEEK)
                    except OSError:
                        conn.close()
                        return
                    if first == b"\x16":
                        try:
                            tls_conn = self.ssl_ctx.wrap_socket(conn, server_side=True)
                        except (ssl.SSLError, OSError):
                            try:
                                conn.close()
                            except OSError:
                                pass
                            return
                        conn = tls_conn
                        scheme = "https"
                inner = _read_request(conn)
                if inner is None:
                    conn.close()
                    return
                method, target, version, headers, body = inner
                authority = req[1]
                path = target
                if scheme == "https" and authority.endswith(":443"):
                    shown = authority[:-4]
                elif scheme == "http" and authority.endswith(":80"):
                    shown = authority[:-3]
                else:
                    shown = authority
                url = scheme + "://" + shown + path
                self._answer(conn, method, authority, path, url, headers, body, via_proxy=True)
                return
            via_proxy = target.startswith(("http://", "https://"))
            host, path, url = _split_host(target, "localhost")
            if url.startswith("http://") and url.split("/", 3)[2].endswith(":80"):
                url = url.replace(":80/", "/", 1)
            self._answer(conn, method, host, path, url, headers, body, via_proxy=via_proxy)
        except Exception:
            try:
                conn.close()
            except OSError:
                pass

    def _answer(self, conn, method, host, path, url, headers, body, via_proxy=False):
        rules = _load_rules(self.rules_path)
        rule = _reply_for(rules, host, path, headers, body)
        self.log({"method": method, "url": url, "host": host, "path": path,
                  "headers": [[n, v] for n, v in headers],
                  "proxy": self.proxy_url if via_proxy else "<unset>",
                  "body": body.decode("utf-8", "replace")})
        _send_reply(conn, rule)


class StubServer:
    """In-process stub: an origin server for loopback URLs and a forward proxy
    for named hosts (HTTPS through CONNECT with TLS the stub terminates)."""

    def __init__(self, rules=None, tls=True, log_file=None, sans=None, connect_refused=False,
                 port=0, host="127.0.0.1"):
        self._dir = tempfile.mkdtemp(prefix="ccmorph-httpstub-")
        self.rules_path = os.path.join(self._dir, "rules.json")
        self.log_path = log_file or os.path.join(self._dir, "requests.jsonl")
        self._rules_lock = threading.Lock()
        self._rules = rules or default_rules()
        if connect_refused:
            self._rules = dict(self._rules, connect_status=502)
        self._write_rules(self._rules)
        if tls and sans is not None:
            tls_dir = os.path.join(self._dir, "tls")
            self.tls = make_tls(tls_dir, sans)
        else:
            self.tls = shared_tls() if tls else None
        self._server = _Server(self.rules_path, self.log_path, host=host, port=port, tls=self.tls)
        self._thread = threading.Thread(target=self._server.serve_forever, daemon=True)
        self._thread.start()

    @property
    def port(self):
        return self._server.port

    @property
    def url(self):
        return f"http://127.0.0.1:{self.port}"

    @property
    def proxy_url(self):
        return self.url

    @property
    def ca_file(self):
        return self.tls[0] if self.tls else None

    def _write_rules(self, rules):
        tmp = self.rules_path + ".tmp"
        with open(tmp, "w") as handle:
            json.dump(rules, handle)
        os.replace(tmp, self.rules_path)

    def set_rules(self, rules):
        with self._rules_lock:
            self._write_rules(rules)
        self._rules = rules

    def configure(self, **kwargs):
        rules = dict(self._rules)
        rules.update(kwargs)
        self.set_rules(rules)

    def reply(self, status=200, body='{"data":[]}', host=None, path_prefix=None, **extra):
        """Set the reply for one host (or the default when host is None)."""
        rule = {"status": status, "body": body}
        rule.update(extra)
        rules = json.loads(json.dumps(self._rules))
        if host is None:
            if path_prefix is None:
                rules["default"] = rule
            else:
                rules.setdefault("paths", []).append({"prefix": path_prefix, **rule})
        else:
            rules.setdefault("hosts", {})[host] = rule
        self.set_rules(rules)

    def add_rule(self, host=None, path_prefix=None, **rule):
        """Append a path rule (checked before host entries)."""
        rules = json.loads(json.dumps(self._rules))
        entry = dict(rule)
        if host is not None:
            entry["host"] = host
        if path_prefix is not None:
            entry["prefix"] = path_prefix
        rules.setdefault("paths", []).insert(0, entry)
        self.set_rules(rules)

    def reset_rules(self, rules=None):
        self.set_rules(rules or default_rules())

    def requests(self):
        try:
            with open(self.log_path) as handle:
                return [json.loads(line) for line in handle if line.strip()]
        except OSError:
            return []

    def clear(self):
        with self._rules_lock:
            try:
                open(self.log_path, "w").close()
            except OSError:
                pass

    def log_text(self):
        """The recorded requests as curl-style lines: the URL, then `name: value`."""
        out = []
        for req in self.requests():
            out.append(req["url"])
            for name, value in req["headers"]:
                out.append(f"{name}: {value}")
        return "\n".join(out) + ("\n" if out else "")

    def env(self, base=None):
        """The environment that routes a child's HTTPS/HTTP through the stub."""
        env = dict(os.environ if base is None else base)
        for name in ("NO_PROXY", "no_proxy", "ALL_PROXY", "all_proxy"):
            env.pop(name, None)
        env["HTTPS_PROXY"] = env["https_proxy"] = self.proxy_url
        env["HTTP_PROXY"] = env["http_proxy"] = self.proxy_url
        if self.ca_file:
            env["SSL_CERT_FILE"] = self.ca_file
            env["NODE_EXTRA_CA_CERTS"] = self.ca_file
        return env

    def apply(self, env):
        """Route env's HTTPS/HTTP through this stub (and trust its CA)."""
        for name in ("NO_PROXY", "no_proxy", "ALL_PROXY", "all_proxy"):
            env.pop(name, None)
        env["HTTPS_PROXY"] = env["https_proxy"] = self.proxy_url
        env["HTTP_PROXY"] = env["http_proxy"] = self.proxy_url
        if self.ca_file:
            env["SSL_CERT_FILE"] = self.ca_file
            env["NODE_EXTRA_CA_CERTS"] = self.ca_file
        return env

    def stop(self):
        self._server.running = False
        try:
            self._server.sock.close()
        except OSError:
            pass


def serve_cli(argv):
    parser = argparse.ArgumentParser()
    sub = parser.add_subparsers(dest="cmd", required=True)
    serve = sub.add_parser("serve")
    serve.add_argument("--rules", required=True)
    serve.add_argument("--log", required=True)
    serve.add_argument("--port", type=int, default=0)
    serve.add_argument("--host", default="127.0.0.1")
    serve.add_argument("--pidfile")
    serve.add_argument("--portfile")
    serve.add_argument("--tls", action="store_true", help="terminate CONNECT with TLS")
    serve.add_argument("--tls-dir")
    tls = sub.add_parser("tls")
    tls.add_argument("--dir", required=True)
    edit = sub.add_parser("edit")
    edit.add_argument("--rules", required=True)
    edit.add_argument("--set", action="append", default=[],
                      help="JSON merge into the rules, or key.path=json-value")
    edit.add_argument("--reset", action="store_true")
    args = parser.parse_args(argv)
    if args.cmd == "tls":
        ca, cert, key = make_tls(args.dir)
        print(json.dumps({"ca": ca, "cert": cert, "key": key}))
        return 0
    if args.cmd == "edit":
        rules = default_rules() if args.reset else _load_rules(args.rules)
        for item in args.set:
            key, _, raw = item.partition("=")
            try:
                value = json.loads(raw)
            except ValueError:
                value = raw
            parts = key.split(".")
            node = rules
            for part in parts[:-1]:
                node = node.setdefault(part, {})
            node[parts[-1]] = value
        tmp = args.rules + ".tmp"
        with open(tmp, "w") as handle:
            json.dump(rules, handle)
        os.replace(tmp, args.rules)
        return 0
    tls_material = None
    if args.tls:
        if args.tls_dir:
            tls_material = make_tls(args.tls_dir)
        else:
            tls_material = shared_tls()
    server = _Server(args.rules, args.log, host=args.host, port=args.port,
                     tls=tls_material, pidfile=args.pidfile)
    if args.portfile:
        with open(args.portfile, "w") as handle:
            handle.write(str(server.port))
    server.serve_forever()
    return 0


if __name__ == "__main__":
    sys.exit(serve_cli(sys.argv[1:]))
