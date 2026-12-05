package util

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/profile"
)

var httpURL = regexp.MustCompile(`^https?://[^?#]*$`)

// DoctorRow is one line of doctor's route report: a status (OK, FAIL, WARN,
// INFO, SKIP) and its message; an empty Kind is a bare line. Fix is the command
// or step that repairs a FAIL row, and doctor's verdict names the first one (#282).
type DoctorRow struct{ Kind, Msg, Fix string }

// NativeBase lists the endpoints that need no adapter: launch treats these as
// Anthropic's own, where only the key is in question.
func NativeBase(base string) bool {
	return base == "" || base == "https://api.anthropic.com" || base == "https://api.anthropic.com/"
}

// TranslatorNeed is doctor's verdict on whether a launch of this profile would
// start the translator: Needed is meaningful only when Known is true, which says
// the adapter cache or the endpoint's own model listing decides it. The caller
// computes it from what a launch itself reads without inference, so doctor
// reports what launch would actually do, never a guess.
type TranslatorNeed struct {
	Known     bool // the cache or the listing's declarations decide the need
	Needed    bool // at least one usable model needs the translator
	Installed bool // cliproxyapi can be found and run
}

// DoctorRoute is doctor's read-only endpoint checks for a profile of the given
// type, base_url and credential; home is the profile home, where a sub
// profile's sign-in is read when Claude Code keeps it there. failed is true
// when a row is FAIL, and keyRejected is true when the endpoint itself refused
// the credential — the caller uses it to drop Claude Code's locally stored
// answer, which would otherwise call a rejected key fine (GH-272). model and
// modelMap are the profile's saved default and map, so a reachable listing can
// adjudicate the default (#267). The adapter rows live in DoctorAdapter, which
// the caller starts once these rows have printed: the endpoint metadata is what
// the adapter verdict asks about, and keeping the two apart lets each row
// appear as its own check answers instead of at the end of every wait.
// progress, when given, is told the name of each network check just before it
// starts, with the wait that check can cost: these requests hold the report,
// and a diagnostic that waits in silence reads as one more hang. Nothing is
// started and nothing is written. listed is the listing body when the gateway
// answered with one, "" otherwise.
func DoctorRoute(name, typ, base, model, modelMap, key, home string, progress ...func(string)) (rows []DoctorRow, failed, keyRejected bool, listed string) {
	row := func(kind, msg string, fix ...string) {
		if kind == "FAIL" {
			failed = true
		}
		r := DoctorRow{Kind: kind, Msg: msg}
		if len(fix) > 0 {
			r.Fix = fix[0]
		}
		rows = append(rows, r)
	}
	var say func(string)
	if len(progress) > 0 {
		say = progress[0]
	}
	if say == nil {
		say = func(string) {}
	}

	if NativeBase(base) {
		// Launch sends no request here, so this is the only place a key on
		// Anthropic's own endpoint can be checked before a session fails.
		switch {
		case typ == "provider":
			row("INFO", "endpoint: provider bridge, started by ccmorph run")
		case typ == "apikey" && key != "":
			say("asking Anthropic to check the API key (this request can take about 5 seconds)…")
			_, code := ProbeListing("https://api.anthropic.com", key, "anthropic-version: 2023-06-01")
			switch ProbeVerdict(code) {
			case ProbeAccepted:
				row("OK", "endpoint: Anthropic accepted the API key (HTTP "+code+")")
			case ProbeRejected:
				row("FAIL", "credentials: Anthropic rejected the API key (HTTP "+code+"); replace it: ccmorph config "+name,
					"replace the API key: ccmorph config "+name)
				keyRejected = true
			case ProbeSilent:
				row("WARN", "endpoint: Anthropic did not answer, so the key was not checked (check your network)")
			default:
				row("WARN", "endpoint: Anthropic answered HTTP "+code+", so the key was not checked")
			}
		case typ == "apikey":
			row("SKIP", "endpoint: Anthropic; key not checked (no API key stored)")
		case typ == "token" && key != "":
			// A token is spent as a Bearer on Anthropic's own endpoint, and
			// launch sends no request first: this is the only place a token can
			// be checked before a session fails.
			say("asking Anthropic to check the token (this request can take about 5 seconds)…")
			code := ProbeToken(key)
			switch ProbeVerdict(code) {
			case ProbeAccepted:
				row("OK", "credentials: Anthropic accepted the token (HTTP "+code+")")
			case ProbeRejected:
				row("FAIL", "credentials: Anthropic rejected the token (HTTP "+code+"); replace it: ccmorph config "+name,
					"replace the token: ccmorph config "+name)
				keyRejected = true
			case ProbeSilent:
				row("WARN", "endpoint: Anthropic did not answer, so the token was not checked (check your network)")
			default:
				row("WARN", "endpoint: Anthropic answered HTTP "+code+", so the token was not checked")
			}
		case typ == "sub":
			// The sign-in is a sub profile's whole credential, and launch sends
			// no request first: this is the only place it can be asked about.
			// Read and probe Claude Code's stored sign-in without changing it.
			// A rejection is a warning, not a failure: a sign-in is refreshable
			// by design, and the next session refreshes it if it can.
			say("reading the stored sign-in…")
			token, refresh, known := storedSignin(home)
			switch {
			case known && token == "" && refresh == "":
				row("FAIL", "credentials: signed out of Claude; sign in again: ccmorph login "+name,
					"sign in again: ccmorph login "+name)
			case token == "":
				row("WARN", "credentials: the sign-in was not checked (no stored sign-in could be read; the next session refreshes it if it can)")
			default:
				say("asking Anthropic to check the stored sign-in (this request can take about 5 seconds)…")
				code := ProbeToken(token)
				switch ProbeVerdict(code) {
				case ProbeAccepted:
					row("OK", "credentials: Anthropic accepted the stored sign-in (HTTP "+code+")")
				case ProbeRejected:
					row("WARN", "credentials: Anthropic rejected the stored sign-in (HTTP "+code+"); the next session refreshes it if it can, else sign in again: ccmorph login "+name)
				case ProbeSilent:
					row("WARN", "endpoint: Anthropic did not answer, so the sign-in was not checked (check your network)")
				default:
					row("WARN", "endpoint: Anthropic answered HTTP "+code+", so the sign-in was not checked")
				}
			}
		default:
			row("SKIP", "endpoint: Anthropic; no credential to check")
		}
		// Launch starts no adapter on a native endpoint, so there is no
		// adapter row to print.
		return rows, failed, keyRejected, ""
	}

	listing := ""
	valid := httpURL.MatchString(base)
	if !valid {
		row("FAIL", "config: endpoint must be an http(s) URL without query or fragment", "set an http(s) endpoint: ccmorph config "+name)
	}
	row("INFO", "endpoint: "+profile.RedactURL(base))
	switch {
	case !valid:
		row("SKIP", "gateway: invalid endpoint (no request sent)")
	case key == "":
		row("SKIP", "gateway: no API credential for metadata request")
	default:
		say("asking the gateway for its model list (this request can take about 5 seconds)…")
		body, code, why := ProbeListingWhy(base, key)
		switch ProbeVerdict(code) {
		case ProbeAccepted:
			payload, perr := ordjson.Parse([]byte(body))
			n, ok := 0, false
			if perr == nil {
				n, ok = modelsCountDoc(payload)
			}
			if ok {
				listing = body
				// The listing is all doctor asked: say so, so an OK here never
				// reads as a passed message test (#375).
				row("OK", fmt.Sprintf("gateway: reachable (HTTP %s); models: %d; no message was sent (the model list only)", code, n))
				// A listing that answers and names models adjudicates the saved
				// default: ready would promise a launch that fails at its first
				// message (#267).
				if typ == "apikey" {
					if msg, refuse := servedRefusalDoc(payload, model, modelMap, "this gateway"); refuse {
						// With nothing served there is no model to choose: the fix is on the
						// gateway, or in the endpoint (#282).
						fix := "choose a served model: ccmorph set " + name + " model <model-id>"
						if strings.HasSuffix(msg, "; served: (none)") {
							fix = "make a chat model available on this gateway, or change the endpoint: ccmorph config " + name
						}
						row("FAIL", "model: "+msg, fix)
					}
				}
			} else {
				row("FAIL", fmt.Sprintf("gateway: malformed model listing (HTTP %s)", code),
					"check the endpoint (it must list models at /v1/models): ccmorph config "+name)
			}
		case ProbeRejected:
			row("FAIL", "gateway: rejected the API key (HTTP "+code+"); replace it: ccmorph config "+name,
				"replace the API key: ccmorph config "+name)
			keyRejected = true
		case ProbeSilent:
			// The cause in plain words with its host and port; only a gateway
			// that never answered is told to join a private network (#260).
			if why == "" {
				why = "did not answer; check the endpoint: ccmorph config " + name
			}
			// The verdict names the edit, not the launch that just failed on
			// this endpoint: run sends the person here (#841).
			row("WARN", "gateway: "+why, "if the endpoint is wrong, change it: ccmorph config "+name)
		default:
			if code == "404" {
				// The gateway answered, so it is not unreachable: it offers no model
				// list (#357). A saved model still launches — classification probes
				// it directly — and cannot be checked against a listing; without
				// one, no launch can pick a model, so the report names the step.
				if strings.TrimSpace(model) != "" {
					row("OK", "gateway: reachable (HTTP 404), but offers no model list; the saved model cannot be checked against one")
				} else {
					row("FAIL", "gateway: reachable (HTTP 404), but offers no model list and no model is set",
						"set a model: ccmorph set "+name+" model <model-id>")
				}
			} else {
				row("FAIL", fmt.Sprintf("gateway: unreachable or rejected (HTTP %s)", code),
					"check the endpoint, or change it: ccmorph config "+name)
			}
		}
	}

	return rows, failed, keyRejected, listing
}

