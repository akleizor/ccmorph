"""Kind 50: doctor must carry the evidence and repair into its final verdict."""

import json

import pytest

from doctor_test import OK_CURL, ROOT, run_doctor


def readiness_report(tmp_path, conf, curl):
    # Only the fixture's tools are visible. No completion file or login shell
    # is needed to test readiness, and the stub never calls a live backend.
    install = tmp_path / "install"
    (install / "lib").mkdir(parents=True)
    (install / "libexec").symlink_to(ROOT / "libexec", target_is_directory=True)
    result, _, _ = run_doctor(tmp_path, conf, curl, env_extra={
        "PATH": str(tmp_path / "bin"),
        "CCMORPH_LIB_DIR": str(tmp_path / "install" / "lib"),
        "SHELL": str(tmp_path / "bin" / "disabled-shell"),
        "ZDOTDIR": str(tmp_path / "home"),
        "FPATH": "",
        "CCMORPH_REACH_BOUND": "5",
        "CCMORPH_REACH_PROGRESS": "1",
    })
    return result


@pytest.mark.parametrize(("profile_type", "response", "status", "verdict"), [
    ("token", "200", 0, "OK ready: start it with ccmorph run demo"),
    ("token", "401", 1, "FAIL not ready: replace the token: ccmorph config demo"),
    ("token", "silent", 1, "WARN may not start: check endpoint (see above); then: ccmorph run demo"),
    ("sub", "200", 0, "OK ready: start it with ccmorph run demo"),
    ("sub", "401", 1, "WARN may not start: check credentials (see above); then: ccmorph run demo"),
    ("sub", "silent", 1, "WARN may not start: check endpoint (see above); then: ccmorph run demo"),
])
def test_kind_50_credential_verdict_matches_probe(tmp_path, profile_type, response, status, verdict):
    if profile_type == "sub":
        home = tmp_path / "state" / "profiles" / "demo"
        home.mkdir(parents=True)
        (home / ".credentials.json").write_text(json.dumps({
            "claudeAiOauth": {"accessToken": "fixture-token", "refreshToken": "fixture-refresh"},
        }))
        conf = "type=sub\nemail=fixture@example.test\n"
    else:
        conf = "type=token\ntoken=fixture-token\n"
    curl = ("#!/bin/sh\nexit 1\n" if response == "silent" else
            f"#!/bin/sh\nprintf '%s\\n' '{{\"data\":[]}}' '__CCMORPH_STATUS__{response}'\n")
    result = readiness_report(tmp_path, conf, curl)
    lines = result.stdout.splitlines()
    assert (result.returncode, lines[-1:]) == (status, [verdict]), (
        f"Restore the final verdict and exit status for the {profile_type} probe "
        f"with response {response}: expected {verdict!r} at exit {status}, got exit "
        f"{result.returncode}. Report:\n{result.stdout}{result.stderr}")


def test_kind_50_mask_refusal_verdict_names_repair(tmp_path):
    result = readiness_report(tmp_path, "type=apikey\nbase_url=https://example.test\n"
                              "api_key=k\nenv.CCMORPH_MASK=yes\n", OK_CURL)
    verdict = "FAIL not ready: set env.CCMORPH_MASK=1 or 0: ccmorph config demo"
    assert (result.returncode, result.stdout.splitlines()[-1:]) == (1, [verdict]), (
        "Restore the refused mask value's repair in the final verdict and exit 1. "
        f"Report:\n{result.stdout}{result.stderr}")
