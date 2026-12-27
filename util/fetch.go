package util

import (
	"errors"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/akleizor/ccmorph/ctxwindow"
)

// LaunchListing is the per-launch /v1/models listing: GET <base>/v1/models?limit=1000
// with x-api-key and Bearer headers, sending anthropic-version, the body
// undisguised. ok is false on a non-2xx answer or nothing. The ambient HTTPS_PROXY
// is honoured: it is how a bridge reaches a private endpoint.
func LaunchListing(base, key string, maxSeconds int) (body string, ok bool) {
	return fetchModels(key, io.Discard, "-sS", "-f", "--connect-timeout", "2", "--max-time", strconv.Itoa(maxSeconds),
		ctxwindow.APIURL(base, "/v1/models?limit=1000"), "-H", "anthropic-version: 2023-06-01")
}

// listingArgs is the one curl line every listing fetch asks with: silent, failing
// an HTTP error, the largest page, no anthropic-version (proxies disguise
// non-Claude ids when they see it) — the shape `ccmorph models` reads, so a
// route answers every reader of its listing with the same body. bounds are the
// caller's own and sit before the URL.
func listingArgs(base string, bounds ...string) []string {
	args := append([]string{"-sS", "-f"}, bounds...)
	return append(args, ctxwindow.APIURL(base, "/v1/models?limit=1000"))
}

// modelsListing is the listing `ccmorph models` and model-known read: no
// anthropic-version (proxies disguise non-Claude ids when they see it). curl's
// complaint goes to errw.
func modelsListing(base, key string, errw io.Writer) (body string, ok bool) {
	return fetchModels(key, errw, listingArgs(base, "--max-time", "20")...)
}

// ModelsAnswerWhy is modelsListing for a person: curl's complaint is read,
// never printed; status is the HTTP status the endpoint refused the request
// with, 0 when nothing answered; and why, when nothing answered, is the cause
// in plain words, "" when WhyUnreachable cannot name it (#260).
func ModelsAnswerWhy(base, key string) (body string, status int, why string, ok bool) {
	return modelsAnswer(base, key, true)
}

func modelsAnswer(base, key string, name bool) (body string, status int, why string, ok bool) {
	var complaint strings.Builder
	start := time.Now()
	raw, err := curlKeyed(key, listingArgs(base, "--max-time", "20"), &complaint)
	if err == nil && raw != "" {
		return undisguise(raw), 0, "", true
	}
	if m := refused.FindStringSubmatch(complaint.String()); m != nil {
		status, _ = strconv.Atoi(m[1])
		return "", status, "", false
	}
	if name {
		why = WhyUnreachable(base, exitOf(err), complaint.String(), time.Since(start))
	}
	return "", 0, why, false
}

// ListingReply is the one listing request set's model check reads (gh728),
// with what that request met kept instead of asked again: body is the
// undisguised listing, empty when none came back; status is the HTTP status
// the endpoint refused the request with, 0 when the answer was not a refusal;
// answered is whether any HTTP answer arrived. The status curl writes out is
// the response's own word and is kept even when the transfer breaks after the
// status line (exit 18, 56) or curl -f fails an HTTP error (exit 22), so a
// body that did not arrive never turns an answer into silence. The flag is
// the long --write-out with %{response_code}, not -w with %{http_code}: the
// test stubs answer that shape as a status probe, and this is a listing.
func ListingReply(base, key string) (body string, status int, answered bool) {
	var complaint strings.Builder
	args := append(listingArgs(base, "--max-time", "20"), "--write-out", "\n"+statusMarker+"%{response_code}")
	raw, err := curlKeyed(key, args, &complaint)
	payload, code := splitListingReply(raw)
	if err == nil {
		return undisguise(payload), 0, true
	}
	if n, conv := strconv.Atoi(code); conv == nil && n != 0 {
		// Something answered before curl gave up: a refused status is named,
		// anything else is an answer whose listing did not arrive.
		if n >= 400 {
			status = n
		}
		return "", status, true
	}
	if m := refused.FindStringSubmatch(complaint.String()); m != nil {
		status, _ = strconv.Atoi(m[1])
	}
	var exit *exec.ExitError
	return "", status, status != 0 || (errors.As(err, &exit) && exit.ExitCode() == 22)
}

