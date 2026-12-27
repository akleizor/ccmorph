package cli

// Help and usage rendering: the width a page wraps to, the word wrapper and
// body wrapper, the grid row a page prints, the page printers (usage,
// usageAt) with the conf-dir and profile-template spellings they resolve at
// print time, the picker note and the pages it ends, and the usage text
// every page and every usage: line reads. helpAsked and usageLine moved with
// them: the help dispatch asks the first what asks for help, and every
// "usage:" line a refused word prints is spelled by the second. Moved
// verbatim from main.go (GH-1718); behavior unchanged.

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/akleizor/ccmorph/adapter"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/router"
	"github.com/akleizor/ccmorph/util/paths"
)

// helpAsked reports whether any word asks for help.
func helpAsked(words []string) bool {
	return slices.Contains(words, "-h") || slices.Contains(words, "--help")
}

// usageLine is the Usage line of a command's help page, shared with its errors
// so the two cannot drift apart.
func usageLine(topic string) string {
	if topic == "get" || topic == "set" {
		if topic == "set" {
			return "ccmorph set [profile] [model|effort|monthly_budget_usd] [value]"
		}
		return "ccmorph get [profile] [model|effort|base_url|api_key|--json]"
	}
	return usageTopics[topic][0]
}

// helpWidth is the columns a help page wraps to: stdout's terminal width when
// it is a terminal, 0 — no wrapping, the authored lines stay as written — when
// it is a pipe or file, and 80 when a terminal reports no width.
func helpWidth() int {
	if !isTTY(1) {
		return 0
	}
	_, cols := winsize(1)
	if cols < 1 {
		return 80
	}
	return cols
}

// wrapWords breaks text into lines of at most width cells on word boundaries;
// a word is never split, so one wider than width keeps a line of its own.
func wrapWords(text string, width int) []string {
	if width < 1 {
		return []string{text}
	}
	words := strings.Fields(text)
	if len(words) == 0 {
		return []string{""}
	}
	lines, line := []string{}, words[0]
	for _, word := range words[1:] {
		if cells(line)+1+cells(word) <= width {
			line += " " + word
			continue
		}
		lines, line = append(lines, line), word
	}
	return append(lines, line)
}

// wrapBody wraps every line of a help body to width columns, continuing under
// the line's own indent so a wrapped list item stays one item. width 0 returns
// the body unchanged.
func wrapBody(body string, width int) string {
	if width <= 0 {
		return body
	}
	var out []string
	for _, line := range strings.Split(body, "\n") {
		text := strings.TrimLeft(line, " ")
		indent := line[:len(line)-len(text)]
		if cells(line) <= width {
			out = append(out, line)
			continue
		}
		for _, wrapped := range wrapWords(text, width-cells(indent)) {
			out = append(out, indent+wrapped)
		}
	}
	return strings.Join(out, "\n")
}

// helpGrid is grid for the help pages: the same row, but a description longer
// than the width left after the label column wraps under that column, the way
// grid already places a long label's description there. width 0 prints the row
// exactly as grid does.
func helpGrid(w int, label, desc string, width int) {
	if width <= 0 {
		grid(w, label, desc)
		return
	}
	col := 2 + w + 1
	chunks := wrapWords(desc, width-col)
	if len(label) > w {
		fmt.Printf("  %s\n  %-*s %s\n", label, w, "", chunks[0])
	} else {
		fmt.Printf("  %-*s %s\n", w, label, chunks[0])
	}
	for _, chunk := range chunks[1:] {
		fmt.Println(strings.Repeat(" ", col) + chunk)
	}
}

func (l *launcher) usage(topic string) int {
	return l.usageAt(topic, helpWidth())
}

// confDirSpelling is the state root as a help page spells a conf file's
// directory: the root this launcher resolved, cleaned, spelled ~/… under the
// home directory — so the default root spells itself ~/.config/ccmorph and
// only a redirected one changes a page.
func (l *launcher) confDirSpelling() string {
	return paths.SpelledFromHome(l.dir)
}

// profileTemplate is the profile.conf.example this install holds, spelled for a
// help page, or "" when there is none (#392). The code root is lib/'s parent:
// install.sh copies the template to that root on a clone or one-line install;
// a Homebrew package and a source checkout keep the repository's tree, so it
// is in share/ there.
func (l *launcher) profileTemplate() string {
	if l.libDir == "" {
		return ""
	}
	root := filepath.Dir(filepath.Clean(l.libDir))
	for _, p := range []string{
		filepath.Join(root, "profile.conf.example"),
		filepath.Join(root, "share", "profile.conf.example"),
	} {
		if paths.IsFile(p) {
			return paths.SpelledFromHome(p)
		}
	}
	return ""
}

