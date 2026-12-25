package cli

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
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
		"--agent":                                "value",
		"--agents":                               "value",
		"--allow-account-switch":                 "flag",
		"--autocompact":                          "value",
		"--bare":                                 "flag",
		"--bg":                                   "flag",
		"--background":                           "flag",
		"--brief":                                "flag",
		"--cloud":                                "optional",
		"--effort":                               "value",
		"--environment":                          "value",
		"--fallback-model":                       "value",
		"--fork-session":                         "flag",
		"--forward-subagent-text":                "flag",
		"--include-hook-events":                  "flag",
		"--mcp-config":                           "value",
		"--permission-mode":                      "value",
		"--permission-prompts":                   "value",
		"--plugin-dir":                           "value",
		"--remote-control":                       "optional",
		"--remote-control-session-name-prefix":   "value",
		"--restricted":                           "flag",
		"--safe-mode":                            "flag",
		"--setting-sources":                      "value",
		"--settings":                             "value",
		"--strict-mcp-config":                    "flag",
		"--system-prompt-snapshot":               "value",
		"--tmux":                                 "flag",
		"-w":                                     "optional",
		"--worktree":                             "optional",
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
