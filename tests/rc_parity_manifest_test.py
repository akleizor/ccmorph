"""Validate the frozen Remote Control parity inventory (GH-1992).

The manifest records every test definition in the five dedicated Python RC
suites, its parametrized dimensions and fixtures, its platform requirement and
its target Go owner, plus the open upstream RC pull requests whose obligations
must be reconciled when they merge.  The validator parses the suites with AST so
a newly merged upstream test cannot enter the suites without a manifest entry.
"""
import ast
import copy
import json
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parent.parent
MANIFEST_PATH = ROOT / "tests" / "rc_parity_manifest.json"

DEDICATED_SUITES = [
    "tests/rc_hosts_test.py",
    "tests/rc_bridge_test.py",
    "tests/rc_bridge_nested_launch_test.py",
    "tests/rc_install_test.py",
    "tests/rc_route_key_repro_test.py",
]

VALID_OWNERS = {"rc", "agentproxy", "util", "cli"}
VALID_PLATFORMS = {"portable", "darwin"}
VALID_DISPOSITIONS = {"active", "migrated"}
VALID_REQUIREMENTS = {"loopback", "non-root", "zsh", "bash"}
UPSTREAM_PR_NUMBERS = {1833, 1302, 1196}
EXPECTED_ANCILLARY_PATHS = {
    "tests/credential_rc_trust_test.py",
    "cli/doctor_rc_test.go",
    "agentproxy/rcverbs_test.go",
    "util/rcrules_test.go",
}

REQUIRED_TOP_FIELDS = [
    "schema_version",
    "source_issue",
    "description",
    "owners",
    "platforms",
    "requirement_vocabulary",
    "baseline",
    "suite_fixtures",
    "tests",
    "ancillary_tests",
    "upstream_prs",
]
REQUIRED_TEST_FIELDS = [
    "id",
    "file",
    "name",
    "class",
    "target_owner",
    "platform",
    "platform_note",
    "parametrize",
    "fixtures",
    "requirements",
    "disposition",
]


class ManifestError(AssertionError):
    """Raised when the parity manifest is invalid or out of date."""


def _is_function(node):
    return isinstance(node, (ast.FunctionDef, ast.AsyncFunctionDef))


def _function_params(fn):
    args = [*fn.args.posonlyargs, *fn.args.args, *fn.args.kwonlyargs]
    return [arg.arg for arg in args]


def _fixture_autouse(decorator):
    target = ast.unparse(decorator.func) if isinstance(decorator, ast.Call) else ast.unparse(decorator)
    if not (target == "pytest.fixture" or target.endswith(".fixture")):
        return None
    if isinstance(decorator, ast.Call):
        for keyword in decorator.keywords:
            if keyword.arg == "autouse" and isinstance(keyword.value, ast.Constant):
                return bool(keyword.value.value)
    return False


def _literal_string_list(node):
    if (
        isinstance(node, (ast.List, ast.Tuple))
        and all(isinstance(elt, ast.Constant) and isinstance(elt.value, str) for elt in node.elts)
    ):
        return [elt.value for elt in node.elts]
    return None


def _pytest_param_id(node):
    if isinstance(node, ast.Call) and ast.unparse(node.func).endswith(".param"):
        for keyword in node.keywords:
            if keyword.arg == "id" and isinstance(keyword.value, ast.Constant):
                if isinstance(keyword.value.value, str):
                    return keyword.value.value
    return None


