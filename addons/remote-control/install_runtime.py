#!/usr/bin/env python3
"""Install Remote Control as a self-contained runtime generation (#1156).

install.sh delegates here. Why a generation and not the checkout: the
com.ccmorph.rc-hosts supervisor is a long-lived LaunchAgent that ran straight
out of a Git checkout, and a `git pull` under it swapped the files its future
children exec (96e534be) and deleted the library a running one still sourced
(544437c3 -> every `_env` handoff of a supervisor that had not restarted). A
checkout is the worst possible thing to bind a long-lived job to: its content
answers to Git, not to the job.

So install stages an *immutable generation* -- a copy of exactly the files the
add-on runs, named by their SHA-256 -- under ~/.local/libexec/ccmorph-rc-runtime,
binds the launchd job to the absolute generation supervisor (never to `current`,
which moves under a running job), and points the ~/.local/bin commands at
`current`, one symlink an update switches atomically. The checkout then holds
none of the running add-on's code: updates, moves and deletions reach the
add-on only through an explicit `install.sh` run, and `install.sh --check` says
(reading only launchd and digests) whether the running job still matches the
checkout. Nothing here prunes old generations: a session's launcher may still
be exec'd from one, and removing code under a live process is the failure this
whole file exists to stop.

Three verbs, no state of their own beyond the runtime tree:
  (install)    stage -> migrate the job -> publish current and the links
  --uninstall  stop the job, remove only what this owns; generations are kept
  --check      read-only: is the RUNNING generation the checkout's current digest?
"""
from __future__ import annotations

import errno
import fcntl
import hashlib
import os
import plistlib
import re
import shutil
import stat
import struct
import subprocess
import sys
import tempfile
from pathlib import Path

# The tree this installer runs from: addons/remote-control/<here> -> <checkout>.
HERE = Path(__file__).resolve().parent
ROOT = HERE.parent.parent
LABEL = "com.ccmorph.rc-hosts"
DOMAIN = "gui/{}".format(os.getuid())

# The two entry points, copied (never linked) into every generation.
SCRIPTS = ("ccmorph-rc", "ccmorph-rc-hosts")
# A generation's root marker: its presence is what tells an installed script it
# runs from a self-contained tree (see the _GEN_ROOT block in both scripts).
MARKER = ".ccmorph-rc-runtime"


def runtime_root() -> Path:
    return Path.home() / ".local" / "libexec" / "ccmorph-rc-runtime"


def bin_dir() -> Path:
    return Path.home() / ".local" / "bin"


def tcc_launcher() -> "Path | None":
    """The stably signed launcher that owns the supervisor's macOS privacy grants."""
    p = Path.home() / ".local" / "libexec" / "tcc-host"
    return p if p.is_file() and os.access(str(p), os.X_OK) else None


def state_root() -> Path:
    """The profile root, spelled the way every ccmorph reader spells it, and the
    one answer the plist pins so the supervisor and its core cannot disagree
    with the installer (REVIEW.md rule 1)."""
    v = os.environ.get("CCMORPH_STATE_DIR")
    if v:
        return Path(v)
    xdg = os.environ.get("XDG_CONFIG_HOME")
    if xdg:
        return Path(xdg) / "ccmorph"
    return Path.home() / ".config" / "ccmorph"


def plist_path() -> Path:
    return Path.home() / "Library" / "LaunchAgents" / (LABEL + ".plist")


def log_path() -> Path:
    return Path.home() / "Library" / "Logs" / "ccmorph" / "rc-hosts.log"


def log_dir() -> Path:
    return log_path().parent


# ---------------------------------------------------------------- the digest

def runtime_inputs(root: Path) -> "list[tuple[str, Path]]":
    """Every file the running add-on needs from a checkout, as (relative name,
    source path) sorted by relative name. The two scripts, the built core, and
    the share/ tree the core reads beside itself (plugin index, presets, both
    plugin trees). Not the installer itself, not .git, not profile data: a
    generation is code the add-on runs, never state an operator owns."""
    files = [("addons/remote-control/" + s, root / "addons" / "remote-control" / s)
             for s in SCRIPTS]
    files.append(("libexec/ccmorph-core", root / "libexec" / "ccmorph-core"))
    share = root / "share"
    if share.is_dir():
        for dirpath, dirnames, filenames in os.walk(share):
            dirnames.sort()
            for name in sorted(filenames):
                p = Path(dirpath) / name
                if p.is_file():
                    files.append((str(p.relative_to(root)), p))
    files.sort()
    return files


