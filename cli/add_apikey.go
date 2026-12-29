package cli

// API-key onboarding: what the add wizard asks for this sign-in method — the
// preset list and its tier columns, the credential prompt and its cleaning,
// the custom endpoint's question and checks, the key check against the
// endpoint, and the two lines that say where the saved key rests. Moved
// verbatim from add.go (GH-1715); behavior unchanged.

import (
	"bufio"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/akleizor/ccmorph/cli/gatewayd"
	"github.com/akleizor/ccmorph/cli/ops"
	"github.com/akleizor/ccmorph/cli/store"
	"github.com/akleizor/ccmorph/cli/ui"
	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util/modelid"
)

// cleanCredential strips what a paste picks up: whitespace around the value,
// one layer of matching quotes, then whitespace again. A typed credential has
// none of these and comes back unchanged.
func cleanCredential(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && (s[0] == '"' || s[0] == '\'') && s[0] == s[len(s)-1] {
		s = strings.TrimSpace(s[1 : len(s)-1])
	}
	return s
}

// credentialSpace reports whitespace that cleaning cannot remove: it sits
// inside the credential, and a credential is one piece.
func credentialSpace(s string) bool {
	return strings.IndexFunc(s, unicode.IsSpace) >= 0
}

// addInputEnded reports the statuses that mean the input itself ended rather
// than a deliberate leave: the closed-terminal result, and SIGHUP — the hangup
// a terminal sends when it closes while our output still reaches a reader
// (#1612). SIGINT and SIGTERM stay the deliberate ends they were.
func addInputEnded(rc int) bool {
	return ui.InputClosed(rc)
}

// addAsk is one add-wizard prompt whose answer a stdin that ended cannot give:
// the ended input is named with the config sentence, never a bare prompt
// (#1069, #1612). On a pipe every cancel is an ended stdin; at a terminal only
// a closed input or SIGHUP is — Esc keeps the picker's own line and nothing
// more, because configInputEnded only speaks when no terminal will answer.
func (flow *addWizard) addAsk(prompt string, secret bool, shown func(string) string) (string, bool) {
	answer, rc := ui.InputShown(prompt, secret, shown)
	if rc != 0 {
		if addInputEnded(rc) {
			flow.env.err(configNeedsTerminal)
		} else {
			(&configFlow{env: flow.env}).configInputEnded()
		}
		return "", false
	}
	return answer, true
}

// askCredential reads one credential at prompt, cleaning paste artifacts and
// refusing what cannot be cleaned at the prompt itself — never after later
// questions. An empty answer or EOF cancels the whole add.
func (flow *addWizard) askCredential(prompt, what string) (string, bool) {
	for {
		v, ok := flow.addAsk(prompt, true, nil)
		if !ok {
			return "", false
		}
		if v = cleanCredential(v); v == "" {
			flow.env.err("empty " + what)
			return "", false
		}
		if credentialSpace(v) {
			flow.env.err(what + " contains whitespace — copy it again as one piece")
			continue
		}
		return v, true
	}
}

// presets reads share/provider-presets.tsv: id, label, base URL, three tier models.
func (flow *addWizard) presets() [][]string {
	f, err := os.Open(filepath.Join(filepath.Dir(flow.env.libDir), "share", "provider-presets.tsv"))
	if err != nil {
		return nil
	}
	defer f.Close()
	var out [][]string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if line := sc.Text(); line != "" && !strings.HasPrefix(line, "#") {
			out = append(out, strings.Split(line, "\t"))
		}
	}
	return out
}

// tierColumns maps a preset's three tier columns to the env lines the wizard
// writes, each key built from its word in modelid.TierWords. The words are the
// ones after fable: no gateway column maps fable, which is left to `ccmorph
// config set`, not given a fourth column here. add_test.go pins the three
// columns to opus, sonnet and haiku by name, so reordering TierWords cannot
// silently point a column at another tier (#449).
func tierColumns(tiers []string) []string {
	var lines []string
	for i, tier := range modelid.TierWords()[1:] {
		if i >= len(tiers) {
			break
		}
		lines = append(lines, "env."+modelid.TierEnvKey(tier)+"="+tiers[i])
	}
	return lines
}

// credentialLocation says where a profile's credential is kept, read from the
// raw conf: the keychain account when the conf carries only its
// "keychain:" reference, no account with known for a plaintext value, and
// not-known when the conf cannot be read or the field is absent or empty. The
// reference is the conf's own spelling — the caller's resolved fields hold the
// value, never this answer — and the value itself never appears (INTENT
// promise 5).
func credentialLocation(conf, field string) (account string, known bool) {
	_, raw, err := ctxwindow.ReadConf(conf)
	if err != nil {
		return "", false
	}
	value := raw[field]
	switch {
	case value == "":
		return "", false
	case strings.HasPrefix(value, "keychain:"):
		if account = strings.TrimPrefix(value, "keychain:"); account == "" {
			return "", false
		}
		return account, true
	}
	return "", true
}

