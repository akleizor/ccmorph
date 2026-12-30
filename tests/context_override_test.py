"""Exercise manual context overrides through the shipped command."""
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest

from support import CORE, HANG_TIMEOUT, write_discovered, anthropic_accepts_the_key, stub_env

ROOT = Path(__file__).resolve().parents[1]


def _offline_stub(test):
    """A loopback stub that refuses every request, so nothing leaves the machine."""
    from httpstub import StubServer
    stub = StubServer(rules={'default': {'status': 502, 'body': ''}, 'connect_status': 502})
    test.addCleanup(stub.stop)
    return stub


class ContextOverride(unittest.TestCase):
    def test_exact_set_get_reset_and_validation_preserve_other_state(self):
        with tempfile.TemporaryDirectory() as tmp:
            home = Path(tmp)
            state = home / '.config/ccmorph'
            state.mkdir(parents=True)
            conf = state / 'gw.conf'
            conf.write_text('type=apikey\napi_key=secret-context_window.a.b=keep\ncontext_window.axb=654321\n')
            write_discovered(state, 'gw', {'a.b': 200000, 'other': 300000})
            stub = home / 'bin'
            stub.mkdir(exist_ok=True)
            offline = _offline_stub(self)
            env = {k: v for k, v in os.environ.items() if not k.startswith(('CCMORPH', '_CCMORPH', 'CLAUDE_', 'MODEL_WINDOW'))}
            env.update(HOME=tmp, XDG_CONFIG_HOME=str(home / '.config'), CCMORPH_STATE_DIR=str(state),
                       CCMORPH_LIB_DIR=str(ROOT / "lib"), PATH=str(stub) + os.pathsep + env['PATH'])
            stub_env(offline, env)
            def cli(*args):
                return subprocess.run([str(ROOT / "bin/ccmorph"), *args], env=env, capture_output=True, text=True, timeout=HANG_TIMEOUT)
            def resolve(*args):
                return subprocess.run([str(ROOT / "libexec/ccmorph-test"), '--internal', 'launch', '--model-window', *args], env=env, capture_output=True, text=True, timeout=HANG_TIMEOUT)
            result = cli('set', 'gw', 'context', 'a.b', '131072')
            self.assertNotEqual(result.returncode, 0)
            result = cli('models', 'context', 'gw', 'a.b', '131072')
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertIn('api_key=secret-context_window.a.b=keep', conf.read_text())
            self.assertIn('context_window.axb=654321', conf.read_text())
            # The read answers the window the session will use (#372): the pin
            # named as set by hand.
            read = cli('models', 'context', 'gw', 'a.b')
            self.assertEqual(read.returncode, 0, read.stderr)
            self.assertIn('131,072 tokens', read.stdout)
            self.assertIn('set by hand', read.stdout)
            resolved = resolve('gw', 'a.b')
            self.assertEqual(json.loads(resolved.stdout)['window'], 131072)
            self.assertEqual(json.loads(resolved.stdout)['source'], 'conf-manual')
            validated = subprocess.run(['zsh', '-c', 'source "$1"; ccmorph _env gw >/dev/null', 'test', str(ROOT / 'tests/harness/ccmorph.sh')],
                                       env=env, capture_output=True, text=True, timeout=HANG_TIMEOUT)
            self.assertEqual(validated.returncode, 0, validated.stderr)
            self.assertEqual(cli('models', 'context', 'gw', 'claude-opus-5', '1000000').returncode, 0)
            resolved = resolve('gw', 'claude-opus-5')
            self.assertEqual(json.loads(resolved.stdout)['send_id'], 'claude-opus-5[1m]')
            self.assertEqual(json.loads((conf.parent / 'profiles' / conf.stem / 'models.json').read_text())['models']['other'], 300000)
            self.assertEqual(cli('models', 'context', 'gw', 'a.b', 'auto').returncode, 0)
            read = cli('models', 'context', 'gw', 'a.b')
            self.assertEqual(read.returncode, 0, read.stderr)
            self.assertIn('200,000 tokens', read.stdout)
            self.assertIn('found by ccmorph', read.stdout)
            resolved = resolve('gw', 'a.b')
            self.assertEqual(json.loads(resolved.stdout)['window'], 200000)
            self.assertEqual(json.loads(resolved.stdout)['source'], 'conf-discovered')
            baseline = conf.read_text()
            for value in ('0', '-1', '1e6', 'x', '999999999999999999999999999999'):
                self.assertNotEqual(cli('models', 'context', 'gw', 'a.b', value).returncode, 0)
                self.assertEqual(conf.read_text(), baseline)
            self.assertNotEqual(cli('models', 'context', 'gw', 'bad\nkey', '123456').returncode, 0)
            self.assertNotEqual(cli('models', 'context', 'gw', 'a.b', '123456', 'ignored').returncode, 0)

    def test_set_answers_range_suffixes_prefix_and_unknown_models(self):
        with tempfile.TemporaryDirectory() as tmp:
            home = Path(tmp)
            state = home / '.config/ccmorph'
            state.mkdir(parents=True)
            conf = state / 'gw.conf'
            conf.write_text('type=apikey\napi_key=secret-context_window.a.b=keep\ncontext_window.axb=654321\n')
            write_discovered(state, 'gw', {'a.b': 200000})
            stub = home / 'bin'
            stub.mkdir(exist_ok=True)
            offline = _offline_stub(self)
            env = {k: v for k, v in os.environ.items() if not k.startswith(('CCMORPH', '_CCMORPH', 'CLAUDE_', 'MODEL_WINDOW'))}
            env.update(HOME=tmp, XDG_CONFIG_HOME=str(home / '.config'), CCMORPH_STATE_DIR=str(state),
                       CCMORPH_LIB_DIR=str(ROOT / "lib"), PATH=str(stub) + os.pathsep + env['PATH'])
            stub_env(offline, env)
            def cli(*args):
                return subprocess.run([str(ROOT / "bin/ccmorph"), *args], env=env, capture_output=True, text=True, timeout=HANG_TIMEOUT)
            for value, digits in (('100k', '100000'), ('1m', '1000000')):
                result = cli('models', 'context', 'gw', 'a.b', value)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertIn('set to %s tokens' % digits, result.stdout)
                self.assertEqual(result.stderr, '')
                self.assertIn('context_window.a.b=%s' % digits, conf.read_text())
            result = cli('models', 'context', 'gw', 'a.b', '64000')
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertIn('set to 64000 tokens', result.stdout)
            self.assertEqual(result.stderr.count('\n'), 1, result.stderr)
            for needle in ('New sessions use it', 'clamp', '100,000', '1,000,000', 'auto'):
                self.assertIn(needle, result.stderr)
            self.assertEqual(cli('models', 'context', 'gw', 'a.b', '150000').stderr, '')
            self.assertEqual(cli('models', 'context', 'gw', 'a.b', 'auto').stderr, '')
            result = cli('models', 'context', 'gw', 'a.b', '12x')
            self.assertNotEqual(result.returncode, 0)
            self.assertTrue(result.stderr.startswith('ccmorph: '), result.stderr)
            self.assertIn('100k', result.stderr)
            result = cli('models', 'context', 'gw', 'a.b', '123456', 'ignored')
            self.assertEqual(result.returncode, 2, result.stderr)
            self.assertTrue(result.stderr.startswith('ccmorph: '), result.stderr)
            # The warning fires on every unlisted save, not just the first (GH-370):
            # a loopback stub answers api.anthropic.com with a readable empty listing.
            stub_env(anthropic_accepts_the_key(stub), env)
            for value, digits in (('100k', '100000'), ('150000', '150000')):
                result = cli('models', 'context', 'gw', 'nosuch-model', value)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertIn('set to %s tokens' % digits, result.stdout)
                self.assertIn("'nosuch-model' is not listed by gw", result.stderr)
                self.assertIn('ccmorph models gw', result.stderr)
                self.assertEqual(result.stderr.count('\n'), 1, result.stderr)
            self.assertIn('context_window.nosuch-model=150000', conf.read_text())
            # Out of range (GH-370): the clamp advisory, then the listing warning.
            result = cli('models', 'context', 'gw', 'nosuch-model', '64000')
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertIn('set to 64000 tokens', result.stdout)
            self.assertIn('Limit saved', result.stderr)
            self.assertIn("'nosuch-model' is not listed by gw", result.stderr)
            self.assertIn('ccmorph models gw', result.stderr)
            self.assertEqual(result.stderr.count('\n'), 2, result.stderr)
            self.assertIn('context_window.nosuch-model=64000', conf.read_text())
            # A provider is asked through its probe's record; unprobed, it warns with the probe.
            (state / 'b.conf').write_text('type=provider\nprovider=codex\n')
            result = cli('models', 'context', 'b', 'nosuch-model', '64000')
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertIn('Limit saved', result.stderr)
            self.assertIn("'nosuch-model' is not listed by b", result.stderr)
            self.assertIn('ccmorph models b', result.stderr)
            self.assertEqual(result.stderr.count('\n'), 2, result.stderr)