def digest_files(pairs: "list[tuple[str, Path]]", exclude=()) -> "str | None":
    """SHA-256 over each file's relative name and bytes, in sorted order, with
    every length framed into the stream (a digest two framings could agree on
    would not pin anything). Returns None when a named file cannot be read or
    an expected file is missing -- callers say which world that means."""
    h = hashlib.sha256()
    for rel, path in pairs:
        if rel in exclude:
            continue
        try:
            data = path.read_bytes()
        except OSError:
            return None
        rb = rel.encode("utf-8", "surrogatepass")
        h.update(struct.pack(">I", len(rb)) + rb)
        h.update(struct.pack(">Q", len(data)) + data)
    return h.hexdigest()


def checkout_digest(root: Path) -> "tuple[str, list[tuple[str, Path]]]":
    """The digest of a checkout's runtime inputs, refusing the one input a
    plain `git pull` cannot leave ready: the built core lives under libexec/
    and the documented checkout update is Git plus `make shim`."""
    pairs = runtime_inputs(root)
    core = root / "libexec" / "ccmorph-core"
    try:
        st = core.stat()
    except OSError:
        fail("refusing: {} is missing. Build it first: `make shim`, then {}".format(
            core, rel_invocation()))
    if not stat.S_ISREG(st.st_mode) or not os.access(str(core), os.X_OK):
        fail("refusing: {} is not an executable regular file. Rebuild it: "
             "`make shim`, then {}".format(core, rel_invocation()))
    d = digest_files(pairs)
    if d is None:
        fail("refusing: a runtime input of {} cannot be read (re-run `git pull` "
             "cleanly, or `make shim`)".format(root))
    return d, pairs


def rel_invocation() -> str:
    """How the repair messages name this installer: the path a reader types
    from a checkout, which is what every page tells them to run."""
    return "addons/remote-control/install.sh"


def gen_digest(gen: Path) -> "str | None":
    """Re-hash an existing generation against its name. The same framing over
    the same file set -- the marker is generated, not an input, so it is not
    hashed; a generation whose bytes no longer answer to its name is damaged,
    and an update must never quietly run from one."""
    pairs = [(rel, gen / rel) for rel, _ in runtime_inputs(gen)]
    return digest_files(pairs)


def check_generation(gen: Path, digest: str) -> "str | None":
    """None when `gen` is intact and answers to `digest`; else the one-line
    reason it is damaged."""
    if not (gen / MARKER).is_file():
        return "its root marker " + MARKER + " is missing"
    if gen_digest(gen) != digest:
        return "its files no longer hash to its name"
    core = gen / "libexec" / "ccmorph-core"
    try:
        st = core.stat()
    except OSError:
        return "{} is unreadable".format(core)
    if not stat.S_ISREG(st.st_mode) or not os.access(str(core), os.X_OK):
        return "{} lost its executable bit".format(core)
    return None


# ------------------------------------------------------------------- staging

