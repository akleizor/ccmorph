package cli

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/akleizor/ccmorph/util/wire"
)

// sampleClaude21349Help captures the native Options and Commands sections of
// Claude Code 2.1.349 so parity tests stay deterministic and zero-subprocess.
const sampleClaude21349Help = `Usage: claude [options] [command] [prompt]

Options:
  --add-dir <directories...>            More directories
  --agent <agent>                       Agent for session
  --agents <json-or-file>               Custom agents
  --allow-account-switch                Allow account switch
  --allow-dangerously-skip-permissions  Allow bypass option
  --allowedTools, --allowed-tools <tools...>
                                        Allowed tools
  --append-system-prompt <prompt>       Append system prompt
  --autocompact <auto|tokens>           Auto-compact window size
  --ax-screen-reader                    Screen reader output
  --bg, --background                    Background session
  --bare                                Minimal mode
  --betas <betas...>                    Beta headers
  --brief                               Turn on SendUserMessage
  --chrome                              Chrome on
  --cloud [description|session_id|url]  Cloud session
  -c, --continue                        Continue conversation
  --dangerously-skip-permissions        Bypass permission checks
  -d, --debug [filter]                  Debug mode
  --debug-file <path>                   Debug log path
  --desktop                             Desktop app
  --disable-slash-commands              Disable slash commands
  --disallowedTools, --disallowed-tools <tools...>
                                        Disallowed tools
  --effort <level>                      Effort level
  --environment <environment_id>        Cloud environment
  --exclude-dynamic-system-prompt-sections
                                        Move dynamic sections
  --fallback-model <model>              Fallback models
  --file <specs...>                     Files to download
  --fork-session                        Fork on resume
  --forward-subagent-text               Forward subagent text
  --from-pr [value]                     Resume from PR
  -h, --help                            Display help
  --ide                                 Connect to IDE
  --include-hook-events                 Include hook events
  --include-partial-messages            Include partial chunks
  --input-format <format>               Input format
  --json-schema <schema>                JSON Schema
  --max-budget-usd <amount>             Max spend
  --mcp-config <configs...>             Load MCP servers
  --model <model>                       Model
  -n, --name <name>                     Display name
  --no-chrome                           Chrome off
  --no-session-persistence              Do not persist sessions
  --output-format <format>              Output format
  --permission-mode <mode>              Permission mode
  --permission-prompts <target>         Permission prompt target
  --plugin-dir <path>                   Plugin dir
  --plugin-url <url>                    Plugin URL
  -p, --print                           Print response
  --prompt-suggestions [value]          Prompt suggestions
  --remote-control [name]               Remote Control
  --remote-control-session-name-prefix <prefix>
                                        Remote Control prefix
  --replay-user-messages                Replay user messages
  --restricted                          Restricted mode
  -r, --resume [value]                  Resume conversation
  --safe-mode                           Safe mode
  --session-id <uuid>                   Session ID
  --setting-sources <sources>           Setting sources
  --settings <file-or-json>             Settings
  --strict-mcp-config                   Strict MCP config
  --system-prompt <prompt>              System prompt
  --system-prompt-snapshot <on|off>     System prompt snapshot
  --teleport [session]                  Teleport session
  --tmux                                Create tmux session
  --tools <tools...>                    Built-in tools
  --verbose                             Verbose output
  -v, --version                         Version
  -w, --worktree [name]                 Create git worktree

Commands:
  accept-program [path]                 Accept moved program
  agents [options]                      Manage background agents
  attach <id|name>                      Attach background session
  auth                                  Manage authentication
  auto-mode                             Auto mode config
  doctor                                Check health
  gateway [options]                     Enterprise gateway
  import [options] [source]             Import config
  install [options] [target]            Install build
  logs <id|name>                        Print background logs
  mcp                                   Manage MCP servers
  plugin|plugins                        Manage plugins
  purge [options] [path]                Delete project data
  respawn [options] [id]                Restart background session
  rm <id>                               Remove background session
  setup-token                           Set up token
  stop|kill <id>                        Stop background session
  ultrareview [options] [target]        Cloud code review
  update|upgrade                        Update Claude Code
`

