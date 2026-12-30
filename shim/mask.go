package shim

// Secret masking, a per-profile opt-in (CCMORPH_MASK=1). Secrets and passwords
// in what Claude Code sends go upstream as placeholders such as
// {{API_KEY_k3v9x2mqa7bc}}, and every placeholder in the reply is put back, in
// text and in tool input, streamed or not: the session and the commands it runs
// keep the real values while the provider never sees them.
//
// A placeholder is a keyed hash of its value, so the same value reads the same
// in every turn and the prompt cache holds. Values are held in memory only, as
// requests bring them; the history every request carries brings them again
// after a restart. A value once found is masked wherever it appears, which is
// what keeps a password the agent typed into a tool from leaking on the next
// turn. Thinking is neither masked nor put back: it reaches the client with its
// placeholders, so a replayed block still matches the signature it was made for.

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/akleizor/ccmorph/util/paths"
)

// minMasked is the shortest value masked, in characters. shortcut: a shorter
// secret (a 4-digit PIN) goes as written; masking it would also hit every
// number that contains it.
const minMasked = 6

type maskRule struct {
	kind string
	re   *regexp.Regexp // the value is group 1 when the pattern has one
	ok   func(string) bool
	// edge judges the value in its surroundings, which a pattern cannot
	// see: Go's regexp has no lookaround. The CARD rule drops a digit run
	// that a number holds, at discovery and again at replacement (#756).
	edge func(s string, a, b int) bool
}

var (
	// referenceRE is a code reference, not a value: token = self.token,
	// password: config.password, api_key = os.environ.
	referenceRE = regexp.MustCompile(`^[A-Za-z_.\-\[\]]*[_.\[\]][A-Za-z_.\-\[\]]*$`)
	digitsRE    = regexp.MustCompile(`^[0-9.]+$`)
	// wordsRE is a value of letters and dashes only. It is a real value (an
	// all-letter password) unless it reads as code: a name of the concept, or
	// a bare type such as password: string.
	wordsRE = regexp.MustCompile(`^[A-Za-z-]+$`)
	// proseRE follows a word that starts a sentence: "password: cannot be
	// empty". Learned, such a word would be masked everywhere it appears.
	proseRE = regexp.MustCompile(`^[ \t]+[A-Za-z]`)
)

// A labeled value is masked only when it is surely a value: a wrong guess is
// masked in every later turn, inside longer words too, and the model loses it.
//
// lettersRE is a value of letters and dashes, with an optional trailing ":" (a
// skill name such as plugin:name:). After a ":" label it is prose or a name far
// more often than a password ("1password: <word> read the window"). After "="
// it is an assignment and is still masked.
var lettersRE = regexp.MustCompile(`^[A-Za-z-]+:?$`)

// nameLabelRE is a label that names something about the secret, not the secret:
// secret_name, token_id, password_hint, api_key_path.
var nameLabelRE = regexp.MustCompile(`(?i)[_.-](?:name|id|ids|type|kind|hint|path|file|url|uri|ref|arn|label|count|len|length|ttl|expiry|expires|expires_at|created|updated|version|scope|scopes|header|env|var|field)$`)

// unsure is a label match whose value may well not be a secret. The prefix a
// URL rule matches is no label — "postgres://app:" names a username in a
// scheme — so the password behind it is a value however it is spelled, and a
// name-like username such as "client_id:" must not unmask it either (#215).
func unsure(label, value string) bool {
	if strings.Contains(label, "://") {
		return false
	}
	t := strings.TrimRight(label, " \t\"'")
	colon := strings.HasSuffix(t, ":")
	name := strings.TrimRight(t, ":=\"' \t")
	return nameLabelRE.MatchString(name) || (colon && lettersRE.MatchString(value))
}

// codeWord is an all-letter value that names the concept rather than holding
// the secret: secretKey, password: Password, token: apiToken.
func codeWord(lower string) bool {
	for _, w := range []string{"password", "passwd", "pwd", "secret", "token", "key"} {
		if strings.Contains(lower, w) {
			return true
		}
	}
	_, ok := notValues[lower]
	return ok
}

// notValues are bare types and placeholders an all-letter value can also be.
var notValues = map[string]bool{
	"string": true, "number": true, "boolean": true, "object": true, "unknown": true,
	"undefined": true, "integer": true, "buffer": true, "bytes": true, "optional": true,
	"required": true, "nullable": true, "redacted": true, "hidden": true, "masked": true,
	"omitted": true,
}

