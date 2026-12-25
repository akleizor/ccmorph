#!/bin/zsh
# Opt-in install of Remote Control. The core installer never runs this; ccmorph
# works identically with or without it.
#   addons/remote-control/install.sh              link the commands, start the supervisor
#   addons/remote-control/install.sh --uninstall  stop the supervisor, remove what this added
#
# The supervisor (ccmorph-rc-hosts) runs as a LaunchAgent: it starts at login,
# relaunches itself if it dies, and keeps every folder listed in rc-hosts served.
set -eu
# Keep the logical path (:a, not :A) so a Homebrew opt symlink survives `brew upgrade`
# when Cellar/<old-version> is removed.
HERE="${0:a:h}"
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
  if [[ -e "$BIN/$cmd" && ! -L "$BIN/$cmd" ]]; then
    print -u2 "refusing: $BIN/$cmd exists and is not a symlink"
    exit 1
  elif [[ -L "$BIN/$cmd" ]]; then
    cur="$(readlink "$BIN/$cmd")"
    if [[ "$cur" != "$HERE/$cmd" ]]; then
      if [[ -e "${cur:h}/install.sh" ]]; then
        print -u2 "refusing: $BIN/$cmd points to $cur (not $HERE/$cmd); run \"${cur:h}/install.sh\" --uninstall first"
      else
        print -u2 "refusing: $BIN/$cmd points to $cur (not $HERE/$cmd); remove it before installing from here"
      fi
      exit 1
    fi
  fi
  ln -sfn "$HERE/$cmd" "$BIN/$cmd"
done

mkdir -p "$STATE"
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
launchctl bootout "$DOMAIN/$LABEL" 2>/dev/null || true
launchctl bootstrap "$DOMAIN" "$PLIST"
# A bootstrap can succeed while launchd keeps or starts an older supervisor.
# Ask the installed script itself whether the live job is this exact installed
# code (pid, process start, installed path, byte digest and loaded code identity)
# and whether launchd itself runs that process for this job.
# launchd's own PATH leads, so the check runs the interpreter launchd selected;
# the caller's PATH follows only to find launchctl where this shell found it.
if ! env PATH="$HOME/.local/bin:/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin:$PATH" \
    "$HERE/ccmorph-rc-hosts" --check-supervisor --observe-seconds 15 \
    --launchd-target "$DOMAIN/$LABEL"; then
  print -u2 "refusing: $LABEL did not start the installed supervisor"
  exit 1
fi
print "running $LABEL (log: $LOG); folders: $STATE/rc-hosts"
