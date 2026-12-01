#!/bin/zsh
# Opt-in install of Remote Control. The core installer never runs this; ccmorph
# works identically with or without it.
#   addons/remote-control/install.sh              stage the runtime, link the commands, start the supervisor
#   addons/remote-control/install.sh --uninstall  stop the supervisor, remove what this added
#   addons/remote-control/install.sh --check      is the running supervisor this checkout's current code?
#
# The supervisor (ccmorph-rc-hosts) runs as a LaunchAgent: it starts at login,
# relaunches itself if it dies, and keeps every folder listed in rc-hosts served.
#
# It does NOT run from this checkout (issue #1156: a `git pull` under a running
# supervisor changed the files its future children exec'd, and a deleted library
# broke every hand-off of a supervisor that had not restarted). install.sh copies
# the scripts, the built core (libexec/ccmorph-core -- run `make shim` first) and
# share/ into an immutable generation under ~/.local/libexec/ccmorph-rc-runtime,
# binds the job to that generation's absolute path, and switches a single
# `current` symlink for the command links. Day-to-day operation needs no clone;
# the clone is what updates and --check read against. Reinstalling to upgrade
# interrupts hosted sessions (the job restarts; sessions resume from their rows).
# install_runtime.py owns the details: staging, migration of an old checkout
# job, and the digests --check compares.
set -eu
HERE="${0:A:h}"
exec python3 "$HERE/install_runtime.py" "$@"
