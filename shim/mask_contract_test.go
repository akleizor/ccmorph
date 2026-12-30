package shim

import (
	"strings"
	"testing"
)

// TestKind26MaskingContract pins REVIEW.md kind 26 — "a value filter that
// rejects the very values it exists to catch" — at the boundary that matters:
// the outbound request. With masking on, the provider sees a placeholder, not
// the password (INTENT.md promise 5). Every incident was the same shape: a
// filter grew a guard against prose, code or metadata, and the guard then
// rejected a value an "=" or a URL userinfo named as a credential — an
// all-letter value read as a code identifier (#64), an all-letter value with
// a word after it read as a sentence (#186), a URL userinfo password behind
// a label-read username (#215).
//
// So this test walks the exact boundary in both directions: a structured
// password masks whatever its spelling, while a genuinely ambiguous labelled
// value stays in the clear — learning a prose word would also hide it in
// every later text, which is the distinction the guards exist to keep.
//
// The values below are fixture words, never real credentials. Each subtest
// builds a fresh masker: a learned value is masked everywhere in later
// turns, so one subtest's match must not teach the next case its value.
func TestKind26MaskingContract(t *testing.T) {
	const (
		letters = "lavender" + "quartz"
		dashed  = "lavender" + "-" + "quartz"
		digits  = "lavender" + "4" + "quartz"
	)
	const (
		fixAssignment = "cause: the value filter rejected the very value it exists to catch; fix: distinguish a bare assigned password from a code reference (self.password, os.environ) — do not reject all-letter values (#64)"
		fixFollowing  = "cause: the prose-tail veto refused a value because a word follows it; fix: exempt a value standing right after \"=\" from the prose-tail veto — what follows a shell or .env assignment is the next assignment or command argument, not a sentence (#186)"
		fixUserinfo   = "cause: the label and prose heuristics ran on URL userinfo, reading the scheme's username as a label; fix: keep them off URL userinfo — a username is not a label, and a name-like one such as client_id names no metadata field (#215)"
		fixGuard      = "cause: an ambiguous labelled value was learned as a secret; fix: retain the code, prose and metadata guards for ambiguous labelled text — a wrong guess is masked in every later turn, inside longer words too (#174, #213)"
	)
	for _, tc := range []struct {
		name, prefix, value, suffix, fix string
	}{
		// After "=": the value is an assignment at end of line, before the
		// next assignment, and before a command's arguments.
		{"assignment_at_end", "DB_PASSWORD=", letters, "", fixAssignment},
		{"assignment_before_assignment", "DB_PASSWORD=", letters, " DEBUG=1", fixFollowing},
		{"assignment_before_command", "PASSWORD=", letters, " npm start", fixFollowing},
		// In URL userinfo: the password masks however it is spelled, and a
		// name-like username does not unmask it. The digit control behind an
		// ordinary username isolates the username heuristic from the
		// all-letter one: it masked even on the incident tree.
		{"url_letters", "postgres://app:", letters, "@db:5432/x", fixUserinfo},
		{"url_dashes", "redis://default:", dashed, "@cache:6379", fixUserinfo},
		{"url_name_like_user", "https://client_id:", digits, "@host.example.com/x", fixUserinfo},
		{"url_digit_control", "postgres://app:", digits, "@db:5432/x", fixUserinfo},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := testMasker(t, "")
			got := maskOne(t, m, tc.prefix+tc.value+tc.suffix)
			if strings.Contains(got, tc.value) {
				t.Errorf("%s: the password went upstream in the clear. %s", tc.name, tc.fix)
				return
			}
			g := placeholderRE.FindAllStringSubmatch(got, -1)
			if len(g) != 1 {
				t.Errorf("%s: want exactly one placeholder standing for the value, found %d. %s", tc.name, len(g), tc.fix)
				return
			}
			if g[0][1] != "PASSWORD" {
				t.Errorf("%s: the value masked as kind %s, want PASSWORD. %s", tc.name, g[0][1], tc.fix)
				return
			}
			if got != tc.prefix+g[0][0]+tc.suffix {
				t.Errorf("%s: want the input with the value replaced by its PASSWORD placeholder and nothing else changed. %s", tc.name, tc.fix)
			}
		})
	}
	for _, tc := range []struct {
		name, plain string
	}{
		{"guard_code_reference", "password = self.password"},
		{"guard_prose_tail", "Password: unable to read the vault"},
		{"guard_name_label", "token_id=tok-2024-11-06-abc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := testMasker(t, "")
			if got := maskOne(t, m, tc.plain); got != tc.plain {
				t.Errorf("%s: masked a non-secret. %s", tc.name, fixGuard)
			}
		})
	}
}

// A phone or credential learned in an earlier turn cannot hide part of an ID
// in a later turn. A full UUID explicitly assigned as a credential still masks.
func TestMaskKnownValuesLeaveIDsIntact(t *testing.T) {
	phone := "138001" + "38000"
	chunk := "a04d1e9c722b"
	uuid := "b48f20af-4a30-4796-bba0-a" + phone
	hash := "8fa04d1e9c722b61" + chunk + "f17e4dd6"
	for _, tc := range []struct{ name, learn, plain string }{
		{"phone-in-uuid", "call " + phone + " today", uuid},
		{"phone-under-id-field", "call " + phone + " today", "trace_id=" + phone},
		{"credential-in-hash", "postgres://app:" + chunk + "@db/x", "sha: " + hash},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := testMasker(t, "")
			if got := maskOne(t, m, tc.learn); !placeholderRE.MatchString(got) {
				t.Fatalf("test value was not learned: %q", got)
			}
			if got := maskOne(t, m, tc.plain); got != tc.plain {
				t.Fatalf("learned value damaged %q: %q", tc.plain, got)
			}
		})
	}
	got := maskOne(t, testMasker(t, ""), "API_KEY="+uuid)
	if g := placeholderRE.FindStringSubmatch(got); len(g) != 3 || g[1] != "SECRET" || got != "API_KEY="+g[0] {
		t.Fatalf("explicit credential was not masked whole: %q", got)
	}
}
