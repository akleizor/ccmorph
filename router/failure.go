package router

import (
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/akleizor/ccmorph/shim"
	"github.com/akleizor/ccmorph/util"
)

// FailureCause classifies why a route attempt failed so policy, health updates,
// and failover operate on structured facts instead of ad-hoc status guesses.
type FailureCause string

const (
	CauseNone              FailureCause = ""
	CauseQuota             FailureCause = "quota"
	CauseBalance           FailureCause = "balance"            // shared account balance exhausted
	CauseAuth              FailureCause = "auth"               // invalid or expired credential
	CauseModelUnsupported  FailureCause = "model_unsupported"  // model unserved or no upstream provider
	CauseEffortUnsupported FailureCause = "effort_unsupported" // model rejects the requested effort/thinking
	CauseRequestInvalid    FailureCause = "request_invalid"    // context limit or malformed caller request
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
	ScopeProvider    FailureScope = "provider"     // whole profile/account (shared balance, invalid key)
	ScopePool        FailureScope = "pool"         // subscription quota pool (e.g. agy:gemini)
	ScopeModel       FailureScope = "model"        // profile/model (unserved model, per-model 429/error)
	ScopeModelEffort FailureScope = "model_effort" // profile/model@effort (unsupported effort)
)

// ExecPhase records whether inference actually started before the failure.
type ExecPhase string

const (
	PhaseNotStarted ExecPhase = "not_started" // confirmed pre-inference rejection (0 real turns, 0 tokens, no tool)
	PhaseStarted    ExecPhase = "started"     // tokens consumed, real turn produced, or tool ran
	PhaseUnknown    ExecPhase = "unknown"     // stream unparsed / uncertain execution state
)

// ClassifiedFailure is the single structured verdict produced by failure
// classification and consumed by Dispatch failover and completeWithUsage.
type ClassifiedFailure struct {
	Cause      FailureCause
	Scope      FailureScope
	Phase      ExecPhase
	RetryAfter float64 // seconds when upstream reported an explicit retry hint
	Failover   bool    // true only when switching routes can resolve it without repeating work
	LegacyKind string  // ledger-compatible outcome/failure string
}

