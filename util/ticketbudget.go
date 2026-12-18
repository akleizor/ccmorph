package util

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// The caller's ticket-budget knobs (issue #1285). A guarded launch is one the
// caller opted into by supplying BOTH of these: the remaining allowance for the
// ticket, and a hard upper bound on what any single permitted upstream attempt
// can incur on this launch. The cap and the lifetime-spend arithmetic stay with
// the caller; a guarded launch only ever gets the remaining allowance, never a
// new cap.
//
// The maximum is the caller's conservative, externally guaranteed total bill for
// any attempt permitted on this launch — prompt, cache, output, and any
// server-side tools or fees included. It is never an estimate from a price
// table and never the last receipt's cost: a stream can be billed before the
// client sees usage, and cancelling it does not undo a charge. Where no hard
// bound is guaranteed, the honest answer is to refuse the opt-in, not to guess.
const (
	RemainingBudgetEnv  = "CCMORPH_REMAINING_BUDGET_MICRO_USD"
	MaxAttemptBudgetEnv = "CCMORPH_MAX_ATTEMPT_MICRO_USD"
)

// TicketBudget is a validated pair from the caller: micro-USD still available
// on the ticket, and the guaranteed worst-case charge of one attempt.
type TicketBudget struct {
	Remaining  int64
	MaxAttempt int64
}

// ParseTicketBudget reads the public pair through lookup (os.LookupEnv at every
// real call site). Absent means unset: with neither knob set the answer is
// (nil, nil) and the launch is ordinary. Exactly one set, or a value that is
// not an exact nonnegative decimal integer inside the signed-64 range, is a
// refusal that names the knob — a sign, a decimal point, an exponent,
// whitespace, an empty value, leading zeroes and overflow all read as
// refusals, never as a number. An explicit "0" remainder is present and
// distinct from unset: it guards a launch that may spend nothing. The maximum
// must be strictly positive: a zero attempt bound admits no attempt at all,
// which is a launch the caller should not start.
//
// The pair is read from the caller's environment only — never from a profile
// conf, settings, session history or a request header: a profile that could
// set its own allowance could refill it.
func ParseTicketBudget(lookup func(string) (string, bool)) (*TicketBudget, error) {
	rawRemaining, hasRemaining := lookup(RemainingBudgetEnv)
	rawMax, hasMax := lookup(MaxAttemptBudgetEnv)
	switch {
	case !hasRemaining && !hasMax:
		return nil, nil
	case !hasRemaining:
		return nil, fmt.Errorf("%s is set but %s is not: a guarded launch must supply both (the ticket's remaining micro-USD and the guaranteed maximum micro-USD charge of one attempt), or neither",
			MaxAttemptBudgetEnv, RemainingBudgetEnv)
	case !hasMax:
		return nil, fmt.Errorf("%s is set but %s is not: a guarded launch must supply both (the ticket's remaining micro-USD and the guaranteed maximum micro-USD charge of one attempt), or neither",
			RemainingBudgetEnv, MaxAttemptBudgetEnv)
	}
	remaining, err := parseMicroUSD(RemainingBudgetEnv, rawRemaining)
	if err != nil {
		return nil, err
	}
	maxAttempt, err := parseMicroUSD(MaxAttemptBudgetEnv, rawMax)
	if err != nil {
		return nil, err
	}
	if maxAttempt <= 0 {
		return nil, fmt.Errorf("%s must be greater than zero: a launch whose guaranteed per-attempt charge is zero admits no attempt at all", MaxAttemptBudgetEnv)
	}
	return &TicketBudget{Remaining: remaining, MaxAttempt: maxAttempt}, nil
}

// ParseTicketBudgetFromGetenv adapts a plain getenv reader (the shim's
// settings view, where an empty value already reads as unset). Every launch
// and adapter call site uses ParseTicketBudget with os.LookupEnv, so a
// caller-set empty value refuses there; this form exists for the shim, whose
// env map clears a knob by holding it empty (the translated route meters at
// the adapter's paid-side boundary, so the shim must not meter again).
func ParseTicketBudgetFromGetenv(getenv func(string) string) (*TicketBudget, error) {
	return ParseTicketBudget(func(k string) (string, bool) {
		v := getenv(k)
		return v, v != ""
	})
}

// parseMicroUSD accepts exactly the canonical decimal spelling of a
// nonnegative int64: digits only, no sign, no whitespace, no decimal point, no
// exponent, and no leading zero but the single digit "0" (a padded spelling is
// ambiguous, and a guard's arithmetic reads one value, not two). Overflow is
// refused by ParseInt's own range error rather than saturating: a wrapped
// negative allowance would admit every attempt.
func parseMicroUSD(name, raw string) (int64, error) {
	bad := func() error {
		return fmt.Errorf("%s must be a nonnegative decimal integer in the range 0..%d (no sign, spaces, decimal point, exponent or leading zeroes), got %q",
			name, int64(math.MaxInt64), raw)
	}
	if raw == "" {
		return 0, bad()
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return 0, bad()
		}
	}
	if len(raw) > 1 && raw[0] == '0' {
		return 0, bad()
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, bad()
	}
	return n, nil
}

// IsTicketBudgetEnv reports whether an environ entry holds a budget control.
func IsTicketBudgetEnv(entry string) bool {
	k, _, _ := strings.Cut(entry, "=")
	return k == RemainingBudgetEnv || k == MaxAttemptBudgetEnv
}

// WithoutTicketBudget copies an environment without the caller's controls.
func WithoutTicketBudget(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if !IsTicketBudgetEnv(kv) {
			out = append(out, kv)
		}
	}
	return out
}
