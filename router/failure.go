package router

import (
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/akleizor/ccmorph/shim"
	"github.com/akleizor/ccmorph/util"
)

// FailureCause classifies why a route attempt failed.
type FailureCause string

const (
	CauseNone              FailureCause = ""
	CauseQuota             FailureCause = "quota"
	CauseBalance           FailureCause = "balance"
	CauseAuth              FailureCause = "auth"
	CauseModelUnsupported  FailureCause = "model_unsupported"
	CauseEffortUnsupported FailureCause = "effort_unsupported"
	CauseRequestInvalid    FailureCause = "request_invalid"
	CauseTimeout           FailureCause = "timeout"
	CauseEmpty             FailureCause = "empty"
	CauseTransient         FailureCause = "transient"
	CauseRefusal           FailureCause = "refusal"
	CauseBudgetExceeded    FailureCause = "budget_exceeded"
	CauseError             FailureCause = "error"
)

// FailureScope names the narrowest resource proved faulty by a failure.
type FailureScope string

const (
	ScopeNone        FailureScope = ""
	ScopeProvider    FailureScope = "provider"
	ScopePool        FailureScope = "pool"
	ScopeModel       FailureScope = "model"
	ScopeModelEffort FailureScope = "model_effort"
)

// ExecPhase records whether inference started before a failure.
type ExecPhase string

const (
	PhaseNotStarted ExecPhase = "not_started"
	PhaseStarted    ExecPhase = "started"
	PhaseUnknown    ExecPhase = "unknown"
)

// ClassifiedFailure is the structured verdict consumed by failover and health updates.
type ClassifiedFailure struct {
	Cause      FailureCause
	Scope      FailureScope
	Phase      ExecPhase
	RetryAfter float64
	Failover   bool
	LegacyKind string
}

var (
	http400ClassRE       = regexp.MustCompile(`(?i)(?:api error:\s*(?:request rejected\s*\()?|\bhttp\s*)(?:400|404|422)\b`)
	http401RE            = regexp.MustCompile(`\b401\b`)
	http402RE            = regexp.MustCompile(`(?i)(?:api error:\s*(?:request rejected\s*\()?|\bhttp\s*|status\s*[:=]?\s*)402\b`)
	http403RE            = regexp.MustCompile(`\b403\b`)
	localTicketRefusalRE = regexp.MustCompile(`(?i)(?:ccmorph refused this request locally|nothing was sent to the provider)`)
	effortUnsupportedRE  = regexp.MustCompile(`(?i)(?:always engages in thinking|thinking[^\n]{0,40}cannot be disabled|(?:unsupported|invalid|unknown)\s+(?:reasoning[_\s]*)?effort|reasoning[_\s]*effort[^\n]{0,40}(?:unsupported|invalid|not supported)|effort[^\n]{0,40}(?:please use|must be|only supports|not supported))`)
	modelUnsupportedRE   = regexp.MustCompile(`(?i)(?:is not served by\b|has no provider supported|model[_\s]+not[_\s]+found|unrecognized[_\s]+model|unknown\s+model|model\s+['"\x60]?[^\s'"\x60]+['"\x60]?\s+(?:does not exist|not found|is not supported|is not available)|no such model)`)
	requestInvalidRE     = regexp.MustCompile(`(?i)(?:prompt is too long|context[_\s]+length[_\s]+exceeded|maximum context length|input is too long|too many tokens|exceeds[^\n]{0,30}context|malformed|json[_\s]+schema|invalid[_\s]+schema)`)
	ccmorphPreflightRE   = regexp.MustCompile(`(?m)^\s*ccmorph:\s+`)
	launcherAuthRE       = regexp.MustCompile(`(?i)(?:\bnot signed in\b|\bsign in again\b|\bccmorph login\b|was told not to use the api key)`)
	retryAfterSecRE      = regexp.MustCompile(`(?i)\bretry[-_\s]+(?:after|in)\s*[:=]?\s*(\d+(?:\.\d+)?)\s*(?:s|sec|seconds?)?\b`)
)

