package budget

import (
	"strings"
	"testing"
)

// The reader's grammar is one rule; the writer needs the gate's number too.
// A fraction whose only nonzero digit lies past float64's range, or an
// integer past float64's maximum, is a spelling the conf reader accepts but
// the budget gate reads as no cap (0 or +Inf). ParseAmount is that numeric
// side, so a store write can never install a value the gate does not enforce.
func TestParseAmountRefusesWhatTheGateCannotEnforce(t *testing.T) {
	underflow := "0." + strings.Repeat("0", 400) + "1"
	overflow := "1" + strings.Repeat("0", 400)
	denormal := "0." + strings.Repeat("0", 320) + "1"
	for _, tc := range []struct {
		name string
		in   string
		want float64
		ok   bool
	}{
		{"whole", "5", 5, true},
		{"fraction below one", ".5", 0.5, true},
		{"leading zeros", "007", 7, true},
		{"cents", "0.07", 0.07, true},
		{"smallest denormal is still a cap", denormal, 1e-321, true},
		{"zero", "0", 0, false},
		{"zero fraction", "0.0", 0, false},
		{"all-zero digits", "000", 0, false},
		{"empty", "", 0, false},
		{"negative", "-5", 0, false},
		{"words", "abc", 0, false},
		{"NaN", "NaN", 0, false},
		{"underflows to zero", underflow, 0, false},
		{"overflows to +Inf", overflow, 0, false},
		// ParseAmount is the number's grammar, not the conf spelling's:
		// ValidAmount is the other half, and the store asks both.
		{"exponent", "1e3", 1000, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := ParseAmount(tc.in)
			if ok != tc.ok || (ok && got != tc.want) {
				t.Fatalf("ParseAmount(%q) = %v, %t; want %v, %t", tc.in, got, ok, tc.want, tc.ok)
			}
		})
	}
}

// ValidAmount is the reader's grammar and stays it: a decimal spelling with a
// nonzero digit. The underflow spelling is grammar-valid, which is why the
// reader may not use ParseAmount — a conf already holding it must still load.
func TestValidAmount(t *testing.T) {
	underflow := "0." + strings.Repeat("0", 400) + "1"
	for _, tc := range []struct {
		in   string
		want bool
	}{
		{"5", true},
		{"500", true},
		{".5", true},
		{"007", true},
		{"0.07", true},
		{underflow, true},
		{"0", false},
		{"0.0", false},
		{"000", false},
		{"", false},
		{".", false},
		{"-5", false},
		{"+5", false},
		{"1e3", false},
		{"0x1p-2", false},
		{"abc", false},
		{"NaN", false},
	} {
		if got := ValidAmount(tc.in); got != tc.want {
			t.Fatalf("ValidAmount(%q) = %t; want %t", tc.in, got, tc.want)
		}
	}
}