def _extract_parametrize(fn, constants):
    dimensions = []
    for decorator in fn.decorator_list:
        if not (
            isinstance(decorator, ast.Call)
            and ast.unparse(decorator.func).endswith(".parametrize")
        ):
            continue
        if len(decorator.args) < 2:
            raise ManifestError(f"{fn.name}: parametrize without names and cases")
        names_node, cases_node = decorator.args[0], decorator.args[1]
        if not (isinstance(names_node, ast.Constant) and isinstance(names_node.value, str)):
            raise ManifestError(f"{fn.name}: parametrize names are not a literal string")
        names = [name.strip() for name in names_node.value.split(",") if name.strip()]
        source = cases_node.id if isinstance(cases_node, ast.Name) else None
        if isinstance(cases_node, ast.Name):
            resolved = constants.get(cases_node.id)
            if resolved is None:
                raise ManifestError(f"{fn.name}: cannot resolve parametrize source {cases_node.id}")
            cases_node = resolved
        if not isinstance(cases_node, (ast.List, ast.Tuple)):
            raise ManifestError(f"{fn.name}: parametrize cases are not a literal list")
        cases = len(cases_node.elts)
        ids = None
        ids_keyword = next((kw for kw in decorator.keywords if kw.arg == "ids"), None)
        if ids_keyword is not None:
            ids = _literal_string_list(ids_keyword.value)
            if ids is None:
                raise ManifestError(f"{fn.name}: parametrize ids are not a literal string list")
            if len(ids) != cases:
                raise ManifestError(f"{fn.name}: parametrize ids count differs from cases count")
        else:
            param_ids = [_pytest_param_id(elt) for elt in cases_node.elts]
            if all(param_id is not None for param_id in param_ids):
                ids = param_ids
        dimensions.append({"names": names, "cases": cases, "ids": ids, "source": source})
    return dimensions


def collect_definitions(sources):
    """Parse test definitions and module fixtures from source_by_file."""
    definitions = {}
    suite_fixtures = {}
    for label, source in sources.items():
        tree = ast.parse(source, filename=label)
        constants = {}
        for stmt in tree.body:
            if (
                isinstance(stmt, ast.Assign)
                and len(stmt.targets) == 1
                and isinstance(stmt.targets[0], ast.Name)
            ):
                constants[stmt.targets[0].id] = stmt.value

        fixtures = []
        for stmt in tree.body:
            if not isinstance(stmt, ast.FunctionDef):
                continue
            for decorator in stmt.decorator_list:
                autouse = _fixture_autouse(decorator)
                if autouse is not None:
                    fixtures.append(
                        {"name": stmt.name, "autouse": autouse, "params": _function_params(stmt)}
                    )
                    break
        suite_fixtures[label] = fixtures

        def register(fn, class_name):
            if not fn.name.startswith("test_"):
                return
            params = _function_params(fn)
            dimensions = _extract_parametrize(fn, constants)
            parametrized_names = {name for dim in dimensions for name in dim["names"]}
            fixture_names = [param for param in params if param not in parametrized_names]
            qualified = f"{class_name}::{fn.name}" if class_name else fn.name
            identifier = f"{label}::{qualified}"
            if identifier in definitions:
                raise ManifestError(f"duplicate test definition in source: {identifier}")
            definitions[identifier] = {
                "id": identifier,
                "file": label,
                "name": fn.name,
                "class": class_name,
                "parametrize": dimensions,
                "fixtures": fixture_names,
            }

        for stmt in tree.body:
            if _is_function(stmt):
                register(stmt, None)
            elif isinstance(stmt, ast.ClassDef) and stmt.name.startswith("Test"):
                for child in stmt.body:
                    if _is_function(child):
                        register(child, stmt.name)
    return definitions, suite_fixtures


def dedicated_sources():
    return {label: (ROOT / label).read_text(encoding="utf-8") for label in DEDICATED_SUITES}


def load_manifest(path=MANIFEST_PATH):
    return json.loads(Path(path).read_text(encoding="utf-8"))


