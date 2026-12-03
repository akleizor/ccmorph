"""GH-1194: `ccmorph mv` moves the profile's Claude Code sign-in with the profile.

On macOS: the real Security.framework move of the generic password named for the
profile's config dir, run against a disposable keychain this file creates,
unlocks, seeds with dummy credentials and deletes — never the login keychain,
never the default keychain, never the search list. On Linux and anywhere else:
the profile's sign-in is its .credentials.json, which moves with the profile
directory while no keychain command runs at all.

The credential values here are dummies this file invented; no assertion text
quotes a captured password."""
import hashlib
import os
import secrets
import shutil
import subprocess
import sys
from pathlib import Path

import pytest

from support import HANG_TIMEOUT, path_without

ROOT = Path(__file__).resolve().parents[1]
IS_MAC = sys.platform == 'darwin'
SECURITY = '/usr/bin/security'
needs_mac_keychain = pytest.mark.skipif(
    not IS_MAC or not Path(SECURITY).exists(),
    reason='the macOS sign-in move needs macOS and /usr/bin/security (runs on the macOS CI matrix)')

ACCOUNT = 'ccmorph-mv-signin-tester'
MCP_ACCOUNT = 'ccmorph-mv-mcp-tester'


def sha_service(dir_spelled: str) -> str:
    """The service Claude Code files a profile's password under, computed the
    way util's reader computes it: the spelled config dir, never its resolved
    target."""
    return 'Claude Code-credentials-' + hashlib.sha256(dir_spelled.encode()).hexdigest()[:8]


def security_argv(*args):
    return [SECURITY, *args]


class SigninBox:
    """One isolated run of `ccmorph mv a b`: a scratch HOME, a profile root
    whose *spelling* runs through a symlink under a root whose name holds a
    space (the spelling every hash must use — ccmorph refuses a symlinked
    root itself, so the link is a middle component and the hashed string is
    never the resolved target), and a `security` stub that answers exactly
    `list-keychains` with this run's disposable keychains and logs every call
    it was asked about. The stub never execs the host tool, so no code under
    test can reach the operator's keychain through it; the fixture's own
    setup calls name /usr/bin/security by absolute path and this run's
    keychain explicitly. CCMORPH_STATE_DIR stays a separate real path."""

    def __init__(self, tmp_path, keychains=()):
        self.tmp = tmp_path
        self.stub_calls = tmp_path / 'security-calls.log'

        home = tmp_path / 'home'
        (home / 'bin').mkdir(parents=True)
        self.state = tmp_path / 'state'
        real_root = tmp_path / 'profiles target'
        (real_root / 'profiles').mkdir(parents=True)
        link_root = tmp_path / 'link root'
        link_root.symlink_to(real_root)
        self.profile_dirs = link_root / 'profiles'
        self.real_profiles = real_root / 'profiles'

        stub_dir = tmp_path / 'stub-bin'
        stub_dir.mkdir()
        paths_file = tmp_path / 'keychain-paths'
        self.list_keychains(keychains)
        stub = stub_dir / 'security'
        stub.write_text(
            '#!/bin/sh\n'
            f'printf "%s\\n" "$*" >> "{self.stub_calls}"\n'
            'if [ "$1" = "list-keychains" ] && [ "$#" -eq 1 ]; then\n'
            f'  while IFS= read -r line; do printf "    \\"%s\\"\\n" "$line"; done < "{paths_file}"\n'
            '  exit 0\n'
            'fi\n'
            'exit 1\n')
        stub.chmod(0o755)

        env = {k: v for k, v in os.environ.items()
               if k != 'CLAUDECODE'
               and not k.startswith(('CCMORPH', '_CCMORPH', 'CLAUDE', 'ANTHROPIC'))
               and k not in ('LOGNAME', 'USER', 'LNAME', 'USERNAME',
                             'NO_PROXY', 'no_proxy', 'ALL_PROXY', 'all_proxy')}
        env.update(HOME=str(home), ZDOTDIR=str(home), XDG_CONFIG_HOME=str(home / '.config'),
                   CCMORPH_STATE_DIR=str(self.state), CCMORPH_LIB_DIR=str(ROOT / 'lib'),
                   _CCMORPH_PROFILE_DIRS=str(self.profile_dirs),
                   LOGNAME=ACCOUNT,
                   PATH=os.pathsep.join([str(stub_dir),
                                         path_without('security', 'fzf', 'cliproxyapi')]),
                   LANG='C.UTF-8', LC_ALL='C.UTF-8', NO_COLOR='1',
                   HTTP_PROXY='http://127.0.0.1:1', HTTPS_PROXY='http://127.0.0.1:1',
                   http_proxy='http://127.0.0.1:1', https_proxy='http://127.0.0.1:1')
        self.env = env

    def list_keychains(self, keychains):
        (self.tmp / 'keychain-paths').write_text(''.join(f'{path}\n' for path in keychains))

    def service(self, name):
        return sha_service(self.env['_CCMORPH_PROFILE_DIRS'] + '/' + name)

    def profile(self, name):
        return self.profile_dirs / name

    def conf(self, name):
        conf = self.state / f'{name}.conf'
        conf.parent.mkdir(parents=True, exist_ok=True)
        conf.write_text('type=sub\n')
        (self.real_profiles / name).mkdir(exist_ok=True)

    def mv(self, old, new):
        return subprocess.run([str(ROOT / 'bin' / 'ccmorph'), 'mv', old, new],
                              env=self.env, capture_output=True, text=True,
                              timeout=HANG_TIMEOUT)

    def calls(self):
        return self.stub_calls.read_text() if self.stub_calls.exists() else ''


