"""Adapter startup: the wire model id it is handed, and the wait it must not add."""
import os
from pathlib import Path
import subprocess
import tempfile
import time

import pytest

from support import HANG_TIMEOUT
from fake_adapter import CORE_DISPATCH

ROOT = Path(__file__).resolve().parents[1]


def _adapter_start_run(home, selected, delay):
    """Start a fake adapter through the real shell helper; build state, never assert."""
    lib = Path(home) / 'lib'
    lib.mkdir()
    (lib.parent / 'libexec').mkdir()
    for f in (ROOT / 'lib').glob('ccmorph-*.zsh'):
        (lib / f.name).write_bytes(f.read_bytes())
    log = Path(home) / 'args'
    adapter = lib.parent / 'libexec/ccmorph-core'
    adapter.write_text('#!/bin/sh\n' + CORE_DISPATCH + 'printf "%s\\n" "$@" > "$ARG_LOG"\n'
                       f'sleep {delay}\nprintf "PORT=12345\\n"\n')
    adapter.chmod(0o755)
    env = {**os.environ, 'HOME': home, 'CCMORPH_LIB_DIR': str(lib), 'ARG_LOG': str(log)}
    # The real launcher, its adapter core the fake in this lib's libexec.
    script = ('source "$1"; _ccm_core_env; '
              'exec env "${reply[@]}" "$3" launch --adapter-start gw "$2"')
    start = time.monotonic()
    result = subprocess.run(['zsh', '-c', script, 'test', str(ROOT / 'tests/harness/ccmorph.sh'), selected,
                             str(ROOT / 'libexec/ccmorph-core')],
                            env=env, capture_output=True, text=True, timeout=HANG_TIMEOUT)
    # A launch that failed before the adapter ran leaves no argv log; reading it
    # unconditionally would mask the launcher's own message with FileNotFound,
    # so hand back empty argv and let the caller's returncode assertion speak.
    argv = log.read_text() if log.exists() else ''
    return result, time.monotonic() - start, argv


@pytest.mark.parametrize(('selected', 'wire'), [
    pytest.param('gpt-6-astra', 'gpt-6-astra', id='bare-id'),
    pytest.param('claude-sonnet-5-5[1m]', 'claude-sonnet-5-5',
                 id='window-marker-stripped-issue-232'),
])
def test_adapter_receives_the_wire_model_id(selected, wire):
    # The [1m] window marker is ccmorph's own tag: the shell strips it before
    # handing the adapter the model to prepare (#232).
    with tempfile.TemporaryDirectory() as tmp:
        result, _, argv = _adapter_start_run(tmp, selected, 0)
        assert result.returncode == 0, result.stderr
        assert f'--model\n{wire}\n' in argv


def test_adapter_start_reports_the_wait():
    with tempfile.TemporaryDirectory() as tmp:
        result, elapsed, _ = _adapter_start_run(tmp, 'gpt-6-astra', 2.2)
        assert result.returncode == 0, result.stderr
        assert elapsed < 6
        assert 'Starting' in result.stderr and 'gw' in result.stderr


def test_adapter_alias_uses_profile_settings_before_startup():
    import json
    with tempfile.TemporaryDirectory() as tmp:
        home = Path(tmp)
        state = home / 'state'
        state.mkdir()
        (state / 'gw.conf').write_text('type=apikey\napi_key=synthetic\n')
        settings = state / 'profiles/gw/settings.json'
        settings.parent.mkdir(parents=True)
        settings.write_text(json.dumps({'env': {'ANTHROPIC_DEFAULT_OPUS_MODEL': 'gpt-6-astra'}}))
        # The adapter's tier alias is the conf/settings value config-store resolves.
        result = subprocess.run(['zsh', '-c', 'source "$1"; _ccm_launch_core --config-store get gw env.ANTHROPIC_DEFAULT_OPUS_MODEL',
                                 'test', str(ROOT / 'tests/harness/ccmorph.sh')],
                                env={**os.environ, 'HOME': tmp, 'CCMORPH_STATE_DIR': str(state)}, capture_output=True,
                                text=True, timeout=HANG_TIMEOUT)
        assert result.returncode == 0, result.stderr
        assert result.stdout.strip() == 'gpt-6-astra'


def test_native_session_launch_process_count_and_startup_budget(tmp_path):
    """INTENT.md promise 7: launching a native session spawns only the core
    launcher and claude itself (no Python, no adapter/bridge helpers) within a
    generous startup ceiling."""
    home = tmp_path / 'home'
    state = tmp_path / 'state'
    fake_bin = tmp_path / 'bin'
    report = tmp_path / 'ps.txt'
    for d in (home / '.claude', state, fake_bin):
        d.mkdir(parents=True)
    (state / 'solo.conf').write_text('type=token\ntoken=sk-ant-oat01-solo\nmodel=claude-sonnet-5-5\n')

    claude = fake_bin / 'claude'
    claude.write_text(
        '#!/bin/sh\n'
        'ps -o pid=,ppid=,comm= -p "$PPID" -p "$$" > "$REPORT_PATH"\n'
        'ps -eo ppid=,comm= | awk -v p="$PPID" \'$1 == p { print $2 }\' > "$REPORT_PATH.children"\n'
        'exit 0\n'
    )
    claude.chmod(0o755)

    env = {k: v for k, v in os.environ.items()
           if not k.startswith(('CCMORPH_', '_CCMORPH_', 'CLAUDE_', 'ANTHROPIC_'))}
    env.update(
        HOME=str(home),
        CCMORPH_STATE_DIR=str(state),
        CCMORPH_LIB_DIR=str(ROOT / 'lib'),
        PATH=f"{fake_bin}:{os.environ.get('PATH', '')}",
        REPORT_PATH=str(report),
    )

    t0 = time.monotonic()
    res = subprocess.run(
        [str(ROOT / 'libexec/ccmorph-core'), 'ccmorph', 'run', 'solo', '-p', 'ping'],
        env=env, capture_output=True, text=True, timeout=HANG_TIMEOUT)
    elapsed = time.monotonic() - t0
    assert res.returncode == 0, res.stderr
    # Ceiling is intentionally generous for contended CI hosts while still catching multi-second hangs.
    assert elapsed < 10.0, f'native session launch took {elapsed:.2f}s (exceeds 10s ceiling)'
    children = [line.strip() for line in Path(str(report) + '.children').read_text().splitlines() if line.strip()]
    assert not any('python' in c.lower() for c in children), f'unexpected python helper child: {children}'
    assert len(children) <= 2, f'native launch spawned too many direct children: {children}'

