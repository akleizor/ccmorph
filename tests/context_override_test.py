"""Exercise manual context overrides through the shipped command."""
import os
from pathlib import Path
import subprocess
import tempfile
import unittest

from support import HANG_TIMEOUT, anthropic_accepts_the_key, helper_cmd

ROOT = Path(__file__).resolve().parents[1]


class ContextOverride(unittest.TestCase):
    def test_exact_set_get_reset_and_validation_preserve_other_state(self):
        with tempfile.TemporaryDirectory() as tmp:
            home = Path(tmp)
            state = home / '.config/ccmorph'
            state.mkdir(parents=True)
            conf = state / 'gw.conf'
            conf.write_text('type=apikey\napi_key=secret-context_window.a.b=keep\ncontext_window.axb=654321\n')
            cache = state / 'profiles/gw/cache/context-window'
            cache.parent.mkdir(parents=True)
            cache.write_text('a.b\t200000\nother\t300000\n')
            env = {k: v for k, v in os.environ.items() if not k.startswith(('CCMORPH', '_CCMORPH', 'CLAUDE_', 'MODEL_WINDOW'))}
            env.update(HOME=tmp, XDG_CONFIG_HOME=str(home / '.config'), CCMORPH_STATE_DIR=str(state), CCMORPH_LIB_DIR=str(ROOT / "lib"))
            def cli(*args):
                return subprocess.run([str(ROOT / "bin/ccmorph"), *args], env=env, capture_output=True, text=True, timeout=HANG_TIMEOUT)
            result = cli('set', 'gw', 'context', 'a.b', '131072')
            self.assertNotEqual(result.returncode, 0)
            result = subprocess.run([*helper_cmd('model-window'), '--context', 'gw', 'a.b', '131072'], env=env, capture_output=True, text=True, timeout=HANG_TIMEOUT)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertIn('api_key=secret-context_window.a.b=keep', conf.read_text())
            self.assertIn('context_window.axb=654321', conf.read_text())
            import json
            # The --context read answers the resolver's record (#372): the pin
            # the session will use, named as set by hand.
            read = subprocess.run([*helper_cmd('model-window'), '--context', 'gw', 'a.b'], env=env, capture_output=True, text=True, timeout=HANG_TIMEOUT)
            self.assertEqual(json.loads(read.stdout)['window'], 131072)
            self.assertEqual(json.loads(read.stdout)['source'], 'conf-manual')
            resolved = subprocess.run([*helper_cmd('model-window'), 'gw', 'a.b'], env=env,
                                      capture_output=True, text=True, timeout=HANG_TIMEOUT)
            self.assertEqual(json.loads(resolved.stdout)['window'], 131072)
            validated = subprocess.run(['zsh', '-c', 'source "$1"; ccmorph _env gw >/dev/null', 'test', str(ROOT / 'tests/harness/ccmorph.sh')],
                                       env=env, capture_output=True, text=True, timeout=HANG_TIMEOUT)
            self.assertEqual(validated.returncode, 0, validated.stderr)
            self.assertEqual(subprocess.run([*helper_cmd('model-window'), '--context', 'gw', 'claude-opus-5', '1000000'], env=env, capture_output=True, text=True, timeout=HANG_TIMEOUT).returncode, 0)
            resolved = subprocess.run([*helper_cmd('model-window'), 'gw', 'claude-opus-5'], env=env,
                                      capture_output=True, text=True, timeout=HANG_TIMEOUT)
            self.assertEqual(json.loads(resolved.stdout)['send_id'], 'claude-opus-5[1m]')
            self.assertFalse(cache.exists())
            self.assertIn('other\t300000', cache.with_name('context-window.migrated').read_text())
            self.assertEqual(json.loads((conf.parent / 'profiles' / conf.stem / 'models.json').read_text())['models']['other'], 300000)
            self.assertEqual(subprocess.run([*helper_cmd('model-window'), '--context', 'gw', 'a.b', 'auto'], env=env, capture_output=True, text=True, timeout=HANG_TIMEOUT).returncode, 0)
            read = subprocess.run([*helper_cmd('model-window'), '--context', 'gw', 'a.b'], env=env, capture_output=True, text=True, timeout=HANG_TIMEOUT)
            self.assertEqual(json.loads(read.stdout)['window'], 200000)
            self.assertEqual(json.loads(read.stdout)['source'], 'conf-discovered')
            resolved = subprocess.run([*helper_cmd('model-window'), 'gw', 'a.b'], env=env,
                                      capture_output=True, text=True, timeout=HANG_TIMEOUT)
            self.assertEqual(json.loads(resolved.stdout)['window'], 200000)
            self.assertEqual(json.loads(resolved.stdout)['source'], 'conf-discovered')
            baseline = conf.read_text()
            for value in ('0', '-1', '1e6', 'x', '999999999999999999999999999999'):
                self.assertNotEqual(subprocess.run([*helper_cmd('model-window'), '--context', 'gw', 'a.b', value], env=env, capture_output=True, text=True, timeout=HANG_TIMEOUT).returncode, 0)
                self.assertEqual(conf.read_text(), baseline)
            self.assertNotEqual(subprocess.run([*helper_cmd('model-window'), '--context', 'gw', 'bad\nkey', '123456'], env=env, capture_output=True, text=True, timeout=HANG_TIMEOUT).returncode, 0)
            self.assertNotEqual(subprocess.run([*helper_cmd('model-window'), '--context', 'gw', 'a.b', '123456', 'ignored'], env=env, capture_output=True, text=True, timeout=HANG_TIMEOUT).returncode, 0)

    def test_set_answers_range_suffixes_prefix_and_unknown_models(self):
        with tempfile.TemporaryDirectory() as tmp:
            home = Path(tmp)
            state = home / '.config/ccmorph'
            state.mkdir(parents=True)
            conf = state / 'gw.conf'
            conf.write_text('type=apikey\napi_key=secret-context_window.a.b=keep\ncontext_window.axb=654321\n')
            cache = state / 'profiles/gw/cache/context-window'
            cache.parent.mkdir(parents=True)
            cache.write_text('a.b\t200000\n')
            env = {k: v for k, v in os.environ.items() if not k.startswith(('CCMORPH', '_CCMORPH', 'CLAUDE_', 'MODEL_WINDOW'))}
            env.update(HOME=tmp, XDG_CONFIG_HOME=str(home / '.config'), CCMORPH_STATE_DIR=str(state), CCMORPH_LIB_DIR=str(ROOT / "lib"))
            def run_helper(*args):
                return subprocess.run([*helper_cmd('model-window'), *args], env=env, capture_output=True, text=True, timeout=HANG_TIMEOUT)
            def cli(*args):
                return subprocess.run([str(ROOT / "bin/ccmorph"), *args], env=env, capture_output=True, text=True, timeout=HANG_TIMEOUT)
            self.assertEqual(run_helper('--migrate').returncode, 0)
            for value, digits in (('100k', '100000'), ('1m', '1000000')):
                result = run_helper('--context', 'gw', 'a.b', value)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertIn('set to %s tokens' % digits, result.stdout)
                self.assertEqual(result.stderr, '')
                self.assertIn('context_window.a.b=%s' % digits, conf.read_text())
            result = run_helper('--context', 'gw', 'a.b', '64000')
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertIn('set to 64000 tokens', result.stdout)
            self.assertEqual(result.stderr.count('\n'), 1, result.stderr)
            for needle in ('New sessions use it', 'clamp', '100,000', '1,000,000', 'auto'):
                self.assertIn(needle, result.stderr)
            self.assertEqual(run_helper('--context', 'gw', 'a.b', '150000').stderr, '')
            self.assertEqual(run_helper('--context', 'gw', 'a.b', 'auto').stderr, '')
            result = run_helper('--context', 'gw', 'a.b', '12x')
            self.assertNotEqual(result.returncode, 0)
            self.assertTrue(result.stderr.startswith('ccmorph: '), result.stderr)
            self.assertIn('100k', result.stderr)
            result = cli('context', 'gw', 'a.b', '123456', 'ignored')
            self.assertEqual(result.returncode, 2, result.stderr)
            self.assertTrue(result.stderr.startswith('ccmorph: '), result.stderr)
            result = run_helper('--context', 'gw', 'nosuch-model', '64000')
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertIn('context_window.nosuch-model=64000', conf.read_text())
            # 64000 is out of range, so the one stderr line is the clamp advisory; the
            # unlisted-model warning is the cli's to say, from the listing `ccmorph
            # models` reads (GH-370; tests/ccmorph_test.zsh,
            # test_context_save_warns_only_for_models_the_listing_leaves_out_issue_370).
            self.assertEqual(result.stderr.count('\n'), 1, result.stderr)
            self.assertIn('Limit saved', result.stderr)
            # Saving again is the same save: the pin already there is not evidence of
            # anything, and the helper has nothing to say about it either way.
            result = run_helper('--context', 'gw', 'nosuch-model', '100k')
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertIn('context_window.nosuch-model=100000', conf.read_text())
            self.assertEqual(result.stderr, '')
            # The warning is the cli's, and it fires on every unlisted save, not
            # just the first (GH-370): a stub curl answers api.anthropic.com with
            # a readable empty listing, so both saves through the real command
            # warn exactly like the zsh suite's gateway case.
            stub = home / 'bin'
            stub.mkdir()
            anthropic_accepts_the_key(stub)
            env['PATH'] = str(stub) + os.pathsep + env['PATH']
            for value, digits in (('100k', '100000'), ('150000', '150000')):
                result = cli('context', 'gw', 'nosuch-model', value)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertIn('set to %s tokens' % digits, result.stdout)
                self.assertIn("'nosuch-model' is not listed by gw", result.stderr)
                self.assertIn('ccmorph models gw', result.stderr)
                self.assertEqual(result.stderr.count('\n'), 1, result.stderr)
            self.assertIn('context_window.nosuch-model=150000', conf.read_text())
            # Out of range (GH-370): the clamp advisory, then the listing warning.
            result = cli('context', 'gw', 'nosuch-model', '64000')
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertIn('set to 64000 tokens', result.stdout)
            self.assertIn('Limit saved', result.stderr)
            self.assertIn("'nosuch-model' is not listed by gw", result.stderr)
            self.assertIn('ccmorph models gw', result.stderr)
            self.assertEqual(result.stderr.count('\n'), 2, result.stderr)
            self.assertIn('context_window.nosuch-model=64000', conf.read_text())
            # A provider is asked through its probe's record; unprobed, it warns with the probe.
            (state / 'b.conf').write_text('type=provider\nprovider=codex\n')
            result = cli('context', 'b', 'nosuch-model', '64000')
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertIn('Limit saved', result.stderr)
            self.assertIn("'nosuch-model' is not listed by b", result.stderr)
            self.assertIn('ccmorph probe b', result.stderr)
            self.assertEqual(result.stderr.count('\n'), 2, result.stderr)