func TestNativeParityPassthroughFlagsAndSubcommands(t *testing.T) {
	arity := claudeOptArities(sampleClaude21349Help)

	wantArities := map[string]string{
		"--agent":                              "value",
		"--agents":                             "value",
		"--allow-account-switch":               "flag",
		"--autocompact":                        "value",
		"--bare":                               "flag",
		"--bg":                                 "flag",
		"--background":                         "flag",
		"--brief":                              "flag",
		"--cloud":                              "optional",
		"--effort":                             "value",
		"--environment":                        "value",
		"--fallback-model":                     "value",
		"--fork-session":                       "flag",
		"--forward-subagent-text":              "flag",
		"--include-hook-events":                "flag",
		"--mcp-config":                         "value",
		"--permission-mode":                    "value",
		"--permission-prompts":                 "value",
		"--plugin-dir":                         "value",
		"--remote-control":                     "optional",
		"--remote-control-session-name-prefix": "value",
		"--restricted":                         "flag",
		"--safe-mode":                          "flag",
		"--setting-sources":                    "value",
		"--settings":                           "value",
		"--strict-mcp-config":                  "flag",
		"--system-prompt-snapshot":             "value",
		"--tmux":                               "flag",
		"-w":                                   "optional",
		"--worktree":                           "optional",
	}
	for flag, want := range wantArities {
		if got := arity[flag]; got != want {
			t.Errorf("arity[%q] = %q, want %q", flag, got, want)
		}
	}

	verbs := claudeVerbs(sampleClaude21349Help)
	for _, want := range []string{
		"accept-program", "agents", "attach", "auth", "auto-mode", "doctor",
		"gateway", "import", "install", "logs", "mcp", "plugin", "plugins",
		"purge", "respawn", "rm", "setup-token", "stop", "kill", "ultrareview",
		"update", "upgrade",
	} {
		if !slices.Contains(verbs, want) {
			t.Errorf("claudeVerbs missing native subcommand %q (got %v)", want, verbs)
		}
	}

	// Native flags must forward verbatim through parseLaunchArgv even when
	// flag-shaped values sit behind a value-taking native option.
	raw := []string{
		"-a", "demo",
		"--agent", "worker",
		"--agents", `{"r":{"description":"d","prompt":"-i"}}`,
		"--autocompact", "150000",
		"--fallback-model", "sonnet,haiku",
		"--system-prompt-snapshot", "off",
		"--forward-subagent-text",
		"--include-hook-events",
		"--permission-prompts", "none",
		"--allow-account-switch",
		"--remote-control", "devbox",
		"--remote-control-session-name-prefix", "box",
		"--worktree", "wt1",
		"--tmux",
		"--bare",
		"--safe-mode",
		"--restricted",
		"--bg",
		"--mcp-config", "/tmp/mcp.json",
		"--strict-mcp-config",
		"--plugin-dir", "/tmp/plug",
	}
	parsed, err := parseLaunchArgv(raw, arity)
	if err != nil {
		t.Fatalf("parseLaunchArgv error: %v", err)
	}
	if parsed.Profile != "demo" {
		t.Fatalf("Profile = %q, want demo", parsed.Profile)
	}
	if parsed.Interactive {
		t.Fatalf("Interactive = true, want false (value -i belonged to --agents)")
	}
	if !slices.Equal(parsed.Forward, raw[2:]) {
		t.Fatalf("Forward mismatch:\n got: %v\nwant: %v", parsed.Forward, raw[2:])
	}

	// Flag-shaped values behind native value flags must not fool opensNoSession.
	if opensNoSession([]string{"--agent", "--version", "--autocompact", "--help"}, arity) {
		t.Errorf("opensNoSession mistook value arguments for --version/--help")
	}
	if !opensNoSession([]string{"--agent", "worker", "--version"}, arity) {
		t.Errorf("opensNoSession missed real --version after value flag")
	}
}

func TestNativeParityMatrixDocumentClassifications(t *testing.T) {
	p := filepath.Join("..", "docs", "NATIVE_PARITY.md")
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	allowed := map[string]bool{
		"`native-passthrough`": true,
		"`thin-extension`":     true,
		"`over-engineered`":    true,
		"`gap`":                true,
	}
	rows := 0
	for line := range strings.SplitSeq(string(b), "\n") {
		if !strings.HasPrefix(line, "|") {
			continue
		}
		cells := strings.Split(line, "|")
		if len(cells) < 5 {
			continue
		}
		// Match matrix rows whose 4th column is a backticked classification.
		col4 := strings.TrimSpace(cells[4])
		if strings.HasPrefix(col4, "`") && strings.HasSuffix(col4, "`") {
			if !allowed[col4] {
				t.Errorf("unexpected classification %s in row: %s", col4, line)
			}
			rows++
		}
	}
	if rows < 25 {
		t.Errorf("expected at least 25 classified parity rows in docs/NATIVE_PARITY.md, got %d", rows)
	}
}

