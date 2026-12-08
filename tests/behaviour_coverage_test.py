"""Regression tests for user-facing behaviour no other suite pinned down.

Covers the profile lifecycle commands (use, list, mv, rm, login), the launch
guards of `ccmorph run`, and the credential environment a launch hands Claude
Code per profile type. Everything runs the real `ccmorph` executable against an
isolated HOME with a stub `claude`; nothing touches the network or a real home.
"""
import datetime
import fcntl
import hashlib
import json
import os
import pty
import shutil
import stat
import subprocess
import time
from pathlib import Path

import pytest

from support import HANG_TIMEOUT, path_without

ROOT = Path(__file__).resolve().parents[1]


class Box:
    def __init__(self, home, state='.config/ccmorph'):
        self.home = home
        self.state = home / state
        (self.state / 'profiles').mkdir(parents=True)
        (home / 'bin').mkdir()
        # A scratch HOME does not isolate macOS's login keychain: the first-use
        # migration and add's own store would write fixture keys into the
        # operator's keychain (GH-915, GH-1085). The fixture's own security
        # fails every call, so "no login keychain" is its state; a test that
        # needs one replaces this stub.
        security = home / 'bin/security'
        security.write_text('#!/bin/sh\nexit 1\n')
        security.chmod(0o755)
        (home / '.claude/projects').mkdir(parents=True)
        claude = home / 'bin/claude'
        claude.write_text(
            '#!/bin/sh\n'
            '# `claude --help` is how ccmorph discovers subcommands; not a launch.\n'
            '[ "$1" = --help ] && exit 0\n'
            '{ printf "ARGS"; for a do printf " [%s]" "$a"; done; echo\n'
            '  echo "TOKEN=${CLAUDE_CODE_OAUTH_TOKEN-<unset>}"\n'
            '  echo "KEY=${ANTHROPIC_API_KEY-<unset>}"\n'
            '  echo "BASE=${ANTHROPIC_BASE_URL-<unset>}"\n'
            '  echo "CFG=${CLAUDE_CONFIG_DIR-<unset>}"\n'
            '  echo "PROFILE=${CCMORPH_PROFILE-<unset>}"\n'
            '} >> "$HOME/claude.log"\n')
        claude.chmod(claude.stat().st_mode | stat.S_IXUSR)
        self.env = {k: v for k, v in os.environ.items()
                    if k != 'CLAUDECODE'
                    and not k.startswith(('CCMORPH', '_CCMORPH', 'CLAUDE_', 'ANTHROPIC_'))}
        # The host's own fzf and cliproxyapi must not answer a verb that seeded
        # neither: a real fzf opens a picker no one answers, and the bridge
        # decides the add menu's provider rows (#414). A test that needs one
        # writes its stub in home/bin, ahead of this PATH.
        hermetic = os.pathsep.join(p for p in (f'{home}/bin', path_without()) if p)
        self.env.update(HOME=str(home), ZDOTDIR=str(home), XDG_CONFIG_HOME=str(home / '.config'),
                        CCMORPH_STATE_DIR=str(self.state), CCMORPH_LIB_DIR=str(ROOT / "lib"),
                        PATH=hermetic, LANG='C.UTF-8', LC_ALL='C.UTF-8', NO_COLOR='1')
        # `add` offers a pasted credential to its endpoint before saving it, and
        # a launch's sizing fetches the models.dev catalogue; point both at a
        # port nothing owns so the box stays offline and every answer is the
        # deterministic one (setup_home does the same for the zsh suite).
        self.env.update(HTTP_PROXY='http://127.0.0.1:1', HTTPS_PROXY='http://127.0.0.1:1',
                        http_proxy='http://127.0.0.1:1', https_proxy='http://127.0.0.1:1')
        self.env.pop('NO_PROXY', None)
        self.env.pop('no_proxy', None)

    def conf(self, name, text):
        (self.state / f'{name}.conf').write_text(text)

    def stub_oauth_claude(self, email):
        # What `add` of a subscription profile needs from `claude`: auth
        # login/logout succeed, and auth status reports an oauth session for
        # `email` — the readback that names the new profile.
        claude = self.home / 'bin/claude'
        claude.write_text(
            '#!/bin/sh\n'
            '[ "$1" = --help ] && exit 0\n'
            'if [ "$1 $2" = "auth status" ]; then\n'
            f'  printf \'{{"loggedIn": true, "authMethod": "claude.ai", "email": "{email}"}}\\n\'\n'
            'fi\n'
            'exit 0\n')
        claude.chmod(claude.stat().st_mode | stat.S_IXUSR)

    def run(self, *args, answer=None):
        return subprocess.run([str(ROOT / "bin/ccmorph"), *args], env=self.env, input=answer or '',
                              capture_output=True, text=True, timeout=HANG_TIMEOUT)

    @property
    def active(self):
        p = self.state / 'active'
        return p.read_text().strip() if p.exists() else None

    def log(self):
        p = self.home / 'claude.log'
        return p.read_text() if p.exists() else ''


@pytest.fixture
def box(tmp_path):
    return Box(tmp_path)


def test_box_hides_the_hosts_picker_and_bridge(box):
    """#414: the box prepends its stubs to the inherited PATH, so the host's
    real fzf and cliproxyapi reached every verb: a picker no one answers, and
    provider rows and widths the test never seeded."""
    for tool in ('fzf', 'cliproxyapi'):
        assert shutil.which(tool, path=box.env['PATH']) is None, box.env['PATH']
    # Hiding a tool must not take its directory's other executables with it:
    # bin/ccmorph's `#!/usr/bin/env zsh` has to find a shell.
    assert shutil.which('zsh', path=box.env['PATH']), 'the box must still find zsh'


def test_hiding_a_tool_keeps_its_directorys_other_executables(tmp_path):
    """#414: hiding fzf by dropping its whole PATH entry also hid zsh on a
    merged-/usr Linux, where /usr/bin is both fzf's home and the shell that
    bin/ccmorph's `#!/usr/bin/env zsh` needs; the entry becomes links to its
    other executables instead."""
    host = tmp_path / 'host-bin'
    host.mkdir()
    real_zsh = shutil.which('zsh')
    assert real_zsh, 'the test needs a zsh on the host PATH'
    (host / 'zsh').symlink_to(real_zsh)
    (host / 'fzf').symlink_to(shutil.which('sh') or '/bin/sh')
    shadowed = path_without('fzf', path=str(host))
    assert shutil.which('fzf', path=shadowed) is None, shadowed
    kept = shutil.which('zsh', path=shadowed)
    assert kept is not None, shadowed
    assert Path(kept).resolve() == Path(real_zsh).resolve(), shadowed


def seed(box):
    box.conf('work', 'type=sub\nemail=me@example.invalid\n')
    box.conf('tok', 'type=token\ntoken=sk-ant-oat-canary\n')
    box.conf('gw', 'type=apikey\napi_key=canary-key\nbase_url=https://gw.example.invalid\n')


# The one hint `list` prints when the pointer names nothing that runs: the
# screen people read for "which runs by default?" must say it.
DEFAULT_HINT = 'no default set — ccmorph use <name>'


# --- use / list -------------------------------------------------------------

def test_use_sets_the_default_and_bare_use_reports_it(box):
    seed(box)
    bare = box.run('use')
    assert bare.returncode == 0, bare.stderr
    assert 'No default set' in bare.stdout
    # GH-368: profiles exist but none is the default, so the answer names the
    # profiles to choose from and never the command just typed.
    assert 'Profiles: gw tok work' in bare.stdout
    assert 'ccmorph use' not in bare.stdout
    done = box.run('use', 'tok')
    assert done.returncode == 0, done.stderr
    assert 'Default set' in done.stdout
    assert done.stdout == 'Default set to tok\n', done.stdout
    assert box.active == 'tok'
    assert box.run('use').stdout.strip() == 'tok'


def test_use_refuses_an_unknown_or_invalid_profile_and_keeps_the_default(box):
    seed(box)
    box.run('use', 'work')
    missing = box.run('use', 'nope')
    assert missing.returncode != 0 and "no profile 'nope'" in missing.stderr
    bad = box.run('use', 'bad/name')
    assert bad.returncode != 0 and 'invalid profile name' in bad.stderr
    assert box.active == 'work'


@pytest.mark.parametrize('verb', ['use', 'rm', 'run'])
def test_a_wrong_case_name_is_refused_with_the_real_spelling_gh_259(box, verb):
    # GH-259: on a case-insensitive volume every conf open succeeded under the
    # wrong case, so use rewrote the default to TOK, rm deleted gw2, and run
    # launched with .../profiles/TOK.
    seed(box)
    box.run('use', 'work')
    done = box.run(verb, 'TOK')
    assert done.returncode != 0, done.stdout
    assert "no profile 'TOK'" in done.stderr
    assert "'tok'" in done.stderr, done.stderr
    assert 'Removed' not in done.stdout and 'Default set' not in done.stdout
    assert 'type=token' in (box.state / 'tok.conf').read_text()
    assert box.active == 'work'
    assert box.log() == ''


def test_a_default_saved_with_the_wrong_case_still_marks_the_real_profile_gh_259(box):
    # A ccmorph before this fix wrote the typed spelling into `active`; reading
    # it as the profile that is really there restores the person's default.
    seed(box)
    box.run('use', 'tok')
    (box.state / 'active').write_text('TOK\n')
    assert box.run('use').stdout.strip() == 'tok'
    out = box.run('list').stdout
    tok = next(line for line in out.splitlines() if line.strip().endswith('(Claude token)'))
    assert tok.lstrip().startswith('*'), out
    # doctor with no name reads the same default, not the spelling TOK. The
    # box is offline, so the token goes unchecked and the verdict says may not
    # start — which since GH-970 is also the exit status; the name the report
    # resolved stays the assertion this fixture exists for.
    doctor = box.run('doctor')
    assert doctor.returncode != 0, doctor.stdout
    assert doctor.stdout.splitlines()[-1].startswith('WARN may not start'), doctor.stdout
    assert 'profile: tok (Claude token)' in doctor.stdout, doctor.stdout


def test_doctor_refuses_a_wrong_case_name_with_the_real_spelling_gh_259(box):
    # GH-259: doctor opened tok.conf as TOK and could end with
    # `ready: start it with ccmorph run TOK`, a command that now refuses TOK.
    seed(box)
    box.run('use', 'tok')
    done = box.run('doctor', 'TOK')
    assert done.returncode != 0, done.stdout
    assert "no profile 'TOK'" in done.stdout
    assert "'tok'" in done.stdout, done.stdout
    assert 'profile: TOK' not in done.stdout
    assert 'ready: start it with ccmorph run TOK' not in done.stdout


def test_an_invalid_default_is_refused_as_written_never_rescued_to_a_case_twin(box):
    # The Kelvin sign K (U+212A) is no profile name, but case folding reads it
    # as k: only a spelling that is itself a name is rescued to its twin.
    box.conf('k', 'type=sub\n')
    (box.state / 'active').write_text('\u212a\n', encoding='utf-8')
    bare = box.run('use')
    # An invalid pointer is a refusal, not an exit-0 summary that reads as
    # though no default was ever set.
    assert bare.returncode == 1, (bare.stdout, bare.stderr)
    assert bare.stdout == '', bare.stdout
    assert "invalid active profile '\u212a'" in bare.stderr, bare.stderr
    doctor = box.run('doctor')
    assert doctor.returncode == 1, doctor.stdout
    assert doctor.stdout == '', doctor.stdout
    assert 'invalid profile name' in doctor.stderr, doctor.stderr


# The pointer states one state root can hold. `content` is what
# `active` says (None: no file); `extra` are the confs this state needs beyond
# solo; `verdict` is the one validated answer — the live default, absence, or a
# refusal whose cause is named.
@pytest.mark.parametrize('content,extra,verdict,cause', [
    pytest.param('solo\n', {}, 'live', '', id='live-solo'),
    pytest.param('SOLO\n', {}, 'live', '', id='legacy-wrong-case'),
    pytest.param(None, {}, 'absent', '', id='missing'),
    pytest.param('ghost\n', {}, 'invalid', "no profile 'ghost'. Profiles: solo", id='stale-ghost'),
    pytest.param('', {}, 'invalid', "invalid active profile ''", id='zero-byte'),
    pytest.param('\n', {}, 'invalid', "invalid active profile ''", id='newline-only'),
    pytest.param('K\n', {'k': 'type=sub\nemail=me@example.invalid\n'},
                 'invalid', "invalid active profile 'K'", id='invalid-kelvin'),
])
def test_every_reader_of_the_default_pointer_reaches_one_verdict(tmp_path, content, extra, verdict, cause):
    """#1208: `use`, `list` and an unnamed `run` read the same `active` file and
    gave three answers: a stale or empty pointer was endorsed as the answer by
    use, left list silent, and was refused only by run. One validated resolve
    now answers all three — a live profile is selected, a missing file is
    absent, and a present file naming no live profile is invalid — and no
    reader rewrites the pointer it judged."""
    box = Box(tmp_path, state='redirected')
    # HOME's default root holds a live `ghost`. A reader that asks the default
    # root about existence instead of the CCMORPH_STATE_DIR-selected one would
    # find it and endorse the stale pointer (REVIEW rule 1).
    fallback = box.home / '.config/ccmorph'
    fallback.mkdir(parents=True)
    (fallback / 'ghost.conf').write_text('type=sub\nemail={{EMAIL_ghostfallback}}\n')
    box.conf('solo', 'type=sub\nemail=me@example.invalid\n')
    for name, text in extra.items():
        box.conf(name, text)
    assert box.run('use', 'solo').returncode == 0
    pointer = box.state / 'active'
    if content is None:
        pointer.unlink()
    else:
        pointer.write_text(content, encoding='utf-8')
    before = pointer.read_bytes() if pointer.exists() else None

    # `list` is the screen people read to ask which profile runs by default.
    listed = box.run('list')
    assert listed.returncode == 0, listed.stderr
    solo = next(line for line in listed.stdout.splitlines() if ' solo (' in line)
    if verdict == 'live':
        assert solo.lstrip().startswith('*'), listed.stdout
        assert DEFAULT_HINT not in listed.stdout, listed.stdout
    else:
        assert not solo.lstrip().startswith('*'), listed.stdout
        assert listed.stdout.count(DEFAULT_HINT) == 1, listed.stdout
    assert listed.stderr == '', listed.stderr

    # Bare `use` reports the live name, the absent summary, or a refusal on
    # stderr with nothing on stdout — never an endorsement of the dead name.
    bare = box.run('use')
    if verdict == 'live':
        assert (bare.returncode, bare.stdout, bare.stderr) == (0, 'solo\n', '')
    elif verdict == 'absent':
        assert bare.returncode == 0, bare.stderr
        assert 'No default set. Profiles: solo' in bare.stdout, bare.stdout
        assert bare.stderr == '', bare.stderr
    else:
        assert bare.returncode == 1, (bare.stdout, bare.stderr)
        assert bare.stdout == '', bare.stdout
        assert cause in bare.stderr, bare.stderr

    # An unnamed `run` starts Claude only on a live default.
    ran = box.run('run')
    if verdict == 'live':
        assert ran.returncode == 0, ran.stderr
        assert 'PROFILE=solo\n' in box.log(), box.log()
    else:
        assert ran.returncode == 1, (ran.stdout, ran.stderr)
        assert box.log() == '', box.log()
        if verdict == 'invalid':
            assert cause in ran.stderr, ran.stderr
            # The cause comes with the repair, as a broken route does (promise
            # 8): name a default, or pick one for this launch.
            assert 'ccmorph use <profile>' in ran.stderr, ran.stderr
            assert 'ccmorph run -i' in ran.stderr, ran.stderr
        else:
            assert 'no default profile set' in ran.stderr, ran.stderr
            assert 'profiles: solo' in ran.stderr, ran.stderr

    # Reads only: the pointer's bytes (or its absence) survive all three.
    after = pointer.read_bytes() if pointer.exists() else None
    assert after == before


@pytest.mark.parametrize('target_exists', [True, False], ids=['live-target', 'dangling'])
def test_a_symlinked_default_pointer_never_blocks_list_or_a_named_run(box, target_exists):
    """A symlinked pointer is invalid for the default readers, but the state
    guard must not refuse every verb for it: list still lists with its hint, an
    explicit run still selects its profile, and the link's target is never
    followed or tightened."""
    box.conf('solo', 'type=sub\nemail=me@example.invalid\n')
    assert box.run('use', 'solo').returncode == 0
    target = box.home / 'pointer-target'
    if target_exists:
        target.write_text('solo\n')
        target.chmod(0o644)
    pointer = box.state / 'active'
    pointer.unlink()
    pointer.symlink_to(target)

    # The install-facing state check still refuses a symlinked pointer.
    secure = box.run('_secure')
    assert secure.returncode == 1, (secure.stdout, secure.stderr)
    assert 'cannot secure ccmorph directories' in secure.stderr, secure.stderr

    listed = box.run('list')
    assert listed.returncode == 0, listed.stderr
    solo = next(line for line in listed.stdout.splitlines() if ' solo (' in line)
    assert not solo.lstrip().startswith('*'), listed.stdout
    assert listed.stdout.count(DEFAULT_HINT) == 1, listed.stdout
    assert listed.stderr == '', listed.stderr

    bare = box.run('use')
    assert bare.returncode == 1, (bare.stdout, bare.stderr)
    assert bare.stdout == '', bare.stdout
    assert 'invalid active-profile file' in bare.stderr, bare.stderr

    # A bare run refuses the invalid pointer, names its cause and repair, and
    # starts no session; naming a profile needs no pointer at all.
    ran = box.run('run')
    assert ran.returncode == 1, (ran.stdout, ran.stderr)
    assert 'invalid active-profile file' in ran.stderr, ran.stderr
    assert 'ccmorph use <profile>' in ran.stderr, ran.stderr
    assert 'ccmorph run -i' in ran.stderr, ran.stderr
    assert box.log() == '', box.log()
    named = box.run('run', 'solo')
    assert named.returncode == 0, named.stderr
    assert 'PROFILE=solo\n' in box.log(), box.log()

    assert pointer.is_symlink()
    repaired = box.run('use', 'solo')
    assert repaired.returncode == 0, repaired.stderr
    assert not pointer.is_symlink()
    assert pointer.read_bytes() == b'solo\n'
    if target_exists:
        assert target.read_bytes() == b'solo\n'
        assert target.stat().st_mode & 0o777 == 0o644
    else:
        assert not target.exists()


