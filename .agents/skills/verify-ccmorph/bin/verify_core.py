"""verify_core: the driver core every Hive repo's verification skill runs on.

A repo's bin/verify-<repo> holds only its probes; this file holds the rest and is byte-identical in every Hive repo
(agents-harness templates/hive-repo is its home: `hive stamp` writes it, `hive contract` holds it there). Stdlib only,
Python 3.8 (the oldest any Hive repo's CI runs), and no import from the harness, because a public repo runs it on
hosted runners.

A driver:

    #!/usr/bin/env python3
    import sys
    from pathlib import Path
    sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "bin"))
    from verify_core import Result, main

    def hello(root, evidence):          # root: the repo root; evidence: the run's evidence dir
        ...
        return Result(entry_point="bin/hello --flag", cmd=["bin/hello", "--flag"], exit=rc,
                      checks={"exit_0": rc == 0}, log=out)

    if __name__ == "__main__":
        sys.exit(main({"hello": hello}))

features.json, in the skill dir, is the routing table, kept once:

    {"features": [{"name": "hello", "paths": ["src/hello/", "bin/hello"], "gate": true}, ...],
     "self_proves": ["hello"]}

  paths        what this feature proves: an entry ending in "/" is a directory and covers every path under it;
               any other entry is one file and covers only that exact path.
  gate         true: `all` and `--changed` drive it, so it reaches only this checkout (no live service, device,
               network or credential) and fits the merge gate's 120 s. false: driven by name only.
  self_proves  gate features a change under the skill dir itself (driver, this core, features.json) drives.
  A key starting with "_" is a note and is ignored. A feature with no probe is listed but not driven here (it needs
  a live machine); naming it exits 2. Every gate feature has a probe.

Every driver's CLI:

  verify-<repo> FEATURE|all [--evidence DIR]
  verify-<repo> --changed PATH... [--evidence DIR]   the merge gate: drive each gate feature the paths touch;
                                                      none touched: exit 0 with no output
  verify-<repo> --list                               each feature, whether the gate drives it, whether it has a probe
  verify-<repo> --route PATH...                      one line per PATH: PATH, a tab, then the features (gate or not)
                                                      whose paths cover it, space-separated; none: nothing after the tab
  verify-<repo> --check-cases CASES                  every mutation in CASES (the skill's evals/cases.json) routes
                                                      to its own feature, so the gate drives the feature a regression
                                                      there flips; exit 1 naming each one that does not

Evidence: DIR/<feature>.json (CONTRACT's keys, then seconds and the probe's extra) and DIR/<feature>.log.
DIR defaults to <repo root>/.verify/<UTC stamp>.
Exit 0 every driven feature passed, 1 one failed, 2 a usage error or an unsound features.json.
"""
from __future__ import annotations

import argparse
import json
import subprocess
import sys
import time
import traceback
from dataclasses import dataclass, field
from pathlib import Path

ROOT = Path(__file__).resolve().parents[4]
SKILL = Path(__file__).resolve().parents[1]
SKILL_REL = SKILL.relative_to(ROOT).as_posix() + "/"

# The evidence record every driver writes and bin/verify-eval reads: key -> type. One home, here.
CONTRACT = {"feature": str, "entry_point": str, "cmd": str, "exit": int, "checks": dict, "passed": bool}


@dataclass
class Result:
    """What a probe observed. passed = checks is not empty and every value is truthy."""
    entry_point: str
    cmd: str | list
    exit: int
    checks: dict
    log: str = ""
    extra: dict = field(default_factory=dict)


