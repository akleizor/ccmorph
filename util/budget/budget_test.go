package budget

import (
	"math"
	"strings"
	"testing"
)

// fixedLookup is an env with exactly the named keys set.
func fixedLookup(kv map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := kv[k]; return v, ok }
}

// getenvLookup adapts a map as a plain getenv: an empty value reads as unset,
// as the shim's settings view does.
func getenvLookup(kv map[string]string) func(string) string {
	return func(k string) string { return kv[k] }
}

func TestTicketBudgetParser(t *testing.T) {
	for _, tc := range []struct {
		name           string
		remaining      *string // nil: absent; pointer to "": set empty
		max            *string
		wantErrWant    string // substring of the refusal; "" with wantNil means unset
		wantNil        bool
		wantRemain     int64
		wantMaxAttempt int64
	}{
		{name: "unset pair is an ordinary launch", remaining: nil, max: nil, wantNil: true},
		{name: "explicit zero remainder is present", remaining: ptr("0"), max: ptr("1"), wantRemain: 0, wantMaxAttempt: 1},
		{name: "exact fit pair", remaining: ptr("178000"), max: ptr("317000"), wantRemain: 178000, wantMaxAttempt: 317000},
		{name: "max int64 accepted", remaining: ptr("0"), max: ptr("9223372036854775807"), wantMaxAttempt: math.MaxInt64},
		{name: "max zero refuses", remaining: ptr("10"), max: ptr("0"), wantErrWant: MaxAttemptBudgetEnv},
		{name: "only the remainder set", remaining: ptr("10"), max: nil, wantErrWant: MaxAttemptBudgetEnv},
		{name: "only the maximum set", remaining: nil, max: ptr("10"), wantErrWant: RemainingBudgetEnv},
		{name: "empty remainder refuses", remaining: ptr(""), max: ptr("10"), wantErrWant: RemainingBudgetEnv},
		{name: "overflow refuses", remaining: ptr("9223372036854775808"), max: ptr("1"), wantErrWant: RemainingBudgetEnv},
		{name: "negative refuses", remaining: ptr("-1"), max: ptr("1"), wantErrWant: RemainingBudgetEnv},
		{name: "sign refuses", remaining: ptr("+1"), max: ptr("1"), wantErrWant: RemainingBudgetEnv},
		{name: "decimal point refuses", remaining: ptr("1.5"), max: ptr("1"), wantErrWant: RemainingBudgetEnv},
		{name: "exponent refuses", remaining: ptr("1e3"), max: ptr("1"), wantErrWant: RemainingBudgetEnv},
		{name: "whitespace refuses", remaining: ptr(" 7"), max: ptr("1"), wantErrWant: RemainingBudgetEnv},
		{name: "inner whitespace refuses", remaining: ptr("7 0"), max: ptr("1"), wantErrWant: RemainingBudgetEnv},
		{name: "leading zeroes refuse", remaining: ptr("007"), max: ptr("1"), wantErrWant: RemainingBudgetEnv},
		{name: "padded maximum refuses", remaining: ptr("7"), max: ptr("007"), wantErrWant: MaxAttemptBudgetEnv},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kv := map[string]string{}
			if tc.remaining != nil {
				kv[RemainingBudgetEnv] = *tc.remaining
			}
			if tc.max != nil {
				kv[MaxAttemptBudgetEnv] = *tc.max
			}
			b, err := ParseTicketBudget(fixedLookup(kv))
			if tc.wantNil {
				if err != nil || b != nil {
					t.Fatalf("unset pair: b=%v err=%v", b, err)
				}
				return
			}
			if tc.wantErrWant == "" {
				if err != nil || b == nil || b.Remaining != tc.wantRemain || b.MaxAttempt != tc.wantMaxAttempt {
					t.Fatalf("accepted pair wrong: b=%v err=%v", b, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected refusal, got %+v", b)
			}
			if !strings.Contains(err.Error(), tc.wantErrWant) {
				t.Fatalf("refusal %q does not name %q", err, tc.wantErrWant)
			}
			if b != nil {
				t.Fatal("a refusal never carries a budget")
			}
		})
	}
	t.Run("valid pair returns both values", func(t *testing.T) {
		b, err := ParseTicketBudget(fixedLookup(map[string]string{
			RemainingBudgetEnv: "178000", MaxAttemptBudgetEnv: "317000"}))
		if err != nil || b == nil || b.Remaining != 178000 || b.MaxAttempt != 317000 {
			t.Fatalf("b=%v err=%v", b, err)
		}
	})
	t.Run("the getenv adapter reads an empty value as unset", func(t *testing.T) {
		b, err := ParseTicketBudgetFromGetenv(getenvLookup(map[string]string{
			RemainingBudgetEnv: "", MaxAttemptBudgetEnv: ""}))
		if err != nil || b != nil {
			t.Fatalf("b=%v err=%v", b, err)
		}
	})
	t.Run("a refusal never echoes the value as a number", func(t *testing.T) {
		// The message must name the knob and the rejected spelling, so a
		// caller can fix the line that produced it (INTENT 8).
		_, err := ParseTicketBudget(fixedLookup(map[string]string{RemainingBudgetEnv: "1.5", MaxAttemptBudgetEnv: "1"}))
		if err == nil || !strings.Contains(err.Error(), `"1.5"`) {
			t.Fatalf("refusal must show the rejected spelling: %v", err)
		}
	})
}

func ptr(s string) *string { return &s }

func TestMeteredBudget(t *testing.T) {
	for _, tc := range []struct {
		raw     string
		reserve string
		want    int64
		hold    int64
	}{{"0", "", 0, 250000}, {"9223372036854775807", "1", math.MaxInt64, 1}} {
		env := map[string]string{MeteredBudgetEnv: tc.raw}
		if tc.reserve != "" {
			env[MeteredReserveEnv] = tc.reserve
		}
		b, err := ParseTicketBudget(fixedLookup(env))
		if err != nil || !b.Metered() || b.Remaining != tc.want || b.Reserve != tc.hold || b.MaxAttempt != 0 {
			t.Fatalf("%+v %v", b, err)
		}
		if left := WithoutTicketBudget(append(b.AdapterEnv(), "X=1")); len(left) != 1 || left[0] != "X=1" {
			t.Fatal(left)
		}
	}
	for _, key := range []string{MeteredBudgetEnv, MeteredReserveEnv} {
		for _, bad := range []string{"", "-1", "+1", "1.0", "0e3", "01", " 9", "1 ", "9223372036854775808"} {
			env := map[string]string{MeteredBudgetEnv: "1"}
			env[key] = bad
			if b, err := ParseTicketBudget(fixedLookup(env)); b != nil || err == nil || !strings.Contains(err.Error(), key) {
				t.Errorf("accepted %s=%q: %v", key, bad, err)
			}
		}
		for _, other := range []string{MaxAttemptBudgetEnv, RemainingBudgetEnv} {
			_, err := ParseTicketBudget(fixedLookup(map[string]string{key: "1", other: "1"}))
			if err == nil || !strings.Contains(err.Error(), key) || !strings.Contains(err.Error(), other) {
				t.Errorf("mixed: %v", err)
			}
		}
	}
	for _, env := range []map[string]string{{MeteredReserveEnv: "1"}, {MeteredBudgetEnv: "1", MeteredReserveEnv: "0"}} {
		if _, err := ParseTicketBudget(fixedLookup(env)); err == nil {
			t.Errorf("accepted %v", env)
		}
	}
}