class InspectAndContextAgree(unittest.TestCase):
    """#1248 (findings 3, 4): the save, the public read, and inspect read the
    same pin from the same file and name where each count came from — under a
    redirected state root, beside an ambient ceiling or conf override, for a
    pin equal to the default, for a mapped id, and for a provider route. And a
    model with no pin says there is none instead of re-announcing the number
    that was just cleared."""

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        home = Path(self.tmp.name)
        self.state = home / '.config/ccmorph'
        self.state.mkdir(parents=True)
        self.home = home
        base = {k: v for k, v in os.environ.items()
                if not k.startswith(('CCMORPH', '_CCMORPH', 'CLAUDE_', 'MODEL_WINDOW'))}
        base.update(HOME=str(home), XDG_CONFIG_HOME=str(home / '.config'),
                    CCMORPH_STATE_DIR=str(self.state), CCMORPH_LIB_DIR=str(ROOT / 'lib'))
        self.base = base

    def cli(self, *args, env=None):
        return subprocess.run([str(ROOT / 'bin/ccmorph'), *args], env=env or self.base,
                              capture_output=True, text=True, timeout=HANG_TIMEOUT)

    def gateway(self, name='gw', extra=''):
        (self.state / f'{name}.conf').write_text(
            f'type=apikey\napi_key=k\n'
            f'base_url=https://gw.invalid\nmodel=a.b\n{extra}')
        return self.state / f'{name}.conf'

    def test_pin_equal_to_the_default_still_reads_set_by_hand_everywhere(self):
        conf = self.gateway()
        cache = self.state / 'profiles/gw/cache/context-window'
        cache.parent.mkdir(parents=True)
        cache.write_text('a.b\t200000\n')  # discovered size equal to the pin
        saved = self.cli('context', 'gw', 'a.b', '200000')
        self.assertEqual(saved.returncode, 0, saved.stderr)
        read = self.cli('context', 'gw', 'a.b')
        self.assertEqual(read.returncode, 0, read.stderr)
        self.assertEqual(read.stdout, 'gw: a.b context 200,000 tokens · set by hand\n')
        inspect = self.cli('inspect', 'gw')
        self.assertEqual(inspect.returncode, 0, inspect.stderr)
        self.assertIn('200,000  set by hand', inspect.stdout)  # not the cache row
        self.assertIn('context_window.a.b=200000', conf.read_text())
        # Clearing it returns the read and inspect to the discovered fact: the
        # same number, now honestly named as what the resolver found.
        self.assertEqual(self.cli('context', 'gw', 'a.b', 'auto').returncode, 0)
        read = self.cli('context', 'gw', 'a.b')
        self.assertEqual(read.stdout, 'gw: a.b context 200,000 tokens · found by ccmorph\n')

    def test_no_pin_names_the_default_it_falls_back_to(self):
        self.gateway()
        read = self.cli('context', 'gw', 'brand-new')
        self.assertEqual(read.returncode, 0, read.stderr)
        self.assertEqual(
            read.stdout,
            "gw: brand-new context: no pin; Claude Code's default (200,000 tokens) applies\n")
        # And restoring auto after a pin says the same thing the first read did.
        self.assertEqual(self.cli('context', 'gw', 'brand-new', '200000').returncode, 0)
        self.assertEqual(self.cli('context', 'gw', 'brand-new', 'auto').returncode, 0)
        read = self.cli('context', 'gw', 'brand-new')
        self.assertEqual(
            read.stdout,
            "gw: brand-new context: no pin; Claude Code's default (200,000 tokens) applies\n")
        inspect = self.cli('inspect', 'gw')
        self.assertIn('unknown · compacts early', inspect.stdout)

    def test_a_pinned_model_still_reads_manual_through_an_ambient_ceiling_or_conf(self):
        # An exported ceiling must not answer for the profile, and an exported
        # conf path must not move the pin to a different file than the readers
        # read (rule 1: one reader honouring the knob while another forgets).
        conf = self.gateway()
        elsewhere = self.state / 'elsewhere.conf'
        elsewhere.write_text('type=apikey\napi_key=k\n')
        env = {**self.base,
               'CLAUDE_CODE_MAX_CONTEXT_TOKENS': '150000',
               'MODEL_WINDOW_PROFILE_CONF': str(elsewhere)}
        saved = self.cli('context', 'gw', 'a.b', '250000', env=env)
        self.assertEqual(saved.returncode, 0, saved.stderr)
        self.assertIn('context_window.a.b=250000', conf.read_text())  # the nominal conf
        self.assertNotIn('context_window', elsewhere.read_text())
        read = self.cli('context', 'gw', 'a.b', env=env)
        self.assertEqual(read.returncode, 0, read.stderr)
        self.assertEqual(read.stdout, 'gw: a.b context 250,000 tokens · set by hand\n')
        inspect = self.cli('inspect', 'gw', env=env)
        self.assertIn('250,000  set by hand', inspect.stdout)
        self.assertNotIn('150,000', inspect.stdout)

    def test_profile_env_ceiling_keeps_its_own_label_in_inspect(self):
        self.gateway(extra='env.CLAUDE_CODE_MAX_CONTEXT_TOKENS=300000\n')
        inspect = self.cli('inspect', 'gw')
        self.assertEqual(inspect.returncode, 0, inspect.stderr)
        self.assertIn('300,000  manual (env.CLAUDE_CODE_MAX_CONTEXT_TOKENS)', inspect.stdout)
        read = self.cli('context', 'gw', 'a.b')
        self.assertEqual(read.stdout, 'gw: a.b context 300,000 tokens · set by hand\n')

    def test_mapped_pin_resolves_under_the_saved_id(self):
        # The pin saved under the served id sizes the requested id a launch
        # sends — inspect asks with the saved model, and the resolver's own
        # ranking answers; the label still names the hand.
        (self.state / 'gw.conf').write_text(
            f'type=apikey\napi_key=k\n'
            'base_url=https://gw.invalid\nmodel=requested-id\n'
            'model_map={"requested-id":"served-id"}\n')
        saved = self.cli('context', 'gw', 'served-id', '250000')
        self.assertEqual(saved.returncode, 0, saved.stderr)
        inspect = self.cli('inspect', 'gw')
        self.assertIn('250,000  set by hand', inspect.stdout)

    def test_provider_window_shows_only_the_hand_set_count(self):
        (self.state / 'prov.conf').write_text(
            'type=provider\nprovider=mockprov\nmodel=gpt-x\n')
        inspect = self.cli('inspect', 'prov')
        self.assertEqual(inspect.returncode, 0, inspect.stderr)
        self.assertNotIn('window', inspect.stdout)  # nothing was pinned: no row
        saved = self.cli('context', 'prov', 'gpt-x', '150000')
        self.assertEqual(saved.returncode, 0, saved.stderr)
        inspect = self.cli('inspect', 'prov')
        self.assertIn('150,000  set by hand', inspect.stdout)
        read = self.cli('context', 'prov', 'gpt-x')
        self.assertEqual(read.stdout, 'prov: gpt-x context 150,000 tokens · set by hand\n')
        # The profile's ceiling is also "hand" for a provider route.
        (self.state / 'prov2.conf').write_text(
            'type=provider\nprovider=mockprov\nmodel=gpt-y\n'
            'env.CLAUDE_CODE_MAX_CONTEXT_TOKENS=128000\n')
        inspect = self.cli('inspect', 'prov2')
        self.assertIn('128,000  manual (env.CLAUDE_CODE_MAX_CONTEXT_TOKENS)', inspect.stdout)
