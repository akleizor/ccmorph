package rc

import (
	"fmt"
	"os"
	"sort"
	"strings"
)

// confStem is Python pathlib's Path(name).stem for one *.conf candidate, so
// account profile names come from the same spelling as the add-on's
// STATE_ROOT.glob("*.conf") stems.
func confStem(name string) (string, bool) {
	if !strings.HasSuffix(name, ".conf") {
		return "", false
	}
	if name == ".conf" {
		return name, true
	}
	return strings.TrimSuffix(name, ".conf"), true
}

// AccountCandidates returns the sorted names of the readable Claude account
// profiles under stateDir: every *.conf whose type is "sub". A missing state
// directory has no candidates. A missing, unreadable or damaged conf is not
// fatal (GH-845): it yields no profile and its cause is handed to report as
// one "ccmorph-rc: ..." line, matching profile_fields; no credential value
// can appear in that line. It never calls DefaultAccount's one-shot refusal.
func AccountCandidates(stateDir string, report func(string)) []string {
	entries, err := os.ReadDir(stateDir)
	if err != nil {
		return []string{}
	}
	names := []string{}
	for _, entry := range entries {
		stem, ok := confStem(entry.Name())
		if !ok {
			continue
		}
		if LookupProfile(stateDir, stem, report).Type == "sub" {
			names = append(names, stem)
		}
	}
	sort.Strings(names)
	return names
}

// DefaultAccount is the launcher's one-shot Claude account resolution: the
// single readable account profile, or a DiagnosticError (exit 1, ccmorph-rc:
// prefix) naming the next step. No candidates names the command that creates
// one (issue #276); several ask for --as and list them. Long-lived
// supervisors must not call this; they resolve through AccountResolver.
func DefaultAccount(stateDir string, report func(string)) (string, error) {
	subs := AccountCandidates(stateDir, report)
	if len(subs) == 0 {
		return "", &DiagnosticError{
			Program: ProgramLauncher,
			Message: "no Claude account profiles found — Remote Control signs the session in with one; " +
				"create it with 'ccmorph add <name>' and choose 'Claude account'",
		}
	}
	if len(subs) > 1 {
		return "", &DiagnosticError{
			Program: ProgramLauncher,
			Message: "pass --as <profile>; Claude account profiles found: " + strings.Join(subs, ", "),
		}
	}
	return subs[0], nil
}

// AccountResolver is a supervisor's nonfatal Claude account resolution with
// its once-per-episode ambiguity state (GH-807, #596). The state lives on this
// value, never in package globals, and one resolver is shared by every path
// that resolves the account (config reload and login checks), so a given
// candidate set produces one operator-facing Log line.
type AccountResolver struct {
	StateDir string
	// Report receives damaged-profile diagnostics ("ccmorph-rc: ...", stderr
	// in the supervisor). Nil discards them.
	Report func(string)
	// Log receives the once-per-episode ambiguity notice (the supervisor's
	// log() line, stdout). Nil discards it.
	Log func(string)
	// QuietLogin suppresses ambiguity notices while a host-start login probe
	// is running, without consuming the episode.
	QuietLogin bool

	ambiguous    bool
	ambiguousKey string
}

// Name returns the one Claude account profile this run resolves against, or
// "" when no single account can be named. One candidate is the account; zero
// is a silent no-op; several are no account, logged once per candidate-set
// episode (a new set is a new episode; returning to zero or one clears it).
// It never exits the process.
func (r *AccountResolver) Name() string {
	accounts := AccountCandidates(r.StateDir, r.Report)
	if len(accounts) == 1 {
		r.ambiguous = false
		r.ambiguousKey = ""
		return accounts[0]
	}
	if len(accounts) == 0 {
		r.ambiguous = false
		r.ambiguousKey = ""
		return ""
	}
	if r.QuietLogin {
		return ""
	}
	key := strings.Join(accounts, "\x00")
	if !r.ambiguous || key != r.ambiguousKey {
		if r.Log != nil {
			r.Log(fmt.Sprintf("no unique Claude account profile (%s); "+
				"account login checks, the login refresh and inference= need exactly one",
				strings.Join(accounts, ", ")))
		}
		r.ambiguous = true
		r.ambiguousKey = key
	}
	return ""
}