class Keychain:
    """One disposable keychain: created, unlocked and seeded only through the
    absolute /usr/bin/security with this file's own dummy credentials, and
    deleted by name in the fixture's teardown. Searches always name the
    disposable file explicitly; the fixture does not set a default or a
    search list."""

    def __init__(self, path: Path):
        self.path = path
        self.password = 'ccm-disposable-pw-' + secrets.token_hex(8)

    def create(self):
        subprocess.run(security_argv('create-keychain', '-p', self.password, str(self.path)),
                       check=True, capture_output=True, timeout=HANG_TIMEOUT)
        subprocess.run(security_argv('unlock-keychain', '-p', self.password, str(self.path)),
                       check=True, capture_output=True, timeout=HANG_TIMEOUT)

    def add(self, service, secret, account=ACCOUNT):
        # Allow the ad-hoc test core to access this dummy item without a UI
        # prompt. Set the ACL on the generic password itself, not on keys.
        subprocess.run(security_argv('add-generic-password', '-a', account, '-s', service,
                                     '-l', 'ccmorph test dummy', '-A', '-w', secret,
                                     str(self.path)),
                       check=True, capture_output=True, timeout=HANG_TIMEOUT)

    def expect_secret(self, service, expected, account=ACCOUNT):
        got = self.find(service, account)
        if got.returncode != 0 or got.stdout != expected.encode() + b'\n':
            pytest.fail('the item is missing or its payload differs', pytrace=False)

    def find(self, service, account=ACCOUNT):
        return subprocess.run(security_argv('find-generic-password', '-a', account, '-s', service,
                                            '-w', str(self.path)),
                              capture_output=True, timeout=HANG_TIMEOUT,
                              env={**os.environ, 'LC_ALL': 'C'})

    def delete(self):
        subprocess.run(security_argv('delete-keychain', str(self.path)),
                       capture_output=True, timeout=HANG_TIMEOUT)
        self.path.unlink(missing_ok=True)


