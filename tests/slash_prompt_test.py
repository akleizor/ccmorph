"""The UserPromptSubmit hook ccmorph's plugin ships (#1118).

/ccmorph:profile and a bare /ccmorph:hop are informational: the running
profile's name and the profiles worth hopping to are local facts, and as
prompt-type skills they handed those facts to the model — guessed at on a
billed turn. The hook answers both before the skill expands; everything else
must pass through as if the hook were not there. This runs the command
exactly as hooks.json declares it — no reimplementation — against a scratch
copy of the installed layout (its code path carries a space, its state root
is elsewhere) and the built core.
"""
import json
import os
import shutil
import subprocess
from pathlib import Path

import pytest

from support import HANG_TIMEOUT

ROOT = Path(__file__).resolve().parents[1]
HOOKS = ROOT / 'share' / 'claude-plugin' / 'hooks' / 'hooks.json'


def _hook_command():
    hooks = json.loads(HOOKS.read_text(encoding='utf-8'))
    (group,) = hooks['hooks']['UserPromptSubmit']
    (hook,) = group['hooks']
    assert hook['type'] == 'command'
    return hook['command']


def _payload(prompt, event='UserPromptSubmit', session='sid-1118'):
    body = {'hook_event_name': event, 'prompt': prompt, 'session_id': session}
    return json.dumps(body)


@pytest.fixture
def layout(tmp_path):
    """The shipped plugin and core beside each other, code path with a space,
    profiles under a separately redirected state root."""
    core = ROOT / 'libexec' / 'ccmorph-core'
    if not core.exists():
        pytest.fail('libexec/ccmorph-core is missing — run `make shim` first')
    code = tmp_path / 'installed code'
    plugin = code / 'share' / 'claude-plugin'
    (code / 'libexec').mkdir(parents=True)
    (plugin / 'hooks').mkdir(parents=True)
    shutil.copy2(core, code / 'libexec' / 'ccmorph-core')
    shutil.copy2(HOOKS, plugin / 'hooks' / 'hooks.json')
    shutil.copytree(ROOT / 'share' / 'claude-plugin' / 'commands', plugin / 'commands')
    state = tmp_path / 'profiles home'
    (state / 'profiles').mkdir(parents=True)
    for name in ('work', 'work2'):
        (state / f'{name}.conf').write_text('type=apikey\napi_key=k\n', encoding='utf-8')
    (state / 'active').write_text('work\n', encoding='utf-8')
    env = {
        'HOME': str(tmp_path),
        'PATH': os.environ.get('PATH', '/usr/bin:/bin'),
        'CCMORPH_STATE_DIR': str(state),
        'CLAUDE_PLUGIN_ROOT': str(plugin),
    }
    return {'env': env, 'state': state}


def hook(layout, payload, **session):
    env = dict(layout['env'])
    env.update(session)
    if isinstance(payload, str):
        payload = payload.encode('utf-8')
    ran = subprocess.run(['/bin/sh', '-c', _hook_command()], env=env, input=payload,
                         capture_output=True, timeout=HANG_TIMEOUT)
    return subprocess.CompletedProcess(ran.args, ran.returncode,
                                       ran.stdout.decode('utf-8'), ran.stderr.decode('utf-8'))


def session_env(layout, profile='work2', relay=True):
    env = {}
    if profile:
        env['CCMORPH_PROFILE'] = profile
        env['CLAUDE_CONFIG_DIR'] = str(layout['state'] / 'profiles' / profile)
    if relay:
        # The relay id's leading number names the launching process; the test
        # process stands in, exactly as shell_snapshot_test.py's does.
        env['CCMORPH_RELAY_ID'] = f'{os.getpid()}.0.1'
    return env


def assert_blocked(ran, reason):
    assert ran.returncode == 0, ran.stderr
    assert ran.stderr == ''
    lines = ran.stdout.splitlines()
    assert len(lines) == 1, lines
    assert json.loads(lines[0]) == {'decision': 'block', 'reason': reason}