def test_use_names_a_live_profile_over_a_stale_pointer(box):
    """#1208: the repair the refusal names is the one that works — an explicit
    use replaces the stale pointer with a live name."""
    box.conf('solo', 'type=sub\nemail=me@example.invalid\n')
    assert box.run('use', 'solo').returncode == 0
    (box.state / 'active').write_text('ghost\n')
    out = box.run('use', 'solo')
    assert out.returncode == 0, out.stderr
    assert out.stdout == 'Default set to solo\n', out.stdout
    assert (box.state / 'active').read_text() == 'solo\n'
    assert box.run('use').stdout == 'solo\n'


def test_an_explicit_run_selects_its_profile_over_an_invalid_default(box):
    """#1208: the pointer is never consulted when run names a profile, so a
    stale default can neither refuse nor redirect an explicit launch."""
    box.conf('solo', 'type=sub\nemail=me@example.invalid\n')
    assert box.run('use', 'solo').returncode == 0
    (box.state / 'active').write_text('ghost\n')
    before = (box.state / 'active').read_bytes()
    out = box.run('run', 'solo')
    assert out.returncode == 0, out.stderr
    assert 'PROFILE=solo\n' in box.log()
    assert (box.state / 'active').read_bytes() == before


def test_an_unnamed_run_with_claude_arguments_uses_the_live_default(box):
    """#1208: the handoff of the resolved default must not disturb the argv
    that follows it — the words after run stay Claude Code's."""
    seed(box)
    box.run('use', 'tok')
    out = box.run('run', '--', '-p', 'hi')
    assert out.returncode == 0, out.stderr
    assert 'PROFILE=tok\n' in box.log()
    assert 'ARGS [-p] [hi]' in box.log()


def test_list_marks_the_default_and_labels_every_profile_type(box):
    seed(box)
    box.run('use', 'tok')
    # #489: a provider profile with no saved model is described by the same
    # walk as the profile menu — with its Browser login fallback, not a bare
    # kind. One with a saved model joins it the way every other kind already
    # did: kind, colon, detail.
    box.conf('cx', 'type=provider\nprovider=codex\n')
    box.conf('cxm', 'type=provider\nprovider=codex\n')
    (box.state / 'profiles/cxm').mkdir()
    (box.state / 'profiles/cxm/settings.json').write_text('{"model": "codex-model"}\n')
    box.conf('priv', 'type=token\ntoken=t\nprivate=1\n')
    out = box.run('list').stdout
    rows = {line.split()[1] if line.lstrip().startswith('*') else line.split()[0]: line
            for line in out.splitlines() if line.strip()}
    assert rows['tok'].lstrip().startswith('*') and '(Claude token)' in rows['tok']
    assert not rows['work'].lstrip().startswith('*')
    assert 'Claude account: me@example.invalid' in rows['work']
    assert 'API key: https://gw.example.invalid' in rows['gw']
    for internal in ('sub:', '(token)', 'apikey:'):
        assert internal not in out, 'list must not show the file spelling'
    assert 'canary' not in out
    assert 'private' in rows['priv'] and 'private' not in rows['tok']
    assert 'Codex: Browser login' in rows['cx'], rows['cx']
    assert 'Codex: codex-model' in rows['cxm'], rows['cxm']


def test_doctor_names_the_kind_and_the_endpoint(box):
    seed(box)
    (box.state / 'profiles/tok').mkdir()
    out = box.run('doctor', 'tok')
    # The offline box leaves the token unchecked, so the verdict says may not
    # start, and since GH-970 the exit status follows the verdict's words.
    assert out.returncode != 0, out.stderr
    assert 'may not start' in out.stdout, out.stdout
    assert 'profile: tok (Claude token)' in out.stdout
    box.conf('bad', 'type=apikey\napi_key=canary-key\nbase_url=gateway.invalid\n')
    out = box.run('doctor', 'bad')
    assert '(API key)' in out.stdout
    assert 'endpoint must be an http(s) URL' in out.stdout
    assert 'base_url' not in out.stdout


def test_add_done_messages_use_display_names(box):
    out = box.run('add', 't1', answer='2\nsk-ant-oat01-pasted-example-fixture-not-real-00000\n')
    assert out.returncode == 0, out.stderr
    assert 'Added t1 (Claude token)' in out.stdout
    out = box.run('add', 'k1', answer='3\ncustom\n\nsecret-key\n')
    assert out.returncode == 0, out.stderr
    assert 'Added k1 (API key → api.anthropic.com)' in out.stdout
    asked = out.stdout + out.stderr
    assert 'Endpoint (http:// or https:// + host; blank = api.anthropic.com): ' in asked
    assert 'Base URL' not in asked
    # Issue #360: adding a gateway ends by naming the model question each
    # launch will ask, and the command that saves a default and ends it.
    out = box.run('add', 'gw1', answer='3\ncustom\nhttps://gw.example\nsecret-key\n')
    assert out.returncode == 0, out.stderr
    assert 'Added gw1 (API key → https://gw.example)' in out.stdout
    asked = out.stdout + out.stderr
    assert 'Each launch asks which model until one is saved' in asked
    assert 'ccmorph set gw1 model <model-id>' in asked
    # Custom can also name Anthropic's own endpoint; that profile launches
    # native, so add must not promise a model question (#360).
    out = box.run('add', 'nat1', answer='3\ncustom\nhttps://api.anthropic.com\nsecret-key\n')
    assert out.returncode == 0, out.stderr
    assert 'Added nat1 (API key → https://api.anthropic.com)' in out.stdout
    assert 'Each launch asks which model' not in out.stdout + out.stderr


def test_add_reports_the_actual_conf_path_gh_1085(tmp_path):
    """GH-1085: add's Added line named the endpoint alone, while a differently
    built install could move the same key into the login keychain. The success
    line now names where the key actually rests: here, no login keychain, so
    the exact redirected conf path, in plaintext. The key reaches the file and
    nowhere else."""
    box = Box(tmp_path, 'state [redirected]')
    curl = box.home / 'bin/curl'
    curl.write_text("#!/bin/sh\nprintf '%s\\n' '{\"data\":[]}' '__CCMORPH_STATUS__200'\n")
    curl.chmod(0o755)
    key = 'add1085-canary-key'
    out = box.run('add', 'work', answer='3\nanthropic\n' + key + '\n')
    assert out.returncode == 0, out.stderr
    conf = box.state / 'work.conf'
    receipt = f'Added work (API key → api.anthropic.com) — API key stored in {conf} (plaintext)'
    assert out.stdout.count('Added ') == 1, out.stdout
    assert receipt in out.stdout, out.stdout
    assert key not in out.stdout + out.stderr
    assert key in conf.read_text()
    assert stat.S_IMODE(conf.stat().st_mode) == 0o600


# GH-1085: the help page promised the key is "checked with that endpoint before
# the profile is saved", while an endpoint that never answered still saved the
# profile with only a dim note. The four answers below pin the actual contract:
# a 2xx accepts and saves, 401 refuses and saves nothing, and 403 or silence
# saves unchecked and says so.
@pytest.mark.parametrize('body,row,rc,saved,accepted', [
    ("printf '%s\\n' '{\"data\":[]}' '__CCMORPH_STATUS__200'\n",
     'accepted the API key (HTTP 200)', 0, True, True),
    ("printf '%s\\n' '' '__CCMORPH_STATUS__401'\n",
     'rejected the API key (HTTP 401)', 1, False, False),
    ("printf '%s\\n' '' '__CCMORPH_STATUS__403'\n",
     'listing not allowed (HTTP 403) — the key was not checked', 0, True, False),
    ('exit 28\n', 'did not answer, so the API key was not checked', 0, True, False),
], ids=['accepted', 'rejected', 'listing-not-allowed', 'no-answer'])
def test_add_endpoint_verdict_controls_the_save_gh_1085(box, body, row, rc, saved, accepted):
    """The 401 case is followed by EOF at the re-ask, so the add ends without a
    profile: a refusal is never a save, and no answer is a save said aloud."""
    curl = box.home / 'bin/curl'
    curl.write_text('#!/bin/sh\n' + body)
    curl.chmod(0o755)
    key = 'add1085-endpoint-key'
    out = box.run('add', 'demo', answer='3\nanthropic\n' + key + '\n')
    assert out.returncode == rc, out.stdout + out.stderr
    assert row in out.stdout + out.stderr, out.stdout + out.stderr
    conf = box.state / 'demo.conf'
    assert conf.exists() == saved, out.stdout + out.stderr
    if saved:
        assert key in conf.read_text()
    else:
        assert 'Added' not in out.stdout, out.stdout
    assert ('accepted the API key' in out.stdout + out.stderr) == accepted


def test_add_menu_names_each_kind_and_explains_a_provider_login(box):
    fake = box.home / 'bin/cliproxyapi'
    fake.write_text('#!/bin/sh\n'
                    'if [ "$1" = --help ]; then for p in claude codex; do echo "  -$p-login"; done; exit 0; fi\n'
                    'exit 1\n')
    fake.chmod(0o755)
    box.env['PATH'] = f'{box.home}/bin:/usr/bin:/bin'
    out = box.run('add', 'p1', answer='x\n')
    asked = out.stdout + out.stderr
    assert 'Claude token' in asked
    assert 'Paste an sk-ant-oat01- token for scripts/CI' in asked
    # The row names the method and the product it signs in to, not just the
    # bridge, before the choice can launch a browser.
    assert 'Browser via cliproxyapi: ChatGPT (Codex)' in asked
    assert 'Claude: sign in to that service' not in asked


def test_kimi_sign_ins_and_provider_list_share_one_name_per_service_gh_366(box):
    # GH-366: the sign-in methods called the two Kimi sites Kimi-ai and Kimi,
    # while the API-key provider list called the same sites Kimi For Coding
    # (global) and Kimi For Coding (China), so the lists could not be matched
    # and the plain name stood for the less obvious site. Both lists now carry
    # the same region name for each service, and the domain stays in the
    # sign-in row's explanation, not in its name.
    fake = box.home / 'bin/cliproxyapi'
    fake.write_text('#!/bin/sh\n'
                    'if [ "$1" = --help ]; then for p in claude kimi-ai kimi; do echo "  -$p-login"; done; exit 0; fi\n'
                    'exit 1\n')
    fake.chmod(0o755)
    box.env['PATH'] = f'{box.home}/bin:/usr/bin:/bin'
    sign_in = box.run('add', 'p1', answer='x\n')
    sign_in = sign_in.stdout + sign_in.stderr
    assert 'kimi.ai account' in sign_in and 'kimi.com account' in sign_in
    provider_list = box.run('add', 'p2', answer='3\nx\n')
    provider_list = provider_list.stdout + provider_list.stderr
    assert 'api.kimi.ai/coding' in provider_list and 'api.kimi.com/coding' in provider_list
    for name in ('Kimi For Coding (global)', 'Kimi For Coding (China)'):
        assert name in sign_in, f'the sign-in methods do not name {name}'
        assert name in provider_list, f'the provider list does not name {name}'
    assert 'Kimi-ai' not in sign_in, 'the kimi.ai sign-in is still named by its domain alone'


def test_list_with_no_profiles_points_at_add(box):
    out = box.run('list')
    assert out.returncode == 0 and 'ccmorph add' in out.stdout
    # A home with no profile has nothing to select, so the repair is add,
    # never a use line naming a name that does not exist.
    assert DEFAULT_HINT not in out.stdout, out.stdout
    assert 'ccmorph use' not in out.stdout, out.stdout


@pytest.mark.parametrize('meta', [
    pytest.param('[6]', id='brackets-gh-113'),
    pytest.param('*', id='star-gh-113'),
    pytest.param('?', id='question-gh-113'),
])
def test_list_tolerates_glob_metacharacters_in_the_state_dir_gh_113(tmp_path, meta):
    # GH-113: discovery joined the state dir into the glob pattern, so a
    # bracket in the path matched nothing and a * or ? reached into sibling
    # directories. The zsh quoted the directory and globbed only the conf
    # pattern, so the path stayed literal; list must show the same profiles
    # either way.
    plain = Box(tmp_path)
    seed(plain)
    odd = Box(tmp_path / 'odd', state=f'ccm{meta}')
    seed(odd)
    # A sibling the unquoted pattern also matches: ccm[6], ccm* and ccm? all
    # match the name ccm6, so a pattern that is not literal lists its conf too.
    decoy = odd.home / 'ccm6'
    decoy.mkdir()
    (decoy / 'tok.conf').write_text('type=token\ntoken=decoy\n')
    out = odd.run('list')
    baseline = plain.run('list')
    assert out.returncode == 0, out.stderr
    assert out.stdout == baseline.stdout


# --- mv / rm ------------------------------------------------------------------

def test_add_refuses_a_name_that_differs_only_by_case_and_names_the_clash_gh_259(box):
    seed(box)
    names = sorted(p.name for p in box.state.glob('*.conf'))
    before = (box.state / 'work.conf').read_text()
    done = box.run('add', 'Work')
    assert done.returncode != 0, done.stdout
    assert "'work'" in done.stderr, done.stderr
    assert 'ccmorph rm' not in done.stderr, done.stderr
    assert sorted(p.name for p in box.state.glob('*.conf')) == names
    assert (box.state / 'work.conf').read_text() == before


@pytest.mark.parametrize('name, renew', [
    ('work', 'ccmorph login work'), ('cx', 'ccmorph login cx'), ('gw', None), ('tok', None)])
def test_add_on_an_existing_name_names_config_and_rm_only_as_starting_over_gh_391(box, name, renew):
    # GH-391: add on a taken name offered only rm, which deletes the profile and
    # its credential for good. It names config, the command that changes a
    # profile; a browser sign-in is renewed by login and never hears rm.
    seed(box)
    box.conf('cx', 'type=provider\nprovider=codex\n')
    before = {p.name: p.read_text() for p in box.state.glob('*.conf')}
    done = box.run('add', name)
    assert done.returncode != 0, done.stdout
    assert f"'{name}' already exists" in done.stderr, done.stderr
    assert f'ccmorph config {name}' in done.stderr, done.stderr
    if renew:
        assert renew in done.stderr, done.stderr
        assert 'ccmorph rm' not in done.stderr, done.stderr
    else:
        assert (f'To start over instead: ccmorph rm {name} deletes the profile '
                'and its saved credential for good') in done.stderr, done.stderr
    assert {p.name: p.read_text() for p in box.state.glob('*.conf')} == before


def test_mv_carries_conf_profile_dir_auth_and_default_to_the_new_name(box):
    seed(box)
    box.run('use', 'work')
    (box.state / 'profiles/work').mkdir(exist_ok=True)
    (box.state / 'profiles/work/settings.json').write_text('{"keep":true}')
    auth = box.state / 'auth'
    auth.mkdir(exist_ok=True)
    (auth / '.work.bridge').write_text('handle')
    (auth / '.work.bridge.lock').write_text('')
    (auth / '.work.bridge.users').write_text('')
    done = box.run('mv', 'work', 'job')
    assert done.returncode == 0, done.stderr
    assert not (box.state / 'work.conf').exists()
    assert 'email=me@example.invalid' in (box.state / 'job.conf').read_text()
    assert (box.state / 'profiles/job/settings.json').read_text() == '{"keep":true}'
    assert not (box.state / 'profiles/work').exists()
    assert box.active == 'job'
    assert (auth / '.job.bridge').read_text() == 'handle'
    assert (auth / '.job.bridge.lock').exists() and (auth / '.job.bridge.users').exists()
    assert not list(auth.glob('.work.bridge*'))


def test_mv_refuses_a_case_only_rename_gh_259(box):
    # GH-259: mv tok Tok never returned — --locked flocked the one lock file
    # .locks/work2.lock twice. It is refused before any lock is taken.
    seed(box)
    names = sorted(p.name for p in box.state.glob('*.conf'))
    before = (box.state / 'tok.conf').read_text()
    done = box.run('mv', 'tok', 'Tok')
    assert done.returncode != 0, done.stdout
    assert 'only by letter case' in done.stderr, done.stderr
    assert sorted(p.name for p in box.state.glob('*.conf')) == names
    assert (box.state / 'tok.conf').read_text() == before


def test_mv_refuses_a_target_that_differs_only_by_case_from_another_profile_gh_259(box):
    seed(box)
    done = box.run('mv', 'work', 'TOK')
    assert done.returncode != 0, done.stdout
    assert "'tok'" in done.stderr, done.stderr
    assert (box.state / 'work.conf').exists()
    assert 'type=token' in (box.state / 'tok.conf').read_text()


def test_mv_refuses_an_existing_target_and_changes_nothing(box):
    seed(box)
    before = (box.state / 'work.conf').read_text()
    clash = box.run('mv', 'work', 'tok')
    assert clash.returncode != 0 and "'tok' already exists" in clash.stderr
    assert (box.state / 'work.conf').read_text() == before
    assert 'token=sk-ant-oat-canary' in (box.state / 'tok.conf').read_text()
    gone = box.run('mv', 'ghost', 'new')
    assert gone.returncode != 0 and "no profile 'ghost'" in gone.stderr


def test_mv_onto_a_leftover_directory_is_refused_not_nested(box):
    seed(box)
    (box.state / 'profiles/work').mkdir()
    (box.state / 'profiles/job').mkdir()
    refused = box.run('mv', 'work', 'job')
    assert refused.returncode != 0 and 'already exists' in refused.stderr
    assert (box.state / 'work.conf').exists() and not (box.state / 'job.conf').exists()
    assert (box.state / 'profiles/work').is_dir()
    assert not (box.state / 'profiles/job/work').exists()


def test_rm_deletes_the_profile_and_clears_it_as_the_default(box):
    seed(box)
    box.run('use', 'gw')
    (box.state / 'profiles/gw').mkdir(exist_ok=True)
    auth = box.state / 'auth'
    auth.mkdir(exist_ok=True)
    for f in ('.gw.bridge', '.gw.bridge.lock', '.gw.bridge.users', '.tok.bridge'):
        (auth / f).write_text('x')
    done = box.run('rm', 'gw', answer='y\n')
    assert done.returncode == 0, done.stderr
    assert not (box.state / 'gw.conf').exists()
    assert not (box.state / 'profiles/gw').exists()
    assert box.active is None
    assert (box.state / 'tok.conf').exists()
    listed = box.run('list')
    assert listed.returncode == 0, listed.stderr
    assert 'gw' not in listed.stdout
    # With the default gone and another profile left, the listing marks no row
    # and says once that no default is set, naming the repair.
    assert not any(line.lstrip().startswith('*') for line in listed.stdout.splitlines()), listed.stdout
    assert listed.stdout.count(DEFAULT_HINT) == 1, listed.stdout
    assert not list(auth.glob('.gw.bridge*'))
    assert (auth / '.tok.bridge').exists()


def test_rm_of_a_non_default_profile_keeps_the_default(box):
    seed(box)
    box.run('use', 'work')
    assert box.run('rm', 'tok', answer='y\n').returncode == 0
    assert box.active == 'work'


