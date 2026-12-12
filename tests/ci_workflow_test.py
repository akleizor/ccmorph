"""CI guards that read the workflow itself: every job ends inside merge-gate's
30 minutes, so a hung step fails and is retried (#827); and every tracked input a
suite consumes routes to at least one suite (GH-1395), with a path no rule knows
failing closed rather than landing with the gate green."""
import os
import re
import subprocess
from pathlib import Path

from support import HANG_TIMEOUT

CI = Path(__file__).resolve().parent.parent / ".github/workflows/ci.yml"
ROOT = CI.parent.parent.parent
SCOPE_STEP = "      - name: classify changed scope"
SUITES = ("go", "shell", "python", "install")
ALL_ON = {name: True for name in SUITES}
ALL_OFF = {name: False for name in SUITES}

# Files no suite reads. The classifier states this same list in its no_input
# line; test_every_tracked_input_routes_to_a_suite refuses a drift between them.
NO_INPUT = (
    r"^(docs/|.*\.md$|LICENSE$|\.gitignore$|libexec/\.gitkeep$|"
    r"assets/demo\.(gif|tape)$|assets/demo/(record\.py|bin/claude)$|\.github/CODEOWNERS$)"
)


def job_timeouts(text):
    """{job: timeout-minutes or None}; jobs are the two-space keys under `jobs:`."""
    jobs, job = {}, None
    for line in text.split("jobs:\n", 1)[1].splitlines():
        if m := re.match(r"  ([\w-]+):\s*$", line):
            job = m.group(1)
            jobs[job] = None
        elif job and (m := re.match(r"    timeout-minutes:\s*(\d+)", line)):
            jobs[job] = int(m.group(1))
    return jobs


def job_conditions(text):
    """{job: [if-expression, ...]}; the timeouts helper's walk, reading `if:`."""
    jobs, job = {}, None
    for line in text.split("jobs:\n", 1)[1].splitlines():
        if m := re.match(r"  ([\w-]+):\s*$", line):
            job = m.group(1)
            jobs[job] = []
        elif job and (m := re.match(r"    if: (.+)$", line)):
            jobs[job].append(m.group(1))
    return jobs


def classifier_script():
    """The `classify changed scope` step's run: | body, dedented."""
    lines = CI.read_text().splitlines()
    assert SCOPE_STEP in lines, f"ci.yml has no step named {SCOPE_STEP.strip()!r}"
    start = lines.index(SCOPE_STEP)
    try:
        run = next(i for i in range(start, len(lines)) if lines[i].strip() == "run: |")
    except StopIteration:
        raise AssertionError("the classify step has no `run: |` block") from None
    body = []
    for line in lines[run + 1:]:
        if line.strip() and not line.startswith("          "):
            break
        body.append(line[10:])
    script = "\n".join(body)
    assert "has '" in script, "the classifier carries no `has '<regex>'` rule lines; this guard read nothing"
    return script


def classifier_rule_regexes(script):
    """Every regex the classifier runs a changed path against, in file order."""
    return re.findall(r"has '([^']+)'", script)


def classifier_rules(script):
    """[(regex, {suite, ...})] from the classifier's one-line rule statements."""
    rules = []
    for line in script.splitlines():
        match = re.search(r"has '([^']+)'", line)
        if not match:
            continue
        suites = set(re.findall(r"run_(go|shell|python|install)=true", line[match.end():]))
        assert suites, (
            f"classifier rule {match.group(1)!r} does not state its suites on its own line: {line.strip()}")
        rules.append((match.group(1), suites))
    return rules


def classifier_no_input(script):
    match = re.search(r"^no_input='([^']+)'$", script, re.MULTILINE)
    assert match, "the classifier states no no_input='...' allowlist; every path would need a rule"
    return match.group(1)


def tracked_files():
    proc = subprocess.run(["git", "ls-files"], cwd=ROOT, capture_output=True,
                          text=True, timeout=HANG_TIMEOUT)
    assert proc.returncode == 0, proc.stderr
    return proc.stdout.split()