def stage(root: Path, runtime: Path) -> "tuple[Path, str]":
    """Build (or reuse) the generation for this checkout's digest. Returns
    (generation directory, "installed"|"reused"). Never overwrites a
    generation: staging happens in a sibling temp directory, is verified, and
    only then renamed into the digest name."""
    digest, pairs = checkout_digest(root)
    gen = runtime / digest
    if gen.exists():
        why = check_generation(gen, digest)
        if why:
            fail("refusing: generation {} is damaged: {}; it is never rewritten "
                 "in place. Remove it by hand only if nothing runs from it, "
                 "then re-run {}".format(gen.name, why, rel_invocation()))
        return gen, "reused"
    staging = Path(tempfile.mkdtemp(prefix=".staging-", dir=str(runtime)))
    try:
        target = staging / digest
        for rel, src in pairs:
            dst = target / rel
            dst.parent.mkdir(parents=True, exist_ok=True)
            shutil.copyfile(str(src), str(dst))
            shutil.copymode(str(src), str(dst))
        (target / MARKER).write_text(
            "digest {}\nThis directory is an immutable ccmorph Remote Control "
            "generation ({}). Install a new one with {}; nothing rewrites it.\n"
            .format(digest, rel_invocation(), rel_invocation()))
        if digest_files([(rel, target / rel) for rel, _ in pairs]) != digest:
            fail("refusing: the staged copy of generation {} does not hash to "
                 "itself (a copy read back wrong); nothing was published"
                 .format(digest[:12]))
        if not os.access(str(target / "libexec" / "ccmorph-core"), os.X_OK):
            fail("refusing: the staged {} lost its executable bit; nothing was "
                 "published".format("libexec/ccmorph-core"))
        try:
            os.rename(str(target), str(gen))
        except OSError as e:
            if e.errno != errno.EEXIST and e.errno != errno.ENOTEMPTY:
                raise
            why = check_generation(gen, digest)      # a concurrent install won
            if why:
                fail("refusing: generation {} appeared damaged mid-install: {}"
                     .format(gen.name, why))
            return gen, "reused"
        return gen, "installed"
    finally:
        shutil.rmtree(str(staging), ignore_errors=True)


# ------------------------------------------------------------------ launchd

class JobUnreadable(Exception):
    pass


def job_state() -> "tuple[str, str]":
    """("loaded"|"absent", detail) for THIS label only, from `launchctl print`.
    Anything launchd cannot answer about its own job is a JobUnreadable, not
    "absent": an install that guessed "not running" would stack a second
    supervisor beside a live one (#1156; REVIEW.md rule 4 -- doubt reads alive)."""
    done = launchctl("print", "{}/{}".format(DOMAIN, LABEL))
    if done.returncode == 0:
        return "loaded", done.stdout
    text = done.stdout + done.stderr
    if done.returncode in (3, 113) or "Could not find" in text:
        return "absent", text.strip()
    raise JobUnreadable("launchctl print {}/{} exited {}: {}"
                        .format(DOMAIN, LABEL, done.returncode, text.strip()))


def launchctl(*argv) -> subprocess.CompletedProcess:
    # A launchctl that cannot run at all answers like a launchd that cannot: a
    # non-zero status nobody can classify, which every caller reads as
    # "unreadable" -- never as "absent", which an install would take as license
    # to start a second supervisor beside a live one (REVIEW.md rule 4).
    try:
        return subprocess.run(["launchctl"] + list(argv),
                              capture_output=True, text=True, timeout=60)
    except (OSError, subprocess.SubprocessError) as e:
        import types
        return types.SimpleNamespace(returncode=999, stdout="", stderr=str(e))


def build_plist(gen: Path) -> bytes:
    """The job description: the ABSOLUTE generation supervisor (a `current`
    switch must never move the binary a KeepAlive job re-launches), the
    selected state root pinned as the children's CCMORPH_STATE_DIR, and the
    same Interactive/KeepAlive shape the add-on's page describes."""
    args = ([str(tcc_launcher())] if tcc_launcher() else []) + \
           [str(gen / "addons" / "remote-control" / "ccmorph-rc-hosts")]
    home = str(Path.home())
    return plistlib.dumps({
        "Label": LABEL,
        "ProcessType": "Interactive",
        "ProgramArguments": args,
        "EnvironmentVariables": {
            "PATH": home + "/.local/bin:/opt/homebrew/bin:/usr/local/bin:"
                      "/usr/bin:/bin:/usr/sbin:/sbin",
            "CCMORPH_STATE_DIR": str(state_root()),
        },
        "RunAtLoad": True,
        "KeepAlive": True,
        "ThrottleInterval": 2,
        "WorkingDirectory": home,
        "StandardOutPath": str(log_path()),
        "StandardErrorPath": str(log_path()),
    })