def test_rm_unknown_profile_is_an_error(box):
    out = box.run('rm', 'ghost')
    assert out.returncode != 0 and "no profile 'ghost'" in out.stderr


def test_rm_removes_a_saved_key_approval(box):
    # #299: an approval login saved while a session was open waits in
    # .locks/<name>.approve-*; removing the profile must not leave it behind.
    seed(box)
    locks = box.state / '.locks'
    locks.mkdir(parents=True)
    (locks / 'gw.approve-0123456789abcdef').touch()
    (locks / 'tok.approve-0123456789abcdef').touch()
    done = box.run('rm', 'gw', answer='y\n')
    assert done.returncode == 0, done.stderr
    assert not (locks / 'gw.approve-0123456789abcdef').exists()
    assert (locks / 'tok.approve-0123456789abcdef').exists()


# --- login ----------------------------------------------------------------------

def test_login_for_an_api_key_profile_records_the_approval_again(box):
    # The fix a refused launch names: the key stays as it is, and Claude Code is
    # told to use it, so the next launch reaches a session instead of the login menu.
    seed(box)
    key = next(line.split('=', 1)[1] for line in (box.state / 'gw.conf').read_text().splitlines()
               if line.startswith('api_key='))
    out = box.run('login', 'gw')
    assert out.returncode == 0, out.stderr
    doc = json.loads((box.state / 'profiles' / 'gw' / '.claude.json').read_text())
    assert doc['customApiKeyResponses']['approved'] == [key[-20:]], doc
    # login still refuses what it cannot serve: a token profile has no sign-in
    # to renew, so the refusal names the command that replaces its credential.
    bad = box.run('login', 'tok')
    assert bad.returncode != 0 and 'ccmorph config tok' in bad.stderr
    gone = box.run('login', 'ghost')
    assert gone.returncode != 0 and "no profile 'ghost'" in gone.stderr


def test_a_login_saved_under_an_open_session_lands_at_the_next_launch(box):
    # #299: while a session of the profile is open, login saves the answer
    # instead of rewriting .claude.json under the session. A launch then waits
    # for the session and starts nothing; once it ends, the next launch records
    # the answer before claude starts, and the session's own save survives.
    key = 'sk-issue-299-test-key-0001'
    box.conf('gw', f'type=apikey\napi_key={key}\n')
    home = box.state / 'profiles' / 'gw'
    home.mkdir(parents=True)
    (home / '.claude.json').write_text(json.dumps(
        {"numStartups": 3, "customApiKeyResponses": {"approved": [], "rejected": [key[-20:]]}}))
    (box.state / '.locks').mkdir(parents=True)

    holder = open(box.state / '.locks' / 'gw.live', 'a+')
    fcntl.flock(holder, fcntl.LOCK_SH)
    try:
        saved = box.run('login', 'gw')
        assert saved.returncode == 0, saved.stderr
        assert 'next launch' in saved.stdout, saved.stdout
        assert list((box.state / '.locks').glob('gw.approve-*')), 'no approval was saved'

        blocked = box.run('run', 'gw')
        assert blocked.returncode != 0, blocked.stdout
        assert 'waits for the open session' in blocked.stderr, blocked.stderr
        assert box.log() == '', box.log()

        # The session saves its own state, then ends.
        (home / '.claude.json').write_text(json.dumps(
            {"numStartups": 4, "customApiKeyResponses": {"approved": [], "rejected": [key[-20:]]}}))
    finally:
        holder.close()

    done = box.run('run', 'gw')
    assert done.returncode == 0, done.stderr
    doc = json.loads((home / '.claude.json').read_text())
    assert doc['numStartups'] == 4, doc
    assert doc['customApiKeyResponses']['approved'] == [key[-20:]], doc
    assert doc['customApiKeyResponses']['rejected'] == [], doc
    assert f'KEY={key}' in box.log(), box.log()
    assert not list((box.state / '.locks').glob('gw.approve-*')), 'the marker outlived its landing'


def test_login_signs_a_signed_out_account_profile_in_again(box):
    # GH-256: cred pointed at `ccmorph login` for an account profile and login
    # refused it — a circle with no working command. login runs the browser
    # sign-in on the profile's existing home and records the account it lands
    # on, the same readback `add` performs on a fresh profile.
    seed(box)
    box.stub_oauth_claude('sub@example.invalid')
    out = box.run('login', 'work')
    assert out.returncode == 0, out.stderr
    assert 'Signed in to Claude as sub@example.invalid' in out.stdout
    assert (box.state / 'work.conf').read_text() == 'type=sub\nemail=sub@example.invalid\n'
    # The circle's other half: cred's refusal names the command that works.
    refused = box.run('cred', 'work')
    assert refused.returncode == 1 and 'ccmorph login work' in refused.stderr


# --- run guards ------------------------------------------------------------------

def test_run_with_no_default_and_no_profile_launches_nothing(box):
    seed(box)
    out = box.run('run')
    assert out.returncode != 0 and 'no default profile set' in out.stderr
    assert box.log() == ''


@pytest.mark.parametrize('empty_pointer', [False, True], ids=['absent', 'empty'])
def test_run_with_no_profiles_points_at_add(box, empty_pointer):
    if empty_pointer:
        (box.state / 'active').write_bytes(b'')
    out = box.run('run')
    assert out.returncode != 0
    assert 'ccmorph add' in out.stderr and 'ccmorph use' not in out.stderr
    if empty_pointer:
        assert "invalid active profile ''" in out.stderr
    assert box.log() == ''


def test_add_prompts_name_formats_and_reject_bad_endpoints_gh_1210(box):
    """Issue #1210: the hidden prompts asked for a paste without saying what
    to paste, and the Custom endpoint question accepted a bare scheme — a key
    was then asked for and probed against an address that could not be one.
    The token prompt now names its prefix on every attempt, every API-key
    prompt names the complete key and its service, and a malformed nonblank
    Custom endpoint is refused at its own question, before a key is asked for,
    probed, or saved."""
    calls = box.home / 'curl.calls'
    curl = box.home / 'bin/curl'
    curl.write_text(
        '#!/bin/sh\n'
        'printf "%s\\n" "$*" >> "$CURL_CALLS"\n'
        "printf '%s\\n' '{\"data\":[]}' '__CCMORPH_STATUS__200'\n")
    curl.chmod(0o755)
    box.env['CURL_CALLS'] = str(calls)

    # A malformed token is refused at the prompt; both attempts carry the
    # expected prefix and neither echoes the value.
    token = 'sk-ant-oat01-' + 'fixture' * 4
    done = box.run('add', 'tk', answer='token\nbad-token\n' + token + '\n')
    assert done.returncode == 0, done.stderr
    prompt = 'Paste the Claude token (starts with sk-ant-oat01-…), hidden — for tk: '
    assert done.stderr.count(prompt) == 2, done.stderr
    assert 'not a Claude token' in done.stderr, done.stderr
    assert token not in done.stdout + done.stderr
    assert token in (box.state / 'tk.conf').read_text()
    # The one-time provenance line stays.
    assert 'claude setup-token' in done.stdout, done.stdout

    # Direct Anthropic and preset keys name the complete key and the service.
    anthropic = box.run('add', 'anth', answer='3\nanthropic\nanth-key\n')
    assert anthropic.returncode == 0, anthropic.stderr
    assert ('Paste the complete API key, hidden, for Anthropic (profile anth): '
            in anthropic.stderr), anthropic.stderr
    assert 'anth-key' not in anthropic.stdout + anthropic.stderr
    preset = box.run('add', 'dk', answer='3\ndeepseek\nds-key\n')
    assert preset.returncode == 0, preset.stderr
    assert ('Paste the complete API key, hidden, for DeepSeek (profile dk): '
            in preset.stderr), preset.stderr
    assert 'ds-key' not in preset.stdout + preset.stderr
    assert 'base_url=https://api.deepseek.com/anthropic' in (box.state / 'dk.conf').read_text()

    # Every malformed Custom answer is re-asked at its own question, with the
    # fixed refusal and no raw answer; EOF then cancels before a key prompt,
    # a probe, or a conf. The line after it is a credential-shaped canary the
    # wizard must never echo.
    refusal = 'endpoint must be an http:// or https:// URL with a host (or leave blank for api.anthropic.com)'
    for i, endpoint in enumerate((
            'http://', 'https://', 'gateway.invalid', 'ftp://gateway.invalid',
            'http://gateway invalid.example', 'http://:8080',
            'https://gw.invalid:99999', 'http://gw.invalid:0')):
        name = f'bad{i}'
        canary = f'endpoint-canary-{i}'
        calls.unlink(missing_ok=True)
        done = box.run('add', name, answer='3\ncustom\n' + endpoint + '\n' + canary + '\n')
        asked = done.stdout + done.stderr
        assert done.returncode != 0, asked
        assert refusal in asked, asked
        assert 'Paste the complete API key' not in asked, asked
        assert 'Added' not in done.stdout, asked
        assert canary not in asked, asked
        assert not (box.state / f'{name}.conf').exists()
        assert not calls.exists(), 'a refused endpoint was probed'

    # A correction on the same add: one bad answer, then a valid credential-
    # bearing URL and a key. One probe, the URL saved exactly as typed, and
    # no login or query in the output.
    canary = 'endpoint-canary-1210'
    endpoint = f'https://user:{canary}@gw.example.invalid/v1?key={canary}'
    calls.unlink(missing_ok=True)
    fixed = box.run('add', 'fixed', answer='3\ncustom\nhttp://\n' + endpoint + '\nfix-key\n')
    assert fixed.returncode == 0, fixed.stdout + fixed.stderr
    assert fixed.stdout.count('Added fixed') == 1, fixed.stdout
    assert canary not in fixed.stdout + fixed.stderr
    conf = (box.state / 'fixed.conf').read_text()
    assert f'base_url={endpoint}\n' in conf, conf
    assert 'fix-key' in conf
    assert len(calls.read_text().splitlines()) == 1, calls.read_text()
    assert ('Paste the complete API key, hidden, for https://gw.example.invalid/v1 (profile fixed): '
            in fixed.stderr), fixed.stderr

    # A blank answer is Anthropic's default, and valid URLs keep their exact
    # spelling: the loopback with a port, an IPv6 host, and an escaped path.
    blank = box.run('add', 'blank', answer='3\ncustom\n\nblank-key\n')
    assert blank.returncode == 0, blank.stderr
    assert ('Paste the complete API key, hidden, for api.anthropic.com (profile blank): '
            in blank.stderr), blank.stderr
    assert 'base_url=' not in (box.state / 'blank.conf').read_text()
    for i, endpoint in enumerate((
            'http://127.0.0.1:8080/v1',
            'https://[::1]:8443/v1',
            'https://GW.Example.invalid/caf%C3%A9')):
        name = f'kept{i}'
        done = box.run('add', name, answer='3\ncustom\n' + endpoint + '\nkept-key\n')
        assert done.returncode == 0, done.stdout + done.stderr
        got = (box.state / f'{name}.conf').read_text()
        assert f'base_url={endpoint}\n' in got, got
        assert 'kept-key' in got


def test_the_first_added_profile_becomes_the_default(box):
    first = box.run('add', 't1', answer='token\nsk-ant-oat01-first-added-profile-fixture-not-real-00000')
    assert first.returncode == 0, first.stderr
    assert box.active == 't1'
    second = box.run('add', 't2', answer='token\nsk-ant-oat01-second-added-profile-fixture-not-real-0000\n')
    assert second.returncode == 0, second.stderr
    assert box.active == 't1'


def test_add_token_prompt_names_where_a_token_comes_from_issue_290(box):
    # GH-290: the token prompt asked for a paste and never said where a token
    # comes from or what a valid one starts with, so a person without one hit a
    # dead end that no other screen in ccmorph opened a way out of.
    done = box.run('add', 'tk1', answer='token\nsk-ant-oat01-pasted-example-fixture-not-real-00000\n')
    assert done.returncode == 0, done.stderr
    assert 'claude setup-token' in done.stdout
    assert 'starts with sk-ant-oat01-' in done.stdout
    # The retry prompt itself names the expected prefix and the paste, not
    # only the one-time preamble above it.
    assert 'Paste the Claude token (starts with sk-ant-oat01-…), hidden — for tk1: ' in done.stderr
    # The quota caveat lives in help add with the row's detail.
    help_page = box.run('help', 'add')
    assert 'Quota cannot read plan usage' in ' '.join(help_page.stdout.split())


@pytest.mark.parametrize('with_a_default', [
    pytest.param(True, id='an-existing-default-is-kept-gh-17'),
    pytest.param(False, id='a-first-subscription-profile-becomes-the-default'),
])
def test_adding_a_subscription_profile_and_the_default(box, with_a_default):
    # GH-17: the sub branch of `add` wrote `active` itself, ahead of the shared
    # first-profile guard, so a subscription add replaced whichever profile
    # held the default.
    box.stub_oauth_claude('sub@example.invalid')
    if with_a_default:
        seed(box)
        box.run('use', 'work')
    done = box.run('add', 'personal', answer='1\n')
    assert done.returncode == 0, done.stderr
    assert box.active == ('work' if with_a_default else 'personal')


def test_run_names_an_unknown_profile_instead_of_launching_the_default(box):
    seed(box)
    box.run('use', 'work')
    out = box.run('run', 'ghost')
    assert out.returncode != 0 and "no profile 'ghost'" in out.stderr
    assert box.log() == ''


def test_run_rejects_the_retired_dash_a_profile_flag(box):
    seed(box)
    out = box.run('run', '-a', 'work')
    assert out.returncode == 2 and 'launch profile is positional' in out.stderr
    assert box.log() == ''


def test_a_profile_with_a_missing_credential_is_refused_at_launch(box):
    box.conf('empty', 'type=token\n')
    box.conf('anon', 'type=sub\n')
    box.conf('odd', 'type=banana\n')
    box.conf('keyless', 'type=apikey\n')
    for name, why in (('empty', 'has no token'), ('anon', 'has no email'),
                      ('odd', 'invalid or missing type'),
                      ('keyless', 'has no api_key')):
        out = box.run('run', name)
        assert out.returncode != 0 and why in out.stderr, (name, out.stderr)
    assert box.log() == ''


def test_a_key_foreign_to_the_profile_type_is_rejected(box):
    box.conf('tok', 'type=token\ntoken=t\napi_key=oops\n')
    out = box.run('run', 'tok')
    assert out.returncode != 0 and "key 'api_key' is invalid for token profile" in out.stderr
    assert box.log() == ''


@pytest.mark.parametrize('name, kind', [('work', 'Claude account'), ('tok', 'Claude token')])
def test_models_and_probe_answer_an_account_or_token_profile_alike_gh_390(box, name, kind):
    # GH-390: models named the internal key api_key and probe said "profile has
    # no api key, skipped"; neither named the kind or a command that helps.
    seed(box)
    replies = [box.run(verb, name) for verb in ('models', 'probe')]
    for out in replies:
        assert out.returncode == 1, out.stderr
        assert out.stdout == ''
        assert f"'{name}' is a {kind} profile and has no model list from an endpoint" in out.stderr
        assert f'choose its model: ccmorph set {name} model -i' in out.stderr
        assert 'api_key' not in out.stderr and 'api key' not in out.stderr
    assert replies[0].stderr == replies[1].stderr


# --- the credential environment a launch hands Claude Code -------------------------

def test_a_token_profile_launches_with_its_token_and_no_api_key(box):
    seed(box)
    box.env['ANTHROPIC_API_KEY'] = 'ambient-must-not-leak'
    out = box.run('run', 'tok')
    assert out.returncode == 0, out.stderr
    log = box.log()
    assert 'TOKEN=sk-ant-oat-canary' in log
    assert 'KEY=<unset>' in log and 'BASE=<unset>' in log
    assert f'CFG={box.state}/profiles/tok' in log


def test_a_subscription_profile_launches_with_no_injected_credential(box):
    seed(box)
    box.env.update(CLAUDE_CODE_OAUTH_TOKEN='ambient-token', ANTHROPIC_API_KEY='ambient-key')
    out = box.run('run', 'work')
    assert out.returncode == 0, out.stderr
    log = box.log()
    assert 'TOKEN=<unset>' in log and 'KEY=<unset>' in log
    assert f'CFG={box.state}/profiles/work' in log


def test_a_running_session_names_its_profile_in_env_and_status_line(box):
    # #275: a person with a work subscription and a personal key must be able to
    # tell from inside the session which one serves it. The session's environment
    # carries the name, and the settings a launch projects render it in the status
    # line Claude Code draws on its own. An ambient value from an outer session
    # must never survive into the launch.
    seed(box)
    box.env['CCMORPH_PROFILE'] = 'ambient-must-not-leak'
    out = box.run('run', 'work')
    assert out.returncode == 0, out.stderr
    log = box.log()
    assert 'PROFILE=work\n' in log
    assert 'ambient-must-not-leak' not in log
    settings = json.loads((box.state / 'profiles/work/settings.json').read_text())
    assert settings['statusLine']['command'] == "printf 'profile: work'"


# --- the running session's one-word answer -------------------------------------------

def test_profile_answers_from_inside_a_session(box):
    # #275: one short command names the profile the session runs on.
    seed(box)
    box.env.update(CCMORPH_PROFILE='work', CLAUDE_CONFIG_DIR=str(box.state / 'profiles/work'))
    out = box.run('profile')
    assert (out.returncode, out.stdout) == (0, 'work\n'), out.stderr


def test_profile_names_the_config_dir_of_an_older_launch(box):
    # A session of a ccmorph older than CCMORPH_PROFILE still names its config
    # dir, which sits under the launcher's profile dirs.
    seed(box)
    box.env['CLAUDE_CONFIG_DIR'] = str(box.state / 'profiles/work')
    out = box.run('profile')
    assert (out.returncode, out.stdout) == (0, 'work\n'), out.stderr


def test_profile_outside_a_session_names_nothing(box):
    seed(box)
    out = box.run('profile')
    assert out.returncode == 1
    assert 'not inside a ccmorph session' in out.stderr


def test_profile_refuses_arguments(box):
    out = box.run('profile', 'extra')
    assert out.returncode == 2
    assert 'usage: ccmorph profile' in out.stderr


# --- launch arguments, retired verbs, secret handling ----------------------------------

@pytest.mark.parametrize('argv, forwarded', [
    (('--', '--continue', '-p', 'hi'), 'ARGS [--continue] [-p] [hi]'),
    # GH-321: `-a` after the profile is claude's value, not ccmorph's flag.
    (('--system-prompt', '-a'), 'ARGS [--system-prompt] [-a]'),
])
def test_run_forwards_claude_arguments_and_swallows_its_own_separator(box, argv, forwarded):
    seed(box)
    out = box.run('run', 'tok', *argv)
    assert out.returncode == 0, out.stderr
    assert forwarded in box.log()