def classify(paths, workdir):
    """Drive the workflow's own classifier shell over a synthetic changed-file list.

    The step's ${{ github.* }} expressions are filled with values this driver
    controls, and a fake `git` answers the two calls the classifier makes, so
    what runs is the script CI runs, not a reimplementation of it.
    """
    script = classifier_script()
    for expression, value in {
        "${{ github.event_name }}": "pull_request",
        "${{ github.event.pull_request.base.sha }}": "deadbeef",
        "${{ github.event.before }}": "deadbeef",
    }.items():
        script = script.replace(expression, value)
    assert "${{" not in script, "the classifier gained a ${{ ... }} expression this driver does not fill"
    workdir.mkdir(parents=True)
    bindir = workdir / "bin"
    bindir.mkdir()
    fake_git = bindir / "git"
    fake_git.write_text(
        "#!/bin/sh\n"
        'case "$1" in\n'
        "  cat-file) exit 0 ;;\n"
        '  diff) cat "$FAKE_GIT_FILES" ;;\n'
        "  *) exit 0 ;;\n"
        "esac\n",
        encoding="utf-8")
    fake_git.chmod(0o755)
    changed = workdir / "changed"
    changed.write_text("".join(f"{path}\n" for path in paths), encoding="utf-8")
    output = workdir / "github-output"
    output.write_text("", encoding="utf-8")
    script_path = workdir / "classify.sh"
    script_path.write_text(script + "\n", encoding="utf-8")
    env = dict(os.environ, GITHUB_OUTPUT=str(output), FAKE_GIT_FILES=str(changed),
               PATH=f"{bindir}{os.pathsep}{os.environ.get('PATH', '')}")
    proc = subprocess.run(["bash", "-e", str(script_path)], cwd=ROOT, env=env,
                          capture_output=True, text=True, timeout=HANG_TIMEOUT)
    assert proc.returncode == 0, f"the classifier exited {proc.returncode}:\n{proc.stderr}"
    values = dict(line.split("=", 1) for line in output.read_text().splitlines() if "=" in line)
    wanted = {f"run_{name}" for name in SUITES}
    assert set(values) == wanted, f"the classifier wrote {sorted(values)} instead of the four job outputs"
    return {name: values[f"run_{name}"] == "true" for name in SUITES}


def test_every_job_ends_inside_merge_gates_30_minutes():
    jobs = job_timeouts(CI.read_text())
    assert {"test", "python-floor", "install-check"} <= jobs.keys()
    late = {j: t for j, t in jobs.items() if t is None or t > 30}
    assert not late, f"set timeout-minutes <= 30 on {late}: a hung step otherwise holds CI for GitHub's 6 h default"


def test_apt_gives_up_on_a_dead_mirror():
    apt_updates = [line for line in CI.read_text().splitlines()
                   if re.search(r"\bapt-get\b.*\bupdate\b", line)]
    assert apt_updates, "no apt-get update line matched in ci.yml: the matcher drifted, so this guard enforced nothing"
    for line in apt_updates:
        assert "Acquire::http::Timeout" in line, line
        assert "Acquire::Retries" in line, line


def test_every_tracked_input_routes_to_a_suite():
    """A tracked file a suite reads must match one of the classifier's rules.

    The rules and the allowlist are read out of ci.yml's own classifier, so a
    rule added or a path allowlisted without a witness fails here, not after a
    green gate on main (GH-1395: 36 tracked inputs, util/antigravity_catalog.json
    and share/provider-presets.tsv among them, routed to no suite).
    """
    script = classifier_script()
    regexes = classifier_rule_regexes(script)
    assert regexes, "the classifier matches no path against any rule; this guard read nothing"
    tracked = tracked_files()
    routed = {path for path in tracked if any(re.search(regex, path) for regex in regexes)}
    uncovered = [path for path in tracked if path not in routed and not re.search(NO_INPUT, path)]
    assert not uncovered, (
        "these tracked inputs route to no suite, so editing one lands with the gate green:\n"
        + "\n".join(f"  {path}" for path in uncovered))
    stated = classifier_no_input(script)
    assert stated == NO_INPUT, (
        "ci.yml's no-input allowlist and this test's stated allowlist drifted; keep one list:\n"
        f"  ci.yml: {stated!r}\n  test:   {NO_INPUT!r}")
    dead = [regex for regex in regexes if not any(re.search(regex, path) for path in tracked)]
    assert not dead, f"classifier rules that name no tracked file: {dead}"
    assert classifier_rules(script), "the classifier's rule statements are not parseable by the guard above"