func parseRetryAfter(text string) float64 {
	m := retryAfterSecRE.FindStringSubmatch(text)
	if len(m) < 2 {
		return 0
	}
	v, err := strconv.ParseFloat(m[1], 64)
	if err != nil || v <= 0 || v > 86400 {
		return 0
	}
	return v
}

func matchesBalanceError(text string) bool {
	return http402RE.MatchString(text) || shim.BalanceExhaustedText(text)
}

func isUpstreamTransient(text, apiError string) bool {
	return transientError.MatchString(text) || transientError.MatchString(apiError) ||
		slices.Contains([]string{"rate_limit", "server_error", "overloaded"}, apiError)
}

func isPrelaunchError(w workerRun) bool {
	return !w.streamParsed && !w.toolRan && w.usage.total() == 0 && w.realTurns == 0 &&
		strings.TrimSpace(w.out) == "" && (w.status == util.RCGatewayDown || ccmorphPreflightRE.MatchString(w.errText))
}

func workerExecPhase(w workerRun, text string) ExecPhase {
	if w.toolRan || w.usage.total() > 0 || w.realTurns > 0 {
		return PhaseStarted
	}
	if w.streamParsed || cliErrorPrefix.MatchString(text) || strings.Contains(text, "is not served by") || isPrelaunchError(w) {
		return PhaseNotStarted
	}
	return PhaseUnknown
}

func classifyWorkerFailure(c Config, w workerRun, resume bool) ClassifiedFailure {
	text := w.answer + "\n" + w.errText
	fullText := text + "\n" + w.apiError
	phase := workerExecPhase(w, fullText)

	switch {
	case w.status == 124 || w.status == 137:
		return ClassifiedFailure{Cause: CauseTimeout, Scope: ScopeModel, Phase: phase, LegacyKind: "timeout"}
	case w.status == ExitBudgetExceeded:
		return ClassifiedFailure{Cause: CauseBudgetExceeded, Scope: ScopeNone, Phase: phase, LegacyKind: "budget_exceeded"}
	case w.status == ExitRefusal || w.apiError == "refusal" || w.stopReason == "refusal" || w.stopReason == "content_filter":
		return ClassifiedFailure{Cause: CauseRefusal, Scope: ScopeNone, Phase: phase, LegacyKind: "refusal"}
	}

	failed := w.status != 0 || w.isError || w.apiError != ""
	if !failed && w.answer == "" && w.out != "" && strings.TrimSpace(w.errText) == "" {
		return ClassifiedFailure{Cause: CauseNone, Phase: phase}
	}
	if failed || cliErrorPrefix.MatchString(text) {
		if refusalError.MatchString(text) || refusalError.MatchString(w.apiError) {
			return ClassifiedFailure{Cause: CauseRefusal, Scope: ScopeNone, Phase: phase, LegacyKind: "refusal"}
		}
		if resume && !localTicketRefusalRE.MatchString(fullText) && !matchesBalanceError(fullText) &&
			!effortUnsupportedRE.MatchString(fullText) && !modelUnsupportedRE.MatchString(fullText) &&
			isUpstreamTransient(text, w.apiError) {
			return ClassifiedFailure{Cause: CauseTransient, Scope: ScopeNone, Phase: phase, LegacyKind: "transient"}
		}
	}
	legacy := classifyFailure(c, text, failed, "")
	if legacy == "" {
		return ClassifiedFailure{Cause: CauseNone, Phase: phase}
	}
	cf := classifyOutcome(fullText, legacy, phase)
	if (cf.Cause == CauseError || cf.Cause == CauseTimeout) && isPrelaunchError(w) {
		cf.Scope = ScopeProvider
		cf.Failover = true
	} else if cf.Cause == CauseError && cf.Phase == PhaseNotStarted && isUpstreamTransient(text, w.apiError) {
		cf.Failover = true
	}
	return cf
}

