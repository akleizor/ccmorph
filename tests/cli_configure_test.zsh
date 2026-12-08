#!/bin/zsh
# `get`/`set`/`configure` against the conf-owned defaults contract: ccmorph
# reads native settings once to seed, then owns model/effort in its own conf and
# never writes settings.json again.
setopt nounset pipefail
readonly ROOT="${0:A:h:h}"
# The cli verbs run in the compiled core, so a checkout has no
# libexec/ccmorph-core until `make shim` builds it; without it every case below
# fails on the missing binary instead of the contract under test.
[[ -x "$ROOT/libexec/ccmorph-core" ]] || {
  print -u2 -- "no libexec/ccmorph-core: a checkout has none until 'make shim' builds it (needs Go)"
  exit 1
}
readonly TMP="${TMPDIR:-/tmp}/ccmorph-cli-configure.$$"
trap 'rm -rf "$TMP"' EXIT
mkdir -p "$TMP/state/profiles/demo" "$TMP/home/.agents/runtime/policies"
print -r -- '{"schemaVersion":1,"autoCompactAtPercent":80}' > "$TMP/home/.agents/runtime/policies/context.json"
mkdir -p "$TMP/lib" "$TMP/libexec"
cp "$ROOT/libexec/ccmorph-core" "$TMP/libexec/"
export HOME="$TMP/home" CCMORPH_STATE_DIR="$TMP/state" CCMORPH_LIB_DIR="$TMP/lib"
readonly CONF="$TMP/state/demo.conf"
readonly SETTINGS="$TMP/state/profiles/demo/settings.json"
print -r -- 'type=apikey
api_key=old-secret
base_url=https://old.example
adapter=true
tag=keep-me' > "$CONF"
print -r -- '{"model":"old-model","effortLevel":"low","modelSettings":{"custom":{"effortLevel":"high"}},"other":{"keep":true}}' > "$SETTINGS"
source "$ROOT/tests/harness/ccmorph.sh"

fail() { print -u2 -- "FAIL: $1"; exit 1; }
assert_eq() { [[ "$1" == "$2" ]] || fail "$3 (got ${(qqq)1}, expected ${(qqq)2})"; }
conf_field() { command sed -n "s|^$1=||p" "$CONF" | command head -1; }

# The native values are what a pre-upgrade install already had; the first read
# reports them without writing anything.
native=$(<"$SETTINGS")
before_conf=$(<"$CONF")
assert_eq "$(ccmorph get demo model)" old-model 'get model seeds from native'
assert_eq "$(ccmorph get demo effort)" low 'get effort seeds from native'
assert_eq "$(<"$CONF")" "$before_conf" 'get did not write the conf'
assert_eq "$(<"$SETTINGS")" "$native" 'get did not write settings'

ccmorph set demo model new-model >/dev/null || fail 'set model'
ccmorph set demo effort high >/dev/null || fail 'set effort'
assert_eq "$(ccmorph get demo model)" new-model 'set model persisted'
assert_eq "$(ccmorph get demo effort)" high 'set effort persisted'
assert_eq "$(conf_field model)" new-model 'model saved to the conf'
assert_eq "$(conf_field effort)" high 'effort saved to the conf'
assert_eq "$(conf_field model_defaults)" 1 'defaults marker written'
assert_eq "$(conf_field 'effort\.custom')" high 'per-model effort captured on seed'
assert_eq "$(<"$SETTINGS")" "$native" 'set left native settings untouched'

ccmorph set demo model >/dev/null 2>&1 && fail 'set accepted missing value'
ccmorph set demo model -i >/dev/null 2>&1 && fail 'set accepted interactive flag'
ccmorph get demo model extra >/dev/null 2>&1 && fail 'get accepted extra argument'
# gh264: a level off the list is refused as one sentence naming the levels, not
# as a failed save or read; max is a level like the template lists.
output=$(ccmorph set demo effort invalid 2>&1) && fail 'set accepted invalid effort'
[[ "$output" == "ccmorph: effort must be low, medium, high, xhigh or max" ]] || \
  fail "off-list effort refusal was not one sentence naming the levels (got ${(qqq)output})"
# gh418: a flag or picker token is a fault in the request too, so the model
# refusal is its own one sentence, never the could-not-save-or-read wrap.
output=$(ccmorph set demo model '@x' 2>&1); rc=$?
(( rc == 1 )) || fail "flag-shaped model exited $rc, not 1"
[[ "$output" == "ccmorph: model must be a nonempty model id, not a flag or picker token" ]] || \
  fail "flag-shaped model refusal was not one sentence naming the refusal (got ${(qqq)output})"
output=$(ccmorph configure demo </dev/null 2>&1) && fail 'removed configure alias was accepted'
[[ "$output" == *"unknown command 'configure'"* ]] || fail 'configure must be an unknown command'