// assigned is a value worth masking after "<name>=" or "<name>:".
func assigned(v string) bool {
	if strings.ContainsAny(v[:1], "$%{<*([@#&|") || strings.Contains(v, "{{") || strings.Contains(v, "(") {
		return false
	}
	if digitsRE.MatchString(v) || referenceRE.MatchString(v) {
		return false
	}
	if wordsRE.MatchString(v) && codeWord(strings.ToLower(v)) {
		return false
	}
	return true
}

func notTemplate(v string) bool {
	return !strings.ContainsAny(v[:1], "${<*%") && !strings.Contains(v, "{{")
}

// cardKind marks the learned values whose replacement cannot be context-free:
// a strings.Replacer would rewrite a learned card's digits inside a decimal,
// so once a card is known the pass scans by hand instead (#756).
const cardKind = "CARD"

var maskRules = []maskRule{
	{"PRIVATE_KEY", regexp.MustCompile(`-----BEGIN[A-Z ]*PRIVATE KEY-----[\s\S]*?-----END[A-Z ]*PRIVATE KEY-----`), nil, nil},
	{"TOKEN", regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`), nil, nil},
	{"TOKEN", regexp.MustCompile(`(?i)\bbearer\s+([A-Za-z0-9._~+/=-]{20,})`), notTemplate, nil},
	// user:password@ in a URL or connection string
	{"PASSWORD", regexp.MustCompile(`\b[a-zA-Z][a-zA-Z0-9+.-]*://[^\s:/@'"]+:([^\s@/'"]+)@`), notTemplate, nil},
	{"PASSWORD", regexp.MustCompile(`(?i)[A-Za-z0-9_.-]*(?:password|passwd|pwd)[A-Za-z0-9_.-]*["']?\s*[:=]\s*["']?([^\s"'` + "`" + `,;]{6,})`), assigned, nil},
	{"SECRET", regexp.MustCompile(`(?i)[A-Za-z0-9_.-]*(?:secret|token|api[_-]?key|access[_-]?key|private[_-]?key)[A-Za-z0-9_.-]*["']?\s*[:=]\s*["']?([^\s"'` + "`" + `,;]{12,})`), assigned, nil},
	// Personal data. Each pattern is narrow on purpose: a learned value is masked
	// everywhere, so a loose one hides ordinary numbers from the model.
	// shortcut: only the written form with the check digit in brackets, A123456(7);
	// unbracketed, a letter and seven digits is as often a product or order code.
	{"HKID", regexp.MustCompile(`\b[A-Z]{1,2}[0-9]{6}\([0-9A]\)`), hkidValid, nil},
	// shortcut: 16-digit cards only (Visa, Mastercard, UnionPay, JCB, Discover), grouped
	// in fours or written whole; add 15-digit Amex if it is needed.
	{cardKind, regexp.MustCompile(`\b(?:4[0-9]{3}|5[1-5][0-9]{2}|2(?:2[2-9][0-9]|[3-6][0-9]{2}|7[01][0-9]|720)|62[0-9]{2}|35[0-9]{2}|6011|65[0-9]{2})(?:[ -]?[0-9]{4}){3}\b`), luhnValid, notInNumber},
	// Explicit +852/+86 numbers keep their original rules; the bare PRC
	// mobile rule in mask_rules.go checks its surroundings.
	{"PHONE", regexp.MustCompile(`\+852[ -]?[2-9][0-9]{3}[ -]?[0-9]{4}\b|\+86[ -]?1[3-9][0-9][ -]?[0-9]{4}[ -]?[0-9]{4}\b`), nil, nil},
	{"EMAIL", regexp.MustCompile(`\b[A-Za-z0-9._%+-]+@(?:[A-Za-z0-9-]+\.)+[A-Za-z]{2,}\b`), personalEmail, nil},
}

// hkidValid checks an HKID's check digit: letters count 10-35, a missing
// second letter 36, weights 9 down to 2, and the sum with the check is 0 mod 11.
func hkidValid(v string) bool {
	var s []byte
	for i := 0; i < len(v); i++ {
		if c := v[i]; (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			s = append(s, c)
		}
	}
	if len(s) == 8 {
		s = append([]byte{' '}, s...)
	}
	if len(s) != 9 {
		return false
	}
	val := func(c byte) int {
		switch {
		case c == ' ':
			return 36
		case c >= 'A':
			return int(c-'A') + 10
		}
		return int(c - '0')
	}
	sum := 0
	for i := 0; i < 8; i++ {
		sum += val(s[i]) * (9 - i)
	}
	check := 10
	if s[8] != 'A' {
		check = int(s[8] - '0')
	}
	return (sum+check)%11 == 0
}

// luhnValid is the card checksum, which also drops most other 16-digit numbers.
func luhnValid(v string) bool {
	sum, n := 0, 0
	for i := len(v) - 1; i >= 0; i-- {
		c := v[i]
		if c < '0' || c > '9' {
			continue
		}
		d := int(c - '0')
		if n%2 == 1 {
			if d *= 2; d > 9 {
				d -= 9
			}
		}
		sum, n = sum+d, n+1
	}
	return n == 16 && sum%10 == 0
}

// notInNumber is the CARD rule's edge: a 16-digit run is a card only where no
// number holds it (#756) — \b fires at the ".", so a long decimal's fraction
// carries a BIN+Luhn candidate about one time in ten, and rewriting the run
// corrupts the number the model reads. A card stands alone: no digit or dot
// touches its front, no digit its back, and a dot behind it may not carry a
// digit. A dot with nothing behind it is a period, and the card is still a
// card. Discovery and replacement share this one rule, so the digits of a
// learned card pass through untouched inside a number too.
func notInNumber(s string, a, b int) bool {
	if a > 0 {
		if c := s[a-1]; c == '.' || (c >= '0' && c <= '9') {
			return false
		}
	}
	if b < len(s) {
		switch c := s[b]; {
		case c >= '0' && c <= '9':
			return false
		case c == '.' && b+1 < len(s) && s[b+1] >= '0' && s[b+1] <= '9':
			return false
		}
	}
	return true
}

// personalEmail drops addresses that name no person: placeholders, no-reply
// senders and git's GitHub-hidden addresses, which every commit carries.
func personalEmail(v string) bool {
	l := strings.ToLower(v)
	at := strings.LastIndexByte(l, '@')
	local, domain := l[:at], l[at+1:]
	if strings.Contains(local, "noreply") || strings.Contains(local, "no-reply") || local == "git" {
		return false
	}
	for _, d := range []string{"example.com", "example.org", "example.net", "users.noreply.github.com", "localhost"} {
		if domain == d || strings.HasSuffix(domain, "."+d) {
			return false
		}
	}
	return notTemplate(v)
}

// fetchRE is a command whose whole output is a password: one simple command
// (no pipe, list or redirect) from a password manager. Its one-line output is
// masked as written.
var fetchRE = regexp.MustCompile(`^\s*(?:[A-Za-z_][A-Za-z0-9_]*=\S*\s+)*(?:` +
	`op\s+read\b|op\s+item\s+get\b[^;&|<>]*--(?:fields|reveal)\b|` +
	`security\s+find-(?:generic|internet)-password\b[^;&|<>]*\s-w\b|` +
	`bw\s+get\s+(?:password|totp)\b|(?:go)?pass\s+show\b)[^;&|<>]*$`)

var placeholderRE = regexp.MustCompile(`\{\{([A-Z_]+)_([a-z2-7]{12})\}\}`)

// placeholderPrefixRE is a text end that may be the start of a placeholder a
// stream split across two events.
var placeholderPrefixRE = regexp.MustCompile(`\{(?:\{(?:[A-Z_]*(?:_[a-z2-7]{0,12}\}?)?)?)?$`)

type masker struct {
	key      []byte
	commands *regexp.Regexp // the profile's own password commands, beside fetchRE

	mu     sync.Mutex
	values map[string]string // placeholder -> value
	known  map[string]string // value -> placeholder
}

func newMasker(key []byte, commands string) (*masker, error) {
	m := &masker{key: key, values: map[string]string{}, known: map[string]string{}}
	if commands = strings.TrimSpace(commands); commands != "" {
		re, err := regexp.Compile(commands)
		if err != nil {
			return nil, fmt.Errorf("CCMORPH_MASK_COMMANDS: %w", err)
		}
		m.commands = re
	}
	return m, nil
}

// maskKey is the install's placeholder key, made on first use: placeholders
// stay the same across relaunches, so a resumed session's cache still holds.
// The key file is never seen half-written: it is written whole to a temp file
// and linked into place, so two launches starting together both come up.
func maskKey() ([]byte, error) {
	dir := paths.StateDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "mask.key")
	key, err := paths.ReadRegularFile(path)
	if err == nil && len(key) == 0 {
		// An empty file holds no key: a crash or a racing first launch left
		// it. Replace it rather than refuse every launch after it.
		os.Remove(path)
		err = os.ErrNotExist
	}
	if errors.Is(err, os.ErrNotExist) {
		key, err = newMaskKey(dir, path)
	}
	if err != nil {
		return nil, err
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("%s is not a masking key; delete it to make a new one", path)
	}
	return key, nil
}

