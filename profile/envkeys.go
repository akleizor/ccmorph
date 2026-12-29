package profile

import (
	"github.com/akleizor/ccmorph/util/budget"
	"github.com/akleizor/ccmorph/util/modelid"
)

// The env-key lists every launch, read and sweep uses. One copy, here.

// MappingEnv returns every model-choice key: each tier word's default (opus also
// carries its display name and description), then the small-fast and subagent
// models. The tier keys come from modelid.TierEnvKey, their one spelling.
func MappingEnv() []string {
	return append(tierEnv(), "ANTHROPIC_SMALL_FAST_MODEL", "CLAUDE_CODE_SUBAGENT_MODEL")
}

func tierEnv() []string {
	var keys []string
	for _, w := range modelid.TierWords() {
		k := modelid.TierEnvKey(w)
		keys = append(keys, k)
		if w == "opus" {
			keys = append(keys, k+"_NAME", k+"_DESCRIPTION")
		}
	}
	return keys
}

// TuningEnv returns the Claude Code tuning environment variables.
func TuningEnv() []string {
	return []string{
		"CLAUDE_CODE_SIMPLE",
		"MAX_THINKING_TOKENS",
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC",
	}
}

// BackendEnv returns every backend authentication and routing environment variable.
func BackendEnv() []string {
	return []string{
		"CLAUDE_CODE_OAUTH_TOKEN",
		"CLAUDE_CODE_OAUTH_REFRESH_TOKEN",
		"CLAUDE_CODE_OAUTH_TOKEN_FILE_DESCRIPTOR",
		"ANTHROPIC_API_KEY",
		"ANTHROPIC_AUTH_TOKEN",
		"ANTHROPIC_BASE_URL",
		"ANTHROPIC_UNIX_SOCKET",
		"ANTHROPIC_CUSTOM_HEADERS",
		"CLAUDE_CODE_USE_BEDROCK",
		"CLAUDE_CODE_USE_VERTEX",
		"CLAUDE_CODE_USE_FOUNDRY",
		"CLAUDE_CODE_USE_GATEWAY",
		"CLAUDE_CODE_USE_MANTLE",
		"CLAUDE_CODE_USE_ANTHROPIC_AWS",
		"CLAUDE_CODE_USE_ANTHROPIC_GOOGLE_CLOUD",
		"AWS_BEARER_TOKEN_BEDROCK",
		"ANTHROPIC_AWS_API_KEY",
		"ANTHROPIC_FOUNDRY_API_KEY",
		"ANTHROPIC_FOUNDRY_AUTH_TOKEN",
		"ANTHROPIC_FOUNDRY_BASE_URL",
		"ANTHROPIC_GOOGLE_CLOUD_BASE_URL",
		"ANTHROPIC_AWS_BASE_URL",
		"ANTHROPIC_BEDROCK_BASE_URL",
		"ANTHROPIC_BEDROCK_MANTLE_BASE_URL",
		"ANTHROPIC_VERTEX_BASE_URL",
		"CLAUDE_CODE_API_BASE_URL",
		"ANTHROPIC_ORGANIZATION_ID",
		"ANTHROPIC_WORKSPACE_ID",
		"ANTHROPIC_PROFILE",
		"ANTHROPIC_FEDERATION_RULE_ID",
		"ANTHROPIC_IDENTITY_TOKEN",
		"ANTHROPIC_IDENTITY_TOKEN_FILE",
		"CLAUDE_CODE_ACCOUNT_UUID",
		"CLAUDE_CODE_ORGANIZATION_UUID",
		"CLAUDE_CODE_API_KEY_FILE_DESCRIPTOR",
		"CLAUDE_CODE_GATEWAY_TOKEN_FILE_DESCRIPTOR",
		"CLAUDE_CODE_SESSION_ACCESS_TOKEN",
	}
}

// ProxyEnv returns the proxy URL variables owned by the launch environment
// (local.sh / edge-proxy). util/reach.go reads this list to tell whether an
// ambient proxy URL is active (a bare NO_PROXY is an exemption, not a proxy).
func ProxyEnv() []string {
	return []string{
		"HTTP_PROXY", "http_proxy",
		"HTTPS_PROXY", "https_proxy",
		"ALL_PROXY", "all_proxy",
	}
}