// DoctorAdapter is the adapter half of doctor's route report: one line answers
// the reader's question — does this profile need a translator now, and can
// launch find one — or is left out when only a billed check could answer.
// Pids, listeners and a failed ps are internal detail: --verbose only. Each
// row goes to emit as soon as the check that decides it has answered, so a
// reader of a slow machine sees the verdict line while a listener read is
// still running, not every adapter row at once at the end. listing is the
// listing the endpoint check already read ("" when none), and need answers the
// translator question for it. progress, when given, is told the name of each
// process-table and listener read just before it starts, with the wait that
// read is bounded at.
func DoctorAdapter(name, model, listing string, need func(listing string) TranslatorNeed, verbose bool,
	progress func(string), emit func(DoctorRow)) {
	if emit == nil {
		return
	}
	say := func(string) {}
	if progress != nil {
		say = progress
	}
	// One adapter line answers the reader's question — does this profile need a
	// translator now, and can launch find one — or is left out when only a billed
	// check could answer.
	if verbose {
		say("looking for a running translator (this check takes up to about 1 second)…")
	}
	running := runningAdapter(name)
	if kind, msg := adapterLine(name, model, listing, running, need(listing)); kind != "" {
		fix := ""
		if kind == "FAIL" {
			fix = "install the translator: " + ClipInstallStep()
		}
		emit(DoctorRow{Kind: kind, Msg: msg, Fix: fix})
	}
	if verbose {
		switch {
		case running == "__UNKNOWN__":
			emit(DoctorRow{Kind: "SKIP", Msg: "adapter: could not tell whether a translator is running"})
		case running != "":
			pid, children, _ := strings.Cut(running, "\t")
			adapterListenerRows(pid, children, listenerOf, say, emit)
		}
	}
}

