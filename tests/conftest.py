import getpass
import http.server
import os
import socketserver
import subprocess
import sys
from pathlib import Path

import pytest

if sys.version_info < (3, 11):  # pytest's own dependency below 3.11, as its runner uses it
    from exceptiongroup import BaseExceptionGroup

# Fake gateways take the adapter's 8 concurrent probes; the stdlib default backlog
# of 5 makes macOS reset the overflow, which the adapter reads as a transport
# error and the tests saw as a randomly missing model.
socketserver.TCPServer.request_queue_size = 128

# #892: the ceiling probes in timeout_verdict_test.py sleep past the 60 s
# ceiling by design, so the suite never even collects them — they run only
# when CCMORPH_TIMEOUT_REPRO names them.
collect_ignore = [] if os.environ.get("CCMORPH_TIMEOUT_REPRO") else ["timeout_verdict_test.py"]


# HTTPServer.server_bind resolves its own address with socket.getfqdn, a reverse
# DNS lookup of 127.0.0.1 that can stall for tens of seconds on macOS; every fake
# gateway here binds loopback and never uses the name. Subprocess fakes the tests
# write out cannot see this file, so each of those carries FAKE_SERVER_NO_DNS.
def _bind_without_reverse_dns(self):
    socketserver.TCPServer.server_bind(self)
    self.server_name, self.server_port = self.server_address[:2]


http.server.HTTPServer.server_bind = _bind_without_reverse_dns


# Identity is ambient env, and per #774 env is a tool too: a subject that reads
# the machine's username asserts what that machine happens to carry. On the rig
# CPU worker nothing carries one — USER and LOGNAME are unset and the uid has no
# name — so getpass.getuser raises its no-username error, the first member of
# rc-hosts' TRANSIENT, so every reader's LOGIN_ERRORS guard swallowed it as a
# routine login failure: the rc-hosts suite was red there and green on the gate,
# where a username resolves (GH-809). The suite names itself one fixed name.
# Scripts that load_script runs consult this module attribute at call time, so
# the pin reaches them; a test that needs another name sets it after this fixture.
@pytest.fixture(autouse=True)
def fixed_identity(monkeypatch):
    monkeypatch.setattr(getpass, "getuser", lambda: "ccmorph-tester")


@pytest.hookimpl(tryfirst=True)
def pytest_cmdline_main(config):
    # Every core by default when pytest-xdist is installed; `-n0` or a plain
    # environment without xdist runs serially, as before. `make gate` overlaps
    # this suite with test-go, so CCMORPH_PYTEST_WORKERS caps pytest's xdist
    # workers to its share of the host cores; `-n` on the command line still wins.
    if (config.pluginmanager.hasplugin("xdist") and not hasattr(config, "workerinput")
            and config.option.numprocesses is None):
        cap = os.environ.get("CCMORPH_PYTEST_WORKERS", "").strip()
        if cap and (not cap.isdigit() or int(cap) < 1):
            raise pytest.UsageError(
                f"CCMORPH_PYTEST_WORKERS must be a positive integer, got {cap!r}")
        config.option.numprocesses = int(cap) if cap else "auto"
        config.option.dist = "worksteal"
    # Build before xdist starts, so the workers all reuse one harness binary.
    # CCMORPH_PYTEST_NO_HARNESS=1 skips the build for suites that never spawn
    # libexec/ccmorph-test (CI's preflight runs the two config/layout guard
    # files, and a cold Go build there only delays every job that needs plan).
    if (not hasattr(config, "workerinput")
            and getattr(config.option, "collectonly", True) is False
            and os.environ.get("CCMORPH_PYTEST_NO_HARNESS") != "1"):
        root = Path(__file__).resolve().parent.parent
        if (root / "Makefile").is_file() and (root / "cmd" / "ccmorph").is_dir():
            if subprocess.call(["make", "-C", str(root), "test-harness"]) != 0:
                raise pytest.UsageError("could not build libexec/ccmorph-test")
            os.environ["_CCM_TEST_CORE_BUILT_ROOT"] = str(root)