@pytest.fixture
def macbox(tmp_path):
    """A box whose list-keychains answers one or two disposable keychains,
    with a signed-in profile `a` reached through the space-and-symlink root."""
    kcs = [Keychain(tmp_path / 'disposable.keychain'),
           Keychain(tmp_path / 'second.keychain')]
    try:
        kcs[0].create()
        box = _mac_box(tmp_path, kcs[:1])
        box.kcs = kcs
        yield box
    finally:
        for kc in kcs:
            kc.delete()


def _mac_box(tmp_path, kcs):
    box = SigninBox(tmp_path, [k.path for k in kcs])
    box.conf('a')
    return box


def seed_signed_in(box, name, secret):
    service = box.service(name)
    box.kcs[0].add(service, secret)
    return service


@needs_mac_keychain
class TestMvMovesTheSigninItem:

    @pytest.mark.parametrize('accounts', [(ACCOUNT,), (MCP_ACCOUNT,), (ACCOUNT, MCP_ACCOUNT)],
                             ids=['login', 'mcp-only', 'login-and-mcp'])
    @pytest.mark.parametrize('root_suffix', ['', '/'], ids=['plain-root', 'trailing-slash'])
    def test_the_secret_arrives_under_the_new_service_and_the_old_item_is_gone(self, macbox, accounts, root_suffix):
        macbox.env['_CCMORPH_PROFILE_DIRS'] += root_suffix
        kc = macbox.kcs[0]
        old_service = macbox.service('a')
        payloads = {account: 'ccm-dummy-' + secrets.token_hex(8) for account in accounts}
        for account, secret in payloads.items():
            kc.add(old_service, secret, account)
        done = macbox.mv('a', 'b')
        assert done.returncode == 0, 'the sign-in move failed'
        assert 'Renamed' in done.stdout
        new_service = macbox.service('b')
        for account, secret in payloads.items():
            kc.expect_secret(new_service, secret, account)
            old = kc.find(old_service, account)
            if old.returncode == 0 or b'could not be found' not in old.stderr:
                pytest.fail('source is not positively absent', pytrace=False)
        assert macbox.calls().splitlines() == ['list-keychains']

    def test_a_signed_out_profile_moves_and_creates_no_item(self, macbox):
        # Nothing is filed under either name: the positively absent source and
        # destination answer "signed out", and the move must not mint an item.
        done = macbox.mv('a', 'b')
        assert done.returncode == 0, done.stderr
        assert macbox.kcs[0].find(macbox.service('b')).returncode != 0
        assert not (macbox.state / 'a.conf').exists()
        assert (macbox.state / 'b.conf').exists()

    @pytest.mark.parametrize('account', [ACCOUNT, MCP_ACCOUNT], ids=['login', 'mcp-only'])
    def test_an_occupied_target_is_never_overwritten_and_mv_says_no(self, macbox, account):
        occupant = 'occupant-' + secrets.token_hex(8)
        new_service = macbox.service('b')
        macbox.kcs[0].add(new_service, occupant, account)
        done = macbox.mv('a', 'b')
        assert done.returncode != 0
        assert 'Renamed' not in done.stdout
        macbox.kcs[0].expect_secret(new_service, occupant, account)
        assert (macbox.state / 'a.conf').exists() and not (macbox.state / 'b.conf').exists()

    def test_both_existing_is_a_refusal_and_neither_item_changes(self, macbox):
        src_secret = 'source-' + secrets.token_hex(8)
        old_service = seed_signed_in(macbox, 'a', src_secret)
        dst_secret = 'target-' + secrets.token_hex(8)
        new_service = macbox.service('b')
        macbox.kcs[0].add(new_service, dst_secret, MCP_ACCOUNT)
        done = macbox.mv('a', 'b')
        assert done.returncode != 0
        assert 'Renamed' not in done.stdout
        macbox.kcs[0].expect_secret(old_service, src_secret)
        macbox.kcs[0].expect_secret(new_service, dst_secret, MCP_ACCOUNT)
        assert (macbox.state / 'a.conf').exists() and not (macbox.state / 'b.conf').exists()

    def test_two_keychains_holding_the_source_is_an_ambiguous_search(self, macbox):
        secret = 'dup-' + secrets.token_hex(8)
        service = seed_signed_in(macbox, 'a', secret)
        macbox.kcs[1].create()
        macbox.kcs[1].add(service, secret)
        macbox.list_keychains(kc.path for kc in macbox.kcs)
        done = macbox.mv('a', 'b')
        assert done.returncode != 0
        assert 'Renamed' not in done.stdout
        assert macbox.kcs[0].find(service).returncode == 0
        assert macbox.kcs[1].find(service).returncode == 0
        assert (macbox.state / 'a.conf').exists()