// adapterListenerRows is the verbose listener walk: one row per holder of the
// running adapter, each emitted as soon as its own read answers. listen is
// that read — listenerOf in production, injected so a test can watch the rows
// arrive one check at a time.
func adapterListenerRows(pid, children string, listen func(string) string, say func(string), emit func(DoctorRow)) {
	for _, spec := range strings.Split(children, ",") {
		cpid, cname, _ := strings.Cut(spec, ":")
		what := cname + " child"
		if cpid == pid {
			what = "in-process shim"
		}
		say("checking what a translator process is listening on (this check takes up to about 1 second)…")
		listener := listen(cpid)
		switch {
		case listener == "__UNKNOWN__":
			emit(DoctorRow{Kind: "SKIP", Msg: fmt.Sprintf("adapter: %s listener status unknown (pid %s)", what, cpid)})
		case listener != "":
			emit(DoctorRow{Kind: "OK", Msg: fmt.Sprintf("adapter: %s listener %s (pid %s; read-only check)", what, listener, cpid)})
		default:
			emit(DoctorRow{Kind: "WARN", Msg: fmt.Sprintf("adapter: %s running without TCP listener (pid %s)", what, cpid)})
		}
	}
}

// adapterLine is the one adapter row, or none (kind ""). running is
// runningAdapter's answer and listing the model list doctor read ("" if none).
// The first applicable answer wins: what launch would do from the cache and the
// declared protocols; else what an open session shows; else, when no model is
// set and nothing names a protocol, that no translator starts until one is
// chosen. A saved model nothing has classified is left out: only a billed
// check could answer it, and doctor sends none.
func adapterLine(name, model, listing, running string, n TranslatorNeed) (kind, msg string) {
	translator := running != "__UNKNOWN__" && strings.Contains(running, ":cliproxyapi")
	inUse := ""
	if translator {
		inUse = "; an open session on this profile is using one now"
	}
	switch {
	case n.Known && n.Needed && n.Installed:
		return "OK", "adapter: this endpoint needs a translator; cliproxyapi is installed" + inUse
	case n.Known && n.Needed:
		return "FAIL", "adapter: this endpoint needs a translator; cliproxyapi is not installed; install it: " + ClipInstallStep() + inUse
	case n.Known:
		return "OK", "adapter: this endpoint needs no translator"
	case translator:
		return "OK", "adapter: this profile needs a translator now: an open session on it is running cliproxyapi"
	case running != "" && running != "__UNKNOWN__":
		return "OK", "adapter: this profile needs no translator now: its open session runs without one"
	case strings.TrimSpace(model) == "" && listing != "":
		installed := "cliproxyapi is not installed"
		if n.Installed {
			installed = "cliproxyapi is installed"
		}
		return "INFO", "adapter: this profile needs no translator until a model is chosen (none is set, and the endpoint's model list names no protocol); " +
			installed + "; choose one: ccmorph set " + name + " model <model-id>"
	}
	return "", ""
}