def _validate_parametrize_dimensions(entry, identifier, errors):
    dimensions = entry.get("parametrize")
    if not isinstance(dimensions, list):
        errors.append(f"{identifier}: parametrize must be a list")
        return
    for dim in dimensions:
        if not isinstance(dim, dict):
            errors.append(f"{identifier}: parametrize dimension must be an object")
            continue
        names = dim.get("names")
        if not (
            isinstance(names, list)
            and names
            and all(isinstance(name, str) and name for name in names)
        ):
            errors.append(f"{identifier}: parametrize dimension needs non-empty string names")
        cases = dim.get("cases")
        if not isinstance(cases, int) or isinstance(cases, bool) or cases < 1:
            errors.append(f"{identifier}: parametrize cases must be a positive integer")
        ids = dim.get("ids")
        if ids is not None:
            if not (isinstance(ids, list) and all(isinstance(item, str) for item in ids)):
                errors.append(f"{identifier}: parametrize ids must be a list of strings or null")
            elif isinstance(cases, int) and len(ids) != cases:
                errors.append(f"{identifier}: parametrize ids count does not match cases")
        source = dim.get("source")
        if source is not None and not isinstance(source, str):
            errors.append(f"{identifier}: parametrize source must be a string or null")


def _validate_test_schema(entry, identifier, manifest_owners, manifest_platforms, errors):
    for field in REQUIRED_TEST_FIELDS:
        if field not in entry:
            errors.append(f"{identifier}: manifest test entry missing required field {field}")
    file_name = entry.get("file")
    name = entry.get("name")
    class_name = entry.get("class")
    expected_id = f"{file_name}::{(class_name + '::') if class_name else ''}{name}"
    if entry.get("id") != expected_id:
        errors.append(f"{identifier}: id does not match file/class/name ({expected_id})")
    if class_name is not None and not isinstance(class_name, str):
        errors.append(f"{identifier}: class must be a string or null")
    owner = entry.get("target_owner")
    if owner not in VALID_OWNERS or owner not in manifest_owners:
        errors.append(f"{identifier}: invalid target_owner {owner!r}")
    platform = entry.get("platform")
    if platform not in VALID_PLATFORMS or platform not in manifest_platforms:
        errors.append(f"{identifier}: invalid platform {platform!r}")
    note = entry.get("platform_note")
    if note is not None and not isinstance(note, str):
        errors.append(f"{identifier}: platform_note must be a string or null")
    _validate_parametrize_dimensions(entry, identifier, errors)
    fixtures = entry.get("fixtures")
    if not isinstance(fixtures, list) or not all(isinstance(item, str) for item in fixtures):
        errors.append(f"{identifier}: fixtures must be a list of strings")
    requirements = entry.get("requirements")
    if not (
        isinstance(requirements, list)
        and all(isinstance(item, str) and item in VALID_REQUIREMENTS for item in requirements)
    ):
        errors.append(f"{identifier}: invalid requirements list")
    disposition = entry.get("disposition")
    if disposition not in VALID_DISPOSITIONS:
        errors.append(f"{identifier}: invalid disposition {disposition!r}")
    if disposition == "migrated":
        migration = entry.get("migration")
        valid_migration = (
            isinstance(migration, dict)
            and isinstance(migration.get("replacement"), str)
            and bool(migration["replacement"].strip())
            and isinstance(migration.get("note"), str)
            and bool(migration["note"].strip())
        )
        if not valid_migration:
            errors.append(
                f"{identifier}: migrated entry must record migration replacement and note"
            )


def _validate_ancillary(manifest, errors):
    ancillary = manifest.get("ancillary_tests")
    if not isinstance(ancillary, list):
        errors.append("manifest ancillary_tests must be a list")
        return
    required = ["id", "path", "kind", "name", "target_owner", "platform", "disposition"]
    seen_ids = set()
    for entry in ancillary:
        if not isinstance(entry, dict):
            errors.append("ancillary test entry must be an object")
            continue
        identifier = entry.get("id", "<missing id>")
        for field in required:
            if field not in entry:
                errors.append(f"ancillary entry {identifier} missing required field {field}")
        expected_id = f"{entry.get('path')}::{entry.get('name')}"
        if entry.get("id") != expected_id:
            errors.append(f"ancillary entry {identifier} id does not match path/name")
        if identifier in seen_ids:
            errors.append(f"duplicate ancillary test id: {identifier}")
        seen_ids.add(identifier)
        if entry.get("kind") not in {"python", "go"}:
            errors.append(f"ancillary entry {identifier} has invalid kind {entry.get('kind')!r}")
        if entry.get("target_owner") not in VALID_OWNERS:
            errors.append(
                f"ancillary entry {identifier} has invalid target_owner {entry.get('target_owner')!r}"
            )
        if entry.get("platform") not in VALID_PLATFORMS:
            errors.append(f"ancillary entry {identifier} has invalid platform {entry.get('platform')!r}")
        if entry.get("disposition") not in VALID_DISPOSITIONS:
            errors.append(
                f"ancillary entry {identifier} has invalid disposition {entry.get('disposition')!r}"
            )