@needs_mac_keychain
def test_seed_helper_sanity_on_the_disposable_keychain(macbox):
    service = seed_signed_in(macbox, 'a', 'sanity-' + secrets.token_hex(8))
    assert macbox.kcs[0].find(service).returncode == 0


needs_shim = pytest.mark.skipif(not (ROOT / 'libexec' / 'ccmorph-core').exists(),
                                reason='run `make shim` first')


@needs_shim
def test_non_macos_moves_the_credentials_file_without_any_keychain_command(tmp_path):
    """Off macOS the profile's sign-in is the owner-only .credentials.json
    inside its config dir: mv carries it, and the run never asks a `security`
    anything at all."""
    if IS_MAC:
        pytest.skip('the file-based sign-in is the non-macOS form')
    box = SigninBox(tmp_path)
    box.conf('a')
    secret = b'{"claudeAiOauth": {"accessToken": "ccm-dummy"}}'
    cred = box.profile('a') / '.credentials.json'
    cred.write_bytes(secret)
    cred.chmod(0o600)
    done = box.mv('a', 'b')
    assert done.returncode == 0, done.stderr
    moved = box.profile('b') / '.credentials.json'
    assert moved.read_bytes() == secret
    assert os.stat(moved).st_mode & 0o777 == 0o600, 'mv widened the credential file'
    assert not cred.exists()
    assert box.calls() == '', 'a non-macOS mv ran a keychain command'


def test_check_live_mv_mcp_hands_exactly_json_to_the_operator_doctor(tmp_path):
    """The live MCP check (the second acceptance entry's probe) is this repo's
    wrapper around the operator's own harness-doctor: it passes exactly
    `--json`, leaves stdout and the exit status untouched, and names itself
    when the tool is not there."""
    script = ROOT / 'scripts' / 'check-live-mv-mcp'
    sh = shutil.which('sh') or '/bin/sh'  # the "missing tool" case empties PATH
    syntax = subprocess.run([sh, '-n', str(script)], capture_output=True, text=True,
                            timeout=HANG_TIMEOUT)
    assert syntax.returncode == 0, syntax.stderr

    fake = tmp_path / 'bin'
    fake.mkdir()
    argv = tmp_path / 'argv'
    (fake / 'harness-doctor').write_text(
        '#!/bin/sh\n'
        f'printf "%s\\n" "$*" > "{argv}"\n'
        'printf "doctor json on stdout\\n"\n'
        'exit 7\n')
    (fake / 'harness-doctor').chmod(0o755)
    env = {'PATH': str(fake), 'HOME': str(tmp_path)}
    done = subprocess.run([sh, str(script)], env=env, capture_output=True, text=True,
                          timeout=HANG_TIMEOUT)
    assert done.stdout == 'doctor json on stdout\n', done.stdout
    assert done.returncode == 7, done.stderr
    assert argv.read_text() == '--json\n'

    missing = subprocess.run([sh, str(script)], env={'PATH': str(tmp_path / 'empty'),
                                                       'HOME': str(tmp_path)},
                             capture_output=True, text=True, timeout=HANG_TIMEOUT)
    assert missing.returncode != 0
    assert 'harness-doctor' in missing.stderr
