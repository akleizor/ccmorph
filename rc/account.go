package rc

import (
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