@pytest.hookimpl(trylast=True)  # after pytest-timeout's own pytest_configure
def pytest_configure(config):
    # #892: pytest-timeout's signal method calls pytest.fail() wherever the
    # main thread happens to be. A test finishing just under the ceiling gets
    # it raised inside report construction (`TestReport.from_item_and_call`,
    # outside the runner's exception protection); the failure then escapes the
    # worker's protocol loop instead of becoming a FAILED line, the worker
    # never reports `runtest_protocol_complete`, and the controller's
    # bookkeeping asserts (`worker_workerfinished` → `assert not crashitem`):
    # the whole xdist session dies with counts and a traceback but no named
    # failure. On a worker the thread method is the safe verdict — its
    # os._exit surfaces as one FAILED naming the crashed test, and xdist
    # replaces the worker and finishes the session. The controller and serial
    # runs (CI's no-xdist install, `-n0`) keep signal: there the handler lands
    # as an ordinary per-test FAILED and there is no dsession to collapse.
    # Workers rebuild their config from the command line, so the choice has
    # to be made inside each worker, on the attribute `_get_item_settings`
    # reads (pytest-timeout exposes no public per-run method hook).
    if hasattr(config, "workerinput"):
        config._env_timeout_method = "thread"


# GH-919: every worker's OWN descendant tree is read while each test runs, by a
# watcher process outside that tree (proc_pressure_test.RunTreeWatch); a test
# whose tree passes RUN_SHARE of the per-user cap fails at its teardown, named.
# The window is opened by a tryfirst setup hook and closed by a teardown hook
# wrapper, not by a fixture: a fixture opens it after every higher-scoped
# fixture (a module's or the session's) has been built and closes it before they
# are torn down, so what those hold would belong to no test.
_RUN_TREE = {}


def _run_tree_watch():
    """This process's watch, started by its first test (None: no finite cap,
    where the in-file probes skip and say why, or a copy of this file run away
    from tests/)."""
    if "watch" not in _RUN_TREE:
        try:
            import proc_pressure_test as probe
        except ModuleNotFoundError as missing:
            # A copy of this conftest in an inner run away from tests/
            # (timeout_headroom_test's probe): that run is a descendant of the
            # outer worker, whose own watch already reads its tree. Beside the
            # module, a failed import is a broken suite and stays loud.
            beside = os.path.join(os.path.dirname(__file__), "proc_pressure_test.py")
            if missing.name != "proc_pressure_test" or os.path.exists(beside):
                raise
            _RUN_TREE["watch"] = None
            return None
        cap = probe.per_user_cap()
        _RUN_TREE["watch"] = None if cap is None else probe.RunTreeWatch(
            cap[0], probe.RUN_SHARE, f"the {cap[1]} cap").start()
    return _RUN_TREE["watch"]


@pytest.hookimpl(tryfirst=True)
def pytest_runtest_setup(item):
    watch = _run_tree_watch()
    if watch is not None:
        watch.begin(item.nodeid)


def _run_tree_verdict():
    """Close this test's window: the GH-919 text when its tree passed the share
    or the watch could not read the table, else None."""
    watch = _RUN_TREE.get("watch")
    return watch.end() if watch is not None else None


@pytest.hookimpl(wrapper=True)
def pytest_runtest_teardown(item, nextitem):
    # A wrapper, not a trylast impl: pytest tears every fixture down inside the
    # yield, and when one of them raises or skips the hook chain stops there, so
    # an impl ordered after it never ran - the window stayed open, the next
    # test's begin() discarded its samples, and a tree past the share passed
    # green (#hive-repro-38948e07). The code after the yield runs however the
    # teardown ended, and keeps that ending beside the verdict, the way pytest
    # itself reports two finalizers that both failed.
    try:
        result = yield
    except BaseException as ended:
        message = _run_tree_verdict()
        if message is None or isinstance(ended, KeyboardInterrupt):
            raise  # ^C: the run stops as interrupted (exit 2), never green
        if isinstance(ended, pytest.exit.Exception):  # a stop pytest must still see
            raise pytest.exit.Exception(f"{ended.msg}; and {message}",
                                        returncode=ended.returncode) from None
        raise BaseExceptionGroup("errors during test teardown", [
            ended, pytest.fail.Exception(message, pytrace=False)]) from None
    message = _run_tree_verdict()
    if message:
        pytest.fail(message, pytrace=False)
    return result


def pytest_sessionfinish(session):
    watch = _RUN_TREE.pop("watch", None)
    if watch is not None:
        watch.stop()


@pytest.fixture(scope="session")
def run_tree_watch():
    return _run_tree_watch()