// templateNote ends the config page: where this install keeps the template that
// lists every key a conf file may carry (#392).
func (l *launcher) templateNote() string {
	const lead = "Every key a profile's conf file may carry, including ones no menu offers, is\nlisted with what it does in "
	if p := l.profileTemplate(); p != "" {
		return lead + "this install's template:\n  " + p
	}
	return lead + "the template profile.conf.example, which this\ninstall is missing: reinstall ccmorph to restore it."
}

// usageAt prints a help page wrapped to width columns (helpWidth). width 0 is
// what a pipe receives: the authored lines, unwrapped.
func (l *launcher) usageAt(topic string, width int) int {
	help := func(k, t string) { helpGrid(32, k, t, width) }
	head := func(s string) { fmt.Println("\n" + l.bold + s + l.reset) }
	switch topic {
	case "", "all":
		// `all` is the same page with the rest of the vocabulary below the
		// everyday groups, not the short page printed again inside it (#365).
		all := topic == "all"
		// Every row prints the command's own page synopsis (usageLine), so the
		// list and the pages cannot drift apart again: GH-730 closed that gap
		// for the router row, GH-1034 for the rest of the list, whose hand-
		// copied spellings taught optional profiles as required. run is the one
		// command shown per use instead: each row is one whole invocation whose
		// brackets are true for that use, and the three together name every use
		// a scanner of the list reads.
		fmt.Println("ccmorph — Claude Code profile switcher")
		fmt.Println("\nUsage: ccmorph <command> [arguments]")
		head("Launch:")
		help("ccmorph run", "Launch the default profile")
		help("ccmorph run <profile>", "Use a profile for this session")
		help("ccmorph run -i", "Choose a profile interactively")
		help(usageLine("hop"), "Switch a running session, from inside Claude; without a profile it names the choices")
		head("Profiles:")
		help(usageLine("add"), "Add a profile: sign in with an account or token, or add an API key")
		help(usageLine("list"), "See profiles and the default")
		help(usageLine("quota"), "Plan usage and spend of every profile")
		help(usageLine("use"), "Set the default without launching; no argument shows the current default")
		help(usageLine("config"), "Change model, effort, or connection")
		head("Troubleshooting:")
		help(usageLine("inspect"), "Show effective settings and masking; no secrets")
		help(usageLine("doctor"), "Check why a profile is not working; doctor check tests one model")
		if all {
			head("More commands:")
			help(usageLine("models"), "List models; subcommands: price, context, probe")
			help(usageLine("router"), "Spread subagents across profiles; off by default")
			help(usageLine("serve"), "Serve local profiles over one Anthropic HTTP gateway")
			help(usageLine("get"), "Read one profile field, or JSON without the stored key or token")
			help(usageLine("set"), "Save a default; omit value to choose")
			help(usageLine("login"), "Sign in again: a Claude account in its browser, a provider account in its own, or re-allow a refused API key")
			help(usageLine("mv"), "Rename a profile")
			help(usageLine("rm"), "Delete a profile and its private sign-in state")
			help(usageLine("profile"), "Name the profile a session runs on")
			help(usageLine("sessions"), "List live ccmorph sessions and their binary versions")
			help(usageLine("reload"), "Reload one running session in place onto the installed binary")
			help(usageLine("update"), "Update to the latest version, or to a branch or tag")
			help(usageLine("uninstall"), "Remove the command; profiles stay")
		}
		// The footer ends whichever page this is, once. Where to start is advice
		// for a reader with no profile yet: one who has any is past it, and the
		// example name might be a profile they already have (#365).
		fmt.Println()
		if len(l.confNames()) == 0 {
			fmt.Println("Start here: ccmorph add work")
		}
		if !all {
			fmt.Println("More commands: ccmorph help all")
		}
		fmt.Println("Command details: ccmorph help <command>")
		fmt.Println("Version: ccmorph --version")
		return 0
	}
	t, ok := usageTopics[topic]
	if !ok {
		l.err("unknown help topic '" + topic + "'. Run: ccmorph help all")
		return 2
	}
	if u := usageLine(topic); width > 0 && len("Usage: "+u) > width {
		fmt.Println("Usage:\n  " + u)
	} else {
		fmt.Println("Usage: " + u)
	}
	fmt.Println()
	body := t[1]
	if topic == "add" {
		// Every machine learns what the More sign-ins row offers and what
		// turns it on, bridge or no bridge; only the discovered provider names
		// stay conditional on one being installed. The prerequisite is the
		// same step the More answer prints, so the page and the menu cannot
		// disagree (#1210 review).
		lines := []string{
			"  More sign-ins: browser and device-code sign-ins use cliproxyapi.",
			"  Install it: " + adapter.ClipInstallStep() + ", then run: ccmorph add <profile>.",
		}
		if list, _ := addProvidersIn(l.dir); len(list) > 0 {
			for _, group := range providerSignInHelpGroups(l.dir, list) {
				lines = append(lines, "  "+group)
			}
		}
		body = strings.Replace(body, "\n\nCredentials",
			"\n"+strings.Join(lines, "\n")+"\n\nCredentials", 1)
	}
	// A page that names a conf file names the one this launcher reads: the
	// state root follows CCMORPH_STATE_DIR and XDG_CONFIG_HOME, so a redirected
	// root — not the default spelling — is where the advice takes effect.
	// The settings path is copied, not read: it leaves the body here and is
	// printed after the wrap below, so no terminal width can break it across
	// lines or collapse the spaces inside it (GH-730).
	settings := ""
	if l.dir != "" {
		if topic == "router" {
			// The router page names the settings file "router status" names,
			// joined exactly as the router joins it — filepath.Join over the
			// resolved root, the way router.ConfigPath builds its own path —
			// so both screens print the same characters for any spelling of
			// the root, "." among them (GH-730).
			if before, _, found := strings.Cut(body, "\n  ~/.config/ccmorph/router.json"); found {
				body = before
				settings = "  " + filepath.Join(filepath.Clean(l.dir), "router.json")
			}
		} else {
			// Every other page keeps spelling a root under home ~/… (GH-384).
			body = strings.ReplaceAll(body, "~/.config/ccmorph/", l.confDirSpelling()+"/")
		}
	}
	// The template's path is the code's, not the state root's: added after the
	// conf-dir rewrite, so a redirected root never rewrites it (#392).
	if topic == "config" {
		body += "\n\n" + l.templateNote()
	}
	fmt.Println(wrapBody(body, width))
	if settings != "" {
		fmt.Println(settings)
	}
	if pickerTopics[topic] {
		fmt.Println("\n" + wrapBody(pickerNote, width))
	}
	return 0
}