var (
	http400ClassRE       = regexp.MustCompile(`(?i)(?:api error:\s*(?:request rejected\s*\()?|\bhttp\s*)(?:400|404|422)\b`)
	http401RE            = regexp.MustCompile(`\b401\b`)
	http402RE            = regexp.MustCompile(`(?i)(?:api error:\s*(?:request rejected\s*\()?|\bhttp\s*|status\s*[:=]?\s*)402\b`)
	http403RE            = regexp.MustCompile(`\b403\b`)
	localTicketRefusalRE = regexp.MustCompile(`(?i)(?:ccmorph refused this request locally|nothing was sent to the provider)`)

	// Effort/thinking incompatibility reported by an upstream (e.g. HTTP 400 [1210]
	// "This model always engages in thinking and cannot be disabled; please use low, high, or max",
	// or OpenAI/Anthropic invalid reasoning_effort / effort errors).
	effortUnsupportedRE = regexp.MustCompile(`(?i)(?:always engages in thinking|thinking[^\n]{0,40}cannot be disabled|(?:unsupported|invalid|unknown)\s+(?:reasoning[_\s]*)?effort|reasoning[_\s]*effort[^\n]{0,40}(?:unsupported|invalid|not supported)|effort[^\n]{0,40}(?:please use|must be|only supports|not supported))`)

	// Model incompatibility: model does not exist, is not served, or has no backing provider.
	modelUnsupportedRE = regexp.MustCompile(`(?i)(?:is not served by\b|has no provider supported|model[_\s]+not[_\s]+found|unrecognized[_\s]+model|unknown\s+model|model\s+['"\x60]?[^\s'"\x60]+['"\x60]?\s+(?:does not exist|not found|is not supported|is not available)|no such model)`)

	// Caller/request-level 400s that switching to another model will not fix (and
	// must never poison healthy models with cooldowns).
	requestInvalidRE = regexp.MustCompile(`(?i)(?:prompt is too long|context[_\s]+length[_\s]+exceeded|maximum context length|input is too long|too many tokens|exceeds[^\n]{0,30}context|malformed|json[_\s]+schema|invalid[_\s]+schema)`)

	// Launcher preflight errors printed by ccmorph itself before Claude Code runs
	// (unreachable gateway, dead bridge, adapter failure, refused credential).
	ccmorphPreflightRE = regexp.MustCompile(`(?m)^\s*ccmorph:\s+`)

	// Auth refusals reported by ccmorph's own preflight/quota probes without an HTTP 401 line.
	launcherAuthRE = regexp.MustCompile(`(?i)(?:\bnot signed in\b|\bsign in again\b|\bccmorph login\b|was told not to use the api key)`)

	retryAfterSecRE = regexp.MustCompile(`(?i)\bretry[-_\s]+(?:after|in)\s*[:=]?\s*(\d+(?:\.\d+)?)\s*(?:s|sec|seconds?)?\b`)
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

// matchesBalanceError reports whether a failure text carries an HTTP 402 or
// explicit account-balance exhaustion signal. Callers exclude local ticket
// refusals separately via localTicketRefusalRE.
func matchesBalanceError(text string) bool {
	return http402RE.MatchString(text) || shim.BalanceExhaustedText(text)
}

// isUpstreamTransient reports whether the failure text or structured API error
// indicates an upstream 5xx/overload/transport outage (reused by both
// --resume-on-transient and pre-start model-scoped failover).
func isUpstreamTransient(text, apiError string) bool {
	return transientError.MatchString(text) || transientError.MatchString(apiError) ||
		slices.Contains([]string{"rate_limit", "server_error", "overloaded"}, apiError)
}

// isPrelaunchError reports whether ccmorph itself failed before Claude Code
// produced any output or stream events (dead bridge, unreachable gateway,
// adapter startup failure).
func isPrelaunchError(w workerRun) bool {
	return !w.streamParsed && !w.toolRan && w.usage.total() == 0 && w.realTurns == 0 &&
		strings.TrimSpace(w.out) == "" && (w.status == util.RCGatewayDown || ccmorphPreflightRE.MatchString(w.errText))
}

// workerExecPhase determines whether inference started before a worker failed.
// Zero usage alone is not proof of non-execution when stream-json never parsed.
func workerExecPhase(w workerRun, text string) ExecPhase {
	if w.toolRan || w.usage.total() > 0 || w.realTurns > 0 {
		return PhaseStarted
	}
	if w.streamParsed || cliErrorPrefix.MatchString(text) || strings.Contains(text, "is not served by") || isPrelaunchError(w) {
		return PhaseNotStarted
	}
	return PhaseUnknown
}

// classifyWorkerFailure turns a finished workerRun into one typed verdict shared
// by --resume-on-transient, Dispatch failover, and health-store updates.
func classifyWorkerFailure(c Config, w workerRun, resume bool) ClassifiedFailure {
	text := w.answer + "\n" + w.errText
	fullText := text + "\n" + w.apiError
	phase := workerExecPhase(w, fullText)

	if w.status == 124 || w.status == 137 {
		return ClassifiedFailure{Cause: CauseTimeout, Scope: ScopeModel, Phase: phase, LegacyKind: "timeout"}
	}
	if w.status == ExitBudgetExceeded {
		return ClassifiedFailure{Cause: CauseBudgetExceeded, Scope: ScopeNone, Phase: phase, LegacyKind: "budget_exceeded"}
	}
	if w.status == ExitRefusal || w.apiError == "refusal" || w.stopReason == "refusal" || w.stopReason == "content_filter" {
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
		// Never treat an explicit balance exhaustion or permanent capability
		// mismatch as a same-route transient retry under --resume-on-transient.
		if resume && !localTicketRefusalRE.MatchString(fullText) && !matchesBalanceError(fullText) &&
			!effortUnsupportedRE.MatchString(fullText) &&
			!modelUnsupportedRE.MatchString(fullText) &&
			isUpstreamTransient(text, w.apiError) {
			return ClassifiedFailure{Cause: CauseTransient, Scope: ScopeNone, Phase: phase, LegacyKind: "transient"}
		}
	}
	legacy := classifyFailure(c, text, failed, "")
	if legacy == "" {
		return ClassifiedFailure{Cause: CauseNone, Phase: phase}
	}
	cf := classifyOutcome(fullText, legacy, phase)
	// Confirmed ccmorph pre-launch failure (dead bridge, unreachable gateway,
	// adapter startup failure, or preflight reachability timeout) before Claude
	// emitted any stream output: pause the failing provider and fail over safely.
	if (cf.Cause == CauseError || cf.Cause == CauseTimeout) && isPrelaunchError(w) {
		cf.Scope = ScopeProvider
		cf.Failover = true
	} else if cf.Cause == CauseError && cf.Phase == PhaseNotStarted && isUpstreamTransient(text, w.apiError) {
		// Upstream 5xx/overload/transport failure confirmed before any turn,
		// token, or tool ran: keep backoff scoped to this model and fail over.
		cf.Failover = true
	}
	return cf
}

// classifyOutcome maps a failure's text, legacy kind, and execution phase to a
// typed ClassifiedFailure. Used by both Dispatch and PostToolUse/SubagentStop hooks.
func classifyOutcome(text, legacyHard string, phase ExecPhase) ClassifiedFailure {
	retryAfter := parseRetryAfter(text)
	if legacyHard != "" && localTicketRefusalRE.MatchString(text) {
		return ClassifiedFailure{
			Cause: CauseBudgetExceeded, Scope: ScopeNone, Phase: phase,
			Failover: false, LegacyKind: "budget_exceeded",
		}
	}
	if (legacyHard == "quota" || legacyHard == "auth" || legacyHard == "error") && matchesBalanceError(text) {
		return ClassifiedFailure{
			Cause: CauseBalance, Scope: ScopeProvider, Phase: phase,
			RetryAfter: retryAfter, Failover: phase != PhaseStarted, LegacyKind: "quota",
		}
	}
	switch legacyHard {
	case "":
		return ClassifiedFailure{Cause: CauseNone, Phase: phase}
	case "quota":
		return ClassifiedFailure{
			Cause: CauseQuota, Scope: ScopeModel, Phase: phase,
			RetryAfter: retryAfter, Failover: phase != PhaseStarted, LegacyKind: "quota",
		}
	case "auth":
		scope := ScopeModel
		if http401RE.MatchString(text) && !http403RE.MatchString(text) {
			scope = ScopeProvider
		}
		return ClassifiedFailure{
			Cause: CauseAuth, Scope: scope, Phase: phase,
			RetryAfter: retryAfter, Failover: phase != PhaseStarted, LegacyKind: "auth",
		}
	case "timeout":
		return ClassifiedFailure{Cause: CauseTimeout, Scope: ScopeModel, Phase: phase, LegacyKind: "timeout"}
	case "empty":
		return ClassifiedFailure{Cause: CauseEmpty, Scope: ScopeModel, Phase: phase, LegacyKind: "empty"}
	case "error":
		// Effort incompatibility (e.g. model rejects medium effort): scoped to
		// (profile, model, effort) so other efforts on the same model stay usable.
		if effortUnsupportedRE.MatchString(text) && (http400ClassRE.MatchString(text) || cliErrorPrefix.MatchString(text)) {
			return ClassifiedFailure{
				Cause: CauseEffortUnsupported, Scope: ScopeModelEffort, Phase: phase,
				Failover: phase == PhaseNotStarted, LegacyKind: "error",
			}
		}
		// Model incompatibility (unserved, no upstream provider, model_not_found):
		// scoped to (profile, model) as a capability mismatch.
		if modelUnsupportedRE.MatchString(text) {
			return ClassifiedFailure{
				Cause: CauseModelUnsupported, Scope: ScopeModel, Phase: phase,
				Failover: phase == PhaseNotStarted, LegacyKind: "error",
			}
		}
		// Caller/request-level 400 (prompt too long, schema/context error):
		// switching models will not fix it and must not poison healthy models.
		if http400ClassRE.MatchString(text) && requestInvalidRE.MatchString(text) {
			return ClassifiedFailure{
				Cause: CauseRequestInvalid, Scope: ScopeNone, Phase: phase,
				Failover: false, LegacyKind: "error",
			}
		}
		// Signed-out / refused-key launcher messages without an HTTP 401 line:
		// pause the whole profile/provider and fail over when inference has not started.
		if launcherAuthRE.MatchString(text) {
			return ClassifiedFailure{
				Cause: CauseAuth, Scope: ScopeProvider, Phase: phase,
				RetryAfter: retryAfter, Failover: phase != PhaseStarted, LegacyKind: "auth",
			}
		}
		return ClassifiedFailure{Cause: CauseError, Scope: ScopeModel, Phase: phase, Failover: false, LegacyKind: "error"}
	default:
		return ClassifiedFailure{Cause: FailureCause(legacyHard), Scope: ScopeNone, Phase: phase, LegacyKind: legacyHard}
	}
}
