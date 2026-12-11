"""An aging module pin silently re-opens a fixed vulnerability (GH-1337).

`golang.org/x/net v0.60.0` shipped two called CPU-exhaustion holes —
GO-2026-7051 through `netroute.Exempt` -> `httpproxy.Config.ProxyFunc` ->
`idna.Profile.ToASCII`, and GO-2026-7052 through `agentproxy.Proxy.forward`
-> `httputil.ReverseProxy.ServeHTTP` — both fixed in `v0.64.0`. Nothing in
the repo refreshes the pin (no dependency bot, no vulnerability check in
the gate), so the pin itself is the thing to guard: this test fails on any
go.mod that carries a module below the version its advisory was fixed in.

The comparison is on integer (major, minor, patch), never on the version
string: "v0.9.0" sorts above "v0.64.0" as text but below it as a version,
so a lexicographic guard would pass the very hole it exists to catch.
"""
import re
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent

# module -> ((minimum major, minor, patch), advisories the floor answers to)
VULN_FLOORS = {
    "golang.org/x/net": ((0, 64, 0), "GO-2026-7051, GO-2026-7052"),
}

REQ_LINE = re.compile(r"^\s*([\w.~/-]+)\s+v(\d+)\.(\d+)\.(\d+)\b")


def go_mod_pins(text):
    """{module: (major, minor, patch)} for every versioned require line.

    Covers both shapes go.mod uses: single-line `require mod v1.2.3` and
    `require ( ... )` blocks whose lines are bare `mod v1.2.3`.
    """
    pins = {}
    in_block = False
    for line in text.splitlines():
        stripped = line.strip()
        if stripped.startswith("//"):
            continue
        if in_block:
            if stripped.startswith(")"):
                in_block = False
                continue
        elif stripped.startswith("require ("):
            in_block = True
            continue
        elif stripped.startswith("require "):
            line = stripped[len("require "):]
        else:
            continue
        m = REQ_LINE.match(line)
        if m:
            pins[m.group(1)] = tuple(int(g) for g in m.groups()[1:])
    return pins


def test_xnet_pin_is_at_or_above_the_cpu_exhaustion_fix():
    pins = go_mod_pins((ROOT / "go.mod").read_text())
    module, (floor, advisories) = "golang.org/x/net", VULN_FLOORS["golang.org/x/net"]
    assert module in pins, f"{module} is not pinned in go.mod at all"
    assert pins[module] >= floor, (
        f"{module} is pinned to v{pins[module][0]}.{pins[module][1]}."
        f"{pins[module][2]}, below the {advisories} fix in v{floor[0]}.{floor[1]}.{floor[2]}"
    )


def test_go_sum_carries_both_hashes_for_the_pinned_version():
    """A bumped go.mod whose go.sum lost a hash line fails every `go build`."""
    pins = go_mod_pins((ROOT / "go.mod").read_text())
    module = "golang.org/x/net"
    assert module in pins, f"{module} is not pinned in go.mod at all"
    major, minor, patch = pins[module]
    version = f"v{major}.{minor}.{patch}"
    lines = (ROOT / "go.sum").read_text().splitlines()
    got = set()
    for line in lines:
        rest = line.removeprefix(f"{module} {version}")
        if rest.startswith(" h1:"):
            got.add("module zip (h1:)")
        elif rest.startswith("/go.mod h1:"):
            got.add("go.mod (/go.mod h1:)")
    assert len(got) == 2, (
        f"go.sum must carry both the module zip hash and the go.mod hash for "
        f"{module} {version}; found {sorted(got) or 'neither'}"
    )