// pickerNote teaches a picker's keys. It ends only the pages whose command can
// open one (#263); a page for a command that never shows a picker stays silent.
const pickerNote = "Pickers: move with the arrow keys, Enter selects, Esc to cancel.\n" +
	"Profile and model lists also let you type to search (with fzf installed);\n" +
	"without fzf, type the number or part of the name of your choice."

// pickerTopics are the help pages whose command, used as its page teaches, can
// open a picker: an omitted argument, -i, or a menu the command always shows.
var pickerTopics = map[string]bool{"run": true, "add": true, "config": true, "use": true,
	"inspect": true, "doctor": true, "models": true, "get": true, "set": true, "login": true,
	"models probe": true, "models context": true}

var usageTopics = map[string][2]string{
	"run": {"ccmorph run [profile] [-i] [-- <claude arguments...>]", `Omit the profile to use your default. -i asks for a profile if needed,
then a model for routed profiles; a gateway with no model saved is
asked on a plain run too. Explicit --model <id> skips the model picker.
Choices apply to this session only; save a default with
ccmorph set <profile> model <id>.

Examples:
  ccmorph run work
  ccmorph run work --model sonnet
  ccmorph run work -- --continue

Native Claude help: ccmorph run <profile> --help`},
	"add": {"ccmorph add <profile>", `Choose how to sign in. Only the selected method asks for credentials:
  Claude account: browser sign-in to your Claude account.
  Claude token: paste a token for scripts/CI, with no browser sign-in. Make
  one with claude setup-token; a valid one starts with sk-ant-oat01-.
  Quota cannot read plan usage.
  API key: sent to Anthropic or a gateway. Paste the complete key for the
  service you pick — API keys have no universal prefix — with no browser
  sign-in.
  The key is checked before saving only if the endpoint answers with a verdict.
  Otherwise the profile can be saved unchecked, and add says so.
  The provider list opens with Anthropic itself, then known gateways.
  Custom endpoint: an http:// or https:// URL with a host; leave it blank for
  api.anthropic.com.

Credentials are hidden while typing. Ctrl-C cancels setup.`},
	"config": {"ccmorph config [profile]", `Choose what to change: model and effort, or connection/sign-in details.
Only settings relevant to that task and profile are shown.
Keep the current defaults or select new values. Changes save when you finish;
there is no extra confirmation. Esc cancels a picker without saving.
Changes affect new sessions.

For a single setting: ccmorph set <profile> model|effort [value]

Masking is a line in the profile's conf file, not a menu item: on an API-key
gateway profile, env.CCMORPH_MASK=1 in ~/.config/ccmorph/<profile>.conf sends
secrets as placeholders; ccmorph inspect shows whether it is on.`},
	"doctor check": {"ccmorph doctor check <profile> <model> [--json]", `Ask one model of a profile whether it answers right now: one real request
with one output token, on the route a session of that profile takes, with
its own credential. Each route is asked at most once.
Exit 0 when it answers, 1 when it refuses, 2 for a usage error.
--json prints {"ok","route","status","ms","note"}; note is the upstream's
own reason, empty when it answers. No secret is ever printed.`},
	"list": {"ccmorph list", "List saved profiles. * marks the default used by ccmorph run; private marks one whose history is deleted when the session ends."},
	"serve": {"ccmorph serve [--listen host:port] [--token-file path] [--profiles list]", `Serve locally configured profiles over one Anthropic Messages HTTP gateway.
Every profile kind (Claude account, token, API key, proxy, or provider bridge)
is reachable under /p/<profile>/v1/messages behind a single gateway token, so
credentials and local provider CLIs stay on this machine.

Options:
  --listen <host:port>   Bind address (default 127.0.0.1:0).
  --token-file <path>    File holding the gateway token (or set CCMORPH_SERVE_TOKEN).
  --no-auth              Disable token auth (loopback --listen only).
  --profiles <a,b>       Comma-separated allowlist of profiles (default: all).
  --parent-pid <pid>     Exit when the named process disappears.

GET /healthz returns {"status":"ok"} without authentication. Once listening,
stdout prints one line: READY pid=<pid> addr=<host:port>.`},
	"models price": {"ccmorph models price <model>... [--json]", `Read cached model list prices in US dollars per million tokens.
A missing model in a populated cache is unpriced; --json omits it. The cache is never fetched.
An empty cache is reported explicitly. Run a provider profile with ccmorph run <profile> to refresh it.`},

	"quota": {"ccmorph quota [profile] [--json]", `ccmorph quota spend --task ID [--json] prints local spend in USD across all
retained receipts for ID, billed first, estimated otherwise. Unpriced turns
add zero. No network request. JSON fields: task, spend_usd.

Every profile in one view, grouped by kind: Claude accounts and tokens,
Codex subscriptions, Google AI plans, Antigravity CLI plans, budget accounts,
and API key or provider profiles. Each
plan window is a bar with the percent used and when it resets; a plan tier
comes from the provider's own account data. Plan usage is read for Claude
account, Codex, Google AI and Antigravity CLI profiles; a pasted Claude token
cannot read it. A
rate-limited or unreachable read shows the last good reading and its age.
Gateways and API keys show today's and this month's billed spend from their
receipts, and the account balance where the provider publishes one (DeepSeek,
Kimi, GLM, OpenRouter, SiliconFlow, StepFun). An API-key gateway's endpoint is
also asked whether its listing answers: a refused key (HTTP 401) says
"sign-in refused" and names ccmorph config; a server error (HTTP 5xx) names the
status and ccmorph doctor; an endpoint that answers nothing says its spend is
from local receipts only and names ccmorph doctor. --json carries the same
verdict as checked and, for the two error answers, gateway_probe_error with
the status, reason and next step. --json prints the same data for tools. No
inference, nothing billed.
Omit the profile to list every profile.`},
	// The router page is an interpreted string, not a raw one: no backtick
	// appears anywhere in this entry, so the path line visibly ends at
	// router.json here exactly as it does on the page (GH-730).
	"router": {router.Usage, "Route subagent work across your profiles. Off by default.\n" +
		"on and off toggle routing globally (for sessions started afterwards) or,\n" +
		"with a profile name, for that one profile. With the router on, each session\n" +
		"gets Agent hooks that route native subagents across your profiles: lowest\n" +
		"expected cost per passed task, using expiring subscriptions behind pace and\n" +
		"free gateways before paid keys while demoting unreliable models and preserving\n" +
		"warm cache. When routing is enabled and no eligible profile qualifies, automatic\n" +
		"routing denies rather than passing through; only a full profile/model pin\n" +
		"bypasses autorouting checks.\n" +
		"status (the default) lists each profile's class and pace. set configures a\n" +
		"profile's class or a built-in LLM task classifier (see router set --help).\n" +
		"dispatch \"<task>\" runs a task where the router picks. task or dispatch --dry-run\n" +
		"only shows the pick: it runs no worker and reserves no route. Its settings live in:\n" +
		"  ~/.config/ccmorph/router.json"},
	"use": {"ccmorph use [profile|-i]", "Set the default without launching. No argument shows the current default."},
	"inspect": {"ccmorph inspect [profile|-i]", `Show effective settings and their sources, never the stored credential.
Omit the profile to inspect the default; -i opens the profile picker.

Masking replaces secrets with placeholders before they reach the endpoint and
puts the real values back in replies. It is off unless the profile's conf file
(~/.config/ccmorph/<profile>.conf) sets env.CCMORPH_MASK=1, and it covers
API-key gateway routes only: a Claude account or api.anthropic.com profile
keeps its direct connection, where nothing is masked.`},
	"doctor": {"ccmorph doctor [--verbose] [profile|-i]", `Read-only checks of the executable, sign-in and endpoint, ending with whether
the profile is ready. --verbose adds a running adapter's processes and ports.
Omit the profile to check the default. Does not repair or launch a session.

Subcommand:
  ccmorph doctor check <profile> <model> [--json]
    Ask one model whether it answers right now (one output token).
    See: ccmorph doctor check --help`},
	"models": {"ccmorph models [profile] [--filtered|--filtered-json]", `List models from an API-key endpoint. Omit the profile to choose one.
--filtered applies profile exclusions; --filtered-json returns JSON.

Subcommands:
  ccmorph models price <model>... [--json]
    Read cached model list prices (see: ccmorph models price --help).
  ccmorph models context <profile> <model> [tokens|auto]
    Read, set, or restore automatic context limits (see: ccmorph models context --help).
  ccmorph models probe [profile] [options]
    Look up published context window sizes; measuring is opt-in (see: ccmorph models probe --help).`},
	"get": {"", `Read the default model or effort level that new sessions use; nothing changes.
Omit the profile or the setting to choose it in a picker.
The value is printed to stdout; name both in scripts.
Effort: ` + strings.Join(profile.Efforts, ", ") + `. Available models come from the profile.
base_url prints the endpoint; api_key prints the key or token (a secret).
--json prints one object with profile, type, base_url, model, effort and
tiers; it never carries the stored key or token.
It may stand before or after the profile, and with the profile omitted it is
chosen the same way as above.
A deliberate reveal of the credential: ccmorph get <profile> api_key. It warns
on stderr naming the profile before the secret goes to stdout, so a command
substitution captures only the value.
A stored base_url is printed verbatim and may itself carry credentials:
treat --json as configuration, not as safe to share.
With the profile omitted, a leading model or effort names the setting and
the profile is chosen: with one profile it is the answer, with more its
picker opens. A profile named model or effort stays reachable by naming
both words, the profile first: get model model, or get model base_url
for its other fields.
Scripts read a profile only through get, never from its files.`},
	"set": {"", `Save a default for new sessions: the model or the effort level.
Omit the profile, the setting or the value to choose it in a picker.
The saved value goes to stdout for a script to capture; a terminal shows
one confirming line. Name all three in scripts.
With the profile omitted, a leading model or effort is the setting and the
profile is chosen: one saved profile is selected, more open its picker.
A profile named model or effort stays reachable by naming both words,
the profile first: set model effort high.
Effort: ` + strings.Join(profile.Efforts, ", ") + `. Available models come from the profile.`},
	"login": {"ccmorph login [profile|-i]", `Sign in again: a Claude account profile with its browser login, a
provider-backed profile with its own, or let Claude Code use an API-key
profile's key again after it was refused. To replace an API key or token
instead: ccmorph config <profile>`},
	"mv": {"ccmorph mv <old> <new>", "Rename a profile and its private state. Existing destinations are refused."},
	"rm": {"ccmorph rm <profile>", `Delete this profile, its saved credential and private sign-in state.
Shared conversation history is kept. This cannot be undone.
This is always confirmed first, defaulting to No: a terminal answers
the prompt, a pipe answers it with one line (printf 'y' | ...), and
a stdin holding no answer removes nothing. Leftover private state
from a missing profile is confirmed the same way.`},
	"hop": {"ccmorph hop [profile]", `Inside a running Claude Code session, type one of:
  /ccmorph:hop <profile>
  ! ccmorph hop <profile>
The switch happens at once: hop ends this session and the relay resumes the
conversation on the new profile, keeping its model and effort when that profile
serves them. No exit is needed.
Without a profile it names the other profiles to choose from; hopping to the
profile already running changes nothing.
This command does not work from an unrelated terminal.`},
	"profile": {"ccmorph profile", `Inside a running Claude session, type: ! ccmorph profile
It prints the profile the session runs on. The status line names the same
profile without a command, and a hop changes both.`},
	"sessions": {"ccmorph sessions [--json]", `List live interactive Claude Code sessions launched by ccmorph.
Each row shows its profile, ccmorph version (marked outdated when it differs
from the installed binary), live status, session id, and title or folder.
--json emits structured facts for callers; this command is read-only.`},
	"reload": {"ccmorph reload <id> [--if-idle] [--json]", `Reload one running ccmorph session in place by session id or relay id.
The launcher stops its helpers and execs the installed ccmorph binary with
--resume and the session's original launch flags, keeping the terminal pane.
--if-idle refuses unless Claude Code currently reports idle.
Private sessions and sessions started by an older ccmorph build are refused.`},
	"update": {"ccmorph update [ref]", `Download the latest release and run its installer, which updates this install
in place. A branch or tag may be named instead (ccmorph update main), but that
archive contains no ccmorph-core binary, so a plain branch update is refused
before anything changes: ccmorph update with no name installs the latest
release, which ships the binary for your platform.
Profiles, credentials and local.sh are kept, and the installer names what it kept.
A git checkout is refused: update it with git.
A Homebrew install is refused: update it with Homebrew instead:
  brew upgrade ccmorph
Needs the install.sh that sits beside the library; without it, run the one-line
install from the README once.`},
	"uninstall": {"ccmorph uninstall", `Remove the ccmorph command from ~/.local/bin. Your profiles and credentials stay
in ~/.config/ccmorph; it lists what it left (state, usage receipts, keychain
items) with the commands that remove them, if you want them gone.
A Homebrew install is not removed by this command: it lives under Homebrew's
prefix, not in ~/.local/bin. Remove it with Homebrew instead:
  brew uninstall ccmorph
Needs the install.sh that sits beside the library.`},
	"models probe": {"ccmorph models probe [profile] [options]", `Look up each model's context window size, the most tokens one session can hold,
in what the gateway publishes and in the model catalogue, and save the sizes for
new sessions. Omit the profile to look up every API-key, proxy and provider
profile. A model with no size found still works, at Claude Code's 200,000-token
default. No inference request is made unless --allow-inference.

Options:
  -i                         Choose the profile from a list
  --profile <name>           Look up this profile; repeat for more
  --model <id>               Only this model; repeat for more, or -i to choose
  --check                    Show what would change and save nothing
  --declared-only            Use published sizes only, no inference (default)
  --allow-inference          Measure --model with a large prompt; may be billed
  --probe-all                With --allow-inference, measure a sized model too
  --bisect                   If a refusal names no limit, try shorter prompts
  --bisect-accepts <n>       Stop --bisect after n accepted prompts (default 1)
  --probe-timeout <seconds>  Longest wait for each gateway reply (default 10)
  --deadline <seconds>       Time limit for the whole run (default 30)
  --listing-stdin            Size a model listing read from stdin (used by run)
  --jobs <n>                 Ignored; kept so older scripts still work
  -h, --help                 Show this page

--allow-inference needs one profile and one --model; --probe-all and --bisect
need --allow-inference.`},
	"models context": {"ccmorph models context <profile> <model> [tokens|auto]", `Read a context limit, set a known token count, or restore automatic discovery.
Normally unnecessary: compatibility and context limits are automatic.`},
	"help": {"ccmorph help [command|all]", `Show the everyday commands, every command (all), or one command's page.
-h or --help after any command shows that command's page.`},
	"version": {"ccmorph version", "Print the installed version of ccmorph. Same as ccmorph --version, -v or -V."},
}
