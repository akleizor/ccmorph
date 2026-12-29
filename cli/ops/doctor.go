package ops

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/akleizor/ccmorph/cli/store"
	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/wire"
)

var httpURL = regexp.MustCompile(`^https?://[^?#]*$`)

// DoctorRow is one line of doctor's route report: a status (OK, FAIL, WARN,
// INFO, SKIP) and its message; an empty Kind is a bare line. Fix is the command
// or step that repairs a FAIL row, and doctor's verdict names the first one (#282).
type DoctorRow struct{ Kind, Msg, Fix string }

// TranslatorNeed is doctor's verdict on whether a launch of this profile would
// start the built-in translator: Needed is meaningful only when Known is true,
// which says the adapter cache or the endpoint's own model listing decides it.
type TranslatorNeed struct {
	Known  bool // the cache or the listing's declarations decide the need
	Needed bool // at least one usable model needs the translator
}

// DoctorRoute is doctor's read-only endpoint and adapter checks for a profile of
// the given type, base_url and credential; home is the profile home, where a
// sub profile's sign-in is read when Claude Code keeps it there.
func DoctorRoute(name, typ, base, model, modelMap string, need func(listing string) TranslatorNeed, key, home string, verbose bool) (rows []DoctorRow, failed, keyRejected bool, listed string) {
	return doctorRoute(name, typ, base, model, modelMap, need, key, home, verbose, store.StoredSignin)
}

func doctorRoute(name, typ, base, model, modelMap string, need func(listing string) TranslatorNeed, key, home string, verbose bool, readSignin func(string) (string, string, bool)) (rows []DoctorRow, failed, keyRejected bool, listed string) {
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

	if util.NativeBase(base) {
		keyRejected = doctorNativeRoute(row, name, typ, key, home, readSignin)
		return rows, failed, keyRejected, ""
	}

	listing, keyRejected := doctorGatewayRoute(row, name, typ, base, model, modelMap, key)

	running := runningAdapter(name)
	if kind, msg := adapterLine(name, model, listing, running, need(listing)); kind != "" {
		row(kind, msg)
	}
	if verbose {
		doctorAdapterListeners(row, running)
	}
	return rows, failed, keyRejected, listing
}

func doctorNativeRoute(row func(string, string, ...string), name, typ, key, home string, readSignin func(string) (string, string, bool)) (keyRejected bool) {
	switch {
	case typ == "provider":
		row("INFO", "endpoint: provider bridge, started by ccmorph run")
	case typ == "apikey" && key != "":
		_, code := ProbeListing(wire.AnthropicBaseURL, key, wire.AnthropicVersionHeader)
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
		code := store.ProbeToken(key)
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
		doctorStoredSignin(row, name, home, readSignin)
	default:
		row("SKIP", "endpoint: Anthropic; no credential to check")
	}
	return keyRejected
}

func doctorStoredSignin(row func(string, string, ...string), name, home string, readSignin func(string) (string, string, bool)) {
	token, refresh, known := readSignin(home)
	switch {
	case known && token == "" && refresh == "":
		row("FAIL", "credentials: signed out of Claude; sign in again: ccmorph login "+name,
			"sign in again: ccmorph login "+name)
	case token == "":
		row("WARN", "credentials: the sign-in was not checked (no stored sign-in could be read; the next session refreshes it if it can)")
	default:
		code := store.ProbeToken(token)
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
}

func doctorGatewayRoute(row func(string, string, ...string), name, typ, base, model, modelMap, key string) (listing string, keyRejected bool) {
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
		body, code, why := ProbeListingWhy(base, key)
		switch ProbeVerdict(code) {
		case ProbeAccepted:
			listing = doctorGatewayListing(row, name, typ, model, modelMap, body, code)
		case ProbeRejected:
			row("FAIL", "gateway: rejected the API key (HTTP "+code+"); replace it: ccmorph config "+name,
				"replace the API key: ccmorph config "+name)
			keyRejected = true
		case ProbeSilent:
			if why == "" {
				why = "did not answer; check the endpoint: ccmorph config " + name
			}
			row("WARN", "gateway: "+why, "if the endpoint is wrong, change it: ccmorph config "+name)
		default:
			if code == "404" {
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
	return listing, keyRejected
}

func doctorGatewayListing(row func(string, string, ...string), name, typ, model, modelMap, body, code string) string {
	payload, perr := ordjson.Parse([]byte(body))
	n, ok := 0, false
	if perr == nil {
		n, ok = modelsCountDoc(payload)
	}
	if !ok {
		row("FAIL", fmt.Sprintf("gateway: malformed model listing (HTTP %s)", code),
			"check the endpoint (it must list models at /v1/models): ccmorph config "+name)
		return ""
	}
	row("OK", fmt.Sprintf("gateway: reachable (HTTP %s); models: %d; no message was sent (the model list only)", code, n))
	if typ == "apikey" {
		if msg, refuse := servedRefusalDoc(payload, model, modelMap, "this gateway"); refuse {
			fix := "choose a served model: ccmorph set " + name + " model <model-id>"
			if strings.HasSuffix(msg, "; served: (none)") {
				fix = "make a chat model available on this gateway, or change the endpoint: ccmorph config " + name
			}
			row("FAIL", "model: "+msg, fix)
		}
	}
	return body
}

func doctorAdapterListeners(row func(string, string, ...string), running string) {
	switch {
	case running == "__UNKNOWN__":
		row("SKIP", "adapter: could not tell whether a translator is running")
	case running != "":
		pid, children, _ := strings.Cut(running, "\t")
		for _, spec := range strings.Split(children, ",") {
			cpid, cname, _ := strings.Cut(spec, ":")
			what := cname + " child"
			if cpid == pid {
				what = "in-process shim"
			}
			listener := listenerOf(cpid)
			switch {
			case listener == "__UNKNOWN__":
				row("SKIP", fmt.Sprintf("adapter: %s listener status unknown (pid %s)", what, cpid))
			case listener != "":
				row("OK", fmt.Sprintf("adapter: %s listener %s (pid %s; read-only check)", what, listener, cpid))
			default:
				row("WARN", fmt.Sprintf("adapter: %s running without TCP listener (pid %s)", what, cpid))
			}
		}
	}
}

func adapterLine(name, model, listing, running string, n TranslatorNeed) (kind, msg string) {
	translator := running != "__UNKNOWN__" && strings.Contains(running, ":translator")
	inUse := ""
	if translator {
		inUse = "; an open session on this profile is using one now"
	}
	switch {
	case n.Known && n.Needed:
		return "OK", "adapter: this endpoint needs a translator; built-in translator available" + inUse
	case n.Known:
		return "OK", "adapter: this endpoint needs no translator"
	case translator:
		return "OK", "adapter: this profile needs a translator now: an open session on it is running the built-in translator"
	case running != "" && running != "__UNKNOWN__":
		return "OK", "adapter: this profile needs no translator now: its open session runs without one"
	case strings.TrimSpace(model) == "" && listing != "":
		return "INFO", "adapter: this profile needs no translator until a model is chosen (none is set, and the endpoint's model list names no protocol); built-in translator available; choose one: ccmorph set " + name + " model <model-id>"
	}
	return "", ""
}