func TestNativeIsolationAndAutoCompactFlags(t *testing.T) {
	// 1. --restricted counts as an explicit permission choice and relays across hops,
	//    so inheritResumePermission never injects bypassPermissions on --resume.
	f, err := parseLaunchFlags(false, []string{"--resume", "sess-1", "--restricted"}, nil)
	if err != nil {
		t.Fatalf("parseLaunchFlags(--restricted): %v", err)
	}
	if !f.UserPermission || !f.Resuming {
		t.Fatalf("expected UserPermission=true and Resuming=true, got %+v", f)
	}
	if !slices.Equal(f.Relay, []string{"--restricted"}) {
		t.Fatalf("Relay = %v, want [--restricted]", f.Relay)
	}
	l := &launcher{}
	args := []string{"--resume", "sess-1", "--restricted"}
	got, _ := l.runner().inheritResumePermission(args, "sess-1", f, true, map[string]string{
		"--dangerously-skip-permissions": "flag",
		"--permission-mode":              "value",
	})
	if !slices.Equal(got, args) {
		t.Fatalf("inheritResumePermission mutated --restricted args: got %v, want %v", got, args)
	}

	// 2. --bare and --safe-mode both set Minimal=true.
	for _, flag := range []string{"--bare", "--safe-mode"} {
		mf, err := parseLaunchFlags(false, []string{flag}, nil)
		if err != nil {
			t.Fatalf("parseLaunchFlags(%s): %v", flag, err)
		}
		if !mf.Minimal {
			t.Fatalf("expected Minimal=true for %s", flag)
		}
	}

	// 3. --autocompact <val> and --autocompact=<val> set UserAutoCompact=true
	//    and consume their value so flag-shaped values do not fool opensNoSession.
	for _, argv := range [][]string{{"--autocompact", "150000"}, {"--autocompact=auto"}} {
		af, err := parseLaunchFlags(false, argv, nil)
		if err != nil {
			t.Fatalf("parseLaunchFlags(%v): %v", argv, err)
		}
		if !af.UserAutoCompact {
			t.Fatalf("expected UserAutoCompact=true for %v", argv)
		}
	}
	if opensNoSession([]string{"--autocompact", "--version"}, nil) {
		t.Errorf("opensNoSession mistook --autocompact value for --version")
	}
}