def test_run_uses_the_default_profile_when_none_is_named(box):
    seed(box)
    box.run('use', 'tok')
    assert box.run('run').returncode == 0
    assert 'TOKEN=sk-ant-oat-canary' in box.log()


def test_retired_verbs_point_at_their_replacement_and_launch_nothing(box):
    seed(box)
    for old, new in (('start', 'run'), ('default', 'use'), ('show', 'inspect'),
                     ('creds', 'cred'), ('secret', 'cred')):
        out = box.run(old, 'tok')
        assert out.returncode == 1, old
        assert f"unknown command '{old}'. Run: ccmorph {new} tok" in out.stderr, (old, out.stderr)
    assert box.log() == '' and box.active is None


# A guessed or mistyped command names the real one, and the profile list stays
# for a word that could be a profile (#266).
@pytest.mark.parametrize('argv, hint', [
    (('ls',), 'Run: ccmorph list'),
    (('lst',), 'Run: ccmorph list'),
    (('remove', 'gw'), 'Run: ccmorph rm gw'),
    (('delete', 'gw'), 'Run: ccmorph rm gw'),
    (('rename', 'a', 'b'), 'Run: ccmorph mv a b'),
    (('switch', 'gw'), 'Run: ccmorph use gw'),
    (('profil',), 'Run: ccmorph profile'),
], ids=['ls-issue-266', 'lst-issue-266', 'remove-issue-266',
        'delete-issue-266', 'rename-issue-266', 'switch-issue-266',
        'profil-issue-413'])
def test_a_guessed_command_names_the_real_one_and_prints_no_profile_list(box, argv, hint):
    seed(box)
    out = box.run(*argv)
    assert out.returncode == 1, out.stderr
    assert f"unknown command '{argv[0]}'" in out.stderr
    assert hint in out.stderr, out.stderr
    assert 'profiles:' not in out.stderr
    assert box.log() == '' and box.active is None


@pytest.mark.parametrize('flag, near', [
    ('--versoin', '--version'),
    ('--helpp', '--help'),
], ids=['versoin-issue-266', 'helpp-issue-266'])
def test_a_mistyped_flag_is_an_unknown_option_not_a_command(box, flag, near):
    seed(box)
    out = box.run(flag)
    assert out.returncode == 1, out.stderr
    assert f"unknown option '{flag}'" in out.stderr
    assert f'Run: ccmorph {near}' in out.stderr
    assert 'go after the verb' not in out.stderr
    assert 'profiles:' not in out.stderr


def test_a_misplaced_launch_flag_keeps_the_pointer_behind_run(box):
    seed(box)
    out = box.run('-p', 'hi')
    assert out.returncode == 1, out.stderr
    assert "unknown option '-p'" in out.stderr
    assert 'Launch flags go after the verb: ccmorph run -p' in out.stderr
    assert 'profiles:' not in out.stderr


def test_the_profile_list_appears_only_under_a_word_that_could_be_a_profile(box):
    seed(box)
    # A word that names a profile keeps the launch pointer and the list.
    out = box.run('gw')
    assert out.returncode == 1 and "unknown command 'gw'" in out.stderr
    assert 'To launch that profile: ccmorph run gw' in out.stderr
    assert 'profiles:' in out.stderr
    # A word that could be a profile but is not one keeps the list too: it may
    # be a mistyped profile name, and the list is what spots that.
    out = box.run('no_such_profile')
    assert out.returncode == 1 and "unknown command 'no_such_profile'" in out.stderr
    assert 'To launch that profile' not in out.stderr
    assert 'profiles:' in out.stderr


def test_cred_prints_the_stored_secret_bare_and_refuses_when_there_is_none(box):
    seed(box)
    # GH-971: the value is a line of its own — exactly one newline, so a
    # terminal prompt or the next tool's output never welds onto the secret.
    assert box.run('cred', 'tok').stdout == 'sk-ant-oat-canary\n'
    assert box.run('cred', 'gw').stdout == 'canary-key\n'
    # get api_key runs the same code, so a script capturing either gets the
    # same bytes.
    assert box.run('get', 'gw', 'api_key').stdout == box.run('cred', 'gw').stdout
    out = box.run('cred', 'work')
    assert out.returncode == 1 and out.stdout == '' and 'stores no credential' in out.stderr
    # GH-790: the refusal puts an article before the kind label, so it must
    # read "an API key profile", not "a API key profile"; the kinds that took
    # "a" before still do (work above).
    box.conf('bare', 'type=apikey\n')
    out = box.run('cred', 'bare')
    assert out.returncode == 1 and 'is an API key profile and stores no credential' in out.stderr
    assert 'is a Claude account profile' in box.run('cred', 'work').stderr
    out = box.run('cred', 'ghost')
    assert out.returncode == 1 and "no profile 'ghost'" in out.stderr


def test_inspect_never_prints_the_stored_credential(box):
    seed(box)
    for name in ('tok', 'gw'):
        out = box.run('inspect', name)
        assert out.returncode == 0, out.stderr
        assert 'canary' not in out.stdout + out.stderr
        assert 'deleted when the session ends' not in out.stdout


def test_inspect_shows_a_profile_whose_conf_fails_validation_gh_113(box):
    # GH-113: inspect read the conf through the validating reader, so it
    # refused exactly the profiles that need diagnosing — the conf `list`
    # still shows. The zsh read the conf and validated nothing; validation
    # belongs to launch and hop, not to the read-only view.
    box.conf('broken', 'type=apikey\n')
    out = box.run('inspect', 'broken')
    assert out.returncode == 0, out.stderr
    assert 'broken' in out.stdout and 'API key' in out.stdout
    assert 'has no api_key' not in out.stderr


def test_inspect_names_the_history_a_private_profile_deletes_gh_292(box):
    # GH-292: a private profile deletes its conversation when the session ends,
    # and no view said so. inspect is where a profile's promises are read, each
    # line naming its source, so the deleted history is named there too.
    box.conf('priv', 'type=token\ntoken=t\nprivate=1\n')
    out = box.run('inspect', 'priv')
    assert out.returncode == 0, out.stderr
    assert 'deleted when the session ends' in out.stdout
    assert 'private=1' in out.stdout


@pytest.mark.parametrize('with_settings', [True, False], ids=['settings', 'no-settings'])
@pytest.mark.parametrize('name,endpoint,words', [
    ('nat', '', 'Claude Code picks the model'),
    ('gw', 'https://gw.example', 'ccmorph asks which model at each launch'),
])
def test_the_unsaved_state_reads_the_same_words_on_every_screen_gh_381(box, name, endpoint, words,
                                                                        with_settings):
    # GH-381: a profile with no saved model was worded five ways across config,
    # inspect, get and doctor, and none of the five said what a launch does.
    # Every screen now carries the same words for the state, and the words are
    # what the launch really does for that profile type: a gateway (an API key
    # on another endpoint) is asked which model at each launch (#360), every
    # other profile leaves the model to Claude Code, and no saved effort passes
    # no level, so the session starts at Claude Code's own default.
    box.conf(name, 'type=apikey\napi_key={{SECRET_4zo8c1xfyqjs}}\n'
                   + (f'base_url={endpoint}\n' if endpoint else ''))
    # A profile never launched has no settings file and is ready (#291):
    # every screen, doctor too, names the state the same way without one.
    if with_settings:
        (box.state / f'profiles/{name}').mkdir()
        (box.state / f'profiles/{name}/settings.json').write_text('{}')
    effort_words = "Claude Code's own default"
    screens = {}
    # get: stdout stays empty for scripts (#268); the sentence on stderr names
    # the state and the shared words.
    out = box.run('get', name, 'model')
    assert out.returncode == 0, out.stderr
    assert out.stdout == ''
    assert f'{name}: no model saved — {words}' in out.stderr
    screens['get'] = out.stderr
    out = box.run('get', name, 'effort')
    assert out.returncode == 0, out.stderr
    assert out.stdout == ''
    assert f'{name}: no effort saved — {effort_words}' in out.stderr
    screens['get'] += out.stderr
    # inspect: the model, effort and launches-as rows carry the shared words;
    # the gateway's model row keeps its "none saved; " lead-in.
    out = box.run('inspect', name)
    assert out.returncode == 0, out.stderr
    model_row = f'— none saved; {words}' if endpoint else f'— {words}'
    assert model_row in out.stdout
    assert f'— {effort_words}' in out.stdout
    assert f'({words})' in out.stdout
    screens['inspect'] = out.stdout
    # doctor: the effective rows answer what the session runs with. The box is
    # offline by design, so this profile's own verdict is the may-not-start
    # warning — which since GH-970 is also the exit status. The warning is
    # asserted by name: a promotion of the unchecked credential to a hard
    # `FAIL not ready` would exit just as non-zero and must not pass.
    out = box.run('doctor', name)
    assert out.returncode != 0, out.stderr
    assert out.stdout.splitlines()[-1].startswith('WARN may not start'), out.stdout
    assert f'effective model: {words} (no saved model)' in out.stdout
    assert f'effective effort: {effort_words} (no saved effort)' in out.stdout
    screens['doctor'] = out.stdout
    # config: the prompt shows what keeping nothing means, and the summary
    # prints the shared words instead of a name for the state.
    out = box.run('config', name, answer='\n\n\n\n')
    assert out.returncode == 0, out.stderr
    assert f'Default model [none — {words}]: ' in out.stderr
    assert f'Default effort [none — {effort_words}]: ' in out.stderr
    assert f'Model: {words} · Effort: {effort_words}' in out.stderr
    screens['config'] = out.stderr
    # None of the four screens may fall back to the old drift words.
    for screen, text in screens.items():
        for old in ('Claude Code chooses', 'Claude default', 'Claude Code default'):
            assert old not in text, (screen, old)


def test_inspect_names_the_model_the_settings_layer_seeds_gh_520(box):
    # GH-520: inspect's model row read the conf twice — readRaw's parsed copy
    # and a hand scan for model= — and asked the store only when the scan came
    # up empty. The row reads the conf's own line first and asks the store only
    # when the conf is silent, because the store's get is a genuinely different
    # value: the merged default, which the profile's settings layer seeds into
    # a conf that has no model of its own (#478). The row must still name it.
    box.conf('gw', 'type=apikey\napi_key={{SECRET_4zo8c1xfyqjs}}\nbase_url=https://gw.example')
    (box.state / 'profiles/gw').mkdir()
    (box.state / 'profiles/gw/settings.json').write_text('{"model": "seeded-model"}')
    out = box.run('inspect', 'gw')
    assert out.returncode == 0, out.stderr
    assert 'seeded-model' in out.stdout


@pytest.mark.parametrize('saved', [True, False], ids=['saved', 'unsaved'])
@pytest.mark.parametrize('conf,words', [
    ('type=sub\nemail=a@example.com\n', 'Claude Code picks the model'),
    ('type=token\ntoken=t\n', 'Claude Code picks the model'),
    ('type=apikey\napi_key=k\n', 'Claude Code picks the model'),
    ('type=apikey\napi_key=k\nbase_url=https://gw.example\n',
     'ccmorph asks which model at each launch'),
    ('type=provider\nprovider=codex\n', 'Claude Code picks the model'),
], ids=['account', 'token', 'apikey', 'gateway', 'provider'])
def test_the_launches_as_line_names_the_saved_model_on_every_kind_gh_389(box, conf, words, saved):
    # GH-389: inspect named a saved model on its launches-as line only for an
    # API key profile; a Claude account, token or provider profile with one
    # saved read `claude (Claude Code picks the model)` under a model row naming
    # it, though a plain launch starts that model (ANTHROPIC_MODEL). The two
    # rows now name the same thing for every kind: the saved model, or with
    # none saved the same unsaved words (#381).
    box.conf('p', conf + ('model=claude-opus-5-5\n' if saved else ''))
    out = box.run('inspect', 'p')
    assert out.returncode == 0, out.stderr
    lines = [line.strip() for line in out.stdout.splitlines()]
    model_row = next(line for line in lines if line.startswith('model '))
    launch_row = next(line for line in lines if line.startswith('launches as '))
    if saved:
        assert model_row.split()[1] == launch_row.split()[-1] == 'claude-opus-5-5'
        assert launch_row == 'launches as  claude --model claude-opus-5-5'
        for unsaved in ('Claude Code picks the model', 'ccmorph asks which model at each launch'):
            assert unsaved not in out.stdout
    else:
        assert words in model_row
        assert launch_row == f'launches as  claude ({words})'


# GH-932: the case runs eight `box.run()` children, each a HANG_TIMEOUT
# (120 s) CLI spawn; on the night gate's saturated host a single spawn took
# most of the 60 s ceiling by itself. Per-test headroom; the ceiling stays
# 60 s everywhere else (#892's rule).
@pytest.mark.timeout(300)
def test_context_answers_the_window_the_session_will_use_gh_372(box):
    # GH-372: `ccmorph context <profile> <model>` answered the pin alone --
    # `auto`, or a bare number once one was set -- while inspect showed the
    # window the session would actually run at. The read now answers that
    # count in tokens with where it came from, and the number is inspect's
    # window line.
    box.conf('gw', 'type=apikey\napi_key={{SECRET_0eqa8i3kouoh}}\nmodel=claude-opus-5\n')
    out = box.run('context', 'gw', 'claude-opus-5')
    assert out.returncode == 0, out.stderr
    assert out.stdout == 'gw: claude-opus-5 context 1,000,000 tokens · estimated from the model catalogue\n'
    assert '1,000,000  catalogue-estimate' in box.run('inspect', 'gw').stdout
    # a pin reads back as set by hand, still the number inspect shows
    assert box.run('context', 'gw', 'claude-opus-5', '500000').returncode == 0
    out = box.run('context', 'gw', 'claude-opus-5')
    assert out.returncode == 0, out.stderr
    assert out.stdout == 'gw: claude-opus-5 context 500,000 tokens · set by hand\n'
    assert '500,000  manual' in box.run('inspect', 'gw').stdout
    # a model nothing sized answers the default it will run at, named as that
    out = box.run('context', 'gw', 'claude-mystery-9')
    assert out.returncode == 0, out.stderr
    assert out.stdout == "gw: claude-mystery-9 context 200,000 tokens · left at Claude Code's default\n"
    # a ceiling set by hand in the profile's env is the cap every model launches
    # under -- launch keeps it instead of deriving the window -- so the read
    # answers it over the pin
    box.conf('ceil', 'type=apikey\napi_key={{SECRET_0eqa8i3kouoh}}\nmodel=claude-sonnet-5-5\n'
                     'env.CLAUDE_CODE_MAX_CONTEXT_TOKENS=300000\n'
                     'context_window.claude-sonnet-5-5=500000\n')
    out = box.run('context', 'ceil', 'claude-sonnet-5-5')
    assert out.returncode == 0, out.stderr
    assert out.stdout == 'ceil: claude-sonnet-5-5 context 300,000 tokens · set by hand\n'
    # inspect's window line shows the same cap, named by the key that set it
    window = [ln for ln in box.run('inspect', 'ceil').stdout.splitlines() if ln.strip().startswith('window')]
    assert len(window) == 1 and '300,000  manual (env.CLAUDE_CODE_MAX_CONTEXT_TOKENS)' in window[0], window
    # the ceiling is read as launch and Claude Code read it: 1e5 is 100,000
    box.conf('sci', 'type=apikey\napi_key={{SECRET_0eqa8i3kouoh}}\nmodel=claude-sonnet-5-5\n'
                    'env.CLAUDE_CODE_MAX_CONTEXT_TOKENS=1e5\n'
                    'context_window.claude-sonnet-5-5=500000\n')
    out = box.run('context', 'sci', 'claude-sonnet-5-5')
    assert out.returncode == 0, out.stderr
    assert out.stdout == 'sci: claude-sonnet-5-5 context 100,000 tokens · set by hand\n'
    window = [ln for ln in box.run('inspect', 'sci').stdout.splitlines() if ln.strip().startswith('window')]
    assert len(window) == 1 and '100,000  manual (env.CLAUDE_CODE_MAX_CONTEXT_TOKENS)' in window[0], window


# --- an unknown profile name reads the same in every command ---------------

UNKNOWN_PROFILE_ARGV = [
    ['run', 'zzz'], ['use', 'zzz'], ['quota', 'zzz'], ['models', 'zzz'], ['hop', 'zzz'],
    ['context', 'zzz', 'm'], ['config', 'zzz'], ['get', 'zzz', 'model'],
    ['set', 'zzz', 'model', 'x'], ['mv', 'zzz', 'yyy'], ['rm', 'zzz'], ['inspect', 'zzz'],
    ['login', 'zzz'], ['cred', 'zzz'], ['doctor', 'zzz'], ['probe', 'zzz'],
]


@pytest.mark.parametrize('argv', UNKNOWN_PROFILE_ARGV, ids=lambda a: ' '.join(a))
def test_an_unknown_profile_reads_the_same_in_every_command(box, argv):
    seed(box)
    result = box.run(*argv)
    out = result.stdout + result.stderr
    assert result.returncode != 0, out
    assert "no profile 'zzz'. Profiles: gw tok work" in out, out
    assert 'Run: ccmorph list' not in out
    assert 'missing or symlinked' not in out
    assert 'Nothing discovered' not in out


@pytest.mark.parametrize('argv', [['use', 'zzz'], ['inspect', 'zzz'], ['doctor', 'zzz']],
                         ids=lambda a: ' '.join(a))
def test_an_unknown_profile_with_none_saved_points_to_add(box, argv):
    result = box.run(*argv)
    out = result.stdout + result.stderr
    assert result.returncode != 0, out
    assert "no profile 'zzz'. No profiles yet — run: ccmorph add <name>" in out, out


# --- a fresh install hears one sentence from every command -------------------

# GH-269: with no profiles, seven commands answered seven different ways. The
# sentence is now one, never indented, and each command keeps the exit status
# its own nature asks for (a report succeeds, a refused act fails).
NO_PROFILES_YET = 'No profiles yet — run: ccmorph add <name>'

FRESH_INSTALL_ARGV = [
    (['list'], 0), (['quota'], 0), (['probe'], 0),
    # a valid option is still a sweep of nothing; an invalid one stays a usage error
    (['probe', '--check'], 0), (['probe', '--declared-only'], 0), (['probe', '--model', 'm'], 0),
    # GH-368: bare use reports like list, so a fresh install hears the same
    # sentence, not an answer naming the command just typed.
    (['use'], 0),
    (['run'], 1), (['inspect'], 1), (['config'], 1), (['models'], 1),
    (['context'], 1), (['doctor', 'nosuch'], 1),
]


@pytest.mark.parametrize('argv, code', FRESH_INSTALL_ARGV,
                         ids=[' '.join(argv) for argv, _ in FRESH_INSTALL_ARGV])
