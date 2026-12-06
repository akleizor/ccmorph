package cli

import (
	"strings"
	"testing"
)

// #1219: the walk could not find profile on the default page though hop was
// there, never learned doctor belongs to the first three commands a reader
// tries, and did not see router at all; help profile taught only the shell
// form the README never leads with; and the first contact with relay,
// receipts, private and class/pace happened at words nothing on the page
// explained. The everyday index names all three commands, the session-only
// pair carry the same qualification, and every jargon word is explained on
// the page that first prints it, beside a copyable example.

func TestHelpEverydayPageNamesProfileDoctorAndRouter(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	for _, topic := range []string{"", "all"} {
		page := helpPage(t, topic, 0)
		for _, verb := range []string{"profile", "router"} {
			if !overviewHasRow(page, usageLine(verb)) {
				t.Errorf("help %q lost the %s row:\n%s", topic, verb, page)
			}
		}
		if n := strings.Count(page, "\n  "+usageLine("profile")); n != 1 {
			t.Errorf("help %q carries the profile row %d times, want once:\n%s", topic, n, page)
		}
		if n := strings.Count(page, "\n  "+usageLine("router")); n != 1 {
			t.Errorf("help %q carries the router row %d times, want once:\n%s", topic, n, page)
		}
	}
	// doctor sits in the quick-start rows the reader meets first: the README's
	// Quick start begins with it, so the bare page names it before the
	// Profiles group, not only under Troubleshooting.
	short := helpPage(t, "", 0)
	di, pi := strings.Index(short, usageLine("doctor")), strings.Index(short, "Profiles:")
	if di < 0 || pi < 0 || di > pi {
		t.Errorf("bare help must name doctor in the quick-start command list:\n%s", short)
	}
	// profile is qualified session-only the way hop is on both pages.
	for _, topic := range []string{"", "all"} {
		page := helpPage(t, topic, 80)
		for _, verb := range []string{"hop", "profile"} {
			row := overviewRowText(t, page, usageLine(verb), 80)
			if !strings.Contains(row, "inside Claude") {
				t.Errorf("help %q row for %s lacks the session-only qualification the other carries:\n%s", topic, verb, row)
			}
		}
	}
}

func TestHelpProfileLeadsWithTheSlashForm(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	page := helpPage(t, "profile", 0)
	slash := strings.Index(page, "/ccmorph:profile")
	shell := strings.Index(page, "! ccmorph profile")
	if slash < 0 || shell < 0 || slash > shell {
		t.Errorf("help profile must lead with /ccmorph:profile and still show ! ccmorph profile:\n%s", page)
	}
	if !strings.Contains(page, "Examples:") {
		t.Errorf("help profile must carry a copyable example:\n%s", page)
	}
}

func TestHelpPagesExplainTheirJargonAndCarryExamples(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	pages := map[string][]string{
		"hop":    {"relay is the ccmorph launcher", "Examples:"},
		"quota":  {"Receipts are the per-turn usage records", "Examples:"},
		"list":   {"private=1", "not a sign-in kind", "Examples:"},
		"router": {"standing", "account type", "allowance", "Examples:"},
		"price":  {"browser or device sign-in", "Examples:"},
	}
	for topic, wants := range pages {
		page := helpPage(t, topic, 0)
		for _, want := range wants {
			if !strings.Contains(page, want) {
				t.Errorf("help %s must contain %q:\n%s", topic, want, page)
			}
		}
	}
	// The price page and the price verb must both name the real invocation,
	// never a word in backticks that fakes a command.
	if page := helpPage(t, "price", 0); strings.Contains(page, "`provider`") {
		t.Errorf("help price still names a fake `provider` command:\n%s", page)
	}
}

// A narrow terminal may wrap the pages, but no page may lose a form or an
// example line: the words survive at any width the grid accepts.
func TestHelpNarrowPagesKeepTheirForms(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	for topic, want := range map[string]string{
		"profile": "/ccmorph:profile",
		"hop":     "/ccmorph:hop",
		"router":  "ccmorph router status",
	} {
		page := helpPage(t, topic, 40)
		if !strings.Contains(page, want) {
			t.Errorf("help %s at 40 columns lost %q:\n%s", topic, want, page)
		}
		for _, line := range strings.Split(page, "\n") {
			if len(line) > 40 && strings.Contains(line, " ") && !strings.HasPrefix(line, "Usage:") {
				t.Errorf("help %s at 40 columns printed a %d-column line: %q", topic, len(line), line)
			}
		}
	}
}