def _validate_upstream_prs(manifest, errors):
    upstream = manifest.get("upstream_prs")
    if not isinstance(upstream, list):
        errors.append("manifest upstream_prs must be a list")
        return
    seen_numbers = set()
    required = [
        "number",
        "title",
        "state",
        "url",
        "touched_files",
        "behavioral_obligations",
        "test_obligations",
        "disposition",
    ]
    for pr in upstream:
        if not isinstance(pr, dict):
            errors.append("upstream_pr entry must be an object")
            continue
        number = pr.get("number")
        label = f"upstream_pr {number!r}"
        for field in required:
            if field not in pr:
                errors.append(f"{label} missing required field {field}")
        if not isinstance(number, int) or isinstance(number, bool):
            errors.append(f"{label} number must be an integer")
        if number in seen_numbers:
            errors.append(f"duplicate upstream_pr number: {number}")
        seen_numbers.add(number)
        for field in ("title", "state", "url", "disposition"):
            if not (isinstance(pr.get(field), str) and pr[field].strip()):
                errors.append(f"{label} has empty {field}")
        if not (isinstance(pr.get("url"), str) and pr["url"].startswith("https://")):
            errors.append(f"{label} url must be an https URL")
        files = pr.get("touched_files")
        if not (
            isinstance(files, list)
            and files
            and all(isinstance(item, str) and item for item in files)
        ):
            errors.append(f"{label} touched_files must be a non-empty list of paths")
        obligations = pr.get("behavioral_obligations")
        if not (
            isinstance(obligations, list)
            and obligations
            and all(isinstance(item, str) and item.strip() for item in obligations)
        ):
            errors.append(f"{label} behavioral_obligations must be a non-empty list")
        changes = pr.get("test_obligations")
        if not isinstance(changes, dict):
            errors.append(f"{label} test_obligations must be an object")
        else:
            adds = changes.get("adds")
            modifies = changes.get("modifies")
            if not isinstance(adds, list):
                errors.append(f"{label} test_obligations.adds must be a list")
                adds = []
            if not isinstance(modifies, list):
                errors.append(f"{label} test_obligations.modifies must be a list")
                modifies = []
            if not adds and not modifies:
                errors.append(f"{label} test_obligations must name an added or modified test")
            for item in adds:
                if not (
                    isinstance(item, dict)
                    and isinstance(item.get("file"), str)
                    and item["file"]
                    and isinstance(item.get("name"), str)
                    and item["name"]
                ):
                    errors.append(f"{label} added test obligation needs file and name")
            for item in modifies:
                if not (
                    isinstance(item, dict)
                    and isinstance(item.get("file"), str)
                    and item["file"]
                    and isinstance(item.get("name"), str)
                    and item["name"]
                    and isinstance(item.get("change"), str)
                    and item["change"].strip()
                ):
                    errors.append(f"{label} modified test obligation needs file, name and change")