def owned_plist_or_die() -> "bytes | None":
    """The old plist's bytes (None when absent) -- but only when the file at
    the canonical path is ours to replace: a foreign file there is stopped
    over, and the operator decides."""
    p = plist_path()
    if not p.exists():
        return None
    data = p.read_bytes()
    try:
        doc = plistlib.loads(data)
    except Exception:
        fail("refusing: {} is not a plist this installer wrote; nothing was "
             "changed".format(p))
    if doc.get("Label") != LABEL:
        fail("refusing: {} carries another job's Label; nothing was changed"
             .format(p))
    return data


def write_rc_hosts_template() -> None:
    """The folders file, created commented only if absent -- user files are
    never overwritten."""
    state = state_root()
    f = state / "rc-hosts"
    if f.exists():
        return
    state.mkdir(parents=True, exist_ok=True)
    f.write_text(
        "# One Remote Control host per folder, kept up by the com.ccmorph.rc-hosts\n"
        "# LaunchAgent. Edits apply within seconds.\n"
        "#route=<endpoint profile>\n"
        "#permission=bypassPermissions\n"
        "#~/project\n")


# ------------------------------------------------------------------- links

def command_link_target(gen: Path, cmd: str) -> Path:
    return runtime_root() / "current" / "addons" / "remote-control" / cmd


def preflight_link(cmd: str) -> "Path | None":
    """Why this checkout may (None) or may not (the reason) take over
    ~/.local/bin/<cmd>: this runtime's own link, the exact link a previous
    install.sh of THIS checkout made (even dangling -- the checkout may be
    mid-move), or absence. Anything else is the operator's file."""
    link = bin_dir() / cmd
    if not link.is_symlink() and not link.exists():
        return None
    if not link.is_symlink():
        return "{} exists and is not a link".format(link)
    target = os.readlink(str(link))
    if target.startswith(str(runtime_root()) + os.sep):
        return None
    if target == str(HERE / cmd):
        return None
    return "{} points at {}, not at this add-on".format(link, target)


def atomic_link(target: Path, link: Path) -> None:
    """Point `link` at `target` with one rename: a reader at any instant sees
    the old selection or the new one, never a gap."""
    tmp = link.parent / (link.name + ".tmp." + str(os.getpid()))
    tmp.unlink(missing_ok=True)
    os.symlink(str(target), str(tmp))
    os.replace(str(tmp), str(link))


# ------------------------------------------------------------------- verbs

def do_install() -> int:
    runtime = runtime_root()
    runtime.mkdir(parents=True, exist_ok=True)
    lock = acquire_lock(runtime)
    try:
        for cmd in SCRIPTS:
            why = preflight_link(cmd)
            if why:
                fail("refusing: {}; this installer only replaces its own links"
                     .format(why))
        try:
            state, detail = job_state()
        except JobUnreadable as e:
            fail("refusing: could not verify the running job: {}".format(e))
        # Stage first: a failed build must not have touched a working job.
        gen, how = stage(ROOT, runtime)
        new_plist = build_plist(gen)
        old_plist = owned_plist_or_die()
        plist_dir = plist_path().parent
        plist_dir.mkdir(parents=True, exist_ok=True)
        log_dir().mkdir(parents=True, exist_ok=True)
        bin_dir().mkdir(parents=True, exist_ok=True)
        # Stage the plist content before stopping anything: bootout is the
        # first change to the live job from here on.
        staged = plist_dir / (LABEL + ".plist.staged." + str(os.getpid()))
        staged.write_bytes(new_plist)
        try:
            if state == "loaded":
                done = launchctl("bootout", "{}/{}".format(DOMAIN, LABEL))
                if done.returncode != 0:
                    fail("refusing: bootout of {}/{} failed ({}); the running "
                         "job is left exactly as it was -- no second supervisor "
                         "is started on top of it".format(
                             DOMAIN, LABEL, done.stderr.strip() or done.returncode))
            os.replace(str(staged), str(plist_path()))
        finally:
            if staged.exists():
                staged.unlink()
        done = launchctl("bootstrap", DOMAIN, str(plist_path()))
        if done.returncode != 0:
            # Back to exactly the previous selection: plist restored, the old
            # job bootstrapped once if it had been loaded, links untouched.
            if old_plist is not None:
                plist_path().write_bytes(old_plist)
                # Only a job that had been loaded gets one bootstrap back; a
                # plist that sat unloaded stays exactly that: present, stopped.
                again = (launchctl("bootstrap", DOMAIN, str(plist_path()))
                         if state == "loaded" else None)
            else:
                plist_path().unlink(missing_ok=True)
                again = None
            extra = ""
            if again is not None and again.returncode != 0:
                extra = (" -- and restoring the old job FAILED too ({}); the "
                         "service must be started by hand: {}"
                         .format(again.stderr.strip() or again.returncode,
                                 rel_invocation()))
            fail("refusing: bootstrap of the new job failed ({}); the previous "
                 "selection is restored and the commands were not switched{}"
                 .format(done.stderr.strip() or done.returncode, extra))
        # The job answers; publish the paths that follow it.
        atomic_link(gen, runtime / "current")
        for cmd in SCRIPTS:
            atomic_link(command_link_target(gen, cmd), bin_dir() / cmd)
        write_rc_hosts_template()
        print("{} generation {} -> {} as {} (log: {}; folders: {}; commands: {})"
              .format(how.capitalize(), gen.name[:12], LABEL, DOMAIN, log_path(),
                      state_root() / "rc-hosts",
                      " ".join(str(bin_dir() / c) for c in SCRIPTS)))
        return 0
    finally:
        release_lock(lock)