// splitListingReply splits the listing answer at the status marker curl writes
// out: the body before it, the HTTP status after it, "" when no marker came
// back — a stub that never answered that shape, or a curl too old for it.
func splitListingReply(raw string) (payload, code string) {
	if i := strings.LastIndex(raw, statusMarker); i >= 0 {
		return strings.TrimSuffix(raw[:i], "\n"), strings.TrimRight(raw[i+len(statusMarker):], "\n")
	}
	return raw, ""
}

func fetchModels(key string, errw io.Writer, curlArgs ...string) (string, bool) {
	body, err := curlKeyed(key, curlArgs, errw)
	if err != nil || body == "" {
		return "", false
	}
	return undisguise(body), true
}

// ProbeListing is the never-failing probe behind doctor's route checks and the
// launch's native key check (#255): the body and the HTTP status, 000 when
// nothing answered. Each header is sent as a curl -H argument, so a native
// Anthropic check can ask for a version the way the launch route does.
func ProbeListing(base, key string, headers ...string) (body, code string) {
	body, code, _ = probeListing(base, key, false, headers)
	return body, code
}

// ProbeListingWhy is ProbeListing with why: when nothing answered (code "000"
// or ""), the cause in plain words, "" when WhyUnreachable cannot name it
// (#260). doctor's gateway row and the launch's route check read it.
func ProbeListingWhy(base, key string, headers ...string) (body, code, why string) {
	return probeListing(base, key, true, headers)
}

func probeListing(base, key string, name bool, headers []string) (body, code, why string) {
	args := []string{"-sS", "--connect-timeout", "2", "--max-time", "5", "-w", `\n` + statusMarker + `%{http_code}`}
	for _, h := range headers {
		args = append(args, "-H", h)
	}
	var complaint strings.Builder
	start := time.Now()
	raw, err := curlKeyed(key, append(args, ctxwindow.APIURL(base, "/v1/models?limit=1000")), &complaint)
	body, code = splitProbeAnswer(raw, err)
	if name && ProbeVerdict(code) == ProbeSilent {
		why = WhyUnreachable(base, exitOf(err), complaint.String(), time.Since(start))
	}
	return undisguise(body), code, why
}

// statusMarker is the sentinel the never-failing probes ask curl to append to
// an answer: everything before it is the body, after it the HTTP status.
const statusMarker = "__CCMORPH_STATUS__"

// splitProbeAnswer splits a probe's raw answer at the status marker: the body
// before it with its trailing newline trimmed, the HTTP status after it, "000"
// when nothing answered or no marker came back. The verdict on that status is
// ProbeVerdict's; the third answer this splitter once carried was read nowhere
// (#516).
func splitProbeAnswer(body string, err error) (payload, code string) {
	if i := strings.LastIndex(body, statusMarker); err == nil && i >= 0 {
		return strings.TrimSuffix(body[:i], "\n"), strings.TrimRight(body[i+len(statusMarker):], "\n")
	}
	return "", "000"
}

// ProbeStatus is what a probe's HTTP status says about the credential it
// offered — the verdict, not the answer itself.
type ProbeStatus int

const (
	ProbeAccepted ProbeStatus = iota // a 2xx: the credential was taken
	ProbeRejected                    // 401 or 403: the credential was refused
	ProbeSilent                      // "000" or "": nothing answered
	ProbeOther                       // any other status: no verdict on the credential
)

// ProbeVerdict is the status switch every probe of a credential reads, spelled
// once (#488 gave it one copy in cli; #516 moved it down so doctor's four route
// checks read the same one): a 2xx accepts, 401/403 rejects, "000" or empty
// says nothing answered, and anything else is an answer that is no verdict on
// the credential — #255, #286 and #374 all landed in one of this switch's
// copies. The probe that produces the code stays each caller's own, with the
// header set its branch needs: a native endpoint is asked with the
// anthropic-version header its route sends, a gateway with none, doctor's own
// request.
func ProbeVerdict(code string) ProbeStatus {
	switch {
	case strings.HasPrefix(code, "2") && len(code) == 3:
		return ProbeAccepted
	case code == "401" || code == "403":
		return ProbeRejected
	case code == "000" || code == "":
		return ProbeSilent
	default:
		return ProbeOther
	}
}