def validate_manifest(manifest, sources):
    """Raise ManifestError if schema or inventory mapping is invalid."""
    errors = []
    if not isinstance(manifest, dict):
        raise ManifestError("manifest root must be a JSON object")
    for field in REQUIRED_TOP_FIELDS:
        if field not in manifest:
            errors.append(f"manifest missing required field: {field}")
    if manifest.get("schema_version") != 1:
        errors.append(f"unsupported schema_version: {manifest.get('schema_version')!r}")
    if manifest.get("source_issue") != 1992:
        errors.append(f"source_issue must be 1992, got {manifest.get('source_issue')!r}")
    if not (isinstance(manifest.get("description"), str) and manifest["description"].strip()):
        errors.append("description must be a non-empty string")
    owners = manifest.get("owners")
    if not isinstance(owners, dict):
        errors.append("owners must be an object")
        owners = {}
    elif set(owners) != VALID_OWNERS:
        errors.append(
            f"owners must name exactly {sorted(VALID_OWNERS)}, got {sorted(owners)}"
        )
    platforms = manifest.get("platforms")
    if not isinstance(platforms, dict):
        errors.append("platforms must be an object")
        platforms = {}
    elif set(platforms) != VALID_PLATFORMS:
        errors.append(
            f"platforms must name exactly {sorted(VALID_PLATFORMS)}, got {sorted(platforms)}"
        )
    vocabulary = manifest.get("requirement_vocabulary")
    if not isinstance(vocabulary, dict) or set(vocabulary) != VALID_REQUIREMENTS:
        errors.append(
            f"requirement_vocabulary must name exactly {sorted(VALID_REQUIREMENTS)}"
        )

    definitions, parsed_fixtures = collect_definitions(sources)

    baseline = manifest.get("baseline")
    if not isinstance(baseline, dict):
        errors.append("baseline must be an object")
    else:
        total = baseline.get("test_definitions")
        if not isinstance(total, int) or isinstance(total, bool) or total < 0:
            errors.append("baseline.test_definitions must be a non-negative integer")
        by_suite = baseline.get("by_suite")
        if not isinstance(by_suite, dict):
            errors.append("baseline.by_suite must be an object")
        else:
            if not all(
                isinstance(label, str)
                and isinstance(count, int)
                and not isinstance(count, bool)
                and count >= 0
                for label, count in by_suite.items()
            ):
                errors.append("baseline.by_suite values must be non-negative integers")
            elif isinstance(total, int) and sum(by_suite.values()) != total:
                errors.append(
                    f"baseline.by_suite sums to {sum(by_suite.values())}, not {total}"
                )
            counts = {}
            for definition in definitions.values():
                counts[definition["file"]] = counts.get(definition["file"], 0) + 1
            for label, count in counts.items():
                if by_suite.get(label) != count:
                    errors.append(
                        f"baseline by_suite count for {label} is {by_suite.get(label)!r}, "
                        f"but the suite defines {count} tests"
                    )
        ancillary_count = baseline.get("ancillary_tests")
        if not isinstance(ancillary_count, int) or isinstance(ancillary_count, bool) or ancillary_count < 0:
            errors.append("baseline.ancillary_tests must be a non-negative integer")
        elif isinstance(manifest.get("ancillary_tests"), list) and ancillary_count != len(
            manifest["ancillary_tests"]
        ):
            errors.append(
                f"baseline.ancillary_tests is {ancillary_count}, "
                f"but {len(manifest['ancillary_tests'])} are listed"
            )

    manifest_fixtures = manifest.get("suite_fixtures")
    if not isinstance(manifest_fixtures, dict):
        errors.append("suite_fixtures must be an object")
        manifest_fixtures = {}
    if set(manifest_fixtures) != set(sources):
        errors.append(
            "suite_fixtures keys must match dedicated suites: "
            f"expected {sorted(sources)}, got {sorted(manifest_fixtures)}"
        )
    for label, expected in parsed_fixtures.items():
        if manifest_fixtures.get(label) != expected:
            errors.append(f"suite_fixtures for {label} are out of date with source")

    tests = manifest.get("tests")
    if not isinstance(tests, list):
        errors.append("tests must be a list")
        tests = []
    seen_ids = set()
    manifest_ids = set()
    for entry in tests:
        if not isinstance(entry, dict):
            errors.append("manifest tests entry must be an object")
            continue
        identifier = entry.get("id", "<missing id>")
        if not isinstance(identifier, str) or not identifier:
            errors.append("manifest test entry missing string id")
            continue
        if identifier in seen_ids:
            errors.append(f"duplicate manifest test id: {identifier}")
        seen_ids.add(identifier)
        manifest_ids.add(identifier)
        _validate_test_schema(entry, identifier, owners, platforms, errors)
        if entry.get("file") not in sources:
            errors.append(f"manifest test entry references unknown suite: {identifier}")

    for identifier in sorted(definitions):
        if identifier not in manifest_ids:
            errors.append(f"unmapped test definition: {identifier}")

    for entry in tests:
        if not isinstance(entry, dict):
            continue
        identifier = entry.get("id")
        if not isinstance(identifier, str):
            continue
        if identifier not in definitions:
            disposition = entry.get("disposition")
            migration = entry.get("migration")
            has_migration = (
                disposition == "migrated"
                and isinstance(migration, dict)
                and isinstance(migration.get("replacement"), str)
                and bool(migration["replacement"].strip())
                and isinstance(migration.get("note"), str)
                and bool(migration["note"].strip())
            )
            if not has_migration:
                errors.append(
                    "manifest entry references missing test definition without a recorded "
                    f"migration: {identifier}"
                )
            continue
        if entry.get("disposition") == "migrated":
            errors.append(f"manifest entry marks a present test definition as migrated: {identifier}")
        expected = definitions[identifier]
        for field in ("file", "name", "class", "parametrize", "fixtures"):
            if entry.get(field) != expected[field]:
                errors.append(
                    f"manifest entry out of date with test definition {identifier}: {field} differs"
                )

    _validate_ancillary(manifest, errors)
    _validate_upstream_prs(manifest, errors)
    if errors:
        raise ManifestError("\n".join(errors))