def assert_passthrough(ran):
    assert ran.returncode == 0, ran.stderr
    assert ran.stdout == ''


def assert_untouched(layout):
    assert not list(layout['state'].glob('.reswitch.*')), 'the hook queued a switch'
    for conf in layout['state'].glob('*.conf'):
        assert conf.read_text() == 'type=apikey\napi_key=k\n', f'{conf.name} was rewritten'


def test_the_plugin_ships_the_hook_beside_the_untouched_session_end_hook():
    hooks = json.loads(HOOKS.read_text(encoding='utf-8'))['hooks']
    assert 'SessionEnd' in hooks, 'the #285 recorder must ride along'
    command = _hook_command()
    # The hook runs the core the plugin sits beside, by shell expansion of the
    # root Claude Code gives a plugin hook — never PATH, never a hardcoded home.
    assert command == '"$CLAUDE_PLUGIN_ROOT/../../libexec/ccmorph-core" cli _slash_prompt'


@pytest.mark.parametrize('prompt', ['/ccmorph:profile', '/ccmorph:profile  '])
def test_profile_answers_the_running_profile(layout, prompt):
    ran = hook(layout, _payload(prompt), **session_env(layout))
    assert_blocked(ran, 'work2')
    assert_untouched(layout)


def test_profile_names_the_profile_the_config_dir_spells(layout):
    # A session of a ccmorph older than CCMORPH_PROFILE still names its profile
    # through CLAUDE_CONFIG_DIR, and the hook answers from the same lookup.
    env = session_env(layout, profile=False)
    env['CLAUDE_CONFIG_DIR'] = str(layout['state'] / 'profiles' / 'work')
    ran = hook(layout, _payload('/ccmorph:profile'), **env)
    assert_blocked(ran, 'work')
    assert_untouched(layout)


def test_profile_without_a_session_refuses_rather_than_guesses(layout):
    ran = hook(layout, _payload('/ccmorph:profile'))
    assert_blocked(ran, 'not inside a ccmorph session')
    assert_untouched(layout)


@pytest.mark.parametrize('prompt', ['/ccmorph:hop', '/ccmorph:hop  '])
def test_bare_hop_names_the_other_profiles_with_this_one_marked(layout, prompt):
    ran = hook(layout, _payload(prompt), **session_env(layout))
    assert_blocked(ran, 'Name a profile to hop to (now on work2): work')
    assert_untouched(layout)


def test_a_private_session_keeps_its_profile_marked(layout, tmp_path):
    env = session_env(layout)
    env['CLAUDE_CONFIG_DIR'] = str(tmp_path / 'ccmorph-private.abc' / 'work2')
    assert_blocked(hook(layout, _payload('/ccmorph:hop'), **env),
                   'Name a profile to hop to (now on work2): work')
    assert_blocked(hook(layout, _payload('/ccmorph:profile'), **env), 'work2')
    assert_untouched(layout)


def test_bare_hop_with_nowhere_to_go_offers_the_hint(layout):
    (layout['state'] / 'work.conf').unlink()
    ran = hook(layout, _payload('/ccmorph:hop'), **session_env(layout))
    assert_blocked(ran, 'work2 is the only profile — add another with: ccmorph add <name>')
    assert_untouched(layout)


def test_bare_hop_outside_the_relay_refuses_in_hops_words(layout):
    env = session_env(layout, relay=False)
    ran = hook(layout, _payload('/ccmorph:hop'), **env)
    assert_blocked(ran, 'this session was not launched by the ccmorph relay')
    assert_untouched(layout)