func TestMinimalModeStripsCcmorphPluginsInResolveLaunch(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "state")
	profiles := filepath.Join(dir, "profiles")
	libDir := filepath.Join(root, "lib")
	share := filepath.Join(root, "share")
	if err := os.MkdirAll(filepath.Join(profiles, "tok"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tok.conf"), []byte("type=token\ntoken=tok-test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	inherited := filepath.Join(share, "claude-plugin") + ":" + filepath.Join(share, "claude-plugin-router") + ":/custom/plug"
	t.Setenv("CLAUDE_CODE_PLUGIN_DIRS", inherited)

	l := &launcher{dir: dir, profileDirs: profiles, libDir: libDir, libexec: filepath.Join(root, "libexec")}
	for _, flag := range []string{"--bare", "--safe-mode"} {
		plan, rc := l.controller().resolveLaunch("tok", false, false, []string{flag, "-p", "hi"})
		if rc != 0 || plan == nil {
			t.Fatalf("resolveLaunch(%s) rc=%d plan=%v", flag, rc, plan)
		}
		os.Remove(plan.relayFile)
		got, ok := wire.EnvGet(plan.common, "CLAUDE_CODE_PLUGIN_DIRS")
		if !ok || got != "/custom/plug" {
			t.Fatalf("%s CLAUDE_CODE_PLUGIN_DIRS = %q (ok=%v), want /custom/plug", flag, got, ok)
		}
	}
}

func TestBackgroundFlagGuardsHelperBoundProfiles(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "state")
	profiles := filepath.Join(dir, "profiles")
	writeProfile := func(name, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(profiles, name), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name+".conf"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeProfile("tok", "type=token\ntoken=tok-test\n")
	writeProfile("subp", "type=sub\nemail=user@example.com\n")
	writeProfile("gw", "type=apikey\nbase_url=https://gw.example\napi_key=test-key\n")
	writeProfile("prov", "type=provider\nprovider=codex\n")
	writeProfile("capped", "type=token\nmonthly_budget_usd=10\ntoken=tok-test\n")

	l := &launcher{dir: dir, profileDirs: profiles, libDir: filepath.Join(root, "lib"), libexec: filepath.Join(root, "libexec")}

	// Direct Anthropic profiles (token/sub) succeed with --bg and --background
	// and skip ephemeral agentproxy setup.
	for _, tc := range []struct {
		prof string
		flag string
	}{
		{"tok", "--bg"},
		{"tok", "--background"},
		{"subp", "--bg"},
	} {
		plan, rc := l.controller().resolveLaunch(tc.prof, false, false, []string{tc.flag, "hello"})
		if rc != 0 || plan == nil {
			t.Fatalf("resolveLaunch(%s, %s) = rc %d, want 0", tc.prof, tc.flag, rc)
		}
		os.Remove(plan.relayFile)
		if !plan.flags.Background {
			t.Fatalf("resolveLaunch(%s, %s): Background=false, want true", tc.prof, tc.flag)
		}
		if proxy, ok := wire.EnvGet(plan.common, "HTTPS_PROXY"); ok && proxy != "" {
			t.Fatalf("resolveLaunch(%s, %s): started ephemeral proxy %q under --bg", tc.prof, tc.flag, proxy)
		}
	}

	// Non-session invocations (--help) are never blocked even on helper-bound profiles.
	if plan, rc := l.controller().resolveLaunch("gw", false, false, []string{"--bg", "--help"}); rc != 0 || plan == nil {
		t.Fatalf("resolveLaunch(gw, --bg --help) = rc %d, want 0", rc)
	} else {
		os.Remove(plan.relayFile)
	}

	// Adapter, provider-bridge, and monthly_budget_usd profiles refuse --bg cleanly.
	for _, prof := range []string{"gw", "prov", "capped"} {
		plan, rc := l.controller().resolveLaunch(prof, false, false, []string{"--bg", "hello"})
		if rc == 0 || plan != nil {
			if plan != nil {
				os.Remove(plan.relayFile)
			}
			t.Fatalf("resolveLaunch(%s, --bg) succeeded, want refusal", prof)
		}
	}

	// Non-session printouts (--bg --version) still pass through untouched.
	plan, rc := l.controller().resolveLaunch("gw", false, false, []string{"--bg", "--version"})
	if rc != 0 || plan == nil {
		t.Fatalf("resolveLaunch(gw, --bg --version) = rc %d, want 0", rc)
	}
	os.Remove(plan.relayFile)
}

func TestFallbackModelParityAndValidation(t *testing.T) {
	// 1. parseLaunchFlags splits comma-separated --fallback-model entries across
	//    both spellings and consumes flag-shaped values for opensNoSession.
	flags, err := parseLaunchFlags(true, []string{"--fallback-model", "sonnet, haiku", "--fallback-model=model-b", "-p", "hi"}, nil)
	if err != nil {
		t.Fatalf("parseLaunchFlags: %v", err)
	}
	want := []string{"sonnet", "haiku", "model-b"}
	if len(flags.model.Fallbacks) != len(want) {
		t.Fatalf("FallbackModels = %v, want %v", flags.model.Fallbacks, want)
	}
	for i := range want {
		if flags.model.Fallbacks[i] != want[i] {
			t.Fatalf("FallbackModels[%d] = %q, want %q", i, flags.model.Fallbacks[i], want[i])
		}
	}
	if opensNoSession([]string{"--fallback-model", "--version"}, nil) {
		t.Errorf("opensNoSession mistook --fallback-model value for --version")
	}

	// 2. validateFallbackModels honors tier mappings, model_map, and served listings
	//    while refusing unmapped tiers and unserved IDs before launch.
	root := t.TempDir()
	dir := filepath.Join(root, "state")
	profiles := filepath.Join(dir, "profiles")
	if err := os.MkdirAll(filepath.Join(profiles, "gw"), 0o700); err != nil {
		t.Fatal(err)
	}
	conf := "type=apikey\nbase_url=https://gw.example\napi_key=test-key\n" +
		"env.ANTHROPIC_DEFAULT_SONNET_MODEL=model-a\n" +
		`model_map={"alias-x":"model-b"}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, "gw.conf"), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	base, key := "https://gw.example", "test-key"
	l := &launcher{
		dir:         dir,
		profileDirs: profiles,
		adapter:     adapterState{listings: map[string]string{listingKey(base, key): `{"data":[{"id":"model-a"},{"id":"model-b"}]}`}},
	}
	penv := []string{
		"ANTHROPIC_BASE_URL=" + base,
		"ANTHROPIC_API_KEY=" + key,
		"ANTHROPIC_DEFAULT_SONNET_MODEL=model-a",
	}

	if !l.runner().validateFallbackModels("gw", penv, []string{"sonnet", "alias-x", "model-b"}, base, key) {
		t.Fatalf("expected mapped tier, model_map alias, and served model to validate")
	}
	if l.runner().validateFallbackModels("gw", penv, []string{"haiku"}, base, key) {
		t.Fatalf("expected unmapped tier 'haiku' to be refused")
	}
	if l.runner().validateFallbackModels("gw", penv, []string{"sonnet", "model-missing"}, base, key) {
		t.Fatalf("expected unserved model 'model-missing' to be refused")
	}
}
