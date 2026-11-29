"""The verify-ccmorph driver builds its Go core when a landing tree has none.

The merge gate drives `verify-ccmorph --changed` on a fresh worktree. Every
driver runs `bin/ccmorph`, which execs `libexec/ccmorph-core`; a tree with no
build artifacts made the first verb exit 127 and the landing refused on a
missing core rather than a broken feature. `ensure_core` is the guard that
builds the core the way SKILL.md's merge gate says, and reports why if it
cannot.
"""
import importlib.machinery
import importlib.util
import types
from pathlib import Path

SCRIPT = Path(__file__).resolve().parents[1] / ".agents/skills/verify-ccmorph/bin/verify-ccmorph"


def load_driver():
    loader = importlib.machinery.SourceFileLoader("verify_ccmorph_driver", str(SCRIPT))
    spec = importlib.util.spec_from_loader(loader.name, loader)
    module = importlib.util.module_from_spec(spec)
    loader.exec_module(module)
    return module


def test_a_missing_core_is_built_with_make_shim(tmp_path, monkeypatch):
    mod = load_driver()
    core = tmp_path / "libexec" / "ccmorph-core"
    core.parent.mkdir()
    monkeypatch.setattr(mod, "CCMORPH_CORE", str(core))
    calls = []

    def fake_run(argv, **kw):
        calls.append((argv, kw))
        core.write_text("#!/bin/sh\n", encoding="utf-8")
        core.chmod(0o755)
        return types.SimpleNamespace(returncode=0, stdout="", stderr="")

    monkeypatch.setattr(mod.subprocess, "run", fake_run)
    assert mod.ensure_core() is None, "a successful make shim leaves no error"
    assert calls == [(["make", "shim"], {"cwd": mod.ROOT, "capture_output": True,
                                         "text": True, "timeout": 120})]


def test_an_existing_core_is_not_rebuilt(tmp_path, monkeypatch):
    mod = load_driver()
    core = tmp_path / "ccmorph-core"
    core.write_text("#!/bin/sh\n", encoding="utf-8")
    core.chmod(0o755)
    monkeypatch.setattr(mod, "CCMORPH_CORE", str(core))

    def no_build(*a, **kw):
        raise AssertionError("a tree that carries the core must not run make shim")

    monkeypatch.setattr(mod.subprocess, "run", no_build)
    assert mod.ensure_core() is None


def test_a_failed_build_names_the_cause(tmp_path, monkeypatch):
    mod = load_driver()
    core = tmp_path / "libexec" / "ccmorph-core"
    core.parent.mkdir()
    monkeypatch.setattr(mod, "CCMORPH_CORE", str(core))

    def failed(argv, **kw):
        return types.SimpleNamespace(returncode=2, stdout="", stderr="go: no such tool chain\n")

    monkeypatch.setattr(mod.subprocess, "run", failed)
    assert mod.ensure_core() == "make shim failed (exit 2): go: no such tool chain"


def test_main_builds_the_core_before_it_drives(tmp_path, monkeypatch):
    mod = load_driver()
    calls = []
    monkeypatch.setattr(mod, "ensure_core", lambda: calls.append("core") or None)
    monkeypatch.setattr(mod, "drive", lambda feature, evidence: calls.append(feature) or True)
    monkeypatch.setattr(mod.sys, "argv",
                        ["verify-ccmorph", "help", "--evidence", str(tmp_path)])
    assert mod.main() == 0
    assert calls == ["core", "help"], "the driver must build before the first feature"


def test_a_core_that_cannot_build_stops_before_any_driver(tmp_path, monkeypatch):
    mod = load_driver()
    monkeypatch.setattr(mod, "ensure_core", lambda: "make shim failed (exit 2): no tool chain")

    def no_drive(*a, **kw):
        raise AssertionError("a driver ran without the core it needs")

    monkeypatch.setattr(mod, "drive", no_drive)
    monkeypatch.setattr(mod.sys, "argv",
                        ["verify-ccmorph", "help", "--evidence", str(tmp_path)])
    assert mod.main() == 2


def test_a_build_that_does_not_leave_the_core_is_refused(tmp_path, monkeypatch):
    mod = load_driver()
    core = tmp_path / "libexec" / "ccmorph-core"
    core.parent.mkdir()
    monkeypatch.setattr(mod, "CCMORPH_CORE", str(core))

    def silent(argv, **kw):
        return types.SimpleNamespace(returncode=0, stdout="", stderr="")

    monkeypatch.setattr(mod.subprocess, "run", silent)
    assert mod.ensure_core() == f"make shim did not produce {core}"