def test_unknown_input_runs_every_suite_and_a_docs_change_runs_nothing(tmp_path):
    assert classify(["weird/new-input.toml"], tmp_path / "unknown") == ALL_ON, (
        "a path no rule knows must run every suite: GitHub scores a skipped job as a satisfied check")
    assert classify(["docs/guide.md"], tmp_path / "docs") == ALL_OFF, (
        "a docs-only change must still classify to nothing, or every prose edit runs four suites")
    assert classify(["docs/guide.md", "weird/new-input.toml"], tmp_path / "mixed") == ALL_ON, (
        "one unknown input in a mixed change must still turn every suite on")
    assert classify(["share/provider-presets.tsv"], tmp_path / "share") == {
        "go": False, "shell": True, "python": True, "install": True}, (
        "share/ is read by the python suite, the zsh suites and the installer")


def test_the_parsed_rules_are_what_the_classifier_executes(tmp_path):
    """The Python regexes above must classify as the shell's grep -E does."""
    rules = classifier_rules(classifier_script())
    tracked = tracked_files()
    for index, (regex, suites) in enumerate(rules):
        own = [path for path in tracked if re.search(regex, path)
               and sum(bool(re.search(other, path)) for other, _ in rules) == 1]
        assert own, f"classifier rule {regex!r} has no tracked path of its own"
        got = classify([own[0]], tmp_path / f"rule-{index}")
        assert got == {name: name in suites for name in SUITES}, (
            f"rule {regex!r} is parsed as {sorted(suites)} but the shell classified {own[0]!r} as {got}")


def test_the_dead_classifier_rules_are_gone():
    regexes = classifier_rule_regexes(classifier_script())
    assert not [regex for regex in regexes if "libexec/" in regex], (
        "libexec/ matches only the tracked .gitkeep; keep it in the no-input allowlist instead")
    assert not [regex for regex in regexes if "(cmd|internal|router)" in regex], (
        r"the (cmd|internal|router) group cannot name a path `\.go$` does not already cover")
    others = [path for path in tracked_files()
              if path.split("/", 1)[0] in {"cmd", "internal", "router"} and not path.endswith(".go")]
    assert not others, f"a classifier tree now carries a non-Go input: {others}"


def test_the_scope_outputs_and_job_conditions_stay_wired():
    text = CI.read_text()
    for name in SUITES:
        line = f"      run_{name}: ${{{{ steps.scope.outputs.run_{name} || 'true' }}}}"
        assert line in text, f"the syntax job's {name} output changed; every gated job reads it"
    refs = set(re.findall(r"needs\.syntax\.outputs\.(run_[a-z]+)", text))
    assert refs == {f"run_{name}" for name in SUITES}, (
        f"a job condition names an output the classifier does not set: {sorted(refs)}")
    gated = {job: conditions for job, conditions in job_conditions(text).items()
             if any("needs.syntax.outputs" in condition for condition in conditions)}
    assert len(gated) >= 6, f"the classifier-gated job conditions disappeared: {sorted(gated)}"
    for job, conditions in gated.items():
        assert any("needs.syntax.outputs.skip != 'true'" in condition for condition in conditions), (
            f"job {job} no longer refuses to run when the duplicate guard skipped")