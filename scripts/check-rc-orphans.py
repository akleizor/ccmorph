#!/usr/bin/env python3
"""Read-only post-deployment check; run as the account that owns the RC hosts."""
import re
import subprocess
import sys


WORKTREE = re.compile(r"/\.claude/worktrees/bridge-cse_[^/\s]+")
DEV = re.compile(r"(?:^|[ /])vite(?:[ /]|$)|(?:^|[ /])npm run dev(?: |$)")
WORKER = re.compile(r"(?:^|[ /])claude(?= |$).* --session-id (?:cse|session)_\S+(?: |$)")


def candidates(snapshot, cwd):
    rows = {}
    for line in snapshot.splitlines():
        pid, ppid, state, command = line.split(None, 3)
        rows[int(pid)] = int(ppid), state, command
    for pid, (parent, state, command) in rows.items():
        if state.startswith("Z") or not DEV.search(command):
            continue
        seen = {pid}
        while parent in rows and parent not in seen:
            seen.add(parent)
            ancestor, status, args = rows[parent]
            if not status.startswith("Z") and WORKER.search(args) and " --sdk-url " in args:
                break
            parent = ancestor
        else:
            if WORKTREE.search(command) or WORKTREE.search(cwd(pid)):
                yield pid


def cwd(pid):
    result = subprocess.run(["lsof", "-a", "-p", str(pid), "-d", "cwd", "-Fn"],
                            capture_output=True, text=True, timeout=5)
    for line in result.stdout.splitlines():
        if line.startswith("n/"):
            return line[1:]
    current = subprocess.run(["ps", "-p", str(pid), "-o", "stat="],
                             capture_output=True, text=True, timeout=5)
    if (current.returncode == 1 and not current.stdout and not current.stderr
            or current.stdout.strip().startswith("Z")):
        return ""
    raise RuntimeError(f"cannot read working directory for live candidate PID {pid}")


def main():
    try:
        snapshot = subprocess.check_output(["ps", "-ww", "-x", "-o", "pid=,ppid=,stat=,command="],
                                           text=True, timeout=10)
        orphans = sorted(candidates(snapshot, cwd))
    except (OSError, RuntimeError, ValueError, subprocess.SubprocessError) as exc:
        print(f"Snapshot check inconclusive: {exc}", file=sys.stderr)
        return 2
    if orphans:
        print("Possible orphaned RC worktree dev servers (inspect only):", *orphans)
        return 1
    print("No orphaned npm run dev/vite candidates in this RC account's worktrees.")
    return 0


if __name__ == "__main__":
    sys.exit(main())
