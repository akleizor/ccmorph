// Package quirks is the stock shim's gateway quirks: the
// request repairs and header rules that any Anthropic-compatible gateway may need.
// Each rule is decided by the request's structure or the HTTP status code, never
// by a gateway's error text. A custom build calls FromEnv and wraps the hooks it
// returns before handing them to shim.Main.
//
// Profile env (read by FromEnv):
//
//	CCMORPH_AFFINITY_HEADER=<name>   header that carries the Claude Code session id
//	CCMORPH_USER_AGENT=<template>    outbound User-Agent; {version} is the client's claude-cli version
//	CCMORPH_TRANSLATOR_CHAT_MODELS=<ids>        comma-separated chat-path model ids
//	CCMORPH_TRANSLATOR_CHAT_MODELS_FILE=<path>  the same ids in a file, reread on each resend
//	CCMORPH_QUIRKS=off               no hooks at all: the shim passes requests through untouched
//
// On by default: dangling tool_reference repair, malformed/mismatched base64
// image repair, and one resend without thinking blocks after a 400 on
// POST /v1/messages.
package quirks

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/akleizor/ccmorph/shim"
	"github.com/akleizor/ccmorph/util/modelid"
)

var (
	headerName = regexp.MustCompile(`^[A-Za-z0-9-]+$`)
	cliVersion = regexp.MustCompile(`claude-cli/(\d+\.\d+\.\d+)`)
	bareSemver = regexp.MustCompile(`^\s*(\d+\.\d+\.\d+)`)
)

// FromEnv builds the hooks from the profile env. A bad setting is an error the
// caller must surface at startup, never mid-flight.
func FromEnv() (shim.Hooks, error) { return FromGetenv(os.Getenv) }

// FromGetenv is FromEnv over any lookup, for the adapter that runs the shim in its own process.
func FromGetenv(getenv func(string) string) (shim.Hooks, error) {
	if strings.TrimSpace(getenv("CCMORPH_QUIRKS")) == "off" {
		return shim.Hooks{}, nil
	}
	h, err := build(getenv("CCMORPH_AFFINITY_HEADER"), getenv("CCMORPH_USER_AGENT"))
	if err != nil {
		return shim.Hooks{}, err
	}
	chat := modelSet(getenv("CCMORPH_TRANSLATOR_CHAT_MODELS"))
	file := strings.TrimSpace(getenv("CCMORPH_TRANSLATOR_CHAT_MODELS_FILE"))
	if len(chat) > 0 || file != "" {
		h.ResendBody = func(request, _ []byte) []byte { return stripThinking(request, chatNow(chat, file)) }
	}
	return h, nil
}

// chatNow is the translator's chat-path model set: the launch-time list plus the
// ids in file, which the adapter rewrites whenever it renders its config or
// prepares a model mid-session, so a shim that started before that model was
// classified still keeps its carrier.
func chatNow(static map[string]bool, file string) map[string]bool {
	if file == "" {
		return static
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return static
	}
	set := modelSet(string(b))
	for m := range static {
		set[m] = true
	}
	return set
}

// modelSet is a comma-, space- or newline-separated list of model ids as a set,
// each under the one window-marker strip the request side uses, so a listed id
// and the id the client sends agree whichever side carries the marker.
func modelSet(list string) map[string]bool {
	set := map[string]bool{}
	for _, m := range strings.FieldsFunc(list, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t' || r == '\n' || r == '\r'
	}) {
		if m != "" {
			set[modelid.TrimWindowMarker(m)] = true
		}
	}
	return set
}

func build(affinity, uaTemplate string) (shim.Hooks, error) {
	affinity = strings.TrimSpace(affinity)
	uaTemplate = strings.TrimSpace(uaTemplate)
	if affinity != "" && !headerName.MatchString(affinity) {
		return shim.Hooks{}, fmt.Errorf("CCMORPH_AFFINITY_HEADER must be a header name of [A-Za-z0-9-], got %q", affinity)
	}
	h := shim.Hooks{RepairRequest: repairRequest, ResendBody: resendWithoutThinking}
	if affinity != "" {
		h.OutboundHeaders = func(hd http.Header, session string) {
			if session != "" {
				for k := range hd {
					if strings.EqualFold(k, affinity) {
						delete(hd, k)
					}
				}
				hd.Set(affinity, session)
			}
		}
	}
	if uaTemplate != "" {
		h.UserAgent = func(client string) string {
			m := cliVersion.FindStringSubmatch(client)
			if m == nil {
				return client
			}
			return strings.ReplaceAll(uaTemplate, "{version}", m[1])
		}
		h.TranslatorUserAgent = func() string {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			out, err := exec.CommandContext(ctx, "claude", "--version").Output()
			if err != nil {
				return ""
			}
			m := bareSemver.FindSubmatch(out)
			if m == nil {
				return ""
			}
			return strings.ReplaceAll(uaTemplate, "{version}", string(m[1]))
		}
	}
	return h, nil
}