func classifyOutcome(text, legacyHard string, phase ExecPhase) ClassifiedFailure {
	if legacyHard == "" {
		return ClassifiedFailure{Cause: CauseNone, Phase: phase}
	}
	retryAfter := parseRetryAfter(text)
	if localTicketRefusalRE.MatchString(text) {
		return ClassifiedFailure{Cause: CauseBudgetExceeded, Scope: ScopeNone, Phase: phase, LegacyKind: "budget_exceeded"}
	}
	if (legacyHard == "quota" || legacyHard == "auth" || legacyHard == "error") && matchesBalanceError(text) {
		return ClassifiedFailure{Cause: CauseBalance, Scope: ScopeProvider, Phase: phase, RetryAfter: retryAfter, Failover: phase != PhaseStarted, LegacyKind: "quota"}
	}
	switch legacyHard {
	case "quota":
		return ClassifiedFailure{Cause: CauseQuota, Scope: ScopeModel, Phase: phase, RetryAfter: retryAfter, Failover: phase != PhaseStarted, LegacyKind: "quota"}
	case "auth":
		scope := ScopeModel
		if http401RE.MatchString(text) && !http403RE.MatchString(text) {
			scope = ScopeProvider
		}
		return ClassifiedFailure{Cause: CauseAuth, Scope: scope, Phase: phase, RetryAfter: retryAfter, Failover: phase != PhaseStarted, LegacyKind: "auth"}
	case "timeout", "empty":
		return ClassifiedFailure{Cause: FailureCause(legacyHard), Scope: ScopeModel, Phase: phase, LegacyKind: legacyHard}
	case "error":
		switch {
		case effortUnsupportedRE.MatchString(text) && (http400ClassRE.MatchString(text) || cliErrorPrefix.MatchString(text)):
			return ClassifiedFailure{Cause: CauseEffortUnsupported, Scope: ScopeModelEffort, Phase: phase, Failover: phase == PhaseNotStarted, LegacyKind: "error"}
		case modelUnsupportedRE.MatchString(text):
			return ClassifiedFailure{Cause: CauseModelUnsupported, Scope: ScopeModel, Phase: phase, Failover: phase == PhaseNotStarted, LegacyKind: "error"}
		case http400ClassRE.MatchString(text) && requestInvalidRE.MatchString(text):
			return ClassifiedFailure{Cause: CauseRequestInvalid, Scope: ScopeNone, Phase: phase, LegacyKind: "error"}
		case launcherAuthRE.MatchString(text):
			return ClassifiedFailure{Cause: CauseAuth, Scope: ScopeProvider, Phase: phase, RetryAfter: retryAfter, Failover: phase != PhaseStarted, LegacyKind: "auth"}
		default:
			return ClassifiedFailure{Cause: CauseError, Scope: ScopeModel, Phase: phase, LegacyKind: "error"}
		}
	default:
		return ClassifiedFailure{Cause: FailureCause(legacyHard), Scope: ScopeNone, Phase: phase, LegacyKind: legacyHard}
	}
}

var (
	protocolFailures = []struct {
		kind string
		re   *regexp.Regexp
	}{
		{"quota", regexp.MustCompile(`(?i)\b429\b|monthly budget cap`)},
		{"auth", regexp.MustCompile(`\b(?:401|403)\b`)},
		{"timeout", regexp.MustCompile(`(?i)\b(?:timed?\s*out|timeout|deadline exceeded)\b`)},
	}
	cliErrorPrefix = regexp.MustCompile(`(?i)^\s*(?:(?:api )?(?:error|failed)\s*:|monthly budget cap\b)`)
)

// hardFailure detects structured protocol/transport failures (HTTP 429/401/403,
// ccmorph's own monthly budget cap notice, Go transport timeouts, empty output)
// without English keyword heuristics.
func hardFailure(text string, isError bool, status string) string {
	isError = isError || cliErrorPrefix.MatchString(text)
	for _, p := range protocolFailures {
		if p.re.MatchString(status) || isError && p.re.MatchString(text) {
			return p.kind
		}
	}
	if strings.TrimSpace(text) == "" {
		return "empty"
	}
	return ""
}

// classifyFailure identifies a failed run using protocol codes first, then
// model judgment via the configured decider/classifier for unstructured errors.
func classifyFailure(c Config, text string, isError bool, status string) string {
	if kind := hardFailure(text, isError, status); kind != "" {
		return kind
	}
	if !isError {
		return ""
	}
	if kind := judgeFailure(c.Decider, c.Classifier, text, judgeTimeout); kind != "" {
		return kind
	}
	return "error"
}
