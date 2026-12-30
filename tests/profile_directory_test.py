"""Profile setup keeps state under the configured root and repairs plugin indexes."""
import json
import os
from pathlib import Path
import subprocess

from support import HANG_TIMEOUT

ROOT = Path(__file__).resolve().parents[1]


def run(home, state, script='ccmorph list >/dev/null', extra=None):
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
    result = run(tmp_path, state, 'ccmorph list >/dev/null; print -r -- "$_CCMORPH_PROFILE_DIRS"')
    assert result.returncode == 0, result.stderr
    assert result.stdout.strip() == str(state / 'profiles')
    assert (state / 'profiles').is_dir()
    assert not (tmp_path / '.claude-profiles').exists()


def test_two_simultaneous_launches_keep_credentials_and_settings_isolated(tmp_path):
    """INTENT.md promise 3: two terminals running two different profiles at the
    same time must not alter each other's credentials, config dir, or profile settings."""
    import time

    home = tmp_path / 'home'
    state = tmp_path / 'state'
    fake_bin = tmp_path / 'bin'
    out_dir = tmp_path / 'out'
    for d in (home / '.claude', state / 'profiles/alpha', state / 'profiles/beta', fake_bin, out_dir):
        d.mkdir(parents=True)

    (state / 'alpha.conf').write_text('type=token\ntoken=sk-ant-oat01-alpha-canary\nmodel=claude-sonnet-5-5\n')
    (state / 'beta.conf').write_text('type=token\ntoken=sk-ant-oat01-beta-canary\nmodel=claude-opus-5-5\n')
    (state / 'profiles/alpha/settings.profile.json').write_text(json.dumps({'theme': 'dark', 'alphaOnly': True}))
    (state / 'profiles/beta/settings.profile.json').write_text(json.dumps({'theme': 'light', 'betaOnly': True}))

    # Stub claude records its env and holds open briefly so both launches genuinely overlap.
    claude = fake_bin / 'claude'
    claude.write_text(
        '#!/bin/sh\n'
        'tag="${CLAUDE_CONFIG_DIR##*/}"\n'
        'touch "$OUT_DIR/$tag.started"\n'
        'printf "DIR=%s\\nTOKEN=%s\\nMODEL=%s\\n" "$CLAUDE_CONFIG_DIR" "$CLAUDE_CODE_OAUTH_TOKEN" "$ANTHROPIC_MODEL" > "$OUT_DIR/$tag.env"\n'
        'i=0\n'
        'while [ $i -lt 40 ]; do\n'
        '  [ -f "$OUT_DIR/alpha.started" ] && [ -f "$OUT_DIR/beta.started" ] && break\n'
        '  sleep 0.05\n'
        '  i=$((i + 1))\n'
        'done\n'
        'exit 0\n'
    )
    claude.chmod(0o755)

    base_env = {k: v for k, v in os.environ.items()
                if not k.startswith(('CCMORPH_', '_CCMORPH_', 'CLAUDE_', 'ANTHROPIC_'))}
    base_env.update(
        HOME=str(home),
        CCMORPH_STATE_DIR=str(state),
        CCMORPH_LIB_DIR=str(ROOT / 'lib'),
        PATH=f"{fake_bin}:{os.environ.get('PATH', '')}",
        OUT_DIR=str(out_dir),
    )

    core = str(ROOT / 'libexec/ccmorph-core')
    p_alpha = subprocess.Popen(
        [core, 'ccmorph', 'run', 'alpha', '-p', 'hi'],
        env=base_env, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
    p_beta = subprocess.Popen(
        [core, 'ccmorph', 'run', 'beta', '-p', 'hi'],
        env=base_env, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)

    a_out, a_err = p_alpha.communicate(timeout=HANG_TIMEOUT)
    b_out, b_err = p_beta.communicate(timeout=HANG_TIMEOUT)
    assert p_alpha.returncode == 0, f'alpha failed: {a_out}\n{a_err}'
    assert p_beta.returncode == 0, f'beta failed: {b_out}\n{b_err}'

    alpha_env = (out_dir / 'alpha.env').read_text()
    beta_env = (out_dir / 'beta.env').read_text()
    assert f'DIR={state}/profiles/alpha' in alpha_env
    assert 'TOKEN=sk-ant-oat01-alpha-canary' in alpha_env
    assert 'beta-canary' not in alpha_env
    assert f'DIR={state}/profiles/beta' in beta_env
    assert 'TOKEN=sk-ant-oat01-beta-canary' in beta_env
    assert 'alpha-canary' not in beta_env

    alpha_settings = json.loads((state / 'profiles/alpha/settings.json').read_text())
    beta_settings = json.loads((state / 'profiles/beta/settings.json').read_text())
    assert alpha_settings.get('theme') == 'dark' and alpha_settings.get('alphaOnly') is True
    assert 'betaOnly' not in alpha_settings
    assert beta_settings.get('theme') == 'light' and beta_settings.get('betaOnly') is True
    assert 'alphaOnly' not in beta_settings
    assert 'alpha-canary' in (state / 'alpha.conf').read_text()
    assert 'beta-canary' in (state / 'beta.conf').read_text()