# An inline /model or /effort during a session must not become the default.
print -r -- '{"model":"inline-picked","effortLevel":"xhigh","other":{"keep":true}}' > "$SETTINGS"
assert_eq "$(ccmorph get demo model)" new-model 'inline native model ignored'
assert_eq "$(ccmorph get demo effort)" high 'inline native effort ignored'
print -r -- "$native" > "$SETTINGS"

ccmorph set demo effort max >/dev/null || fail 'set refused effort max'
assert_eq "$(ccmorph get demo effort)" max 'set effort max persisted'
assert_eq "$(conf_field effort)" max 'effort max saved to the conf'

before_conf=$(<"$CONF")
before_settings=$(<"$SETTINGS")
printf '\n\n' | CCMORPH_CONTEXT_LOCKED=demo ccmorph config demo >/dev/null 2>&1 && fail 'cancel configure succeeded'
assert_eq "$(<"$CONF")" "$before_conf" 'cancel preserved conf'
assert_eq "$(<"$SETTINGS")" "$before_settings" 'cancel preserved settings'

# GH-971: with no terminal, a config run whose stdin ended before a prompt was
# answered stopped on a dangling bare prompt — no newline, no word about why.
# Every prompt now closes its line and the run names the one thing it needed.
config_eof_case() { # <label> <printf format> <prompt the input stopped at>
  local label=$1 fmt=$2 prompt=$3 out rc
  local msg='ccmorph: config needs a terminal, or one answer per prompt on stdin; input ended, nothing saved'
  local before_conf=$(<"$CONF") before_settings=$(<"$SETTINGS")
  out=$(printf "$fmt" | CCMORPH_CONTEXT_LOCKED=demo ccmorph config demo 2>&1); rc=$?
  (( rc != 0 )) || fail "$label: config exited 0 after its stdin ended"
  [[ "$out" == *"${prompt}"$'\n'"${msg}"* ]] ||
    fail "$label: want '$prompt' closed by a newline then the cause (got ${(qqq)out})"
  (( $(print -r -- "$out" | command grep -c -F -- "$msg") == 1 )) ||
    fail "$label: the cause printed more than once (got ${(qqq)out})"
  assert_eq "$(<"$CONF")" "$before_conf" "$label preserved conf"
  assert_eq "$(<"$SETTINGS")" "$before_settings" "$label preserved settings"
}
config_eof_case 'config stdin empty' '' 'Endpoint [https://old.example]: '
config_eof_case 'config stdin stops at the credential question' '\n' 'Replace stored credential? [y/N] '
config_eof_case 'config stdin stops at the hidden credential' '\ny\n' 'Credential (hidden; Enter keeps current): '
config_eof_case 'config stdin stops at the model' '\n\n' 'Default model [new-model]: '
config_eof_case 'config stdin stops at the effort' '\n\nsome-model\n' 'Default effort [max]: '

output=$(printf 'https://new.example\ny\nnew-secret\nconfigured-model\nmedium\n' | ccmorph config demo 2>&1) || fail "configure failed: $output"
[[ "$output" != *new-secret* ]] || fail 'credential leaked in configure output'
[[ "$output" != *'needs a terminal'* ]] || fail 'a full set of piped answers claimed a terminal is needed'
grep -q '^base_url=https://new.example$' "$CONF" || fail 'endpoint not saved'
grep -q '^api_key=new-secret$' "$CONF" || fail 'credential not saved'
grep -q '^tag=keep-me$' "$CONF" || fail 'unrelated conf key lost'
grep -q '^adapter=true$' "$CONF" || fail 'adapter flag lost'
assert_eq "$(ccmorph get demo model)" configured-model 'configured model'
assert_eq "$(ccmorph get demo effort)" medium 'configured effort'
assert_eq "$(<"$SETTINGS")" "$before_settings" 'configure left native settings untouched'

# #1283: headless config welded all four prompts onto one line — counting
# colons was the only way to see which question a line answered — and it
# explained the stdin sequence only after an answer ran out. It now says so
# before the first question, keeps every prompt on its own stderr line, and
# echoes nothing back: neither the piped credential nor the endpoint's
# userinfo. An empty answer at the replace question keeps the credential.
host1283=pipe.example
u1283=https://user:pass"@""$host1283"
out1283=$(printf '%s\ny\npipe-secret\npipe-model\nlow\n' "$u1283" | ccmorph config demo 2>&1) || fail "#1283 headless config failed: $out1283"
assert_eq "${${(f)out1283}[1]}" \
  'config: one answer per prompt on stdin, one line each; an empty answer keeps the current value' \
  '#1283 preamble explains the stdin sequence up front'