def test_every_dedicated_rc_test_definition_is_in_manifest():
    manifest = load_manifest()
    sources = dedicated_sources()
    validate_manifest(manifest, sources)
    definitions, _ = collect_definitions(sources)
    assert len(definitions) == 322
    assert manifest["baseline"]["test_definitions"] == 322
    assert manifest["baseline"]["by_suite"] == {
        "tests/rc_hosts_test.py": 226,
        "tests/rc_bridge_test.py": 80,
        "tests/rc_bridge_nested_launch_test.py": 9,
        "tests/rc_install_test.py": 5,
        "tests/rc_route_key_repro_test.py": 2,
    }
    manifest_ids = {entry["id"] for entry in manifest["tests"]}
    assert manifest_ids == set(definitions)
    assert all(entry["disposition"] == "active" for entry in manifest["tests"])
    assert {entry["target_owner"] for entry in manifest["tests"]} == VALID_OWNERS
    assert manifest["tests"] and any(
        entry["platform"] == "darwin" for entry in manifest["tests"]
    )
    assert any(entry["parametrize"] for entry in manifest["tests"])
    assert any(entry["fixtures"] for entry in manifest["tests"])


def test_manifest_records_parametrized_dimensions_and_fixture_variants():
    manifest = load_manifest()
    by_id = {entry["id"]: entry for entry in manifest["tests"]}
    read_failures = by_id["tests/rc_hosts_test.py::test_an_unreadable_config_does_not_take_the_supervisor_down"]
    assert read_failures["parametrize"] == [
        {
            "names": ["boom"],
            "cases": 2,
            "ids": ["permissions-pulled", "undecodable-bytes"],
            "source": "READ_FAILURES",
        }
    ]
    stacked = by_id[
        "tests/rc_bridge_test.py::test_termination_during_proxy_startup_removes_the_route_key"
    ]
    assert [dim["names"] for dim in stacked["parametrize"]] == [["spawn_mode"], ["sig", "expected"]]
    assert [dim["cases"] for dim in stacked["parametrize"]] == [2, 4]
    serving_edge = by_id["tests/rc_bridge_test.py::test_an_edge_state_name_keeps_a_profile_name_and_cleans_every_other_route"]
    assert serving_edge["fixtures"] == ["tmp_path", "monkeypatch", "serving_edge"]
    assert manifest["suite_fixtures"]["tests/rc_hosts_test.py"] == [
        {"name": "state_dir", "autouse": True, "params": ["tmp_path", "monkeypatch"]}
    ]