// apiKeyStorageSuffix is the Added line's clause naming where the saved key
// rests: the keychain item by service and account, the conf path when the key
// is plaintext, and an honest admission when the raw conf cannot answer. It
// never carries the key.
func apiKeyStorageSuffix(conf, field string) string {
	account, known := credentialLocation(conf, field)
	switch {
	case !known:
		return " — could not confirm where the API key is stored"
	case account != "":
		location := "a keychain"
		if profile.IsLoginKeychainRef("keychain:" + account) {
			location = "the login keychain"
		}
		return " — API key stored in " + location + " (service " + profile.KeychainService + ", account " + account + ")"
	}
	return " — API key stored in " + conf + " (plaintext)"
}

// urlHostShape is an address typed without its scheme: a dotted host, an
// optional port and path — the way a gateway reads on a first read of the
// question (#727). A preset id has no dot, so nothing a row answers with
// carries this shape.
var urlHostShape = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9-]*[a-zA-Z0-9])?(\.[a-zA-Z0-9]([a-zA-Z0-9-]*[a-zA-Z0-9])?)+(:[0-9]{1,5})?(/\S*)?$`)

// looksLikeURL reports an answer shaped like an endpoint a person meant to
// give: it carries a scheme, or it reads as a dotted host (#727).
func looksLikeURL(s string) bool {
	return strings.Contains(s, "://") || urlHostShape.MatchString(s)
}

// endpointQuestion is the one question the Custom endpoint path asks: the
// scheme and host it needs, and the blank answer that means Anthropic's own.
const endpointQuestion = "Endpoint (http:// or https:// + host; blank = api.anthropic.com): "

// endpointRefusal is the whole answer to a malformed endpoint. It names the
// accepted shape and the blank default, never the parser's error or the raw
// answer: either can carry a login or a key the person pasted by mistake.
const endpointRefusal = "endpoint must be an http:// or https:// URL with a host (or leave blank for api.anthropic.com)"

// endpointUsable is add's own test of a Custom answer before any key is asked
// for or sent: blank is Anthropic's default and accepted; otherwise the shared
// http(s)-scheme/no-whitespace rule plus a parse that names a host and, when a
// port is given, one curl can connect to. A bare scheme, a port with no host,
// or a numeric port outside 1-65535 has no address to send a key to, so it is
// refused at its own question rather than saved and discovered later.
func endpointUsable(endpoint string) bool {
	if endpoint == "" {
		return true
	}
	if profile.ValidateBaseURL("", endpoint) != nil {
		return false
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Hostname() == "" {
		return false
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return false
		}
	}
	return true
}

// apiKeyWizard guides the API-key profile sign-in steps.
type apiKeyWizard struct{ add *addWizard }

func (flow *addWizard) addAPIKey(name string) int {
	w := apiKeyWizard{add: flow}
	presets := flow.presets()
	pick, ok := w.pickProvider(name, presets)
	if !ok {
		return 1
	}
	service, url, tiers, ok := w.selectEndpoint(pick, presets)
	if !ok {
		return 1
	}
	key, ok := w.askCheckedKey(name, service, url)
	if !ok {
		return 1
	}
	conf := "type=apikey\napi_key=" + key + "\n"
	if url != "" {
		conf += "base_url=" + url + "\n"
	}
	// The presets' three tier columns are written as the env keys the store
	// reads back through tierColumns. A word the list gains beyond the columns
	// stays unwritten here rather than hand-spelled (#539).
	if len(tiers) == 3 && tiers[0] != "" {
		for _, line := range tierColumns(tiers) {
			conf += line + "\n"
		}
	}
	if flow.env.profiles.writeConf(name, conf) != nil {
		flow.env.err("could not save profile '" + name + "'")
		return 1
	}
	if _, ok := flow.env.profiles.read(name); !ok || !(profileSetup{env: flow.env}).setupProfileDir(name, "apikey", liveNote) {
		flow.rollback(name)
		return 1
	}
	// GH-1085: secureDirs ran its state-wide migration before this profile
	// existed, so a new plain key would wait for the next launch to move it and
	// the success line could not say where the key rests. Try the login keychain
	// now, on the one profile just written — never the walk: a sibling is not
	// this add's to rewrite. A failed attempt is best effort: the command's
	// error is not printed (it can carry the key), the add does not fail, and
	// the classification below reads what the conf actually holds.
	if isDarwin() {
		_ = store.KeychainMigrateProfile(flow.env.conf(name), name)
	}
	delete(flow.env.profiles.cache.confReads, name)
	delete(flow.env.profiles.cache.storeReads, name)
	w.printAdded(name, url)
	w.approveAdded(name, key)
	return 0
}

func (w apiKeyWizard) printAdded(name, url string) {
	l := w.add.env
	receipt := l.colors.accent + "Added" + l.colors.reset + " " + name + " (API key → " + shownEndpoint(url) + ")"
	receipt += apiKeyStorageSuffix(l.conf(name), "api_key")
	fmt.Println(receipt)
	if url != "" {
		(&contextProjector{env: l}).probeNudge(name)
	}
	// A gateway is asked which model at every launch until a default is saved;
	// the command that ends the question is named here, while the person is
	// still reading (#360). Custom can also name Anthropic's own endpoint,
	// which launches native — nothing asks there — so the line is gated on the
	// same predicate inspect's model row uses, not on a non-empty URL alone.
	if ops.Maskable("apikey", url) {
		fmt.Println(l.colors.dim + "Each launch asks which model until one is saved:  ccmorph set " + name + " model <model-id>" + l.colors.reset)
	}
}

func (w apiKeyWizard) approveAdded(name, key string) {
	l := w.add.env
	// Claude Code asks whether to use a profile's key on its first launch, and
	// highlights No. The answer it would store is recorded here instead, so the
	// question never appears. A file ccmorph cannot safely rewrite leaves the
	// question in place, and the person is told which answer to give.
	if err := store.ApproveKey(l.profileDirs, name, key); err != nil {
		if errors.Is(err, store.ErrProfileInUse) && store.SaveApproval(l.profileDirs, name, key) == nil {
			fmt.Println(l.colors.dim + "A session or launch of '" + name + "' is still open, so your answer to Claude Code's API key question is saved; the next launch records it." + l.colors.reset)
		} else {
			fmt.Println(l.colors.dim + keyQuestionHint + l.colors.reset)
		}
	}
}

func (w apiKeyWizard) pickProvider(name string, presets [][]string) (string, bool) {
	// Anthropic's own API leads the list: the sign-in menu promises "Anthropic or
	// a gateway", and a blank base_url is Claude Code's default endpoint, so the
	// row needs no address and no tier mapping (#278).
	rows := []string{"anthropic\tAnthropic\tapi.anthropic.com"}
	for _, p := range presets {
		if len(p) >= 3 {
			rows = append(rows, p[0]+"\t"+p[1]+"\t"+strings.TrimPrefix(p[2], "https://"))
		}
	}
	rows = append(rows, "custom\tCustom endpoint\tAnthropic or any gateway URL")
	// "" for inputEnded: whoever reaches this second menu answered the first
	// menu's numbers, so a stream ending now is a short pipe, not a terminal
	// that was never there (#1246).
	return w.add.menu("search", "Provider — "+name, strings.Join(rows, "\n"), "", "", func(v string) (string, string, bool) {
		p := v
		if n, err := strconv.Atoi(v); err == nil && n >= 1 && n <= len(rows) {
			p = ui.RowID(rows[n-1])
		}
		if p == "anthropic" || p == "custom" {
			return p, "", true
		}
		for _, pr := range presets {
			if pr[0] == p {
				return p, "", true
			}
		}
		hint := "not a provider — enter a number from the list or a provider id"
		if looksLikeURL(v) {
			// The question's own wording invites the URL; the row that takes
			// one is pointed at by the number it is printed under (#727).
			hint = fmt.Sprintf("unknown provider '%s' — for your own URL pick %d) Custom endpoint", v, len(rows))
		}
		return "", hint, false
	})
}

func (w apiKeyWizard) selectEndpoint(pick string, presets [][]string) (service, url string, tiers []string, ok bool) {
	switch pick {
	case "anthropic":
		service = "Anthropic"
	case "custom":
	default:
		// Reached with an id the list carries: the terminal picker answers with
		// row IDs, and the pipe's loop only returns a matched one (#727).
		for _, p := range presets {
			if p[0] == pick {
				p = append(p, "", "", "", "", "")
				service, url, tiers = p[1], p[2], p[3:6]
			}
		}
	}
	if service == "" {
		// Custom endpoint names its address before the key, so the key prompt
		// can name the service the key is for (#278).
		// The answer's receipt and the header below both name the service
		// through the same masking rule every endpoint line uses (GH-1038):
		// what was just typed folds away with its login hidden, while the
		// value saved stays exactly what was typed; a blank answer reads
		// as the default. The question is asked again — itself, only itself —
		// when the answer is neither blank nor an http(s) URL with a host, so
		// no key is ever asked for or sent to an address that cannot be one.
		for {
			v, ok := w.add.addAsk(endpointQuestion, false, shownEndpoint)
			if !ok {
				return "", "", nil, false
			}
			url = cleanCredential(v)
			if endpointUsable(url) {
				break
			}
			w.add.env.err(endpointRefusal)
		}
		service = shownEndpoint(url)
	}
	return service, url, tiers, true
}

func (w apiKeyWizard) askCheckedKey(name, service, url string) (string, bool) {
	// The expected format and the hidden state lead the one-line heading the
	// input fits; the service follows, and the profile name is last, so a long
	// name can be the only thing a narrow terminal cuts (#1210 review).
	keyPrompt := "Paste the complete API key, hidden, for " + service + " (profile " + name + "): "
	// The endpoint is asked the listing question doctor asks, in this step: a
	// key it refuses is named here and asked for again, not saved as Added and
	// discovered at launch. The endpoint was answered once, before the key; a
	// re-entered key is checked against the same endpoint.
	for {
		key, ok := w.add.askCredential(keyPrompt, "api key")
		if !ok {
			return "", false
		}
		if strings.ContainsAny(key+url, "\r\n") {
			w.add.env.err("apikey values cannot contain CR/LF")
			return "", false
		}
		if w.add.checkKey(url, key) {
			return key, true
		}
	}
}

// shownEndpoint is an endpoint as every human-facing line prints it — add's
// own, the profile menu's, list's, inspect's and config's (GH-1038). Without
// @, ? or # there is no login, query or fragment to hide, so show the endpoint
// as stored without changing the host's case or the path's spelling. With any
// of those markers, use RedactURL if there is a scheme and redact the whole
// value otherwise (INTENT promise 5). Blank means the default endpoint.
// Scripted reads (get base_url, get --json) return the stored value instead.
func shownEndpoint(url string) string {
	switch {
	case url == "":
		return "api.anthropic.com"
	case !strings.ContainsAny(url, "@?#"):
		return url
	case strings.Contains(url, "://"):
		return profile.RedactURL(url)
	}
	return "<redacted>"
}

// checkKey asks the endpoint the listing question doctor asks — the only
// request that can vouch for a key before a session spends it — and reports
// the answer in the add's own step. A 2xx accepts; 401 refuses and returns
// false so the key is asked for again. 403, 404 and 405 answer the question
// that was asked — the listing — and not the key: a gateway that restricts
// listing but serves chat answers 403 while taking the same key on chat, and
// one without a listing endpoint answers 404/405; the add says the listing is
// not allowed and continues unchecked (#835) — a 403 on an actual inference
// probe would refuse, but the add makes no inference probe. Anything else is
// no verdict on the key either, so it is said as not-checked and the add
// continues. The endpoint is named through shownEndpoint, never as typed: a
// URL can carry a login or a key in its query, and a note that echoes it back
// is a credential in the output (INTENT promise 5). The key reaches curl
// through its stdin config, never a command line.
func (flow *addWizard) checkKey(url, key string) bool {
	base, native := gatewayd.NativeBase(url)
	shown := shownEndpoint(url)
	var headers []string
	if native {
		headers = []string{"anthropic-version: 2023-06-01"}
	}
	_, code := ops.ProbeListing(base, key, headers...)
	switch code {
	case "403", "404", "405":
		// The listing itself was refused, by rule or by absence: no word
		// here is a verdict on the key, so the save proceeds unchecked.
		fmt.Println(flow.env.colors.dim + shown + ": listing not allowed (HTTP " + code + ") — the key was not checked" + flow.env.colors.reset)
		return true
	}
	switch probeVerdict(code) {
	case probeAccepted:
		fmt.Println(flow.env.colors.dim + shown + " accepted the API key (HTTP " + code + ")" + flow.env.colors.reset)
	case probeRejected:
		flow.env.err(shown + " rejected the API key (HTTP " + code + ") — paste it again")
		return false
	case probeSilent:
		fmt.Println(flow.env.colors.dim + shown + " did not answer, so the API key was not checked" + flow.env.colors.reset)
	default:
		fmt.Println(flow.env.colors.dim + shown + " answered HTTP " + code + ", so the API key was not checked" + flow.env.colors.reset)
	}
	return true
}
