"""Profile setup keeps state under the configured root and repairs plugin indexes."""
import json
import os
from pathlib import Path
import subprocess

from support import HANG_TIMEOUT

ROOT = Path(__file__).resolve().parents[1]


def run(home, state, script='ccmorph _secure', extra=None):
    env = {k: v for k, v in os.environ.items()
           if not k.startswith(('CCMORPH_', '_CCMORPH_', 'CLAUDE_', 'ANTHROPIC_'))}
    env.update(HOME=str(home), ZDOTDIR=str(home), CCMORPH_STATE_DIR=str(state),
               CCMORPH_LIB_DIR=str(ROOT / "lib"))
    env.update(extra or {})
    return subprocess.run(['zsh', '-fc', 'source "$1"; ' + script, '_',
                           str(ROOT / 'tests/harness/ccmorph.sh')], env=env, text=True,
                          capture_output=True, timeout=HANG_TIMEOUT)


def plugin_indexes(home, state):
    plugins = home / '.claude/plugins'
    market = plugins / 'marketplaces/example'
    cache = plugins / 'cache/example/tool/1.2.3'
    market.mkdir(parents=True)
    cache.mkdir(parents=True)
    known = {
        'example': {
            'source': {'source': 'git', 'url': 'git@example.invalid:owner/repo.git'},
            'installLocation': str(state / 'profiles/demo/plugins/marketplaces/example'),
            'unknown': {'keep': True},
        },
        'external': {
            'source': {'source': 'directory', 'path': '/opt/external'},
            'installLocation': '/opt/external',
        },
        'missing': {
            'source': {'source': 'github', 'repo': 'owner/missing'},
            'installLocation': str(state / 'profiles/demo/plugins/marketplaces/missing'),
        },
    }
    installed = {
        'version': 2,
        'plugins': {
            'tool@example': [{
                'scope': 'project',
                'projectPath': '/work/project',
                'installPath': str(state / 'profiles/demo/plugins/cache/example/tool/1.2.3'),
                'version': '1.2.3',
                'unknown': 'keep',
            }],
            'missing@example': [{
                'scope': 'user',
                'installPath': str(state / 'profiles/demo/plugins/cache/example/missing/9'),
                'version': '9',
            }],
        },
    }
    (plugins / 'known_marketplaces.json').write_text(json.dumps(known, indent=2))
    (plugins / 'installed_plugins.json').write_text(json.dumps(installed, indent=2))
    return plugins, known, installed


def test_plugin_index_paths_follow_shared_plugin_topology(tmp_path):
    state = tmp_path / '.config/ccmorph'
    plugins, known_before, installed_before = plugin_indexes(tmp_path, state)

    result = run(tmp_path, state)
    assert result.returncode == 0, result.stderr

    known = json.loads((plugins / 'known_marketplaces.json').read_text())
    installed = json.loads((plugins / 'installed_plugins.json').read_text())
    assert known['example']['installLocation'] == str(plugins / 'marketplaces/example')
    assert installed['plugins']['tool@example'][0]['installPath'] == str(
        plugins / 'cache/example/tool/1.2.3')
    assert known['example']['source'] == known_before['example']['source']
    assert known['example']['unknown'] == {'keep': True}
    assert known['external'] == known_before['external']
    assert known['missing'] == known_before['missing']
    assert installed['plugins']['tool@example'][0]['scope'] == 'project'
    assert installed['plugins']['tool@example'][0]['projectPath'] == '/work/project'
    assert installed['plugins']['tool@example'][0]['unknown'] == 'keep'
    assert installed['plugins']['missing@example'] == installed_before['plugins']['missing@example']

    paths = [plugins / 'known_marketplaces.json', plugins / 'installed_plugins.json']
    snapshot = [(p.read_bytes(), p.stat().st_mtime_ns) for p in paths]
    assert run(tmp_path, state).returncode == 0
    assert [(p.read_bytes(), p.stat().st_mtime_ns) for p in paths] == snapshot


def test_malformed_plugin_index_does_not_block_profile_setup(tmp_path):
    state = tmp_path / '.config/ccmorph'
    plugins = tmp_path / '.claude/plugins'
    plugins.mkdir(parents=True)
    malformed = plugins / 'known_marketplaces.json'
    malformed.write_text('{not json')

    result = run(tmp_path, state)
    assert result.returncode == 0, result.stderr
    assert malformed.read_text() == '{not json'
    assert (state / 'profiles').is_dir()


def test_doctor_does_not_normalize_plugin_indexes(tmp_path):
    state = tmp_path / '.config/ccmorph'
    state.mkdir(parents=True)
    (state / 'demo.conf').write_text('type=token\ntoken=synthetic\n')
    plugins, _, _ = plugin_indexes(tmp_path, state)
    before = (plugins / 'known_marketplaces.json').read_bytes()

    run(tmp_path, state, 'ccmorph doctor demo')
    assert (plugins / 'known_marketplaces.json').read_bytes() == before


def test_fresh_install_uses_state_profiles_without_legacy_alias(tmp_path):
    state = tmp_path / 'custom-state'
    result = run(tmp_path, state, 'ccmorph _secure; print -r -- "$_CCMORPH_PROFILE_DIRS"')
    assert result.returncode == 0, result.stderr
    assert result.stdout.strip() == str(state / 'profiles')
    assert (state / 'profiles').is_dir()
    assert not (tmp_path / '.claude-profiles').exists()