def test_manifest_records_ancillary_rc_tests():
    manifest = load_manifest()
    paths = {entry["path"] for entry in manifest["ancillary_tests"]}
    assert paths == EXPECTED_ANCILLARY_PATHS
    by_name = {(entry["path"], entry["name"]): entry for entry in manifest["ancillary_tests"]}
    assert by_name[
        (
            "tests/credential_rc_trust_test.py",
            "RemoteControlTrustSeed::test_remote_control_trust_seed_keeps_claude_json_private",
        )
    ]["target_owner"] == "rc"
    assert by_name[("cli/doctor_rc_test.go", "TestRemoteControlUnitLivesInDoctorRCFile")][
        "target_owner"
    ] == "cli"
    agentproxy_tests = [entry for entry in manifest["ancillary_tests"] if entry["path"] == "agentproxy/rcverbs_test.go"]
    util_tests = [entry for entry in manifest["ancillary_tests"] if entry["path"] == "util/rcrules_test.go"]
    assert len(agentproxy_tests) == 8 and all(entry["target_owner"] == "agentproxy" for entry in agentproxy_tests)
    assert len(util_tests) == 12 and all(entry["target_owner"] == "util" for entry in util_tests)


def test_open_upstream_pr_obligations_are_recorded():
    manifest = load_manifest()
    upstream = manifest["upstream_prs"]
    assert {pr["number"] for pr in upstream} == UPSTREAM_PR_NUMBERS
    by_number = {pr["number"]: pr for pr in upstream}
    for number, pr in by_number.items():
        assert pr["state"] == "OPEN", (number, pr["state"])
        assert pr["url"] == f"https://github.com/akleizor/ccmorph/pull/{number}"
        assert pr["behavioral_obligations"]
        assert pr["touched_files"]
        assert pr["disposition"]
        assert pr["test_obligations"]["adds"] or pr["test_obligations"]["modifies"]
    p1833 = by_number[1833]
    assert {
        "addons/remote-control/ccmorph-rc-hosts",
        "tests/rc_hosts_test.py",
    } <= set(p1833["touched_files"])
    assert len(p1833["test_obligations"]["adds"]) == 10
    assert any("park" in text.lower() for text in p1833["behavioral_obligations"])
    assert any("lane" in text.lower() for text in p1833["behavioral_obligations"])
    p1302 = by_number[1302]
    assert p1302["test_obligations"]["adds"] == []
    assert p1302["test_obligations"]["modifies"] == [
        {
            "file": "tests/rc_install_test.py",
            "name": "test_supervisor_plist_is_interactive_and_kept_alive",
            "change": "adds the checkout parameter with unlocked, session-lock, deployment-lock and clone variants",
        }
    ]
    assert any("persistent lock" in text.lower() or "worktree lock" in text.lower() for text in p1302["behavioral_obligations"])
    p1196 = by_number[1196]
    assert p1196["test_obligations"]["adds"] == [
        {
            "file": "tests/rc_hosts_test.py",
            "name": "test_a_bypass_host_passes_a_settings_file_that_holds_threads_in_bypass",
        }
    ]
    assert any("settings" in text.lower() for text in p1196["behavioral_obligations"])


def _fixture_sources():
    suite = "tests/fixture_unmapped_test.py"
    source = """\
import pytest


@pytest.fixture(autouse=True)
def fixture_state(tmp_path):
    return tmp_path


@pytest.mark.parametrize("mode", ["one", "two"], ids=["first", "second"])
def test_mapped_fixture_case(mode):
    pass


def test_deliberately_unmapped(fixture_state):
    pass
"""
    return suite, {suite: source}