// ProxyExemptionEnv returns the proxy exemption variables owned by the launch
// environment alongside ProxyEnv.
func ProxyExemptionEnv() []string {
	return []string{
		"NO_PROXY", "no_proxy",
	}
}

// SessionProxyEnv returns every proxy URL and exemption variable owned by the
// launch environment (local.sh / edge-proxy), never projected into a profile's
// settings.json and never overwritten over a live Remote Control edge session.
func SessionProxyEnv() []string {
	return append(ProxyEnv(), ProxyExemptionEnv()...)
}

const (
	RemainingBudgetEnv  = budget.RemainingBudgetEnv
	MaxAttemptBudgetEnv = budget.MaxAttemptBudgetEnv
	MeteredBudgetEnv    = budget.MeteredBudgetEnv
	MeteredReserveEnv   = budget.MeteredReserveEnv
)

// TicketBudgetEnv returns every ticket-budget control variable.
func TicketBudgetEnv() []string { return budget.TicketBudgetEnv() }

// LaunchEnv returns the per-launch environment variables cleared between launches.
func LaunchEnv() []string {
	return append([]string{
		"ANTHROPIC_MODEL",
		"CLAUDE_CODE_AUTO_COMPACT_WINDOW",
		"CCMORPH_ADVISE",
		"CCMORPH_PROFILE",
		"CCMORPH_TASK",
		"CCMORPH_ATTEMPT",
		"_CCMORPH_USAGE_TASK",
		"_CCMORPH_USAGE_ATTEMPT",
		"_CCMORPH_USAGE_PARENT",
	}, TicketBudgetEnv()...)
}

// ProfileEnv returns the keys a conf may set as env.<NAME>; the mapping keys come first.
func ProfileEnv() []string {
	return append(MappingEnv(),
		"CLAUDE_CODE_ALWAYS_ENABLE_EFFORT",
		"CLAUDE_CODE_MAX_TOOL_USE_CONCURRENCY",
		"ENABLE_TOOL_SEARCH",
		"CLAUDE_CODE_DISABLE_ADVISOR_TOOL",
		"CLAUDE_CODE_SIMPLE",
		"MAX_THINKING_TOKENS",
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC",
		"CCMORPH_RANDOM_DEVICE_ID",
		"CCMORPH_AFFINITY_HEADER",
		"CCMORPH_USER_AGENT",
		"CCMORPH_QUIRKS",
		"CCMORPH_STALL_TIMEOUT",
		"CCMORPH_UPSTREAM_PROXY",
		"CCMORPH_MASK",
		"CCMORPH_MASK_COMMANDS",
		"CLAUDE_CODE_MAX_CONTEXT_TOKENS",
		"CLAUDE_CODE_AUTO_COMPACT_WINDOW",
		"CLAUDE_AUTOCOMPACT_PCT_OVERRIDE",
		"CLAUDE_CODE_MAX_OUTPUT_TOKENS",
		"CLAUDE_CODE_DISABLE_UNKNOWN_MODEL_WINDOW_ENFORCEMENT",
		"CLAUDE_CODE_DISABLE_1M_CONTEXT",
		"CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY",
		"ANTHROPIC_CUSTOM_MODEL_OPTION",
		"ANTHROPIC_CUSTOM_MODEL_OPTION_NAME",
		"ANTHROPIC_CUSTOM_MODEL_OPTION_DESCRIPTION",
		"CLAUDE_CODE_MODEL_CAPABILITIES")
}

// Defaults are the allowlists Read checks a conf against.
func Defaults() Lists { return Lists{ProfileEnv: SetOf(ProfileEnv()), MappingEnv: SetOf(MappingEnv())} }

// SetOf is v as a membership set; settingscompose builds its strip and mapping
// sets with it too (#487).
func SetOf(v []string) map[string]bool {
	m := make(map[string]bool, len(v))
	for _, k := range v {
		m[k] = true
	}
	return m
}
