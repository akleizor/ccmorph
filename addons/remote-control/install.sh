#!/bin/zsh
# Opt-in install of Remote Control. The core installer never runs this; ccmorph
# works identically with or without it.
#   addons/remote-control/install.sh              link the commands, start the supervisor
#   addons/remote-control/install.sh --uninstall  stop the supervisor, remove what this added
#
# The supervisor (ccmorph-rc-hosts) runs as a LaunchAgent: it starts at login,
# relaunches itself if it dies, and keeps every folder listed in rc-hosts served.
set -eu
HERE="${0:A:h}"
BIN="$HOME/.local/bin"
LABEL="com.ccmorph.rc-hosts"
PLIST="$HOME/Library/LaunchAgents/$LABEL.plist"
LOG="$HOME/Library/Logs/ccmorph/rc-hosts.log"
STATE="${CCMORPH_STATE_DIR:-${XDG_CONFIG_HOME:-$HOME/.config}/ccmorph}"
DOMAIN="gui/$(id -u)"

if [[ "${1:-}" == --uninstall ]]; then
  launchctl bootout "$DOMAIN/$LABEL" 2>/dev/null || true
  rm -f "$PLIST"
  for cmd in ccmorph-rc ccmorph-rc-hosts; do
    [[ -L "$BIN/$cmd" && "$(readlink "$BIN/$cmd")" == "$HERE/$cmd" ]] && rm "$BIN/$cmd"
  done
  print "removed $LABEL and its commands (rc-hosts and hosts' state are kept)"
  exit 0
fi

mkdir -p "$BIN"
for cmd in ccmorph-rc ccmorph-rc-hosts; do
  if [[ -e "$BIN/$cmd" && ! -L "$BIN/$cmd" ]] || [[ -L "$BIN/$cmd" && "$(readlink "$BIN/$cmd")" != "$HERE/$cmd" ]]; then
    print -u2 "refusing: $BIN/$cmd exists and is not this add-on's link"
    exit 1
  fi
  ln -sfn "$HERE/$cmd" "$BIN/$cmd"
done

[[ -e "$STATE/rc-hosts" ]] || cat > "$STATE/rc-hosts" <<'CONF'
# One Remote Control host per folder, kept up by the com.ccmorph.rc-hosts
# LaunchAgent. Edits apply within seconds.
#route=<endpoint profile>
#permission=bypassPermissions
#~/project
CONF

mkdir -p "${PLIST:h}" "${LOG:h}"
# A stably signed launcher, when installed, owns the supervisor's macOS privacy grants:
# the interpreter running ccmorph-rc-hosts is ad-hoc signed, so each upgrade would make
# every bridge session ask for removable volumes, Accessibility and the LAN again.
LAUNCHER=
[[ -x $HOME/.local/libexec/tcc-host ]] && LAUNCHER="<string>$HOME/.local/libexec/tcc-host</string>"
# ProcessType Interactive: launchd gives the supervisor no CPU/IO throttling
# (man launchd.plist), so the poll loop keeps its bridges online under heavy load.
cat > "$PLIST" <<PL
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key><string>$LABEL</string>
	<key>ProcessType</key><string>Interactive</string>
	<key>ProgramArguments</key><array>$LAUNCHER<string>$HERE/ccmorph-rc-hosts</string></array>
	<key>EnvironmentVariables</key><dict>
		<key>PATH</key><string>$HOME/.local/bin:/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin</string>
	</dict>
	<key>RunAtLoad</key><true/>
	<key>KeepAlive</key><true/>
	<key>ThrottleInterval</key><integer>2</integer>
	<key>WorkingDirectory</key><string>$HOME</string>
	<key>StandardOutPath</key><string>$LOG</string>
	<key>StandardErrorPath</key><string>$LOG</string>
</dict>
</plist>
PL
# Bring the supervisor up without a moment that leaves every host unserved: a
# host may refuse launchctl bootstrap outright (a supervised gateway does, for
# every label), so a registered job is never stopped to register its
# replacement — the refusal would leave no supervisor to bring the hosts back.
# A failed lookup is not proof of absence: only launchctl's own missing-service
# answer is "not loaded"; any other failure is unknown, and unknown touches
# nothing rather than guessing a job away or registering over a doubt.
# tests/rc_install_test.py pins this block's outcomes case by case.
rc_hosts_registration() {
  local out
  if out=$(LC_ALL=C launchctl print "$DOMAIN/$LABEL" 2>&1); then
    print -r -- loaded
  elif [[ $out == *"Could not find service \"$LABEL\""* ]]; then
    print -r -- "not loaded"
  else
    print -r -- unknown
  fi
}
TARGET="$DOMAIN/$LABEL"
case "$(rc_hosts_registration)" in
  loaded)
    # Restart the registered job in place. kickstart -k keeps the registration
    # and retains the plist definition launchctl already loaded — the refreshed
    # plist written above takes effect only at the next bootstrap — and it
    # briefly interrupts the served hosts; it does not promise unbroken
    # sessions. It cannot strand them: there is no window with no job.
    if ! launchctl kickstart -k "$TARGET"; then
      print -u2 "install could not restart $TARGET: launchctl kickstart -k $TARGET failed; $LABEL is now $(rc_hosts_registration) (check with: launchctl print $TARGET)"
      exit 1
    fi
    ;;
  "not loaded")
    if ! launchctl bootstrap "$DOMAIN" "$PLIST"; then
      print -u2 "install could not register $TARGET: launchctl bootstrap $DOMAIN $PLIST failed; $LABEL is now $(rc_hosts_registration) (check with: launchctl print $TARGET)"
      exit 1
    fi
    ;;
  *)
    print -u2 "install cannot tell whether $LABEL is registered: launchctl print $TARGET did not answer; leaving the job as it is (state: unknown; check with: launchctl print $TARGET)"
    exit 1
    ;;
esac
# A zero answer from the action is not the promise; the registration is. And a
# failure never retries by booting the job out or registering a different job:
# any such retry reopens the window with no supervisor.
REGISTRATION="$(rc_hosts_registration)"
if [[ "$REGISTRATION" != loaded ]]; then
  print -u2 "install cannot confirm $TARGET is registered after the supervisor action (state: $REGISTRATION; check with: launchctl print $TARGET)"
  exit 1
fi
print "running $LABEL (log: $LOG); folders: $STATE/rc-hosts"
