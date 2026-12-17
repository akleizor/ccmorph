"""A captured public function must not depend on uncaptured private shell state."""
import os
import re
from pathlib import Path
import subprocess

import pytest

from support import HANG_TIMEOUT

ROOT = Path(__file__).resolve().parents[1]


def shell(script, env):
    # A python process stands in for Claude Code between the relay (this test) and
    # the shell it runs a command in; hop ends it with SIGTERM.
    stand_in = 'import signal, subprocess, sys; signal.signal(signal.SIGTERM, lambda *_: None); ' \
        'sys.exit(subprocess.call(["zsh", "-f", "-c", sys.argv[1]]))'
    return subprocess.run(
        ['python3', '-c', stand_in, script], env=env,
        capture_output=True, text=True, timeout=HANG_TIMEOUT,
    )


@pytest.fixture
def env(tmp_path):
    state = tmp_path / 'state'
    state.mkdir()
    (state / 'demo.conf').write_text('type=sub\nemail=demo@example.test\n')
    bindir = tmp_path / 'bin'
    bindir.mkdir()
    # The account profile is signed in: hop asks claude auth status the way
    # doctor does before it ends the session (GH-1554).
    claude = bindir / 'claude'
    claude.write_text('#!/bin/sh\n'
                      '[ "$1 $2" = "auth status" ] && '
                      'printf \'{"loggedIn": true, "authMethod": "claude.ai"}\\n\'\n'
                      'exit 0\n')
    claude.chmod(0o755)
    return {
        'HOME': str(tmp_path),
        'XDG_CONFIG_HOME': str(tmp_path / '.config'),
        'CCMORPH_STATE_DIR': str(state), 'CCMORPH_LIB_DIR': str(ROOT / "lib"),
        'CCMORPH_HARNESS': str(ROOT / 'tests/harness/ccmorph.sh'),
        'PATH': f'{bindir}{os.pathsep}{ROOT / "bin"}{os.pathsep}{os.environ["PATH"]}',
        'CLAUDE_CODE_SESSION_ID': 'snapshot-test', 'CCMORPH_RELAY_ID': f'{os.getpid()}.456.789',
    }


@pytest.mark.parametrize('args', ['--help', 'hop demo', 'hop missing'])
def test_public_function_survives_without_private_helpers(env, args):
    captured = shell('source "$CCMORPH_HARNESS"; functions ccmorph', env)
    assert captured.returncode == 0, captured.stderr
    # Claude replays public functions, not their private helpers/globals, and
    # disables bare glob qualifiers in its command shell.
    script = captured.stdout + '\nunsetopt bareglobqual\nccmorph ' + args
    result = shell(script, env)
    assert 'command not found' not in result.stderr
    if args == '--help':
        assert result.returncode == 0, result.stderr
        assert 'Claude Code profile switcher' in result.stdout
    elif args == 'hop demo':
        assert result.returncode == 0, result.stderr
        assert 'Switching' in result.stdout
        relay = Path(env['CCMORPH_STATE_DIR']) / f'.reswitch.{os.getpid()}.456.789'
        assert relay.read_text() == 'profile=demo\nsession=snapshot-test\n'
    else:
        assert result.returncode == 1
        assert "no profile 'missing'" in result.stderr


@pytest.mark.parametrize('arg,answer', [
    ('missing', "no profile 'missing'. Profiles: demo"),
    ('', 'Name a profile to hop to: demo'),
])
def test_the_slash_command_answers_on_stdout_gh_257(env, arg, answer):
    # GH-257: Claude Code wraps a slash command's non-zero exit in "Shell
    # command failed for pattern ...", so the /ccmorph:hop line itself answers a
    # wrong or missing name on stdout with exit 0, and switches nothing.
    text = (ROOT / 'share/claude-plugin/commands/hop.md').read_text()
    line = re.search(r'!`([^`]*)`', text).group(1).replace('$ARGUMENTS', arg)
    captured = shell('source "$CCMORPH_HARNESS"; functions ccmorph', env)
    assert captured.returncode == 0, captured.stderr
    result = shell(captured.stdout + '\nunsetopt bareglobqual\n' + line, env)
    assert result.returncode == 0, result.stderr
    assert answer in result.stdout
    assert 'no profile' not in result.stderr
    assert not list(Path(env['CCMORPH_STATE_DIR']).glob('.reswitch.*'))


def test_sourced_function_restores_options_without_changing_callers(env):
    result = shell('''
source "$CCMORPH_HARNESS"
unsetopt bareglobqual
ccmorph --help || exit $?
[[ -o bareglobqual ]] && exit 9
exit 0
''', env)
    assert result.returncode == 0, result.stderr
    assert 'Claude Code profile switcher' in result.stdout


def test_state_path_ignores_user_utility_functions_and_aliases(env, tmp_path):
    claude = tmp_path / 'claude'
    claude.write_text('#!/bin/sh\nprintf "Commands:\\n  probe\\n"\n')
    claude.chmod(0o755)
    env = {**env, 'PATH': f'{tmp_path}{os.pathsep}{env["PATH"]}'}
    result = shell('''
rm() { print -u2 poisoned-rm; return 97 }
python3() { print -u2 poisoned-python3; return 97 }
sed() { print -u2 poisoned-sed; return 97 }
tr() { print -u2 poisoned-tr; return 97 }
alias rm='false'
alias python3='false'
alias sed='false'
alias tr='false'
source "$CCMORPH_HARNESS"
ccmorph help all
printf 'y\n' | ccmorph rm demo
''', env)
    assert result.returncode == 0, result.stderr
    assert 'probe' in result.stdout
    assert not (Path(env['CCMORPH_STATE_DIR']) / 'demo.conf').exists()
    assert 'poisoned-' not in result.stderr