def test_a_fresh_install_hears_one_sentence_from_every_command_gh_269(box, argv, code):
    result = box.run(*argv)
    out = result.stdout + result.stderr
    lines = [ln for ln in out.splitlines() if NO_PROFILES_YET in ln]
    assert lines, out
    assert all(not ln.startswith((' ', '\t')) for ln in lines), lines
    assert result.returncode == code, out
    # The private wordings the issue lists are gone.
    for gone in ('No profiles. Run:', 'no saved profiles.', 'no compatible profiles',
                 'profiles tried: )', 'Nothing discovered'):
        assert gone not in out, gone


def test_add_and_rm_without_a_name_print_usage(box):
    added = box.run('add')
    assert added.returncode != 0
    assert 'usage: ccmorph add <profile>' in added.stderr
    assert 'invalid profile name' not in added.stderr
    removed = box.run('rm')
    assert removed.returncode != 0
    assert 'usage: ccmorph rm <profile>' in removed.stderr


# --- a word that can never be a profile name gets one reply (#373) ----------

NAME_RULE = 'a name may hold only A-Z, a-z, 0-9 and _ (no hyphen, dot, slash or space)'
BAD_NAME_REPLIES = [
    ('a/b', "invalid profile name 'a/b': " + NAME_RULE),
    ('bad name', "invalid profile name 'bad name': " + NAME_RULE),
    ('a.b', "invalid profile name 'a.b': " + NAME_RULE),
    ('my-work', "invalid profile name 'my-work': " + NAME_RULE),
    ('日本語', "invalid profile name '日本語': " + NAME_RULE),
    ('y' * 300, "invalid profile name '" + 'y' * 32 + "…': too long; at most 200 of A-Z, a-z, 0-9 and _"),
    ('active', "invalid profile name 'active': that word is reserved; choose another"),
]
BAD_NAME_ARGV = [
    ['add', '{n}'], ['use', '{n}'], ['login', '{n}'], ['inspect', '{n}'],
    ['rm', '{n}'], ['mv', '{n}', 'zzz'], ['mv', 'gw', '{n}'], ['cred', '{n}'],
    ['run', '{n}'], ['config', '{n}'], ['get', '{n}', 'model'],
    ['set', '{n}', 'model', 'x'], ['context', '{n}', 'm'], ['context', '{n}'],
    ['probe', '{n}'], ['probe', '--profile', '{n}'], ['probe', '--profile={n}'],
    ['quota', '{n}'], ['quota', '--json', '{n}'], ['models', '{n}'],
    ['doctor', '{n}'], ['hop', '{n}'], ['_menu', '{n}'],
]


# GH-932: every row spawns two HANG_TIMEOUT (120 s) CLI children and walks the
# state twice; the night gate struck the [probe {n}-hyphen] row, whose two
# spawns were the whole test. The marker covers every row; the global 60 s
# ceiling stays.
@pytest.mark.timeout(300)
@pytest.mark.parametrize('name,reply', BAD_NAME_REPLIES,
                         ids=['slash', 'space', 'dot', 'hyphen', 'cjk', 'too long', 'reserved'])
@pytest.mark.parametrize('argv', BAD_NAME_ARGV, ids=lambda a: ' '.join(a))
def test_a_bad_name_gets_the_one_reply_from_every_command_gh_373(box, argv, name, reply):
    seed(box)
    assert box.run('use', 'tok').returncode == 0
    before = state_files(box.state)
    result = box.run(*[a.format(n=name) for a in argv])
    assert result.returncode == 1, (result.stdout, result.stderr)
    # rm takes the pre-#373 range, so its length refusal names rm's own bound,
    # not MaxNameLen's (#551); every other verb still says 200.
    if argv[0] == 'rm':
        reply = reply.replace('at most 200', 'at most 250')
    # The reply names the words that could be the typo, as the no-profile reply
    # does (#228), so a bad name still cannot hide the profiles that exist.
    assert result.stderr == 'ccmorph: ' + reply + '. Profiles: gw tok work\n', result.stderr
    assert result.stdout == '', result.stdout
    assert state_files(box.state) == before
    assert box.log() == '', box.log()


@pytest.mark.parametrize('argv', BAD_NAME_ARGV, ids=lambda a: ' '.join(a))
def test_a_leading_hyphen_word_gets_the_one_reply_gh_373(box, argv):
    seed(box)
    assert box.run('use', 'tok').returncode == 0
    before = state_files(box.state)
    result = box.run(*[a.format(n='-x') for a in argv])
    assert result.returncode == 1, (result.stdout, result.stderr)
    assert result.stderr == ("ccmorph: invalid profile name '-x': " + NAME_RULE
                             + '. Profiles: gw tok work\n'), result.stderr
    assert result.stdout == '', result.stdout
    assert state_files(box.state) == before
    # -x in run's profile slot must not reach a launch (the stub logs every call).
    assert box.log() == '', box.log()


# A short word led by one of Claude Code's own short options is Claude's: the
# rest is that option's value (-nTitle, -dapi) or more of its flags (-pc), so it
# passes through untouched, a profile named or not (INTENT promise 6). A lone -
# was forwarded before #373 and still is.
@pytest.mark.parametrize('argv, forwarded', [
    (('-nTitle', '-p', 'hello'), 'ARGS [-nTitle] [-p] [hello]'),
    (('tok', '-nTitle', '-p', 'hello'), 'ARGS [-nTitle] [-p] [hello]'),
    (('-dapi', '-p', 'hello'), 'ARGS [-dapi] [-p] [hello]'),
    (('-pc',), 'ARGS [-pc]'),
    (('-',), 'ARGS [-]'),
], ids=['attached value', 'attached value after a profile', 'attached optional value',
        'combined flags', 'lone dash'])
def test_a_native_short_option_with_more_attached_still_launches_gh_373(box, argv, forwarded):
    seed(box)
    assert box.run('use', 'tok').returncode == 0
    out = box.run('run', *argv)
    assert out.returncode == 0, out.stderr
    assert 'invalid profile name' not in out.stderr, out.stderr
    assert forwarded in box.log(), box.log()


# A short option Claude Code's own help lists is Claude's too, though it is not
# one of the documented ones the stubbed runs fall back to.
def test_a_short_option_from_claudes_help_still_launches_gh_373(box):
    seed(box)
    assert box.run('use', 'tok').returncode == 0
    claude = box.home / 'bin/claude'
    claude.write_text(claude.read_text().replace(
        '[ "$1" = --help ] && exit 0\n',
        "[ \"$1\" = --help ] && printf 'Options:\\n  -q, --quiet  Hush\\n' && exit 0\n"))
    out = box.run('run', '-qx', '-p', 'hello')
    assert out.returncode == 0, out.stderr
    assert 'ARGS [-qx] [-p] [hello]' in box.log(), box.log()
    refused = box.run('run', '-x')
    assert refused.returncode == 1, refused.stderr
    assert "invalid profile name '-x'" in refused.stderr, refused.stderr


@pytest.mark.parametrize('argv', [
    ['rm', ''], ['mv', ''], ['mv', '', 'x'], ['mv', 'x', ''], ['cred', ''], ['cred', '-i'],
    ['models', ''], ['probe', ''],
], ids=lambda a: repr(a))
def test_a_left_out_name_keeps_the_usage_line_gh_373(box, argv):
    seed(box)
    page = box.run('help', argv[0])
    assert page.returncode == 0, page.stderr
    usage = page.stdout.splitlines()[0]
    assert usage.startswith('Usage: '), usage
    result = box.run(*argv)
    assert result.returncode == 1, (result.stdout, result.stderr)
    assert 'usage: ' + usage[len('Usage: '):] in result.stderr, result.stderr
    assert 'invalid profile name' not in result.stderr


@pytest.mark.parametrize('flag', ['--filtered', '--filtered-json'])
def test_models_with_only_a_mode_flag_is_a_left_out_profile_gh_373(box, flag):
    seed(box)
    result = box.run('models', flag)
    out = result.stdout + result.stderr
    assert result.returncode != 0, out
    assert 'invalid profile name' not in out
    assert 'model listing requires' not in out
    assert 'usage:' not in out


# --- a help flag anywhere is help; a word too many is refused ---------------

def state_files(root):
    return {str(p.relative_to(root)): p.read_bytes()
            for p in sorted(root.rglob('*')) if p.is_file()}


HELP_ANYWHERE = [
    ['rm', 'gw', '--help'], ['rm', 'gw', '-h'], ['use', 'tok', '-h'],
    ['login', 'gw', '--help'], ['cred', 'gw', '--help'], ['inspect', 'gw', '-h'],
    ['context', 'gw', 'm', '--help'], ['models', 'gw', '--help'],
    ['doctor', 'gw', '--help'], ['quota', 'gw', '--help'], ['config', 'gw', '--help'],
    ['get', 'gw', '--help'], ['set', 'gw', 'model', '--help'], ['mv', 'gw', 'new', '--help'],
    ['hop', 'gw', '--help'], ['add', 'new', '--help'], ['list', '--help'],
    ['update', 'v1', '--help'], ['uninstall', '--help'], ['version', '--help'],
    ['help', 'rm', '--help'], ['run', '--help'], ['run', '-h'],
    pytest.param(['profile', '--help'], id='profile-help-issue-413'),
    pytest.param(['profile', '-h'], id='profile-short-help-issue-413'),
]


@pytest.mark.parametrize('argv', HELP_ANYWHERE, ids=lambda a: ' '.join(a))
def test_a_help_flag_anywhere_prints_help_and_changes_nothing(box, argv):
    # The issue: `ccmorph rm gw --help` deleted gw, `ccmorph cred gw --help`
    # printed the key, and use/login changed state. Help must win wherever the
    # flag sits, before secureDirs or any verb runs.
    seed(box)
    assert box.run('use', 'tok').returncode == 0
    before = state_files(box.state)
    result = box.run(*argv)
    assert result.returncode == 0, result.stderr
    assert result.stdout.startswith('Usage: ccmorph ' + argv[0]), result.stdout
    assert state_files(box.state) == before
    assert box.active == 'tok'
    assert 'canary-key\nbase_url=https://gw.example.invalid\n' not in result.stdout + result.stderr
    assert box.log() == ''


VERB_ARITY = [('list', 0), ('use', 1), ('cred', 1), ('inspect', 1), ('context', 3),
              ('models', 2), ('rm', 1), ('mv', 2), ('get', 2), ('set', 3), ('config', 1),
              ('add', 1), ('login', 1), ('hop', 1), ('quota', 2), ('doctor', 2),
              ('update', 1), ('uninstall', 0), ('profile', 0)]


@pytest.mark.parametrize('verb,n', VERB_ARITY, ids=lambda v: str(v))
def test_a_word_after_the_arguments_is_refused_with_the_help_pages_usage(box, verb, n):
    # The issue's second half: `ccmorph rm gw tok` was read as `rm gw`. One word
    # beyond what a command takes is refused before anything runs, named in the
    # message, with the same usage line its help page prints.
    seed(box)
    assert box.run('use', 'tok').returncode == 0
    page = box.run('help', verb)
    assert page.returncode == 0, page.stderr
    usage = page.stdout.splitlines()[0]
    assert usage.startswith('Usage: '), usage
    argv = [verb, *['gw', 'tok', 'x'][:n], 'extra9']
    before = state_files(box.state)
    result = box.run(*argv)
    assert result.returncode == 2, result.stderr
    assert "unexpected argument 'extra9'" in result.stderr
    assert 'usage: ' + usage[len('Usage: '):] in result.stderr
    assert state_files(box.state) == before
    assert box.active == 'tok'


WRONG_ARGUMENT = [
    ['models', 'gw', '--bogus'], ['doctor', 'gw', 'tok'], ['quota', 'gw', 'tok'],
    ['get', 'gw', 'bogus'], ['set', 'gw', 'bogus'], ['config', 'gw', 'extra9'],
    ['login', 'gw', 'extra9'], ['inspect', 'gw', 'extra9'], ['hop', 'gw', 'extra9'],
    ['cred', 'gw', 'extra9'], ['mv', 'gw'], ['context', 'gw', 'm', 'x', 'extra9'], ['rm'],
]


@pytest.mark.parametrize('argv', WRONG_ARGUMENT, ids=lambda a: ' '.join(a))
def test_a_wrong_argument_names_the_help_pages_usage(box, argv):
    # Every rejected shape prints the same usage line its help page does, so
    # the correction cannot drift from the documentation.
    seed(box)
    assert box.run('use', 'tok').returncode == 0
    page = box.run('help', argv[0])
    assert page.returncode == 0, page.stderr
    usage = page.stdout.splitlines()[0]
    assert usage.startswith('Usage: '), usage
    before = state_files(box.state)
    result = box.run(*argv)
    assert result.returncode != 0, (result.stdout, result.stderr)
    assert 'usage: ' + usage[len('Usage: '):] in result.stderr, result.stderr
    assert state_files(box.state) == before


# --- router: help never acts, an unknown word is refused (#784) -------------

def router_usage(box):
    page = box.run('help', 'router')
    assert page.returncode == 0, page.stderr
    return 'usage: ' + page.stdout.splitlines()[0][len('Usage: '):]


ROUTER_HELP = [
    ['router', '--help'], ['router', '-h'], ['router', 'on', '--help'], ['router', 'on', '-h'],
    ['router', 'off', '--help'], ['router', 'status', '--help'], ['router', 'on', 'extra9', '--help'],
    ['router', 'report', '--since', '1h', '--help'],
]


@pytest.mark.parametrize('enabled', [None, False, True], ids=['fresh', 'off', 'on'])
@pytest.mark.parametrize('argv', ROUTER_HELP, ids=lambda a: ' '.join(a))
def test_router_help_prints_the_router_page_and_changes_nothing(box, argv, enabled):
    # #784: help asked before a state-changing word used to act, and the bare
    # help flag used to print a one-line usage error. Help must win, change
    # nothing, and answer before secureDirs provisions any state.
    box.env['XDG_STATE_HOME'] = str(box.home / '.local/state')
    seed(box)
    assert box.run('use', 'tok').returncode == 0
    if enabled is not None:
        assert box.run('router', 'on' if enabled else 'off').returncode == 0
    before = state_files(box.state)
    result = box.run(*argv)
    assert result.returncode == 0, result.stderr
    assert result.stdout.startswith('Usage: ccmorph router '), result.stdout
    assert state_files(box.state) == before
    assert (box.state / 'router.json').exists() == (enabled is not None)
    assert box.log() == ''


ROUTER_DISPATCH_HELP = [
    ['router', 'dispatch', '--help'], ['router', 'dispatch', '-h'],
    ['router', 'dispatch', 'fix the parser', '--tier', '-h'],
    ['router', 'dispatch', '--profile', '--help', '--', '--tools', 'Read'],
]


@pytest.mark.parametrize('argv', ROUTER_DISPATCH_HELP, ids=lambda a: ' '.join(a))
def test_router_dispatch_help_prints_its_flags_and_runs_nothing(box, argv):
    # #784: dispatch's own page, answered before a brief is routed or reserved.
    box.env['XDG_STATE_HOME'] = str(box.home / '.local/state')
    seed(box)
    assert box.run('use', 'tok').returncode == 0
    before = state_files(box.state)
    result = box.run(*argv)
    assert result.returncode == 0, result.stderr
    assert result.stdout.startswith('usage: ccmorph router dispatch '), result.stdout
    assert '--no-decider' in result.stdout
    assert state_files(box.state) == before
    assert not (box.home / '.local/state/ccmorph/router').exists()
    assert box.log() == ''


def test_router_dispatch_help_after_the_delimiter_is_the_workers(box):
    # #784: after -- the words are the worker's claude flags (INTENT 6), so a
    # --help there is not the router's page. GH-971: no task either, so the
    # refusal is the missing task's with the usage line, and stdout stays empty.
    box.env['XDG_STATE_HOME'] = str(box.home / '.local/state')
    seed(box)
    result = box.run('router', 'dispatch', '--', '--help')
    assert 'usage: ccmorph router dispatch' not in result.stdout
    assert not result.stdout.startswith('Usage: ccmorph router'), result.stdout
    assert result.stdout == '', result.stdout
    assert 'ccmorph: router: dispatch needs a task: give it as words or on stdin' in result.stderr, result.stderr
    assert 'usage: ccmorph router [on|off|status|dispatch [--dry-run]|accept|report]' in result.stderr
    assert result.returncode == 2


def test_router_dispatch_never_reads_a_terminal_and_refuses_an_empty_task(box):
    """GH-971: `router dispatch` with no task read stdin silently. On a
    terminal it looked hung — no prompt, no usage line, Ctrl-C the only way
    out — and on EOF it routed the empty task and printed a real pick as if
    asked. A missing task is refused at once, and a terminal is never read."""
    box.env['XDG_STATE_HOME'] = str(box.home / '.local/state')
    seed(box)
    master, slave = pty.openpty()
    try:
        # A read of the terminal would hang: the shared bound ends it as a failure.
        result = subprocess.run(
            [str(ROOT / 'bin/ccmorph'), 'router', 'dispatch', '--dry-run'],
            env=box.env, stdin=slave, capture_output=True, text=True, timeout=HANG_TIMEOUT)
    finally:
        os.close(slave)
        os.close(master)
    assert result.returncode == 2, (result.stdout, result.stderr)
    assert result.stdout == '', result.stdout
    assert 'dispatch needs a task: give it as words or on stdin' in result.stderr, result.stderr
    # The same refusal on an EOF that no person typed into.
    result = box.run('router', 'dispatch', '--dry-run')
    assert result.returncode == 2 and result.stdout == '', (result.stdout, result.stderr)
    assert 'dispatch needs a task' in result.stderr, result.stderr


ROUTER_REFUSED = [
    (['router', 'status', '--bogus'], "unknown option '--bogus'"),
    (['router', '--bogus'], "unknown option '--bogus'"),
    (['router', 'bogus'], "unexpected argument 'bogus'"),
    (['router', 'status', 'extra9'], "unexpected argument 'extra9'"),
    (['router', 'on', 'extra9'], "unexpected argument 'extra9'"),
    (['router', 'on', '--bogus'], "unknown option '--bogus'"),
    (['router', 'off', 'extra9'], "unexpected argument 'extra9'"),
    (['router', 'report', '--bogus'], "unknown option '--bogus'"),
    (['router', 'report', 'extra9'], "unexpected argument 'extra9'"),
    (['router', 'report', '--since', '1h', '--bogus'], "unknown option '--bogus'"),
    (['router', 'report', '--since'], '--since needs a value'),
    (['router', 'report', '--since', '--bogus'], "--since needs a value, not the option '--bogus'"),
    (['router', 'dispatch', '--bogus', 'fix the parser'], "unknown option '--bogus'"),
    (['router', 'dispatch', 'fix the parser', '--bogus'], "unknown option '--bogus'"),
    (['router', 'dispatch', '--tier=top', 'fix the parser'], "unknown option '--tier=top'"),
    (['router', 'dispatch', 'fix the parser', '--tier'], '--tier needs a value'),
    (['router', 'dispatch', '--profile', '--dry-run', 'fix the parser'],
     "--profile needs a value, not the option '--dry-run'"),
    (['router', 'dispatch', '--timeout', '--bogus', 'fix the parser'],
     "--timeout needs a value, not the option '--bogus'"),
    (['router', 'dispatch', 'fix the parser', '--timeout'], '--timeout needs a value'),
    (['router', 'dispatch', '--timeout', '--', 'fix the parser'], '--timeout needs a value'),
    (['router', 'dispatch', '--timeout', 'x', 'fix the parser'], '--timeout has invalid value "x"'),
]