// --- JSON span helpers -------------------------------------------------------

func member(ms []shim.Member, key string) (shim.Span, bool) {
	for i := len(ms) - 1; i >= 0; i-- {
		if ms[i].Key == key {
			return ms[i].Value, true
		}
	}
	return shim.Span{}, false
}

func strOf(b []byte, s shim.Span) (string, bool) {
	if b[s.Start] != '"' {
		return "", false
	}
	return shim.Unquote(b[s.Start:s.End]), true
}

func isStr(b []byte, s shim.Span, want string) bool {
	v, ok := strOf(b, s)
	return ok && v == want
}

func objectAt(b []byte, s shim.Span) []shim.Member {
	if b[s.Start] != '{' {
		return nil
	}
	ms, _ := shim.Object(b, s.Start)
	return ms
}

func arrayAt(b []byte, s shim.Span) []shim.Span {
	if b[s.Start] != '[' {
		return nil
	}
	es, _ := shim.Array(b, s.Start)
	return es
}

// topObject is the body's top-level members, or false when it is not an object.
func topObject(b []byte) ([]shim.Member, bool) {
	i := 0
	for i < len(b) && (b[i] == ' ' || b[i] == '\t' || b[i] == '\n' || b[i] == '\r') {
		i++
	}
	if i >= len(b) || b[i] != '{' {
		return nil, false
	}
	ms, _ := shim.Object(b, i)
	return ms, true
}

// --- dangling tool_reference -------------------------------------------------

// declaredToolNames covers plain tools ({"name": ...}) and grouped toolsets
// ({"tools": [...]}). Deliberately depth 2: a deeper walk would read a `name`
// property inside an input_schema as a tool.
func declaredToolNames(b []byte, top []shim.Member) map[string]bool {
	names := map[string]bool{}
	add := func(ms []shim.Member) {
		if sp, ok := member(ms, "name"); ok {
			if n, isString := strOf(b, sp); isString {
				names[n] = true
			}
		}
	}
	tools, ok := member(top, "tools")
	if !ok {
		return names
	}
	for _, t := range arrayAt(b, tools) {
		ms := objectAt(b, t)
		add(ms)
		if sp, ok := member(ms, "tools"); ok {
			for _, m := range arrayAt(b, sp) {
				add(objectAt(b, m))
			}
		}
	}
	return names
}

func blockType(b []byte, ms []shim.Member) (string, bool) {
	sp, ok := member(ms, "type")
	if !ok {
		return "", false
	}
	return strOf(b, sp)
}

func textBlockEdit(sp shim.Span, text string) shim.Edit {
	return shim.Edit{
		Start: sp.Start,
		End:   sp.End,
		Raw:   append(append([]byte(`{"type":"text","text":`), shim.Quote(text)...), '}'),
	}
}

// repairRequest repairs structural request defects in one pass over messages:
//   - dangling tool_reference blocks inside tool_result whose tool_name is not
//     declared in tools become text blocks (otherwise the request gets a 400).
//   - malformed, truncated, or media_type-mismatched base64 image blocks in
//     messages or tool_result are fixed or replaced with a text placeholder so a
//     single broken image cannot brick every subsequent turn of a shim-fronted
//     session.
//
// Valid blocks and every other byte stay verbatim (preserving prompt cache).
func repairRequest(body []byte) ([]byte, bool) {
	if !bytes.Contains(body, []byte(`"image"`)) && !bytes.Contains(body, []byte(`"tool_reference"`)) {
		return nil, false
	}
	top, ok := topObject(body)
	if !ok {
		return nil, false
	}
	msgs, ok := member(top, "messages")
	if !ok {
		return nil, false
	}
	var known map[string]bool
	var edits []shim.Edit
	for _, m := range arrayAt(body, msgs) {
		blocks, ok := member(objectAt(body, m), "content")
		if !ok {
			continue
		}
		for _, block := range arrayAt(body, blocks) {
			ms := objectAt(body, block)
			typ, ok := blockType(body, ms)
			if !ok {
				continue
			}
			switch typ {
			case "image":
				if e, changed := repairImageBlock(body, block, ms); changed {
					edits = append(edits, e)
				}
			case "tool_result":
				repairToolResult(body, top, ms, &known, &edits)
			}
		}
	}
	if len(edits) == 0 {
		return nil, false
	}
	return shim.Apply(body, edits), true
}