// newMaskKey writes a fresh key to a temp file, then links it into place: the
// name only ever appears with the whole key in it.
func newMaskKey(dir, path string) ([]byte, error) {
	f, err := os.CreateTemp(dir, "mask.key.*")
	if err != nil {
		return nil, err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	key := make([]byte, 32)
	rand.Read(key)
	_, werr := f.Write(key)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		return nil, werr
	}
	switch err := link(tmp, path); {
	case err == nil:
		return key, nil
	case errors.Is(err, os.ErrExist):
		// Another launch won the race: its key is the install's.
		return paths.ReadRegularFile(path)
	default:
		// A filesystem without hard links: rename is atomic too.
		if rerr := os.Rename(tmp, path); rerr != nil {
			return nil, rerr
		}
		return key, nil
	}
}

func (m *masker) learn(value, kind string) {
	if utf8.RuneCountInString(value) < minMasked {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.known[value]; ok {
		return
	}
	mac := hmac.New(sha256.New, m.key)
	mac.Write([]byte(value))
	tag := strings.ToLower(base32.StdEncoding.EncodeToString(mac.Sum(nil)))[:12]
	ph := "{{" + kind + "_" + tag + "}}"
	m.values[ph] = value
	m.known[value] = ph
}

func (m *masker) find(s string, skipBarePhone bool) {
	initMaskRules()
	ids := protectedID.FindAllStringIndex(s, -1)
	var hooks [][]int
	visitMaskMatches(s, hookRules, nil, false, func(_, a, b int, kind string) {
		m.learn(s[a:b], kind)
		hooks = append(hooks, []int{a, b})
	})
	m.findVendorKeys(s)
	visitMaskMatches(s, additionalMaskRules, ids, skipBarePhone, func(_, a, b int, kind string) {
		m.learn(s[a:b], kind)
	})
	m.findIBANs(s, ids)
	visitMaskMatches(s, maskRules, ids, false, func(start, a, b int, kind string) {
		if !overlapsHook(hooks, a, b) && legacyMaskMatch(s, start, a, b) {
			m.learn(s[a:b], kind)
		}
	})
}

func visitMaskMatches(s string, rules []maskRule, ids [][]int, skipBarePhone bool, visit func(start, a, b int, kind string)) {
	for _, r := range rules {
		if skipBarePhone && r.kind == "PHONE" {
			continue
		}
		for _, loc := range r.re.FindAllStringSubmatchIndex(s, -1) {
			a, b := loc[0], loc[1]
			if len(loc) >= 4 && loc[2] >= 0 {
				a, b = loc[2], loc[3]
			}
			if (len(ids) == 0 || !partialID(ids, a, b)) && validMaskMatch(r, s, a, b) {
				visit(loc[0], a, b, r.kind)
			}
		}
	}
}

func validMaskMatch(r maskRule, s string, a, b int) bool {
	return (r.edge == nil || r.edge(s, a, b)) && (r.ok == nil || r.ok(s[a:b]))
}

func legacyMaskMatch(s string, start, a, b int) bool {
	v := s[a:b]
	if a > start && (unsure(s[start:a], v) || protectedID.MatchString(v) && isMetadataLabel(s[start:a])) {
		return false
	}
	return !wordsRE.MatchString(v) || !proseRE.MatchString(s[b:]) || a > start && s[a-1] == '='
}

// A generic assignment can swallow the rest of a webhook URL, including
// unrelated query arguments. Prefer the precise webhook token span.
func overlapsHook(hooks [][]int, a, b int) bool {
	for _, h := range hooks {
		if a < h[1] && b > h[0] && (a != h[0] || b != h[1]) {
			return true
		}
	}
	return false
}

// Context-sensitive values need a leftmost-longest scan instead of an
// unconditional replacement. The same scan protects IDs from learned pieces.
type maskPass struct {
	r          *strings.Replacer
	first      [256][]learned
	contextual bool
}

type learned struct {
	v, ph     string
	edge      func(s string, a, b int) bool
	barePhone bool
}

func (p *maskPass) replace(s string, skipBarePhone bool) string {
	out := p.r.Replace(s)
	if out == s {
		return s
	}
	initMaskRules()
	ids := protectedID.FindAllStringIndex(s, -1)
	if !p.contextual && len(ids) == 0 {
		return out
	}
	var b strings.Builder
	last := 0
	for i := 0; i < len(s); {
		l, ok := p.at(s, i, ids, skipBarePhone)
		if !ok {
			i++
			continue
		}
		b.WriteString(s[last:i])
		b.WriteString(l.ph)
		i += len(l.v)
		last = i
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

// at returns the longest learned value at i that is safe in context.
func (p *maskPass) at(s string, i int, ids [][]int, skipBarePhone bool) (learned, bool) {
	for _, l := range p.first[s[i]] {
		end := i + len(l.v)
		if !(skipBarePhone && l.barePhone) && strings.HasPrefix(s[i:], l.v) && !partialID(ids, i, end) && (l.edge == nil || l.edge(s, i, end)) {
			return l, true
		}
	}
	return learned{}, false
}

// pass builds this request's masking pass.
func (m *masker) pass() *maskPass {
	m.mu.Lock()
	defer m.mu.Unlock()
	vals := make([]string, 0, len(m.known))
	for v := range m.known {
		vals = append(vals, v)
	}
	sort.Slice(vals, func(i, j int) bool { return len(vals[i]) > len(vals[j]) })
	p := &maskPass{}
	pairs := make([]string, 0, 2*len(vals))
	for _, v := range vals {
		ph := m.known[v]
		var edge func(string, int, int) bool
		barePhone := strings.HasPrefix(ph, "{{PHONE_") && len(v) == 11 && v[0] == '1'
		switch {
		case strings.HasPrefix(ph, "{{"+cardKind+"_"):
			edge = notInNumber
		case barePhone:
			edge = barePhoneAt
		}
		p.contextual = p.contextual || edge != nil
		p.first[v[0]] = append(p.first[v[0]], learned{v, ph, edge, barePhone})
		pairs = append(pairs, v, ph)
	}
	p.r = strings.NewReplacer(pairs...)
	return p
}

// target is one string of a request that goes through masking; fetched is the
// output of a password command, masked whole.
type target struct {
	sp            Span
	s             string
	fetched       bool
	skipBarePhone bool
}

// requestTargets are the strings of a Messages request that carry what the
// session read or wrote: system text, message text, tool input and tool
// results. Ids, signatures, thinking, images and documents are left alone.
// ok is false for a body too deep to read.
type requestTargets struct {
	b       []byte
	m       *masker
	fetches map[string]bool // tool_use ids whose command prints a password
	out     []target
	tooDeep bool
}

func (t *requestTargets) addString(sp Span, fetched bool) {
	if s, ok := StringOf(t.b, sp); ok && s != "" {
		t.out = append(t.out, target{sp: sp, s: s, fetched: fetched})
	}
}

// leaves adds every string under the value at sp (tool input).
func (t *requestTargets) leaves(sp Span, depth int, field string) {
	if depth > maxDepth {
		t.tooDeep = true
		return
	}
	switch t.b[sp.Start] {
	case '"':
		if s, ok := StringOf(t.b, sp); ok && s != "" {
			v := strings.TrimSpace(s)
			skip := field != "" && len(v) == 11 && strings.HasPrefix(v, "1") && digitsRE.MatchString(v) && !phoneFieldName(field)
			t.out = append(t.out, target{sp: sp, s: s, skipBarePhone: skip})
		}
	case '{':
		ms := Object(t.b, sp.Start)
		for _, mb := range ms {
			t.leaves(mb.Value, depth+1, mb.Key)
		}
	case '[':
		es := Array(t.b, sp.Start)
		for _, e := range es {
			t.leaves(e, depth+1, field)
		}
	}
}

// content adds the text of a content value: a string or a list of blocks.
func (t *requestTargets) content(sp Span, fetched bool, depth int) {
	if depth > maxDepth {
		t.tooDeep = true
		return
	}
	switch t.b[sp.Start] {
	case '"':
		t.addString(sp, fetched)
	case '[':
		es := Array(t.b, sp.Start)
		for _, e := range es {
			if t.b[e.Start] == '{' {
				t.block(e, fetched, depth+1)
			}
		}
	}
}

func (t *requestTargets) block(sp Span, fetched bool, depth int) {
	ms := Object(t.b, sp.Start)
	typ := ""
	if v, ok := FindMember(ms, "type"); ok {
		typ, _ = StringOf(t.b, v)
	}
	switch typ {
	case "text":
		if v, ok := FindMember(ms, "text"); ok {
			t.addString(v, fetched)
		}
	case "tool_use", "server_tool_use":
		if v, ok := FindMember(ms, "input"); ok {
			t.leaves(v, depth+1, "")
		}
	case "tool_result":
		v, ok := FindMember(ms, "content")
		if !ok {
			return
		}
		id := ""
		if idv, ok := FindMember(ms, "tool_use_id"); ok {
			id, _ = StringOf(t.b, idv)
		}
		// a failed fetch prints an error, not a password
		failed := false
		if e, ok := FindMember(ms, "is_error"); ok {
			failed = string(t.b[e.Start:e.End]) == "true"
		}
		t.content(v, t.fetches[id] && !failed, depth+1)
	}
}

// commandOf is a tool_use block's input.command, if it has one.
func commandOf(b []byte, sp Span) (id, command string) {
	ms := Object(b, sp.Start)
	if v, ok := FindMember(ms, "type"); !ok {
		return "", ""
	} else if typ, _ := StringOf(b, v); typ != "tool_use" {
		return "", ""
	}
	if v, ok := FindMember(ms, "id"); ok {
		id, _ = StringOf(b, v)
	}
	in, ok := FindMember(ms, "input")
	if !ok || b[in.Start] != '{' {
		return id, ""
	}
	ims := Object(b, in.Start)
	if v, ok := FindMember(ims, "command"); ok {
		command, _ = StringOf(b, v)
	}
	return id, command
}

func (m *masker) fetches(command string) bool {
	return fetchRE.MatchString(command) || (m.commands != nil && m.commands.MatchString(command))
}

func (t *requestTargets) collectFetches(turns []Span) {
	body := t.b
	for _, turn := range turns {
		if body[turn.Start] != '{' {
			continue
		}
		tms := Object(body, turn.Start)
		c, ok := FindMember(tms, "content")
		if !ok || body[c.Start] != '[' {
			continue
		}
		blocks := Array(body, c.Start)
		for _, bl := range blocks {
			if body[bl.Start] != '{' {
				continue
			}
			if id, cmd := commandOf(body, bl); id != "" && cmd != "" && t.m.fetches(cmd) {
				t.fetches[id] = true
			}
		}
	}
}

func (m *masker) maskEdits(targets []target) ([]Edit, map[string]int) {
	p := m.pass()
	var edits []Edit
	seen := map[string]string{}
	for _, tg := range targets {
		ns := p.replace(tg.s, tg.skipBarePhone)
		if ns == tg.s {
			continue
		}
		edits = append(edits, Edit{Start: tg.sp.Start, End: tg.sp.End, IsText: true, Text: []byte(ns)})
		for _, g := range placeholderRE.FindAllStringSubmatch(ns, -1) {
			seen[g[0]] = g[1]
		}
	}
	if len(edits) == 0 {
		return nil, nil
	}
	masked := map[string]int{}
	for _, kind := range seen {
		masked[kind]++
	}
	return edits, masked
}

// maskRequest is body with every secret in it replaced by its placeholder, and
// how many distinct values of each kind it masked. ok is false when the body
// cannot be read: the caller then sends nothing. d is the caller's parse of
// the body; nil is an unreadable body.
func (m *masker) maskRequest(d *doc) (out []byte, masked map[string]int, ok bool) {
	if d == nil {
		return nil, nil, false
	}
	body := d.b
	t := &requestTargets{b: body, m: m, fetches: map[string]bool{}}
	var turns []Span
	if msgs, hasMsgs := d.last("messages"); hasMsgs && body[msgs.Start] == '[' {
		turns = Array(body, msgs.Start)
	}
	t.collectFetches(turns)
	if sys, ok := d.last("system"); ok {
		t.content(sys, false, 1)
	}
	for _, turn := range turns {
		if body[turn.Start] == '{' {
			tms := Object(body, turn.Start)
			if c, ok := FindMember(tms, "content"); ok {
				t.content(c, false, 2)
			}
		}
	}
	if t.tooDeep {
		return nil, nil, false
	}
	for _, tg := range t.out {
		if v := strings.TrimSpace(tg.s); tg.fetched && v != "" && !strings.Contains(v, "\n") {
			m.learn(v, "PASSWORD")
		}
		m.find(tg.s, tg.skipBarePhone)
	}
	edits, masked := m.maskEdits(t.out)
	if len(edits) == 0 {
		return body, nil, true
	}
	sort.Slice(edits, func(i, j int) bool { return edits[i].Start < edits[j].Start })
	out, ok = encodeBody(body, edits)
	if !ok {
		return nil, nil, false
	}
	return out, masked, true
}

// restore puts each known placeholder in s back; quoted is for text that sits
// inside a JSON string (a streamed tool input), where the value goes escaped.
func (m *masker) restore(s string, quoted bool) string {
	if !strings.Contains(s, "{{") {
		return s
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return placeholderRE.ReplaceAllStringFunc(s, func(ph string) string {
		v, ok := m.values[ph]
		if !ok {
			return ph
		}
		if quoted {
			q := Quote(v)
			return string(q[1 : len(q)-1])
		}
		return v
	})
}

var (
	placeholderBytes = []byte("{{")
	deltaTypeBytes   = []byte(`"content_block_delta"`)
)

// restoreBody is a JSON reply with its placeholders put back, outside thinking.
func (m *masker) restoreBody(b []byte, spaced bool) []byte {
	if !bytes.Contains(b, placeholderBytes) || !validJSON(b) {
		return b
	}
	var edits []Edit
	m.collectRestoreEdits(b, skipWS(b, 0), 0, false, &edits)
	if len(edits) == 0 {
		return b
	}
	out, ok := (&canon{ascii: true, spaced: spaced}).encode(b, edits)
	if !ok {
		return b
	}
	return out
}

func (m *masker) collectRestoreEdits(b []byte, i, depth int, input bool, edits *[]Edit) {
	if depth > maxDepth {
		return
	}
	switch b[i] {
	case '"':
		end := paths.ScanJSONString(b, i)
		if s, _ := StringOf(b, Span{i, end}); strings.Contains(s, "{{") {
			if ns := m.restore(s, false); ns != s {
				*edits = append(*edits, Edit{Start: i, End: end, IsText: true, Text: []byte(ns)})
			}
		}
	case '{':
		m.collectRestoreObjectEdits(b, i, depth, input, edits)
	case '[':
		es := Array(b, i)
		for _, e := range es {
			m.collectRestoreEdits(b, e.Start, depth+1, input, edits)
		}
	}
}

func (m *masker) collectRestoreObjectEdits(b []byte, i, depth int, input bool, edits *[]Edit) {
	ms := Object(b, i)
	typ := ""
	if v, ok := FindMember(ms, "type"); ok {
		typ, _ = StringOf(b, v)
	}
	// Outside tool input a thinking block keeps its placeholders, so a replayed
	// block still matches its signature. Inside tool input the masking side
	// reaches every leaf, so the restorer does too.
	if !input && (typ == "thinking" || typ == "redacted_thinking") {
		return
	}
	tool := typ == "tool_use" || typ == "server_tool_use"
	for _, mb := range ms {
		m.collectRestoreEdits(b, mb.Value.Start, depth+1, input || (tool && mb.Key == "input"), edits)
	}
}

// maskedJSON is the usage row's "masked" member: distinct values by kind.
func maskedJSON(masked map[string]int) string {
	kinds := make([]string, 0, len(masked))
	for k := range masked {
		kinds = append(kinds, k)
	}
	sort.Strings(kinds)
	var sb strings.Builder
	sb.WriteByte('{')
	for i, k := range kinds {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteString(`"` + k + `":` + strconv.Itoa(masked[k]))
	}
	sb.WriteByte('}')
	return sb.String()
}

// --- streamed replies -------------------------------------------------------------

type lineSource interface {
	readline() ([]byte, error)
	hasBuffered() bool                    // a line is ready without any upstream read
	inHand() (lines [][]byte, cut []byte) // takes what is already read, never reading
}

// unmaskStream is an SSE reply with its placeholders put back in text and tool
// input deltas. It works an event at a time; a delta whose text ends in what may
// be the start of a placeholder is held and joined to the next delta of its
// block, so a placeholder split across two events is put back whole (a ping,
// a comment or an unknown event between the halves does not end the join).
// Nothing is
// added or dropped: the text the client assembles is the reply's, restored.
type unmaskStream struct {
	src   lineSource
	m     *masker
	out   [][]byte
	event [][]byte
	held  *heldDelta
	err   error
}

type heldDelta struct {
	lines       [][]byte
	index       int
	field, text string
	quoted      bool
}

// inHand takes the lines already restored, the event still gathering, then
// the lines its source has read and not yet handed on, and the source's cut
// line start (never relayed as read; see thinkingStream.inHand). It never
// reads.
func (u *unmaskStream) inHand() (lines [][]byte, cut []byte) {
	lines, cut = u.src.inHand()
	lines = append(append(u.out, u.event...), lines...)
	u.out, u.event = nil, nil
	return lines, cut
}

// terminalData reports a data line that carries a terminal event. The reply
// ends at it, so its event is restored and handed on at once instead of
// waiting for the blank line that closes it, which the upstream may never
// send; the relay takes the rest of the event already read through inHand.
func terminalData(line []byte) bool {
	_, payload, _, isData := dataPayload(line)
	if !isData || !containsAny(payload, terminalNeedles) {
		return false
	}
	d := parseDoc(payload)
	if d == nil {
		return false
	}
	kind, _ := d.str("type")
	return terminalEvent(kind)
}

var terminalNeedles = [][]byte{[]byte(`"message_stop"`), []byte(`"error"`)}

// Inner lines may form an incomplete event or a delta held for restoration.
func (u *unmaskStream) hasBuffered() bool { return len(u.out) > 0 }

func (u *unmaskStream) readline() ([]byte, error) {
	for len(u.out) == 0 {
		if u.err != nil {
			// A final event with no closing blank line is the reply's too:
			// it goes through the same restore as any other.
			if ev := u.event; len(ev) > 0 {
				u.event = nil
				u.process(ev)
			}
			u.flush()
			if len(u.out) == 0 {
				return nil, u.err
			}
			break
		}
		line, err := u.src.readline()
		if err != nil {
			u.err = err
			continue
		}
		u.event = append(u.event, line)
		if len(bytes.TrimRight(line, "\r\n")) == 0 || terminalData(line) {
			ev := u.event
			u.event = nil
			u.process(ev)
		}
	}
	line := u.out[0]
	u.out = u.out[1:]
	return line, nil
}

// deltaOf is the event's text delta: its index, field and text.
func deltaOf(ev [][]byte) (line int, d *doc, index int, field, text string, ok bool) {
	for i, l := range ev {
		_, payload, _, isData := dataPayload(l)
		if !isData || !bytes.Contains(payload, deltaTypeBytes) {
			continue
		}
		d = parseDoc(payload)
		if d == nil {
			return 0, nil, 0, "", "", false
		}
		if typ, _ := d.str("type"); typ != "content_block_delta" {
			return 0, nil, 0, "", "", false
		}
		index, ok = blockIndex(d)
		ds, has := d.last("delta")
		if !ok || !has || d.b[ds.Start] != '{' {
			return 0, nil, 0, "", "", false
		}
		dms := Object(d.b, ds.Start)
		for _, f := range []string{"text", "partial_json"} {
			if v, has := FindMember(dms, f); has {
				if s, isStr := StringOf(d.b, v); isStr {
					return i, d, index, f, s, true
				}
			}
		}
		return 0, nil, 0, "", "", false
	}
	return 0, nil, 0, "", "", false
}

func (u *unmaskStream) process(ev [][]byte) {
	at, d, index, field, text, ok := deltaOf(ev)
	if !ok {
		// Only an event that can end the block flushes a held half-delta. A
		// ping, an SSE comment and an event type this shim does not know say
		// nothing about the block, so the other half may still come.
		if u.held != nil && !blockEnd(ev) {
			u.out = append(u.out, ev...)
			return
		}
		u.flush()
		u.out = append(u.out, ev...)
		return
	}
	if h := u.held; h != nil {
		u.held = nil
		if h.index == index && h.field == field {
			text = h.text + text
		} else {
			u.emit(h.lines, h.text, h.field, h.quoted, -1, nil)
		}
	}
	quoted := field == "partial_json"
	if placeholderPrefixRE.MatchString(text) {
		u.held = &heldDelta{lines: ev, index: index, field: field, text: text, quoted: quoted}
		return
	}
	u.emit(ev, text, field, quoted, at, d)
}

// blockEnd reports an event after which a held half-delta cannot be completed:
// the block started or ended, the message moved on, or an error arrived. A
// ping, a comment-only event and an unknown event type leave it waiting.
func blockEnd(ev [][]byte) bool {
	for _, l := range ev {
		_, payload, _, isData := dataPayload(l)
		if !isData {
			continue
		}
		d := parseDoc(payload)
		if d == nil {
			return true
		}
		switch typ, _ := d.str("type"); typ {
		case "content_block_start", "content_block_stop", "message_delta", "message_stop", "error":
			return true
		}
	}
	return false
}

func (u *unmaskStream) flush() {
	if h := u.held; h != nil {
		u.held = nil
		u.emit(h.lines, h.text, h.field, h.quoted, -1, nil)
	}
}

// emit writes the event with its delta's text set to text, restored.
func (u *unmaskStream) emit(ev [][]byte, text, field string, quoted bool, at int, d *doc) {
	if d == nil {
		at, d, _, _, _, _ = deltaOf(ev)
	}
	ds, _ := d.last("delta")
	dms := Object(d.b, ds.Start)
	sp, _ := FindMember(dms, field)
	orig, _ := StringOf(d.b, sp)
	text = u.m.restore(text, quoted)
	if text == orig {
		u.out = append(u.out, ev...)
		return
	}
	payload, ok := (&canon{ascii: true}).encode(d.b, []Edit{{Start: sp.Start, End: sp.End, IsText: true, Text: []byte(text)}})
	if !ok {
		u.out = append(u.out, ev...)
		return
	}
	prefix, _, eol, _ := dataPayload(ev[at])
	lines := append([][]byte{}, ev...)
	lines[at] = append(append(append([]byte{}, prefix...), payload...), eol...)
	u.out = append(u.out, lines...)
}