@pytest.mark.parametrize('enabled', [None, True], ids=['fresh', 'on'])
@pytest.mark.parametrize('argv,message', ROUTER_REFUSED, ids=[' '.join(a) for a, _ in ROUTER_REFUSED])
def test_router_refuses_a_word_it_does_not_take_and_changes_nothing(box, argv, message, enabled):
    # #784: an unknown option or a word too many used to be ignored (status,
    # report) or act (on, off) and exit 0. It must exit 2, name the word, print
    # the help page's usage line, and change nothing.
    box.env['XDG_STATE_HOME'] = str(box.home / '.local/state')
    seed(box)
    assert box.run('use', 'tok').returncode == 0
    if enabled is not None:
        assert box.run('router', 'on').returncode == 0
    usage = router_usage(box)
    before = state_files(box.state)
    result = box.run(*argv)
    assert result.returncode == 2, (result.stdout, result.stderr)
    assert message in result.stderr, result.stderr
    assert usage in result.stderr, result.stderr
    assert result.stdout == ''
    assert state_files(box.state) == before
    assert not (box.home / '.local/state/ccmorph/router/ledger.jsonl').exists()
    assert box.log() == ''


def test_router_on_off_and_status_still_act(box):
    # #784's guard: refusing bad words must not refuse the valid ones.
    box.env['XDG_STATE_HOME'] = str(box.home / '.local/state')
    seed(box)
    on = box.run('router', 'on')
    assert on.returncode == 0 and on.stdout.startswith('Router on.'), on.stdout
    assert json.loads((box.state / 'router.json').read_text())['enabled'] is True
    assert box.run('router', 'status').stdout.startswith('Router on (')
    off = box.run('router', 'off')
    assert off.returncode == 0, off.stderr
    assert json.loads((box.state / 'router.json').read_text())['enabled'] is False
    assert box.run('router').stdout.startswith('Router off (')


# --- status answers "should the router be ON for these profiles?" ------------

def _router_state(box):
    return box.home / '.local/state/ccmorph/router'


def _api_conf(model, base='https://api.test'):
    return f'type=apikey\nbase_url={base}\nmodel={model}\n'


def _window(used, models=None):
    # Half of the 5h window has elapsed (resets in 9000 of 18000 s), so slack
    # is 100 * (.5 - used): .4 is +10 and .2 is +30 points.
    w = {'id': '5h', 'used': used, 'resets_at': int(time.time()) + 9000}
    if models:
        w['models'] = models
    return w


def _seed_status_fixture(box, confs, entries=(), cfg=None, prices=None):
    """The status fixture: its own profile root and XDG state root, a fresh
    stored quota snapshot (so status never sweeps), and a decider address at
    loopback that only the fixture names — a preview must not call it."""
    for name, text in confs.items():
        box.conf(name, text)
    config = {'decider': {'url': 'http://127.0.0.1:1'}}
    config.update(cfg or {})
    (box.state / 'router.json').write_text(json.dumps(config))
    router = _router_state(box)
    router.mkdir(parents=True, exist_ok=True)
    (router / 'quota.json').write_text(
        json.dumps({'read_at': time.time(), 'entries': list(entries)}))
    if prices is not None:
        (box.home / '.local/state/ccmorph/prices-owned-any.json').write_text(json.dumps(prices))


def _case_higher_slack(box):
    _seed_status_fixture(box, {
        'asub': 'type=sub\n',
        'zsub': 'type=sub\n',
        'agw': _api_conf('gpt-test'),
    }, [
        {'profile': 'asub', 'windows': [_window(.4)]},
        {'profile': 'zsub', 'windows': [_window(.2)]},
    ])
    return 'zsub'


def _case_free(box):
    _seed_status_fixture(box, {
        'asub': 'type=sub\n',
        'zfree': _api_conf('gemini-test', 'https://free.test'),
    }, [{'profile': 'asub', 'windows': [_window(.2)]}],
        cfg={'profiles': {'zfree': {'class': 'free'}}})
    return 'zfree'


def _case_configured_order(box):
    _seed_status_fixture(box, {
        'asub': 'type=sub\n',
        'zfree': _api_conf('gemini-test', 'https://free.test'),
    }, [{'profile': 'asub', 'windows': [_window(.2)]}],
        cfg={'order': ['sonnet'],
             'profiles': {'zfree': {'class': 'free'}}})
    return 'asub'


def _case_ahead_of_pace(box):
    _seed_status_fixture(box, {
        'asub': 'type=sub\n',
        'zapi': _api_conf('gpt-test'),
    }, [{'profile': 'asub', 'windows': [_window(.8)]}])
    return 'asub'


def _case_unread_subscription(box):
    _seed_status_fixture(box, {
        'asub': 'type=sub\n',
        'zapi': _api_conf('gpt-test'),
        'zbudget': 'type=apikey\nbase_url=https://budget.test\nmodel=gpt-test\nmonthly_budget_usd=20\n',
    })
    return 'asub'


def _case_unread_budget_and_api(box):
    _seed_status_fixture(box, {
        'aapi': _api_conf('gpt-test'),
        'zbudget': 'type=apikey\nbase_url=https://budget.test\nmodel=gpt-test\nmonthly_budget_usd=20\n',
    })
    return 'aapi'


def _case_only_mid_empty(box):
    _seed_status_fixture(box, {'asub': 'type=sub\n'},
                         [{'profile': 'asub', 'windows': [_window(.2)]}],
                         cfg={'only': {'mid': []}})
    return 'none — no matching profile'


def _case_skipped_profiles(box):
    # Every one of these would rank first on class (free) or would tie the
    # winner; each is skipped for a different reason. zsub remains eligible.
    router = _router_state(box)
    (router / 'unavailable').mkdir(parents=True, exist_ok=True)
    digest = hashlib.sha256(b'cfree').hexdigest()
    until = datetime.datetime.now(datetime.timezone.utc) + datetime.timedelta(hours=1)
    (router / 'unavailable' / f'{digest}.json').write_text(
        json.dumps({'until': until.timestamp()}))
    _seed_status_fixture(box, {
        'afree': _api_conf('gemini-test', 'https://free.test'),
        'bfree': _api_conf('gemini-test', 'https://free.test'),
        'cfree': _api_conf('gemini-test', 'https://free.test'),
        'dfree': 'type=apikey\nbase_url=https://model-less.test\n',
        'zsub': 'type=sub\n',
    }, [{'profile': 'zsub', 'windows': [_window(.2)]}],
        cfg={'profiles': {
            'afree': {'class': 'free', 'reserved': True},
            'bfree': {'class': 'free', 'disabled': True},
            'cfree': {'class': 'free'},
            'dfree': {'class': 'free'},
        }})
    return 'zsub'


def _case_opus_only_spent(box):
    _seed_status_fixture(box, {
        'asub': 'type=sub\n',
        'zapi': _api_conf('gpt-test'),
    }, [{'profile': 'asub', 'windows': [_window(.2), _window(1.0, models=['opus'])]}])
    return 'asub'


def _case_two_api_prices(box):
    _seed_status_fixture(box, {
        'apricier': _api_conf('claude-test'),
        'zcheap': _api_conf('gpt-test'),
    }, prices={
        'host': 'owned:any',
        'fetched': int(time.time()),
        'models': {
            'claude-test': {'input': 10, 'output': 10},
            'gpt-test': {'input': 1, 'output': 1},
        },
    })
    return 'zcheap'


STATUS_PREVIEW_CASES = [
    ('higher slack wins', _case_higher_slack),
    ('free wins by class', _case_free),
    ('configured order beats a free class', _case_configured_order),
    ('ahead of pace still beats per-call', _case_ahead_of_pace),
    ('unread subscription beats api and budget', _case_unread_subscription),
    ('unread budget ties api, name decides', _case_unread_budget_and_api),
    ('empty only-mid excludes everything', _case_only_mid_empty),
    ('reserved disabled backed-off model-less lose', _case_skipped_profiles),
    ('opus-only spent window is not a sonnet pick', _case_opus_only_spent),
    ('cheaper api wins on price, later row', _case_two_api_prices),
]


def _profile_rows(lines):
    rows = {}
    for i, line in enumerate(lines):
        # The table pads the name and class columns to 12 characters each; a
        # legend sentence that happens to contain a class word does not.
        if not line.startswith('  ') or len(line) < 27:
            continue
        name, cls = line[2:14].strip(), line[15:27].strip()
        if name and cls in ('free', 'subscription', 'budget', 'api'):
            rows[name] = i
    return rows


def _decision_indexes(lines):
    return [i for i, line in enumerate(lines) if 'picks in order:' in line]


def _decision_line(out):
    lines = out.splitlines()
    at = _decision_indexes(lines)
    assert len(at) == 1, f'the priority line must be unique:\n{out}'
    return lines[at[0]]


def _check_status_page(out, expected, on):
    """#1212: one priority line, after every row and before the legend, naming
    the first pick the selector makes for the stated writing/mid preview; the
    legend ties a positive slack to the priority it feeds."""
    lines = out.splitlines()
    at = _decision_indexes(lines)
    assert len(at) == 1, f'the priority line must be unique:\n{out}'
    at = at[0]
    line = lines[at]
    rows = _profile_rows(lines)
    assert rows, f'the status screen prints no profile rows:\n{out}'
    assert at > max(rows.values()), f'the priority line must follow every row:\n{out}'
    legends = [i for i, l in enumerate(lines) if l.startswith('legend:')]
    assert legends, f'the status screen prints no legend:\n{out}'
    assert at < legends[0], f'the priority line must precede the legend:\n{out}'
    word = 'first pick now' if on else 'first pick if enabled'
    assert f'{word} (writing/mid, no decider): {expected}' in line, line
    if not on:
        assert 'first pick now' not in line, line
    if expected != 'none — no matching profile':
        assert expected in rows, f'the expected pick has no table row:\n{out}'
    flat = ' '.join(' '.join(lines[legends[0]:]).split())
    assert ('The subscription furthest behind its pace has the largest positive slack.' in flat), \
        f'the legend does not tie a positive slack to the routing priority:\n{out}'
    assert ('After class and slack, lower estimated model cost breaks ties '
            '(free models prefer the task\'s family first).') in flat, \
        f'the legend does not explain the price tie-break:\n{out}'
    assert 'Actual picks also depend on the task and session.' in flat, \
        f'the legend overstates the preview:\n{out}'
    assert 'the tightest quota or budget window\'s elapsed share minus its used share' in flat, \
        f'the legend lost the slack formula:\n{out}'
    return line


@pytest.mark.parametrize('case', STATUS_PREVIEW_CASES, ids=[c[0] for c in STATUS_PREVIEW_CASES])
def test_router_status_decision_1212(box, case):
    """#1212: status was a glossary. It now states the selector's order and the
    first pick for a stated preview, so ON can be judged from the tool's own
    screen; the pick reuses task-aware selection without the write/network
    path a dispatch takes."""
    _, setup = case
    box.env['XDG_STATE_HOME'] = str(box.home / '.local/state')
    box.env.pop('MODEL_WINDOW_PROFILE_CONF', None)
    expected = setup(box)
    roots = (box.state, box.home / '.local/state')
    router = _router_state(box)

    on = box.run('router', 'on')
    assert on.returncode == 0, on.stderr
    pages = {}
    for argv in (('router', 'status'), ('router',)):
        before = tuple(state_files(root) for root in roots)
        result = box.run(*argv)
        after = tuple(state_files(root) for root in roots)
        assert result.returncode == 0, (argv, result.stderr)
        assert before == after, f'{argv} changed state: {set(after[0]) ^ set(before[0]) | set(after[1]) ^ set(before[1])}'
        assert box.log() == '', box.log()
        assert not (router / 'labels').exists(), f'{argv} wrote a label cache'
        assert not (router / 'ledger.jsonl').exists(), f'{argv} wrote a ledger'
        _check_status_page(result.stdout, expected, on=True)
        pages[argv] = result.stdout
    assert (_decision_line(pages[('router', 'status')])
            == _decision_line(pages[('router',)])), 'explicit and bare status disagree'

    # The table itself is the walking surface the issue quoted: the higher
    # slack sits on the later row, and an Opus-only spent window lowers the
    # subscription's table pace without taking its Sonnet out of the preview.
    if case[0] == 'higher slack wins':
        text = pages[('router', 'status')]
        rows = {name: line for line in text.splitlines()
                for name in ('asub', 'zsub') if line.startswith(f'  {name} ')}
        assert '+10.0' in rows['asub'] and '+30.0' in rows['zsub'], rows
        assert text.index(rows['zsub']) > text.index(rows['asub']), rows
    if case[0] == 'opus-only spent window is not a sonnet pick':
        text = pages[('router', 'status')]
        assert '-50.0' in next(l for l in text.splitlines() if l.startswith('  asub ')), text
    if case[0] == 'cheaper api wins on price, later row':
        text = pages[('router', 'status')]
        assert text.index('  zcheap ') > text.index('  apricier '), \
            f'the price case must put the cheaper pick on the later row:\n{text}'

    off = box.run('router', 'off')
    assert off.returncode == 0, off.stderr
    for argv in (('router', 'status'), ('router',)):
        before = tuple(state_files(root) for root in roots)
        result = box.run(*argv)
        after = tuple(state_files(root) for root in roots)
        assert result.returncode == 0, (argv, result.stderr)
        assert before == after, f'{argv} changed state while OFF'
        _check_status_page(result.stdout, expected, on=False)

    # The preview is the existing selector, not a second one: the same
    # writing/mid task through dispatch's dry-run decides the same profile.
    # The dry-run reserves a route and writes labels, so it stays outside the
    # status state-diff windows above.
    if expected != 'none — no matching profile':
        dry = box.run('router', 'dispatch', '--dry-run', '--no-decider', '--json',
                      '--kind', 'writing', '--tier', 'mid', 'summarize notes')
        assert dry.returncode == 0, dry.stderr
        assert json.loads(dry.stdout)['pick']['profile'] == expected, dry.stdout


def test_router_status_legend_links_pace_to_priority_1212(box):
    """The legend closes the loop from the arithmetic to the decision: the
    subscription furthest behind its pace has the largest positive slack, and
    the formula and class/pace/skip-mark vocabulary it already taught stay."""
    box.env['XDG_STATE_HOME'] = str(box.home / '.local/state')
    box.env.pop('MODEL_WINDOW_PROFILE_CONF', None)
    _seed_status_fixture(box, {
        'asub': 'type=sub\n',
        'agw': _api_conf('gpt-test'),
    }, [{'profile': 'asub', 'windows': [_window(.2)]}])
    out = box.run('router', 'status')
    assert out.returncode == 0, out.stderr
    lines = out.stdout.splitlines()
    legends = [i for i, line in enumerate(lines) if line.startswith('legend:')]
    assert legends, out.stdout
    flat = ' '.join(' '.join(lines[legends[0]:]).split())
    for kept in (
        'The subscription furthest behind its pace has the largest positive slack.',
        "the tightest quota or budget window's elapsed share minus its used share",
        'free (no plan)', 'subscription (a paid plan)', 'budget (a',
        'api (a key billed per call)', 'not quota-paced',
        'reserved keeps it for you alone, disabled is off, unavailable is in a backoff',
    ):
        assert kept in flat, (kept, out.stdout)


def test_router_status_with_no_profiles_keeps_no_decision_or_legend_1212(box):
    box.env['XDG_STATE_HOME'] = str(box.home / '.local/state')
    box.env.pop('MODEL_WINDOW_PROFILE_CONF', None)
    out = box.run('router', 'status')
    assert out.returncode == 0, out.stderr
    assert 'picks in order:' not in out.stdout, out.stdout
    assert 'legend:' not in out.stdout, out.stdout


def _seed_skip_fixture(box, confs, cfg=None, unavailable=(), entries=()):
    """The issue's walk as a fixture: profiles whose saved models are what the
    router sees, a fresh quota snapshot (no sweep), and a `ccmorph` sentinel on
    PATH that logs every worker run, so a refusal that started a worker would
    leave a log line. `unavailable` names backoff keys — a profile ('p') or a
    model ('p/m') — held open for an hour."""
    _seed_status_fixture(box, confs, entries=entries, cfg=cfg)
    router = _router_state(box)
    (router / 'unavailable').mkdir(parents=True, exist_ok=True)
    until = datetime.datetime.now(datetime.timezone.utc) + datetime.timedelta(hours=1)
    for key in unavailable:
        digest = hashlib.sha256(key.encode()).hexdigest()
        (router / 'unavailable' / f'{digest}.json').write_text(
            json.dumps({'until': until.timestamp()}))
    worker = box.home / 'bin/ccmorph'
    worker.write_text('#!/bin/sh\necho "run $*" >> "$HOME/worker.log"\n')
    worker.chmod(worker.stat().st_mode | stat.S_IXUSR)


def _case1282_model_less(box):
    # The issue's exact screen: one API-key gateway, no saved model anywhere.
    _seed_skip_fixture(box, {'r2': 'type=apikey\nbase_url=https://api.test\n'})
    return {'pick': None, 'skips': ['r2 — no model saved yet'],
            'drops': ['r2: no model saved yet'],
            'absent': ['no available profile serves'], 'check_off': True}


def _case1282_tier_mismatch(box):
    # The issue's second screen: a saved model, but not the task's tier.
    _seed_skip_fixture(box, {'r2': 'type=apikey\nbase_url=https://api.test\nmodel=claude-haiku-4-5\n'})
    return {'pick': None,
            'skips': ['r2 — its model claude-haiku-4-5 is a small tier; this task wants mid'],
            'drops': ['r2/claude-haiku-4-5: not mid tier'],
            'absent': ['no available profile serves', 'no model saved yet']}


def _case1282_usable_alongside(box):
    # A usable profile next to a model-less one: the skip is named and the
    # pick is still the usable one.
    _seed_skip_fixture(box, {
        'r2': 'type=apikey\nbase_url=https://api.test\n',
        'zsub': 'type=sub\n',
        'agw': _api_conf('gpt-test'),
    })
    return {'pick': 'zsub', 'status_absent': ['skipped: zsub', 'skipped: agw'], 'skips': ['r2 — no model saved yet'],
            'absent': ['zsub — no model']}