func repairToolResult(body []byte, top, ms []shim.Member, known *map[string]bool, edits *[]shim.Edit) {
	content, ok := member(ms, "content")
	if !ok {
		return // string content carries no blocks
	}
	for _, inner := range arrayAt(body, content) {
		ims := objectAt(body, inner)
		it, ok := blockType(body, ims)
		if !ok {
			continue
		}
		switch it {
		case "image":
			if e, changed := repairImageBlock(body, inner, ims); changed {
				*edits = append(*edits, e)
			}
		case "tool_reference":
			if *known == nil {
				*known = declaredToolNames(body, top)
			}
			text := "[tool_reference]"
			if sp, ok := member(ims, "tool_name"); ok {
				if name, isString := strOf(body, sp); isString {
					if (*known)[name] {
						continue
					}
					text = "[tool_reference: " + name + "]"
				}
			}
			*edits = append(*edits, textBlockEdit(inner, text))
		}
	}
}

// --- thinking resend ---------------------------------------------------------

// carrierPrefix starts the signature of the thinking block in which the
// translator (akleizor/CLIProxyAPI from v8.0.76-akleizor.4) hands Claude Code a
// chat gateway's reasoning_details, Gemini's thought signatures among them, and
// reads them back from on the next request (#646).
const carrierPrefix = "cliproxy-reasoning-details:"

// resendWithoutThinking is the body to send once more after a 400: the request
// without thinking and redacted_thinking blocks in assistant turns (a gateway
// that spreads a conversation over backends cannot verify another's signatures).
// nil when the request carries none. The status code alone triggers it, so the
// response is not read: gateway 400 texts differ and some are opaque, and the
// request's structure is the only portable signal. An unrelated 400 therefore
// costs one speculative request at most; when the resend is refused too, the
// shim gives the client the first 400 (shim/server.go), so the real error is
// never replaced by the repair's own refusal.
func resendWithoutThinking(request, _ []byte) []byte { return stripThinking(request, nil) }

// stripThinking is resendWithoutThinking, except that when the request's model
// is in chat (the models the translator serves on its chat path, from
// CCMORPH_TRANSLATOR_CHAT_MODELS) the translator's carrier blocks stay: that
// route needs them back, and Gemini refuses a tool turn without them. Any other
// route strips them with the rest: a native Anthropic route rejects them.
func stripThinking(request []byte, chat map[string]bool) []byte {
	top, ok := topObject(request)
	if !ok {
		return nil
	}
	msgs, ok := member(top, "messages")
	if !ok {
		return nil
	}
	keepCarrier := false
	if sp, ok := member(top, "model"); ok {
		if m, isString := strOf(request, sp); isString {
			keepCarrier = chat[modelid.TrimWindowMarker(m)]
		}
	}
	var edits []shim.Edit
	for _, m := range arrayAt(request, msgs) {
		ms := objectAt(request, m)
		if sp, ok := member(ms, "role"); !ok || !isStr(request, sp, "assistant") {
			continue
		}
		content, ok := member(ms, "content")
		if !ok {
			continue
		}
		blocks := arrayAt(request, content)
		var kept [][]byte
		for _, b := range blocks {
			bm := objectAt(request, b)
			if sp, ok := member(bm, "type"); ok {
				t, _ := strOf(request, sp)
				if t == "redacted_thinking" || (t == "thinking" && !(keepCarrier && isCarrier(request, bm))) {
					continue
				}
			}
			kept = append(kept, request[b.Start:b.End])
		}
		if len(kept) == len(blocks) {
			continue
		}
		raw := []byte(`[{"type":"text","text":"."}]`) // an assistant turn may not be empty
		if len(kept) > 0 {
			raw = append(append([]byte{'['}, bytes.Join(kept, []byte{','})...), ']')
		}
		edits = append(edits, shim.Edit{Start: content.Start, End: content.End, Raw: raw})
	}
	if len(edits) == 0 {
		return nil
	}
	fmt.Fprintln(os.Stderr, "shim: upstream answered 400; resending once without thinking blocks")
	return shim.Apply(request, edits)
}

// isCarrier is a block whose signature is the translator's carrier.
func isCarrier(b []byte, block []shim.Member) bool {
	sp, ok := member(block, "signature")
	if !ok {
		return false
	}
	s, isString := strOf(b, sp)
	return isString && strings.HasPrefix(s, carrierPrefix)
}