def feature_problems(doc, probes=None):
    """Every problem with a features.json document as plain strings; empty = sound. With PROBES, also that every
    gate feature has one and every probe is a listed feature."""
    if not isinstance(doc, dict) or not isinstance(doc.get("features"), list) or not doc["features"]:
        return ['features.json must be {"features": [{"name", "paths", "gate"}, ...], "self_proves": [...]}']
    bad, names, gates = [], [], set()
    for key in doc:
        if key not in ("features", "self_proves") and not key.startswith("_"):
            bad.append(f"unknown key {key!r}")
    for i, f in enumerate(doc["features"]):
        if not isinstance(f, dict):
            bad.append(f"features[{i}] is not an object")
            continue
        name = f.get("name")
        if not isinstance(name, str) or not name or name == "all":
            bad.append(f"features[{i}]: name must be a non-empty string other than 'all'")
            continue
        if name in names:
            bad.append(f"{name}: duplicate name")
        names.append(name)
        for key in f:
            if key not in ("name", "paths", "gate") and not key.startswith("_"):
                bad.append(f"{name}: unknown key {key!r}")
        if not isinstance(f.get("paths"), list) or not all(isinstance(p, str) and p for p in f["paths"]):
            bad.append(f"{name}: paths must be a list of paths (a file, or a directory ending in '/')")
        if not isinstance(f.get("gate"), bool):
            bad.append(f"{name}: gate must be true or false")
        elif f["gate"]:
            gates.add(name)
    selfp = doc.get("self_proves", [])
    if not isinstance(selfp, list):
        bad.append("self_proves must be a list of gate features")
    else:
        bad += [f"self_proves: {s!r} is not a gate feature" for s in selfp if s not in gates]
    if probes is not None:
        bad += [f"{p}: a probe with no entry in features.json" for p in probes if p not in names]
        bad += [f"{g}: a gate feature with no probe" for g in sorted(gates) if g not in probes]
    return bad


def load_table(probes):
    """(features in table order, self_proves) from SKILL/features.json; raises ValueError naming every problem."""
    path = SKILL / "features.json"
    try:
        doc = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, ValueError) as e:
        raise ValueError(f"{path}: {e}") from None
    if bad := feature_problems(doc, probes):
        raise ValueError(f"{path} is unsound:\n  " + "\n  ".join(bad))
    return doc["features"], doc.get("self_proves", [])


def covers(entry, path):
    """Whether a features.json path ENTRY covers PATH: a directory entry ends in "/", any other entry is one file."""
    return path == entry or (entry.endswith("/") and path.startswith(entry))


def route(paths, features, self_proves, skill_rel=SKILL_REL):
    """The features (gate or not) whose paths cover any of PATHS, in table order; a path under the skill dir
    (SKILL_REL, repo-relative with a trailing "/") routes to SELF_PROVES."""
    paths = [p[2:] if p.startswith("./") else p for p in paths]
    hit = {f["name"] for f in features if any(covers(e, p) for p in paths for e in f["paths"])}
    if any(p.startswith(skill_rel) for p in paths):
        hit.update(self_proves)
    return [f["name"] for f in features if f["name"] in hit]


def case_routing(mutations, features, self_proves, skill_rel=SKILL_REL):
    """Each eval mutation ({"id", "feature", "file", ...}, the shape of evals/cases.json) whose file does not route to
    its own feature, as a plain problem string; empty = the gate drives the feature each planted regression flips."""
    gates = {f["name"] for f in features if f.get("gate")}
    bad = []
    for m in mutations:
        if m.get("feature") not in gates:
            bad.append(f"{m.get('id', '?')}: {m.get('feature')} is no gate feature, so the gate never drives it; mark it "
                       '"gate": true in features.json, or drop the case')
            continue
        routed = route([m.get("file") or ""], features, self_proves, skill_rel)
        if m.get("feature") not in routed:
            bad.append(f"{m.get('id', '?')}: {m.get('file')} routes to {', '.join(routed) or 'nothing'}, not "
                       f"{m.get('feature')}; add the path to {m.get('feature')}'s paths in features.json, or the gate "
                       "lands a regression there with no evidence")
    return bad