def _case1282_aliases_are_not_model_less(box):
    # A native subscription and a gateway whose tier alias supplies a usable
    # model without a model= line: neither is model-less.
    _seed_skip_fixture(box, {
        'asub': 'type=sub\n',
        'agw': 'type=apikey\nbase_url=https://gw.test\nenv.ANTHROPIC_DEFAULT_SONNET_MODEL=gpt-test\n',
    })
    return {'pick': 'asub', 'skips': [], 'absent': ['no model saved yet']}


def _case1282_known_models_without_default(box):
    gateway = {'type': 'apikey', 'base_url': 'https://api.test'}
    fields = dict.fromkeys(('type', 'base_url', 'provider', 'adapter', 'api_key', 'token'), '')
    fields.update(gateway)
    route = hashlib.sha256(json.dumps(fields, sort_keys=True).encode()).hexdigest()
    discovered = json.dumps({'route': route, 'models': {'gpt-test': 100000}})
    _seed_skip_fixture(box, {
        'agw': f'type=apikey\nbase_url=https://api.test\ncontext_discovered={discovered}\n',
        'codex': 'type=provider\nprovider=codex\n',
        'r2': 'type=apikey\nbase_url=https://r2.test\n',
    })
    return {'pick': 'codex', 'skips': ['r2 — no model saved yet'],
            'status_absent': ['skipped: agw', 'skipped: codex']}


def _case1282_excluded_model(box):
    # The model IS saved — the profile's own exclusion hides it. Calling that
    # "no model saved yet" would send the person to save a model they saved.
    _seed_skip_fixture(box, {
        'r2': 'type=apikey\nbase_url=https://api.test\nmodel=gpt-test\nexcluded_models=gpt-test\n',
    })
    return {'pick': None, 'skips': ['r2 — its model gpt-test is excluded from the profile'],
            'drops': ['r2/gpt-test: excluded from the profile'],
            'absent': ['no model saved yet']}


def _case1282_disabled_model(box):
    _seed_skip_fixture(box, {'r2': 'type=apikey\nbase_url=https://api.test\nmodel=gpt-test\n'},
                       cfg={'disabled_models': ['gpt-test']})
    return {'pick': None, 'skips': ['r2 — its model gpt-test is disabled in router.json'],
            'drops': ['r2/gpt-test: disabled in router.json'],
            'absent': ['no model saved yet']}


def _case1282_profile_disabled_model(box):
    _seed_skip_fixture(box, {'r2': _api_conf('gpt-test')},
                       cfg={'profiles': {'r2': {'disabled_models': ['gpt-test']}}})
    return {'pick': None, 'skips': ['r2 — its model gpt-test is disabled in router.json'],
            'drops': ['r2/gpt-test: disabled in router.json'],
            'absent': ['no model saved yet']}


def _case1282_advisor_model(box):
    _seed_skip_fixture(box, {'r2': 'type=apikey\nbase_url=https://api.test\nmodel=gpt-test\n'},
                       cfg={'advisor_only': ['gpt']})
    return {'pick': None, 'skips': ['r2 — its model gpt-test is advisor-only in router.json'],
            'drops': ['r2/gpt-test: advisor-only in router.json'],
            'absent': ['no model saved yet']}


def _case1282_backed_off_model(box):
    _seed_skip_fixture(box, {'r2': 'type=apikey\nbase_url=https://api.test\nmodel=gpt-test\n'},
                       unavailable=['r2/gpt-test'])
    return {'pick': None,
            'skips': ['r2 — its model gpt-test is in a backoff after a recent failure'],
            'drops': ['r2/gpt-test: in a backoff after a recent failure'],
            'absent': ['no model saved yet']}


def _case1282_skipped_profiles(box):
    # Reserved, disabled and backed-off profiles are the actual skips; the
    # billing class says nothing about them, and the pick (zsub) holds.
    _seed_skip_fixture(box, {
        'afree': 'type=apikey\nbase_url=https://a.test\nmodel=gpt-test\n',
        'bfree': 'type=apikey\nbase_url=https://b.test\nmodel=gpt-test\n',
        'cfree': 'type=apikey\nbase_url=https://c.test\nmodel=gpt-test\n',
        'zsub': 'type=sub\n',
    }, cfg={'profiles': {
        'afree': {'class': 'free', 'reserved': True},
        'bfree': {'class': 'free', 'disabled': True},
        'cfree': {'class': 'free'},
    }}, unavailable=['cfree'])
    return {'pick': 'zsub', 'skips': [
        'afree — reserved for your own sessions',
        'bfree — disabled in router.json',
        'cfree — in a backoff after a recent failure',
    ], 'drops': ['afree: reserved', 'bfree: disabled', 'cfree: unavailable']}


def _case1282_empty_only_list(box):
    _seed_skip_fixture(box, {'r2': 'type=apikey\nbase_url=https://api.test\nmodel=gpt-test\n'},
                       cfg={'only': {'mid': []}})
    return {'pick': None,
            'skips': ["r2 — its served models are off the mid tier's model list in router.json"],
            'drops': ["r2/gpt-test: outside the tier's model list"],
            'absent': ['no model saved yet']}


def _case1282_populated_only_list(box):
    _seed_skip_fixture(box, {'r2': _api_conf('gpt-test')}, cfg={'only': {'mid': ['other']}})
    return {'pick': None,
            'skips': ["r2 — its served models are off the mid tier's model list in router.json"],
            'drops': ["r2/gpt-test: outside the tier's model list"],
            'absent': ['no model saved yet']}


def _case1282_named_model(box):
    # An explicit --model that no profile serves is the caller's own pin, not
    # a missing saved model.
    _seed_skip_fixture(box, {'r2': 'type=apikey\nbase_url=https://api.test\nmodel=gpt-test\n'})
    return {'pick': None, 'status_pick': 'r2', 'status_skips': [], 'dry': ['--model', 'gpt-nope'],
            'skips': ['r2 — nothing it serves is the model you named'],
            'drops': ['r2/gpt-test: not the named model'],
            'absent': ['no model saved yet']}


def _case1282_named_family(box):
    # The post-selection family check explains itself by family name.
    _seed_skip_fixture(box, {'r2': 'type=apikey\nbase_url=https://api.test\nmodel=gpt-test\n'})
    return {'pick': None, 'status_pick': 'r2', 'status_skips': [], 'dry': ['--family', 'gemini'],
            'skips': ['r2 — none of its models is family gemini'],
            'drops': ['r2/gpt-test: not family gemini'],
            'absent': ['no model saved yet']}


def _case1282_named_profile(box):
    _seed_skip_fixture(box, {
        'r2': 'type=apikey\nbase_url=https://api.test\n',
        'zsub': 'type=sub\n',
    })
    return {'pick': None, 'status_pick': 'zsub', 'dry': ['--profile', 'r2'],
            'status_skips': ['r2 — no model saved yet'],
            'status_absent': ['skipped: zsub'],
            'skips': ['r2 — no model saved yet', 'zsub — not the profile named by --profile r2'],
            'drops': ['r2: no model saved yet', 'zsub: not the named profile']}


def _case1282_many_drops(box):
    # Fourteen profiles, each a one-model tier miss: past the explain list's
    # twelve-line cap, every skipped profile is still named.
    _seed_skip_fixture(box, {
        f'p{i:02d}': f'type=apikey\nbase_url=https://a{i}.test\nmodel=claude-haiku-4-5\n'
        for i in range(14)
    })
    return {'pick': None,
            'skips': [f'p{i:02d} — its model claude-haiku-4-5 is a small tier; this task wants mid'
                      for i in range(14)],
            'drops': ['p00/claude-haiku-4-5: not mid tier']}


SKIP_REASON_CASES = [
    ('a model-less gateway names itself', _case1282_model_less),
    ('a tier mismatch says which tiers', _case1282_tier_mismatch),
    ('a usable profile keeps its pick beside a skip', _case1282_usable_alongside),
    ('aliases without model= are not model-less', _case1282_aliases_are_not_model_less),
    ('discovery and fallback models remain routable', _case1282_known_models_without_default),
    ('an excluded model is not called unsaved', _case1282_excluded_model),
    ('a disabled model is not called unsaved', _case1282_disabled_model),
    ('a model disabled per profile is not called unsaved', _case1282_profile_disabled_model),
    ('an advisor-only model is not called unsaved', _case1282_advisor_model),
    ('a backed-off model is not called unsaved', _case1282_backed_off_model),
    ('reserved, disabled and backed-off profiles', _case1282_skipped_profiles),
    ('an empty only-list names itself', _case1282_empty_only_list),
    ('a populated only-list names itself', _case1282_populated_only_list),
    ('a named model the profiles lack', _case1282_named_model),
    ('a named family none serves', _case1282_named_family),
    ('another profile is outside the named profile', _case1282_named_profile),
    ('past twelve drops every profile is named', _case1282_many_drops),
]


@pytest.mark.parametrize('case', SKIP_REASON_CASES, ids=[c[0] for c in SKIP_REASON_CASES])
def test_router_skip_reasons_1282(box, case):
    """#1282: with one model-less profile `router status` said `none — no
    matching profile` and `router dispatch --dry-run` said only
    `family and tier`; neither named the profile or its actual eligibility
    decision. Every skipped profile is now named with the reason the selector
    really used, on the screen and in the refusal, without changing the pick,
    the state, or the exit codes."""
    _, setup = case
    box.env['XDG_STATE_HOME'] = str(box.home / '.local/state')
    box.env.pop('MODEL_WINDOW_PROFILE_CONF', None)
    want = setup(box)
    roots = (box.state, box.home / '.local/state')
    if want.get('check_off'):
        off = box.run('router', 'status')
        bare = box.run('router')
        assert off.returncode == bare.returncode == 0 and off.stdout == bare.stdout
        _check_status_page(off.stdout, 'none — no matching profile', on=False)
        assert 'skipped: r2 — no model saved yet' in off.stdout, off.stdout


    on = box.run('router', 'on')
    assert on.returncode == 0, on.stderr

    # Status: both spellings, before and after — the skip reason appears under
    # the preview line without touching the table, the decision or the state.
    pages = {}
    for argv in (('router', 'status'), ('router',)):
        before = tuple(state_files(root) for root in roots)
        result = box.run(*argv)
        after = tuple(state_files(root) for root in roots)
        assert result.returncode == 0, (argv, result.stderr)
        assert before == after, f'{argv} changed state'
        assert box.log() == '', box.log()
        _check_status_page(result.stdout,
                           want.get('status_pick') or want['pick'] or 'none — no matching profile', on=True)
        for skip in want.get('status_skips', want['skips']):
            assert f'  skipped: {skip}' in result.stdout, (skip, argv, result.stdout)
        for gone in want.get('absent', []):
            assert gone not in result.stdout, (gone, argv, result.stdout)
        for gone in want.get('status_absent', []):
            assert gone not in result.stdout, result.stdout
        pages[argv] = result.stdout
    assert pages[('router', 'status')] == pages[('router',)], 'explicit and bare status disagree'

    # Dry-run text carries the same named reasons; a refusal keeps exit 3 and
    # starts no worker, reserves no route, and writes nothing outside JSON.
    dry = ['router', 'dispatch', '--dry-run', '--no-decider', '--kind', 'writing', '--tier', 'mid']
    dry += want.get('dry', [])
    before = _route_bookkeeping(box)
    result = box.run(*dry, 'summarize notes')
    out = result.stdout
    for gone in want.get('absent', []):
        assert gone not in out + result.stderr, (gone, out, result.stderr)
    if want['pick'] is None:
        assert result.returncode == 3, (out, result.stderr)
        assert 'No available model fits this task.' in out, out
        for skip in want['skips']:
            assert skip in out, (skip, out)
    else:
        assert result.returncode == 0, (out, result.stderr)
        assert out.startswith('→ ' + want['pick']), out

    # The refusal is the same decision as JSON: the reason rides in dropped,
    # and nothing but JSON leaves stdout.
    result = box.run(*dry, '--json', 'summarize notes')
    assert result.returncode == (0 if want['pick'] else 3), (result.stdout, result.stderr)
    decision = json.loads(result.stdout)
    if want['pick'] is None:
        assert set(decision) == {'pick', 'task', 'shortlist', 'dropped', 'notes'}, decision
    for drop in want.get('drops', []):
        assert drop in decision['dropped'], (drop, decision['dropped'])

    # A real dispatch of the same refusal refuses the same way on stderr:
    # exit 1, no worker's stdout, no reservation.
    if want['pick'] is None:
        result = box.run('router', 'dispatch', '--no-decider', '--kind', 'writing', '--tier', 'mid',
                         *want.get('dry', []), 'summarize notes')
        assert result.returncode == 1, (result.stdout, result.stderr)
        assert result.stdout == '', result.stdout
        for skip in want['skips']:
            assert skip in result.stderr, (skip, result.stderr)
        assert not (box.home / 'worker.log').exists(), 'a refusal started a worker'
    assert _route_bookkeeping(box) == before, (before, _route_bookkeeping(box))


def _repair1282_missing_model(box):
    # The issue's screen: an API-key gateway with no saved model. The status
    # line carries the picker that fills it, and the refusal ends with it.
    _seed_skip_fixture(box, {'r2': 'type=apikey\nbase_url=https://api.test\n'})
    return {'status_skip': 'r2 — no model saved yet: ccmorph set r2 model -i',
            'next': 'ccmorph set r2 model -i',
            'fix': ['set', 'r2', 'model', 'claude-sonnet-4-5']}


def _repair1282_tier_mismatch(box):
    # A saved model on the wrong tier: the step says which tier the model is
    # and asks for one in the task's tier, not a bare re-save.
    _seed_skip_fixture(box, {'r2': 'type=apikey\nbase_url=https://api.test\nmodel=claude-haiku-4-5\n'})
    return {'next': "r2's model claude-haiku-4-5 is a small tier: "
                    "ccmorph set r2 model -i to pick one for the mid tier",
            'fix': ['set', 'r2', 'model', 'claude-sonnet-4-5']}


def _repair1282_shown_while_routing(box):
    # The repair rides the status line even while another profile routes; a
    # preview that has a pick is not a refusal and gets no Next line.
    _seed_skip_fixture(box, {
        'r2': 'type=apikey\nbase_url=https://api.test\n',
        'zsub': 'type=sub\n',
    })
    return {'status_skip': 'r2 — no model saved yet: ccmorph set r2 model -i', 'ok': True}


def _repair1282_override(box):
    # MODEL_WINDOW_PROFILE_CONF redirects every profile's settings: `set r2`
    # would write a file the router is not reading. Name the override instead.
    other = box.home / 'other.conf'
    other.write_text('type=apikey\nbase_url=https://api.test\n')
    box.env['MODEL_WINDOW_PROFILE_CONF'] = str(other)
    _seed_skip_fixture(box, {'r2': 'type=apikey\nbase_url=https://api.test\n'})
    return {'next': f"MODEL_WINDOW_PROFILE_CONF={other} stands in for r2's own "
                    'settings: add a model there',
            'absent': ['ccmorph set']}


def _repair1282_excluded_model(box):
    # The model IS saved; the profile's exclusion hides it. Saving another
    # model would not remove the exclusion — so no command, not even a hint.
    _seed_skip_fixture(box, {
        'r2': 'type=apikey\nbase_url=https://api.test\nmodel=gpt-test\nexcluded_models=gpt-test\n',
    })
    return {'absent': ['Next:', 'ccmorph set', 'no model saved yet']}


def _repair1282_backoff(box):
    # Nothing to save: the profile is in a backoff. The step is to wait, and
    # report is what times the window.
    _seed_skip_fixture(box, {
        'cfree': 'type=apikey\nbase_url=https://c.test\nmodel=gpt-test\n',
    }, unavailable=['cfree'])
    return {'next': "wait for cfree's quota or backoff window to reset; "
                    'ccmorph router report times them'}


def _repair1282_quota(box):
    _seed_skip_fixture(box, {'r2': _api_conf('gpt-test') + 'monthly_budget_usd=10\n'},
                       entries=[{'profile': 'r2', 'windows': [_window(1, ['gpt-test'])]}])
    return {'next': "wait for r2's quota or backoff window to reset; ccmorph router report times them",
            'absent': ['ccmorph set'], 'skips': ['r2 — its quota pool is used up']}


def _repair1282_named_model(box):
    # The caller's own --model is the constraint; a picker that could save
    # any model cannot be assumed to end their refusal.
    _seed_skip_fixture(box, {'r2': 'type=apikey\nbase_url=https://api.test\nmodel=gpt-test\n'})
    return {'dry': ['--model', 'gpt-nope'],
            'next': '--model gpt-nope fits none of these profiles: name a model '
                    'one of them serves, or drop the flag',
            'absent': ['ccmorph set']}


def _repair1282_named_family(box):
    _seed_skip_fixture(box, {'r2': 'type=apikey\nbase_url=https://api.test\nmodel=gpt-test\n'})
    return {'dry': ['--family', 'gemini'],
            'next': '--family gemini fits none of these profiles: name a family '
                    'one of them serves, or drop the flag',
            'absent': ['ccmorph set']}


def _repair1282_mixed_priority(box):
    # Three skippable profiles, two repairs: saving a model outranks changing
    # a tier, and between two model-less profiles the name decides, so the
    # one command shown is the same one on every run of the same screen.
    _seed_skip_fixture(box, {
        'zulu': 'type=apikey\nbase_url=https://z.test\n',
        'mike': 'type=apikey\nbase_url=https://m.test\n',
        'aone': 'type=apikey\nbase_url=https://a.test\nmodel=claude-haiku-4-5\n',
    })
    return {'next': 'ccmorph set mike model -i'}


def _repair1282_only_list(box):
    # The tier's model list is the caller's own policy: widening the list is
    # the fix, saving a model past it never is.
    _seed_skip_fixture(box, {'r2': 'type=apikey\nbase_url=https://api.test\nmodel=gpt-test\n'},
                       cfg={'only': {'mid': []}})
    return {'next_contains': ["the mid tier's model list in", 'router.json allows none'],
            'absent': ['ccmorph set']}


def _repair1282_model_less_only_list(box):
    _seed_skip_fixture(box, {'r2': 'type=apikey\nbase_url=https://api.test\n'},
                       cfg={'only': {'mid': []}})
    return {'next': f"the mid tier's model list in {box.state / 'router.json'} "
                    'allows none of what these profiles serve: widen it in router.json',
            'absent': ['ccmorph set'], 'save_still_refused': True}


