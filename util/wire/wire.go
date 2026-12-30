// Package wire owns the small cross-tier wire rules, tag validators, and
// protocol marker constants shared by shim, quota, adapter, agentproxy, cli,
// and util (ADR 0001). It imports only the standard library.
package wire

import (
	"fmt"
	"math"
	"math/big"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// AnthropicBaseURL is the default first-party Anthropic API endpoint.
const AnthropicBaseURL = "https://api.anthropic.com"

// AnthropicVersion is the Anthropic API version sent by ccmorph.
const AnthropicVersion = "2023-06-01"

// AnthropicVersionHeader is the complete version header for listing probes.
const AnthropicVersionHeader = "anthropic-version: " + AnthropicVersion

// OAuthBeta is the Anthropic beta flag for OAuth requests.
const OAuthBeta = "oauth-2025-04-20"

var envNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// IsEnvName reports whether s can name an environment variable.
func IsEnvName(s string) bool { return envNameRe.MatchString(s) }

// Known foreign reasoning markers: a signature that names its producer (an
// adapter's fixed placeholder, a legacy translator's carrier for another backend's
// thought state) and that no endpoint but that producer can verify.
const (
	AgyThoughtSignature     = "agy-thought"
	CliproxyReasoningPrefix = "cliproxy-reasoning-details:"
)

// JSWS is the ECMAScript WhiteSpace + LineTerminator set, one rune each.
const JSWS = "\t\v\f \u00a0\ufeff\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000\n\r"

// TrimJS trims ECMAScript WhiteSpace and LineTerminator runes from s.
func TrimJS(s string) string { return strings.Trim(s, JSWS) }

// EngineBool is the engine's env boolean: "1", "true", "yes" or "on" after an
// ECMAScript trim and lowercasing. Anything else (off, no, 0, 2) is false.
func EngineBool(raw string) bool {
	switch strings.ToLower(TrimJS(raw)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// ResponseKey is the identity a response's rows are counted under: its id,
// its stamp as written and, when it has one, its turn — so a response the
// store holds under two names (a flat copy and its day folder's, left by a
// move that stopped halfway) counts once, while a recycled id's other turn
// at the same stamp is still its own response (#298). The writer (the shim's
// usage rows) and the readers (quota's spend walk, the report's own count)
// build it here, the one spelling, so the two sides never drift (#514's
// handoff named the doubling; #539 lands it). A row with no id has no
// identity — the caller counts it always — and a row with no turn does not
// carry an empty one.
func ResponseKey(id, stamp, turn string) string {
	key := id + "\x00" + stamp
	if turn != "" {
		key += "\x00" + turn
	}
	return key
}

var (
	taskTagRE    = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
	attemptTagRE = regexp.MustCompile(`^[0-9]{1,3}$`)
)

// ValidTaskTag reports whether s may name a task. The launcher writes this tag
// into x-ccmorph-task and the gateway shim records it, so the two ask one rule
// (#638): a tag either side accepts is one the other accepts too.
func ValidTaskTag(s string) bool { return taskTagRE.MatchString(s) }

// ValidAttemptTag reports whether s has the shape of an attempt number. The
// shim still requires the number to fall in 1..999; the shape is the one rule
// the launcher and the shim share (#638).
func ValidAttemptTag(s string) bool { return attemptTagRE.MatchString(s) }

// maxEnvSeconds is the largest count of seconds a time.Duration holds: one
// more multiplies past MaxInt64 ns and wraps negative, which would arm a
// deadline already past. An out-of-range count is refused before the
// multiplication, like any other unusable value.
const maxEnvSeconds = math.MaxInt64 / int64(time.Second)

// EnvDuration reads an environment timeout in seconds, keeping def on invalid input.
func EnvDuration(name string, def float64) time.Duration {
	if d, err := EnvSeconds(os.Getenv, name, def); err == nil {
		return d
	}
	return time.Duration(def * float64(time.Second))
}

// EnvSeconds reads a number of seconds from getenv(name) and returns it as a
// duration. The value may be whole or fractional ("0.5", "1e3"); an unset or
// empty variable yields def seconds. Anything else is refused with an error
// naming the variable: a non-number; a value under one nanosecond (0 reads as
// an already elapsed deadline to some callers and as "no timeout" to others,
// never as what the operator meant, and a smaller fraction truncates to that
// same 0); or a count above maxEnvSeconds, whose nanoseconds do not fit and
// wrap negative. ParseFloat screens only the syntax (and so refuses an exponent
// float64 cannot hold at all, like "1e400"); the bound is never compared in
// float64, which near 9223372036 cannot tell 9223372036.0000001 from
// 9223372036: the bound and the nanoseconds come from the exact decimal, before
// any conversion to time.Duration (#770).
func EnvSeconds(getenv func(string) string, name string, def float64) (time.Duration, error) {
	raw := getenv(name)
	if raw == "" {
		return time.Duration(def * float64(time.Second)), nil
	}
	bad := fmt.Errorf("%s must be a number of seconds from 0.000000001 to %d, got %q", name, maxEnvSeconds, raw)
	s := strings.TrimSpace(raw)
	// !(secs > 0) refuses NaN as well as zero and negatives; the parsed value
	// decides nothing else.
	if secs, err := strconv.ParseFloat(s, 64); err != nil || !(secs > 0) {
		return 0, bad
	}
	exact, ok := new(big.Rat).SetString(s)
	if !ok || exact.Cmp(new(big.Rat).SetInt64(maxEnvSeconds)) > 0 {
		return 0, bad
	}
	ns := new(big.Int).Mul(exact.Num(), big.NewInt(int64(time.Second)))
	ns.Quo(ns, exact.Denom())
	if ns.Sign() <= 0 {
		return 0, bad
	}
	return time.Duration(ns.Int64()), nil
}

// AdapterReadyLimit returns the adapter readiness wait bound, honouring
// CCMORPH_ADAPTER_START_TIMEOUT (default 600s, #766/#770).
func AdapterReadyLimit() time.Duration {
	if limit, err := EnvSeconds(os.Getenv, "CCMORPH_ADAPTER_START_TIMEOUT", 600); err == nil {
		return limit
	}
	return 600 * time.Second
}

// FormatG is Python's format(v, "g").
func FormatG(v float64) string { return strconv.FormatFloat(v, 'g', 6, 64) }

// EnvGet returns the last value for key in a KEY=VALUE env slice.
func EnvGet(env []string, key string) (string, bool) {
	prefix := key + "="
	for i := len(env) - 1; i >= 0; i-- {
		if strings.HasPrefix(env[i], prefix) {
			return env[i][len(prefix):], true
		}
	}
	return "", false
}

// EnvDrop returns a cloned env slice with every entry for key removed.
func EnvDrop(env []string, key string) []string {
	prefix := key + "="
	return slices.DeleteFunc(slices.Clone(env), func(e string) bool {
		return strings.HasPrefix(e, prefix)
	})
}

// WithEnvVar returns a new env slice with key set to val (replacing prior entries).
func WithEnvVar(env []string, key, val string) []string {
	return append(EnvDrop(env, key), key+"="+val)
}