def do_uninstall() -> int:
    runtime = runtime_root()
    runtime.mkdir(parents=True, exist_ok=True)
    lock = acquire_lock(runtime)
    try:
        try:
            state, _ = job_state()
        except JobUnreadable as e:
            fail("refusing: could not verify the running job: {} -- nothing was "
                 "removed".format(e))
        if state == "loaded":
            done = launchctl("bootout", "{}/{}".format(DOMAIN, LABEL))
            if done.returncode != 0:
                fail("refusing: bootout of {}/{} failed ({}); nothing was "
                     "removed -- the job must not outlive its plist".format(
                         DOMAIN, LABEL, done.stderr.strip() or done.returncode))
        owned_plist_or_die()          # refuses over a foreign file at the path
        plist_path().unlink(missing_ok=True)
        for cmd in SCRIPTS:
            link = bin_dir() / cmd
            why = preflight_link(cmd)
            if why is None and link.is_symlink():
                link.unlink()
        print("removed {} and its commands (rc-hosts and hosts' state are kept)"
              .format(LABEL))
        print("installed generations are KEPT under {} -- a session launched "
              "from one may still run it; remove one only when nothing does"
              .format(runtime))
        return 0
    finally:
        release_lock(lock)


# --------------------------------------------------------------- --check

def parse_launchd_report(out: str) -> "tuple[int, list[str]]":
    """(pid, arguments) from a `launchctl print` report for one job. Each
    argument line is kept whole -- a staged path may hold spaces -- and the
    optional tcc-host wrapper is left where it is (the caller drops it).
    Missing either is ValueError: launchd answered, but not about a running
    supervisor, and --check never guesses."""
    pid = None
    args = []
    args_indent = None
    closed_args = False
    for line in out.splitlines():
        stripped = line.strip()
        if args_indent is not None and not closed_args:
            if line == args_indent + "}":
                closed_args = True
            elif line.startswith(args_indent + "\t") and stripped:
                indexed = re.match(r"^\d+\s*=\s*(.+)$", stripped)
                args.append(indexed.group(1) if indexed else stripped)
            else:
                raise ValueError("the `arguments` block has no matching close")
        elif stripped == "arguments = {" and not closed_args:
            args_indent = line[:len(line) - len(line.lstrip("\t"))]
        elif pid is None:
            m = re.match(r"^pid = (\d+)$", stripped)
            if m:
                pid = int(m.group(1))
    if pid is None:
        raise ValueError("the report names no `pid`")
    if not closed_args:
        raise ValueError("the report has no complete `arguments` block")
    return pid, args