for p1283 in 'Endpoint [https://new.example]: ' 'Replace stored credential? [y/N] ' \
             'Credential (hidden; Enter keeps current): ' 'Default model [configured-model]: ' \
             'Default effort [medium]: '; do
  (( $(print -r -- "$out1283" | command grep -c -F -- "$p1283") == 1 )) || \
    fail "#1283 prompt '$p1283' not printed exactly once (got ${(qqq)out1283})"
  [[ "$out1283" == *$'\n'"$p1283"$'\n'* ]] || \
    fail "#1283 prompt '$p1283' is not alone on its line (got ${(qqq)out1283})"
done
[[ "$out1283" != *pipe-secret* ]] || fail '#1283 the piped credential came back on screen'
[[ "$out1283" != *user:pass* ]] || fail '#1283 raw URL userinfo came back on screen'
grep -q "^base_url=$u1283\$" "$CONF" || fail '#1283 endpoint with userinfo not stored verbatim'
grep -q '^api_key=pipe-secret' "$CONF" || fail '#1283 replaced credential not stored'
assert_eq "$(ccmorph get demo model)" pipe-model '#1283 piped model saved'
assert_eq "$(ccmorph get demo effort)" low '#1283 piped effort saved'
out1283b=$(printf 'https://keep.example\n\n\n\n' | ccmorph config demo 2>&1) || fail "#1283 keep-answer config failed: $out1283b"
grep -q '^api_key=pipe-secret' "$CONF" || fail '#1283 an empty keep answer replaced the credential'
grep -q '^base_url=https://keep.example$' "$CONF" || fail '#1283 the answered endpoint was not saved'

before_conf=$(<"$CONF")
before_settings=$(<"$SETTINGS")
if printf 'not-an-endpoint\n' | CCMORPH_CONTEXT_LOCKED=demo ccmorph config demo >/dev/null 2>&1; then fail 'invalid endpoint accepted'; fi
assert_eq "$(<"$CONF")" "$before_conf" 'invalid input preserved conf'
assert_eq "$(<"$SETTINGS")" "$before_settings" 'invalid input preserved settings'

# A profile marked as seeded with no defaults keeps none: native is no longer read.
print -r -- 'type=apikey
api_key=k
model_defaults=1' > "$CONF"
print -r -- '{"model":"native-model","effortLevel":"high"}' > "$SETTINGS"
before_conf=$(<"$CONF")
assert_eq "$(ccmorph get demo model)" '' 'absent model stays absent'
assert_eq "$(ccmorph get demo effort)" '' 'absent effort stays absent'
assert_eq "$(<"$CONF")" "$before_conf" 'reading an unset default wrote nothing'

# An unset setting explains itself on stderr and keeps stdout empty (#268): a
# person could not tell unset from broken, and a script reading the value must
# still get "" — not even a newline.
ccmorph get demo model >/dev/null 2>&1 || fail 'reading an unset model must still succeed'
raw=$(ccmorph get demo model 2>/dev/null; printf x)
assert_eq "$raw" 'x' 'unset model printed nothing to stdout, not even a newline'
notice=$(ccmorph get demo model 2>&1 >/dev/null)
[[ "$notice" == *'Claude Code picks the model'* ]] ||
  fail "unset model must say Claude Code picks the model on stderr (got ${(qqq)notice})"
ccmorph get demo effort >/dev/null 2>&1 || fail 'reading an unset effort must still succeed'
raw=$(ccmorph get demo effort 2>/dev/null; printf x)
assert_eq "$raw" 'x' 'unset effort printed nothing to stdout, not even a newline'
notice=$(ccmorph get demo effort 2>&1 >/dev/null)
[[ "$notice" == *"Claude Code's own default"* ]] ||
  fail "unset effort must say Claude Code's own default on stderr (got ${(qqq)notice})"

# gh841: run sends a dead endpoint to doctor, and doctor's verdict sent it back to
# run; the verdict names the edit that repairs it.
mkdir -p "$TMP/bin" "$TMP/state/profiles/dead"
print -r -- '#!/bin/sh
exit 0' > "$TMP/bin/claude"
print -r -- "#!/bin/sh
printf '%s\n' 'curl: (7) Failed to connect to 127.0.0.1 port 9: Connection refused' >&2
exit 7" > "$TMP/bin/curl"
chmod +x "$TMP/bin/claude" "$TMP/bin/curl"
print -r -- 'type=apikey
api_key=k
base_url=http://127.0.0.1:9' > "$TMP/state/dead.conf"
output=$(PATH="$TMP/bin:$PATH" ccmorph doctor dead 2>&1)
assert_eq "${${(f)output}[-1]}" \
  'WARN may not start: check gateway (see above); if the endpoint is wrong, change it: ccmorph config dead' \
  'doctor verdict names the edit for a dead endpoint'

print 'PASS cli_configure_test'