def _repair1282_tier_override(box):
    other = box.home / 'other.conf'
    other.write_text('type=apikey\nbase_url=https://api.test\nmodel=claude-haiku-4-5\n')
    box.env['MODEL_WINDOW_PROFILE_CONF'] = str(other)
    _seed_skip_fixture(box, {'r2': 'type=apikey\nbase_url=https://api.test\n'})
    return {'next': f"MODEL_WINDOW_PROFILE_CONF={other} stands in for r2's own "
                    'settings: add a mid-tier model there',
            'absent': ['ccmorph set'], 'save_still_refused': True}


def _repair1282_named_profile(box):
    want = _case1282_named_profile(box)
    return {**want, 'next': 'ccmorph set r2 model -i',
            'fix': ['set', 'r2', 'model', 'claude-sonnet-4-5']}


REPAIR_CASES = [
    ('a model-less gateway ends with the picker', _repair1282_missing_model),
    ('a tier mismatch names both tiers', _repair1282_tier_mismatch),
    ('the repair shows while another profile routes', _repair1282_shown_while_routing),
    ('an override is not cured by the picker', _repair1282_override),
    ('an excluded model is not cured by the picker', _repair1282_excluded_model),
    ('a backoff is waited out, not re-saved', _repair1282_backoff),
    ('spent quota is waited out, not re-saved', _repair1282_quota),
    ('a named model is not cured by the picker', _repair1282_named_model),
    ('a named family is not cured by the picker', _repair1282_named_family),
    ('mixed failures prefer the save, the name ties', _repair1282_mixed_priority),
    ('an only-list is widened, not re-saved', _repair1282_only_list),
    ('an empty only-list still blocks a new model', _repair1282_model_less_only_list),
    ('a tier mismatch in an override is not cured by the picker', _repair1282_tier_override),
    ('a named profile can still be repaired', _repair1282_named_profile),
]


@pytest.mark.parametrize('case', REPAIR_CASES, ids=[c[0] for c in REPAIR_CASES])
def test_router_repair_1282(box, case):
    """#1282: a refusal told the reader everything and nothing to do. Causes
    first, then one applicable Next line — and never a command that would not
    change the answer: not the picker for an override's settings, a policy's
    block, or the caller's own pin, and not a re-save through a backoff."""
    _, setup = case
    box.env['XDG_STATE_HOME'] = str(box.home / '.local/state')
    box.env.pop('MODEL_WINDOW_PROFILE_CONF', None)
    want = setup(box)
    assert box.run('router', 'on').returncode == 0

    dry = ['router', 'dispatch', '--dry-run', '--no-decider', '--kind', 'writing', '--tier', 'mid']
    dry += want.get('dry', [])

    def final(text):
        lines = text.rstrip().splitlines()
        return lines[-1] if lines else ''

    # Status names the repair on the skip line itself, where the preview of
    # this exact task just said it cannot use the profile.
    status = box.run('router', 'status')
    assert status.returncode == 0, status.stderr
    if want.get('status_skip'):
        assert f"  skipped: {want['status_skip']}" in status.stdout, status.stdout
    for gone in want.get('absent', []):
        assert gone not in status.stdout, status.stdout

    # Dry-run: causes first, then one final Next line — or no Next at all.
    result = box.run(*dry, 'summarize notes')
    for gone in want.get('absent', []):
        assert gone not in result.stdout + result.stderr, (result.stdout, result.stderr)
    if want.get('ok'):
        assert result.returncode == 0, (result.stdout, result.stderr)
        assert result.stdout.startswith('→ zsub'), result.stdout
        assert 'Next:' not in result.stdout, result.stdout
        return
    assert result.returncode == 3, (result.stdout, result.stderr)
    assert 'No available model fits this task.' in result.stdout, result.stdout
    for skip in want.get('skips', []):
        assert skip in result.stdout, result.stdout
    if want.get('next'):
        assert final(result.stdout) == 'Next: ' + want['next'], result.stdout
    elif want.get('next_contains'):
        assert final(result.stdout).startswith('Next: '), result.stdout
        for frag in want['next_contains']:
            assert frag in result.stdout, (frag, result.stdout)
    else:
        assert 'Next:' not in result.stdout, result.stdout

    # A real refusal says the same thing on stderr, last: same causes, same one
    # step, exit 1, no worker and no reservation.
    result = box.run('router', 'dispatch', '--no-decider', '--kind', 'writing', '--tier', 'mid',
                     *want.get('dry', []), 'summarize notes')
    assert result.returncode == 1, (result.stdout, result.stderr)
    assert result.stdout == '', result.stdout
    assert not (box.home / 'worker.log').exists(), 'a refusal started a worker'
    for gone in want.get('absent', []):
        assert gone not in result.stderr, result.stderr
    for skip in want.get('skips', []):
        assert skip in result.stderr, result.stderr
    if want.get('next'):
        assert final(result.stderr) == 'Next: ' + want['next'], result.stderr
    elif want.get('next_contains'):
        assert final(result.stderr).startswith('Next: '), result.stderr
        for frag in want['next_contains']:
            assert frag in result.stderr, (frag, result.stderr)
    else:
        assert 'Next:' not in result.stderr, result.stderr

    if want.get('save_still_refused'):
        saved = box.run('set', 'r2', 'model', 'claude-sonnet-4-5')
        assert saved.returncode == 0, (saved.stdout, saved.stderr)
        again = box.run(*dry, 'summarize notes')
        assert again.returncode == 3, (again.stdout, again.stderr)
        assert final(again.stdout) == 'Next: ' + want['next'], again.stdout

    if want.get('fix'):
        # The shown command in its real noninteractive form, typed and run:
        # the same preview then routes the task and stops advising.
        fixed = box.run(*want['fix'])
        assert fixed.returncode == 0, (fixed.stdout, fixed.stderr)
        again = box.run(*dry, 'summarize notes')
        assert again.returncode == 0, (again.stdout, again.stderr)
        assert again.stdout.startswith('→ r2 · claude-sonnet-4-5'), again.stdout
        assert 'Next:' not in again.stdout, again.stdout
        page = box.run('router', 'status')
        assert page.returncode == 0 and 'skipped: r2' not in page.stdout, page.stdout


def test_router_plain_words_1282(box):
    """#1282: 'family and tier' was every miss's whole vocabulary and no
    screen taught it. The status legend and the dispatch help now say what a
    family and a tier are, and the quick-start calls out the one setup a
    gateway with no saved model still needs before the router can use it."""
    box.env['XDG_STATE_HOME'] = str(box.home / '.local/state')
    box.conf('apiter', _api_conf('gpt-terra'))
    store = _router_state(box)
    store.mkdir(parents=True, exist_ok=True)
    (store / 'quota.json').write_text(json.dumps({'read_at': time.time(), 'entries': []}))
    off = box.run('router', 'status')
    assert off.returncode == 0 and 'Router off' in off.stdout, off.stdout
    assert 'family is a model' in off.stdout and 'tier is the effort' in off.stdout, off.stdout
    assert box.run('router', 'on').returncode == 0
    status = box.run('router', 'status')
    assert status.returncode == 0, status.stderr
    legend = status.stdout[status.stdout.index('legend:'):]
    assert 'family is' in legend, legend
    assert 'tier is' in legend, legend
    help_ = box.run('router', 'dispatch', '--help')
    assert help_.returncode == 0, help_.stderr
    assert 'model line like claude' in help_.stdout, help_.stdout
    assert 'effort a task needs' in help_.stdout, help_.stdout
    readme = (ROOT / 'README.md').read_text()
    assert 'ccmorph set <profile> model -i' in readme, readme
    assert 'router on                  # spread subagents across your profiles (off by default)' in readme
    assert 'gateway whose endpoint has no\nknown model yet' in readme


# --- dispatch --dry-run writes no route bookkeeping ---------------------------

def _seed_dryrun_fixture(box):
    """Two API profiles: one serves a mid-tier model (gpt-terra) the writing/mid
    brief qualifies for, the other only a small-tier one (gpt-mini). A fresh
    quota snapshot in the route store means no quota subprocess and no network;
    a `ccmorph` sentinel on PATH logs every worker run, so a preview that ran
    a worker would leave a log line."""
    box.conf('apiter', _api_conf('gpt-terra'))
    box.conf('apimini', _api_conf('gpt-mini'))
    store = _router_state(box)
    store.mkdir(parents=True, exist_ok=True)
    (store / 'quota.json').write_text(json.dumps({'read_at': time.time(), 'entries': []}))
    worker = box.home / 'bin/ccmorph'
    worker.write_text('#!/bin/sh\necho "run $*" >> "$HOME/worker.log"\nprintf \'haiku-answer\\n\'\n')
    worker.chmod(worker.stat().st_mode | stat.S_IXUSR)


def _seed_route_history(box):
    """One in-window completed route for the profile a preview would pick,
    under an unrelated caller id, with an agreeing shadow pick, and one
    successful delegate outcome: the report shows one call, one recent route
    and one shadow route before any preview runs."""
    store = _router_state(box)
    store.mkdir(parents=True, exist_ok=True)
    now = time.time()
    row = {'id': 'route-seeded', 'ts': now, 'kind': 'writing', 'tier': 'mid', 'tier_source': 'heuristic',
           'profile': 'apiter', 'model': 'gpt-terra', 'family': 'gpt', 'effort': 'medium',
           'brief': 'summarize last quarter', 'outcome': 'completed', 'finished': now,
           'caller_id': 'other-run',
           'shadow': {'profile': 'apiter', 'model': 'gpt-terra', 'p': 0.5, 'cost': 0.02}}
    (store / 'ledger.jsonl').write_text(json.dumps(row) + '\n')
    (store / 'outcomes.jsonl').write_text(json.dumps({'event': 'delegate', 'result': 'ok', 'ts': now}) + '\n')


def _route_bookkeeping(box):
    """The route store's three bookkeeping files, as bytes or None for absent.
    The labels cache is a chooser input cache, not route bookkeeping, and is
    deliberately not this fixture's concern."""
    store = _router_state(box)
    return {name: (store / name).read_bytes() if (store / name).exists() else None
            for name in ('ledger.jsonl', 'ledger.lock', 'outcomes.jsonl')}


def _report_lines(page, name, calls):
    return [line for line in page.splitlines()
            if ' '.join(line.split()) == f'{name} {calls} not quota-paced']


@pytest.mark.parametrize('enabled', [False, True], ids=['router-off', 'router-on'])
@pytest.mark.parametrize('history', [False, True], ids=['no-history', 'seeded-history'])
@pytest.mark.parametrize('mode', [(), ('--explain',), ('--json',)], ids=['plain', 'explain', 'json'])
def test_router_dispatch_dry_run_leaves_no_route(box, enabled, history, mode):
    """#1265: `router dispatch --dry-run` reserved a real route id, printed the
    `router accept` instruction, and was counted by `router report` — even with
    the router off. A preview answers who-would-serve and nothing else: no
    reservation, no accept line, nothing counted, and no `--id` it leaves
    behind for `router accept` to settle. A real run still records, accepts
    and reports under its caller id."""
    box.env['XDG_STATE_HOME'] = str(box.home / '.local/state')
    box.env.pop('MODEL_WINDOW_PROFILE_CONF', None)
    _seed_dryrun_fixture(box)
    toggle = box.run('router', 'on' if enabled else 'off')
    assert toggle.returncode == 0, toggle.stderr
    if history:
        _seed_route_history(box)
    config_before = (box.state / 'router.json').read_bytes()
    before = _route_bookkeeping(box)

    baseline = box.run('router', 'report', '--since', '24h')
    assert baseline.returncode == 0, baseline.stderr
    if history:
        assert _report_lines(baseline.stdout, 'apiter', 1), baseline.stdout
        assert 'other-run' in baseline.stdout, baseline.stdout
        assert 'shadow picker: 1 routes, agreed with the real pick on 1 (100%)' in baseline.stdout, baseline.stdout
    else:
        assert all(value is None for value in before.values()), before
        assert _report_lines(baseline.stdout, 'apiter', 0), baseline.stdout
        assert 'none in this window' in baseline.stdout, baseline.stdout
        assert 'shadow picker' not in baseline.stdout, baseline.stdout

    for extra in ([], ['--id', 'preview-only']):
        result = box.run('router', 'dispatch', 'write a haiku', '--dry-run', '--no-decider', *mode, *extra)
        assert result.returncode == 0, (result.stdout, result.stderr)
        # The pick is printed in every mode, and nothing else the old preview
        # printed: no reservation, no accept instruction, no id of any kind.
        out = result.stdout
        assert 'reserved' not in out and 'accept' not in out, out
        assert 'route-' not in out + result.stderr and 'preview-only' not in out, out
        if mode == ('--json',):
            d = json.loads(out)
            assert set(d) <= {'pick', 'task', 'shortlist', 'dropped', 'notes', 'shadow'}, sorted(d)
            assert d['pick']['profile'] == 'apiter' and d['pick']['model'] == 'gpt-terra', d['pick']
            assert d['pick']['effort'] == 'medium', d['pick']
            assert d['task']['kind'] == 'writing' and d['task']['tier'] == 'mid', d['task']
            assert [o['profile'] for o in d['shortlist']] == ['apiter'], d['shortlist']
            assert 'apimini/gpt-mini: not mid tier' in d['dropped'], d['dropped']
        else:
            assert '→ apiter · gpt-terra · effort medium' in out, out
            assert 'writing / mid · api · slack 0.0 points' in out, out
        if mode == ('--explain',):
            assert 'dropped: apimini/gpt-mini: not mid tier' in out, out
            assert 'apiter · gpt-terra · slack 0.0' in out, out

    # No route bookkeeping exists or changed: no ledger row, no lock, no
    # outcome row — a fresh store stays empty on disk, and a seeded store is
    # byte-for-byte the store it was.
    assert _route_bookkeeping(box) == before, (before, _route_bookkeeping(box))
    after = box.run('router', 'report', '--since', '24h')
    assert (after.returncode, after.stdout, after.stderr) == (
        baseline.returncode, baseline.stdout, baseline.stderr)
    assert not (box.home / 'worker.log').exists(), 'a preview ran a worker'
    assert box.log() == ''
    assert (box.state / 'router.json').read_bytes() == config_before

    # The --id a preview was given names nothing: no route was reserved under
    # it, so accept refuses it. (accept takes the ledger lock itself; that
    # write is accept's, never a preview's — only the row files are compared.)
    refused = box.run('router', 'accept', 'preview-only', 'pass')
    assert refused.returncode == 1, (refused.stdout, refused.stderr)
    assert 'no route preview-only in the ledger' in refused.stderr, refused.stderr
    store = _route_bookkeeping(box)
    assert store['ledger.jsonl'] == before['ledger.jsonl']
    assert store['outcomes.jsonl'] == before['outcomes.jsonl']

    # The real workflow is untouched: a real dispatch records under its caller
    # id, accept records the verdict and a second accept replaces it, and
    # report locates the ledger and shows them.
    run = box.run('router', 'dispatch', 'write a haiku', '--no-decider', '--id', 'mine')
    assert run.returncode == 0, (run.stdout, run.stderr)
    assert run.stdout == 'haiku-answer\n', run.stdout
    assert (box.home / 'worker.log').exists(), 'a real dispatch ran no worker'
    acc = box.run('router', 'accept', 'mine', 'pass', '--by', 'merged')
    assert acc.returncode == 0, (acc.stdout, acc.stderr)
    assert 'Route mine: accepted pass.' in acc.stdout, acc.stdout
    page = box.run('router', 'report', '--since', '24h')
    assert page.returncode == 0, page.stdout + page.stderr
    assert 'mine' in page.stdout and 'accepted pass (by merged)' in page.stdout, page.stdout
    box.run('router', 'accept', 'mine', 'fail')
    page = box.run('router', 'report', '--since', '24h')
    assert page.returncode == 0, page.stdout + page.stderr
    assert 'accepted fail' in page.stdout and 'accepted pass' not in page.stdout, page.stdout


def test_list_and_inspect_say_where_the_model_came_from_gh_862(box):
    # GH-862: list and inspect showed a model taken from ~/.claude/settings.json
    # as the profile's own; both now name where it came from, and saving a model
    # makes it this profile's. Reading never writes the conf or the shared file.
    shared = box.home / '.claude/settings.json'
    shared.write_text('{"model": "opus"}')
    gw = 'type=apikey\napi_key=k\n'
    box.conf('gw', gw)
    box.conf('seeded', gw + 'model=opus\nmodel_source=claude-settings\nmodel_defaults=1\n')
    conf = box.state / 'gw.conf'
    before = (conf.read_bytes(), shared.read_bytes())

    def row(out, name):
        return next(line for line in out.splitlines() if f' {name} (' in line)

    def model_row(out):
        return next(line.strip() for line in out.splitlines() if line.strip().startswith('model '))

    listed = box.run('list')
    assert listed.returncode == 0, listed.stderr
    for name in ('gw', 'seeded'):
        assert '→ opus, from ~/.claude/settings.json' in row(listed.stdout, name), listed.stdout
        shown = box.run('inspect', name)
        assert shown.returncode == 0, shown.stderr
        assert 'from ~/.claude/settings.json' in model_row(shown.stdout), shown.stdout
    assert (conf.read_bytes(), shared.read_bytes()) == before

    box.run('set', 'gw', 'model', 'model-a')
    assert 'model_source=' not in conf.read_text(), conf.read_text()
    assert 'model=model-a' in conf.read_text(), conf.read_text()
    assert '→ model-a, saved in this profile' in row(box.run('list').stdout, 'gw')
    assert 'saved in this profile' in model_row(box.run('inspect', 'gw').stdout)
    assert shared.read_bytes() == before[1]


@pytest.mark.parametrize('conf,shown', [
    ('type=apikey\napi_key=k\nexcluded_models=model-a,model-b\n',
     'model-a, model-b'),
    ('type=apikey\napi_key=k\nexcluded_models=model-a\n', 'model-a'),
    ('type=provider\nprovider=codex\nexcluded_models=x\n', 'x'),
    ('type=apikey\napi_key=k\n', None),
], ids=['two', 'one', 'provider', 'none'])
def test_inspect_lists_excluded_models_gh_862(box, conf, shown):
    # GH-862: the guide sends a person whose session misbehaves to inspect, but
    # inspect printed nothing for the picker's exclusions.
    box.conf('p', conf)
    before = (box.state / 'p.conf').read_bytes()
    out = box.run('inspect', 'p')
    assert out.returncode == 0, out.stderr
    rows = [line.strip() for line in out.stdout.splitlines() if line.strip().split()[:1] == ['excluded']]
    if shown is None:
        assert rows == [], out.stdout
    else:
        assert len(rows) == 1, out.stdout
        assert shown in rows[0] and 'excluded_models' in rows[0], rows[0]
    assert (box.state / 'p.conf').read_bytes() == before