def do_check() -> int:
    """Read-only freshness of the RUNNING supervisor against THIS checkout.
    The only evidence read is launchd's own report: the job's pid and the
    script operand its `arguments` name. Never the plist on disk, never
    `current`, never the PID's age, never Git HEAD or file times -- those say
    what SHOULD be running or when, not what IS (#1156: the running add-on was
    days older than the files it was launched from and every one of those
    sources still said "fine")."""
    repair = "`make shim` (if libexec/ccmorph-core is missing or stale) and then " + rel_invocation()
    checkout, _ = checkout_digest(ROOT)      # SystemExit with `make shim` guidance
    try:
        state, detail = job_state()
    except JobUnreadable as e:
        print("check: could not verify: {}".format(e), file=sys.stderr)
        return 1
    if state != "loaded":
        print("check: FAIL -- {} is not loaded; bring it up with {}".format(
            LABEL, rel_invocation()), file=sys.stderr)
        return 1
    try:
        pid, args = parse_launchd_report(detail)
    except ValueError as e:
        print("check: could not verify: launchctl printed a report without "
              "an answer ({})".format(e), file=sys.stderr)
        return 1
    if len(args) >= 2 and Path(args[0]).name == "tcc-host":
        args = args[1:]
    if not args:
        print("check: could not verify: the job's arguments name no supervisor",
              file=sys.stderr)
        return 1
    sup = Path(args[0])
    print("check: running pid {} supervisor {}".format(pid, sup))
    if pid <= 0:
        print("check: FAIL -- the job is loaded but not running (pid {}); "
              "its repair: {}".format(pid, repair), file=sys.stderr)
        return 1
    gen = sup.parent.parent.parent
    if not (gen / MARKER).is_file():
        print("check: UNVERIFIABLE -- the running supervisor {} is a checkout "
              "job: no immutable generation, so no digest can say whether it "
              "predates a change to the files it loaded. Migrate it: {}".format(
                  sup, rel_invocation()), file=sys.stderr)
        return 1
    if gen.name == "current":
        print("check: UNVERIFIABLE -- the job was bound to {} instead of an "
              "absolute generation; reinstall it: {}".format(sup, rel_invocation()),
              file=sys.stderr)
        return 1
    running = gen_digest(gen)
    if running is None or check_generation(gen, gen.name) is not None:
        print("check: FAIL -- the running generation {} cannot be verified "
              "against its own digest (its files are unreadable or damaged); "
              "its repair: {}".format(gen.name[:12], repair), file=sys.stderr)
        return 1
    if running != checkout:
        print("check: FAIL -- the running generation {} predates this checkout "
              "(which now digests to {}); running code and checkout code "
              "disagree. Update it: {}".format(running[:12], checkout[:12], repair),
              file=sys.stderr)
        return 1
    print("check: fresh -- generation {} (pid {}) matches this checkout and "
          "its files are intact".format(running[:12], pid))
    return 0


# ------------------------------------------------------------------ driver

def acquire_lock(runtime: Path):
    """One installer per user at a time: a second concurrent install could
    stage the same digest twice or bootout the job the first one just
    bootstrapped. Non-blocking: an install that waits would boot out a job in
    the window it had already verified gone."""
    fd = os.open(str(runtime / ".lock"), os.O_CREAT | os.O_RDWR, 0o600)
    try:
        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
    except OSError:
        os.close(fd)
        fail("another ccmorph Remote Control install or uninstall is running; "
             "nothing was changed")
    return fd


def release_lock(fd) -> None:
    try:
        fcntl.flock(fd, fcntl.LOCK_UN)
    finally:
        os.close(fd)


def fail(msg: str) -> "None":
    print("ccmorph-rc install: " + msg, file=sys.stderr)
    sys.exit(1)


def main(argv: "list[str]") -> int:
    what = argv[0] if argv else ""
    if what in ("--uninstall", "uninstall"):
        return do_uninstall()
    if what == "--check":
        return do_check()
    if what in ("", "--install"):
        return do_install()
    print("usage: {} [--check|--uninstall]".format(rel_invocation()),
          file=sys.stderr)
    return 2


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