def _fixture_manifest(suite, *, include_unmapped=False):
    definitions, suite_fixtures = collect_definitions(_fixture_sources()[1])
    entries = []
    for identifier in sorted(definitions):
        if not include_unmapped and identifier.endswith("::test_deliberately_unmapped"):
            continue
        meta = definitions[identifier]
        entry = dict(meta)
        entry.update(
            {
                "target_owner": "rc",
                "platform": "portable",
                "platform_note": None,
                "requirements": [],
                "disposition": "active",
            }
        )
        entries.append(entry)
    return {
        "schema_version": 1,
        "source_issue": 1992,
        "description": "Temporary fixture manifest for validator unit tests.",
        "owners": {owner: f"{owner} owner" for owner in sorted(VALID_OWNERS)},
        "platforms": {platform: f"{platform} platform" for platform in sorted(VALID_PLATFORMS)},
        "requirement_vocabulary": {
            requirement: f"{requirement} requirement" for requirement in sorted(VALID_REQUIREMENTS)
        },
        "baseline": {
            "test_definitions": len(entries),
            "by_suite": {suite: len(entries)},
            "ancillary_tests": 0,
        },
        "suite_fixtures": suite_fixtures,
        "tests": entries,
        "ancillary_tests": [],
        "upstream_prs": [],
    }


def test_validator_rejects_a_deliberately_unmapped_test_fixture():
    suite, sources = _fixture_sources()
    manifest = _fixture_manifest(suite)
    assert {entry["name"] for entry in manifest["tests"]} == {"test_mapped_fixture_case"}
    with pytest.raises(ManifestError, match="unmapped test definition.*test_deliberately_unmapped"):
        validate_manifest(manifest, sources)
    complete = _fixture_manifest(suite, include_unmapped=True)
    validate_manifest(complete, sources)
    by_name = {entry["name"]: entry for entry in complete["tests"]}
    assert by_name["test_mapped_fixture_case"]["parametrize"] == [
        {"names": ["mode"], "cases": 2, "ids": ["first", "second"], "source": None}
    ]
    assert by_name["test_mapped_fixture_case"]["fixtures"] == []


def test_validator_rejects_schema_errors_and_allows_recorded_migrations():
    suite, sources = _fixture_sources()
    manifest = _fixture_manifest(suite, include_unmapped=True)
    validate_manifest(manifest, sources)

    bad_owner = copy.deepcopy(manifest)
    bad_owner["tests"][0]["target_owner"] = "not-an-owner"
    with pytest.raises(ManifestError, match="invalid target_owner"):
        validate_manifest(bad_owner, sources)

    missing_field = copy.deepcopy(manifest)
    del missing_field["tests"][0]["platform"]
    with pytest.raises(ManifestError, match="missing required field platform"):
        validate_manifest(missing_field, sources)

    missing_without_migration = copy.deepcopy(manifest)
    missing_without_migration["tests"].append(
        {
            "id": f"{suite}::test_removed_upstream",
            "file": suite,
            "name": "test_removed_upstream",
            "class": None,
            "target_owner": "rc",
            "platform": "portable",
            "platform_note": None,
            "parametrize": [],
            "fixtures": [],
            "requirements": [],
            "disposition": "active",
        }
    )
    with pytest.raises(ManifestError, match="missing test definition without a recorded migration"):
        validate_manifest(missing_without_migration, sources)

    migrated = copy.deepcopy(missing_without_migration)
    migrated["tests"][-1]["disposition"] = "migrated"
    migrated["tests"][-1]["migration"] = {
        "replacement": "tests/test_go_rc_parity.py::test_replacement",
        "note": "Removed in an upstream Go migration commit.",
    }
    validate_manifest(migrated, sources)


def test_validator_rejects_unrecorded_suite_fixture_or_parameter_drift():
    suite, sources = _fixture_sources()
    manifest = _fixture_manifest(suite, include_unmapped=True)
    drift = copy.deepcopy(manifest)
    drift["suite_fixtures"][suite][0]["autouse"] = False
    with pytest.raises(ManifestError, match="suite_fixtures"):
        validate_manifest(drift, sources)
    param_drift = copy.deepcopy(manifest)
    param_drift["tests"][1]["parametrize"][0]["cases"] = 3
    with pytest.raises(ManifestError, match="parametrize"):
        validate_manifest(param_drift, sources)
