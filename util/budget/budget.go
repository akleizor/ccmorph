// Package budget owns the grammar of a monthly_budget_usd amount: the one
// spelling a profile conf stores and every reader parses. The writer of the
// key (the config store's set) and its reader (the profile conf check) both
// compare it, so per ADR 0001 the rule has its one definition here, in a leaf
// both can import — a number is never decided twice (GH-1378: the store
// validated with strconv.ParseFloat, which takes 1e3, +5 and hex floats the
// reader refuses, so a set could succeed and leave a conf no read loads).
package budget

import (
	"math"
	"regexp"
	"strconv"
	"strings"
)

// decimal is the grammar's shape: a plain decimal number with an optional
// fraction — no sign, no exponent, no hex float.
var decimal = regexp.MustCompile(`^([0-9]+\.?[0-9]*|\.[0-9]+)$`)

// ValidAmount reports whether v is a monthly_budget_usd amount: the shape
// above, holding at least one nonzero digit. A zero cap is no cap the store
// could write (it clears the key), so a value with only zero digits is not an
// amount either.
func ValidAmount(v string) bool {
	return decimal.MatchString(v) && strings.ContainsAny(v, "123456789")
}

// ParseAmount parses v as the number the budget gate enforces: a finite
// float64 greater than zero. It is the numeric side every reader of the key
// parses with, so the gate's own read and the store's write agree on what a
// cap is.
//
// The grammar alone is not enough for a value the store may write: it also
// spells fractions whose only nonzero digit lies past float64's range (they
// round to zero) and integers past its maximum (they round to +Inf), and the
// gate reads either as no cap. A writer therefore asks ValidAmount (the
// conf's spelling) and ParseAmount (the gate's number); a reader asks only
// ValidAmount, so a conf already holding such a spelling still loads.
func ParseAmount(v string) (float64, bool) {
	n, err := strconv.ParseFloat(v, 64)
	if err != nil || math.IsNaN(n) || math.IsInf(n, 0) || n <= 0 {
		return 0, false
	}
	return n, true
}