def drive(name, probe, evidence):
    """Run one probe, write its evidence, print its PASS/FAIL line; whether it passed. A probe that raises or times
    out is a failed feature with the reason in its log, never a crashed driver."""
    t0 = time.time()
    try:
        r = probe(ROOT, evidence)
        if not isinstance(r, Result):
            raise TypeError(f"probe {name} returned {type(r).__name__}, not verify_core.Result")
    except subprocess.TimeoutExpired as e:
        cmd = e.cmd if isinstance(e.cmd, str) else " ".join(map(str, e.cmd or [name]))
        r = Result(entry_point=cmd, cmd=cmd, exit=124, checks={"completed": False}, log=f"timed out after {e.timeout} s")
    except Exception:
        r = Result(entry_point=name, cmd=name, exit=1, checks={"completed": False}, log=traceback.format_exc())
    cmd = r.cmd if isinstance(r.cmd, str) else " ".join(map(str, r.cmd))
    passed = bool(r.checks) and all(r.checks.values())
    rec = {"feature": name, "entry_point": r.entry_point, "cmd": cmd, "exit": int(r.exit), "checks": r.checks,
           "passed": passed, "seconds": round(time.time() - t0, 1)}
    rec.update({k: v for k, v in r.extra.items() if k not in rec})
    (evidence / f"{name}.json").write_text(json.dumps(rec, indent=1) + "\n", encoding="utf-8")
    (evidence / f"{name}.log").write_text(f"$ {cmd}\n\n{r.log}\n--- exit {r.exit}\n", encoding="utf-8")
    print(f"{'PASS' if passed else 'FAIL'} {name} -> {evidence / (name + '.json')}", flush=True)
    return passed


def main(probes, argv=None):
    """The driver: parse ARGV (default sys.argv[1:]), drive PROBES {feature: probe(root, evidence) -> Result}."""
    prog = SKILL.name if SKILL.name.startswith("verify-") else "verify-" + SKILL.name
    try:
        features, self_proves = load_table(probes)
    except ValueError as e:
        print(f"{prog}: {e}", file=sys.stderr)
        return 2
    names = [f["name"] for f in features]
    gate = {f["name"] for f in features if f["gate"]}
    doc = (getattr(sys.modules.get("__main__"), "__doc__", None) or "").split("\n\n")[0] or None
    ap = argparse.ArgumentParser(prog=prog, description=doc)
    ap.add_argument("feature", nargs="?", choices=names + ["all"], help="one feature, or `all` (every gate feature)")
    ap.add_argument("--changed", nargs="+", metavar="PATH", help="drive every gate feature these paths touch")
    ap.add_argument("--route", nargs="+", metavar="PATH", help="print each PATH, a tab, the features covering it")
    ap.add_argument("--list", action="store_true", help="print each feature, gate yes/no, probe yes/no")
    ap.add_argument("--check-cases", metavar="CASES", type=Path,
                    help="exit 1 naming each mutation in CASES (evals/cases.json) whose file misses its feature")
    ap.add_argument("--evidence", metavar="DIR", type=Path,
                    default=ROOT / ".verify" / time.strftime("%Y%m%dT%H%M%SZ", time.gmtime()))
    a = ap.parse_args(argv)
    if sum((bool(a.feature), bool(a.changed), bool(a.route), a.list, a.check_cases is not None)) != 1:
        ap.error("give one of: FEATURE, all, --changed PATH..., --route PATH..., --check-cases CASES, --list")
    if a.check_cases is not None:
        try:
            mutations = json.loads(a.check_cases.read_text(encoding="utf-8")).get("mutations", [])
        except (OSError, ValueError, AttributeError) as e:
            print(f"{prog}: {a.check_cases} is not an eval cases file ({e})", file=sys.stderr)
            return 2
        bad = case_routing(mutations, features, self_proves)
        print("\n".join(bad) or f"every mutation in {a.check_cases} routes to its own feature",
              file=sys.stderr if bad else sys.stdout)
        return 1 if bad else 0
    if a.list:
        for n in names:
            print(f"{n:16} gate: {'yes' if n in gate else 'no':4} driven here: {'yes' if n in probes else 'no'}")
        return 0
    if a.route:
        for p in a.route:
            print(p + "\t" + " ".join(route([p], features, self_proves)))
        return 0
    if a.changed:
        chosen = [n for n in route(a.changed, features, self_proves) if n in gate]
        if not chosen:
            return 0  # no gate feature touched: say nothing, change nothing
    elif a.feature == "all":
        chosen = [n for n in names if n in gate]
    elif a.feature not in probes:
        print(f"{prog}: {a.feature} is listed but not driven here: it needs a live machine (see the skill's "
              "SKILL.md)", file=sys.stderr)
        return 2
    else:
        chosen = [a.feature]
    a.evidence.mkdir(parents=True, exist_ok=True)
    return 0 if all([drive(n, probes[n], a.evidence) for n in chosen]) else 1