@pytest.mark.parametrize('prompt', [
    '',
    '/ccmorph:hop work',   # a named hop — different, current and nonexistent
    '/ccmorph:hop work2',  # names every real answer, none from the hook
    '/ccmorph:hop nowhere',
    '/ccmorph:profile extra',
    '/ccmorph:profil',     # near-matches pass with the skill's own behaviour
    '/ccmorph:profilex',
    'please run /ccmorph:profile',  # prose that merely mentions the command
    '/CCMORPH:PROFILE',    # an exact-command match is a case-exact match
])
def test_anything_else_passes_through_unanswered(layout, prompt):
    ran = hook(layout, _payload(prompt), **session_env(layout))
    assert_passthrough(ran)
    assert_untouched(layout)


@pytest.mark.parametrize('payload', [
    '',                      # no input at all
    'not json',
    '{"hook_event_name": ',  # cut off mid-object
    '{"hook_event_name":"SessionEnd","prompt":"/ccmorph:profile","session_id":"s"}',
    '{"prompt":"/ccmorph:profile","session_id":"s"}',  # no event named
    '["/ccmorph:profile"]',  # not an object
])
def test_a_payload_that_is_not_a_user_prompt_submits_nothing(layout, payload):
    ran = hook(layout, payload, **session_env(layout))
    assert_passthrough(ran)
    assert_untouched(layout)


@pytest.mark.parametrize('payload', [
    pytest.param(_payload('/ccmorph:profile') + 'trailing-garbage', id='profile-garbage'),
    pytest.param(_payload('/ccmorph:hop') + 'trailing-garbage', id='hop-garbage'),
    pytest.param(_payload('/ccmorph:profile') * 2, id='second-object'),
    pytest.param(_payload('/ccmorph:profile').ljust((1 << 20) + 1) + 'trailing-garbage',
                 id='garbage-after-long-padding'),
])
def test_a_payload_with_anything_after_it_submits_nothing(layout, payload):
    ran = hook(layout, payload, **session_env(layout))
    assert_passthrough(ran)
    assert_untouched(layout)


@pytest.mark.parametrize('before,after', [
    (' \n', '\n  \n'),
    (' \t\r\n' * (1 << 18), ''),
    ('', ' \t\r\n' * (1 << 18)),
], ids=['short', 'long-prefix', 'long-suffix'])
def test_a_payload_with_surrounding_whitespace_still_answers(layout, before, after):
    ran = hook(layout, before + _payload('/ccmorph:profile') + after, **session_env(layout))
    assert_blocked(ran, 'work2')
    assert_untouched(layout)


@pytest.mark.parametrize('bad_utf8', [b'\xff', b'\xc3', b'\xed\xa0\x80'],
                         ids=['invalid-byte', 'truncated-sequence', 'encoded-surrogate'])
def test_invalid_utf8_anywhere_in_the_payload_passes_through(layout, bad_utf8):
    payload = _payload('/ccmorph:profile').encode('utf-8')
    for member in (b'"cwd":"' + bad_utf8 + b'"', b'"' + bad_utf8 + b'":null'):
        ran = hook(layout, payload[:-1] + b',' + member + b'}', **session_env(layout))
        assert_passthrough(ran)
    assert_untouched(layout)


def test_valid_utf8_in_extra_payload_fields_still_answers(layout):
    payload = _payload('/ccmorph:hop')[:-1] + ',"cwd":"/tmp/café/😀/�"}'
    ran = hook(layout, payload, **session_env(layout))
    assert_blocked(ran, 'Name a profile to hop to (now on work2): work')
    assert_untouched(layout)


def test_a_missing_session_id_does_not_stop_the_profile_answer(layout):
    # /ccmorph:profile needs no session guard; bare hop answers with the
    # missing-session refusal when Claude Code named no session.
    ran = hook(layout, _payload('/ccmorph:profile', session=None), **session_env(layout))
    assert_blocked(ran, 'work2')
    ran = hook(layout, _payload('/ccmorph:hop', session=None), **session_env(layout))
    assert_blocked(ran, 'not inside a ccmorph session')
    assert_untouched(layout)
