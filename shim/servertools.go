package shim

import (
	"net/url"
	"strings"

	"github.com/akleizor/ccmorph/netroute"
	"github.com/akleizor/ccmorph/ordjson"
)

// Anthropic's server tools (web search, the advisor) are typed declarations
// with no input_schema. Only api.anthropic.com can serve them; another
// endpoint refuses the whole request for the missing input_schema. A
// non-first-party target therefore receives the body without them, without
// their server_tool_use / server tool result history, and without a
// tool_choice that named one.

// DropServerTools removes those server tools from p and reports whether p
// changed. It is the one rule the launcher's agent proxy and the gateway shim
// share.
func DropServerTools(p *ordjson.Obj) bool {
	return dropServerToolsObj(p, false)
}

func dropServerToolsObj(p *ordjson.Obj, keepAdvisor bool) bool {
	changed := false
	if l, ok := objField(p, "tools").([]any); ok {
		kept := l[:0:0]
		for _, t := range l {
			if m, ok := t.(*ordjson.Obj); ok && isServerToolDecl(m) {
				if !keepAdvisor || !isAdvisorToolDecl(m) {
					continue
				}
			}
			kept = append(kept, t)
		}
		if len(kept) != len(l) {
			p.Set("tools", kept)
			changed = true
		}
	}
	changed = dropServerToolHistory(p, keepAdvisor) || changed
	changed = sanitizeToolChoice(p) || changed
	return changed
}

func isAdvisorToolDecl(m *ordjson.Obj) bool {
	typ, ok := objStr(m, "type")
	return ok && strings.HasPrefix(typ, "advisor_")
}

func isServerToolDecl(m *ordjson.Obj) bool {
	if objField(m, "input_schema") != nil {
		return false
	}
	typ, ok := m.Get("type")
	if !ok || typ == nil {
		return false
	}
	return typ != "custom"
}

// dropServerToolHistory removes server tool blocks from message history, for
// an endpoint whose tools no longer declare them; true if it did.
func dropServerToolHistory(p *ordjson.Obj, keepAdvisor bool) bool {
	return filterServerToolBlocks(p, func(b *ordjson.Obj) bool {
		if !isServerToolBlock(b) {
			return false
		}
		return !keepAdvisor || !isAdvisorServerBlock(b)
	})
}

func isAdvisorServerBlock(b *ordjson.Obj) bool {
	t, _ := objStr(b, "type")
	if strings.HasPrefix(t, "advisor_") {
		return true
	}
	if t == "server_tool_use" {
		name, _ := objStr(b, "name")
		return name == "advisor"
	}
	return false
}

// serverToolBlockType reports whether t names a server tool's use or result
// block. A client tool's tool_use/tool_result pair is never one.
func serverToolBlockType(t string) bool {
	return strings.HasSuffix(t, "_tool_use") || strings.HasSuffix(t, "_tool_result")
}

func isServerToolBlock(b *ordjson.Obj) bool {
	t, _ := objStr(b, "type")
	return serverToolBlockType(t)
}

// filterServerToolBlocks removes blocks matching drop from messages. An
// emptied turn keeps a text placeholder because neither API accepts an empty
// message.
func filterServerToolBlocks(p *ordjson.Obj, drop func(*ordjson.Obj) bool) bool {
	changed := false
	for _, m := range objList(p, "messages") {
		msg, ok := m.(*ordjson.Obj)
		if !ok {
			continue
		}
		content, ok := objField(msg, "content").([]any)
		if !ok {
			continue
		}
		var kept []any
		for i, b := range content {
			if blk, ok := b.(*ordjson.Obj); ok && drop(blk) {
				if kept == nil {
					kept = make([]any, 0, len(content)-1)
					kept = append(kept, content[:i]...)
				}
				continue
			}
			if kept != nil {
				kept = append(kept, b)
			}
		}
		if kept == nil {
			continue
		}
		changed = true
		if len(kept) == 0 {
			kept = []any{serverToolPlaceholder()}
		}
		msg.Set("content", kept)
	}
	return changed
}

func serverToolPlaceholder() *ordjson.Obj {
	o := ordjson.New()
	o.Set("type", "text")
	o.Set("text", ".")
	return o
}

// sanitizeToolChoice drops a tool_choice that cannot name a tool the body now
// declares: type "tool" whose name is not there, or type "any" with no tools
// left. "none" and the default stay valid with no tools. True if it dropped it.
func sanitizeToolChoice(p *ordjson.Obj) bool {
	tc := objChild(p, "tool_choice")
	if tc == nil {
		return false
	}
	typ, _ := objStr(tc, "type")
	if typ != "tool" && typ != "any" {
		return false
	}
	names := map[string]bool{}
	for _, t := range objList(p, "tools") {
		if m, ok := t.(*ordjson.Obj); ok {
			if n, ok := objStr(m, "name"); ok {
				names[n] = true
			}
		}
	}
	if typ == "tool" {
		if name, _ := objStr(tc, "name"); name != "" && names[name] {
			return false
		}
	}
	if len(names) > 0 && typ == "any" {
		return false
	}
	return objDel(p, "tool_choice")
}

func objField(o *ordjson.Obj, k string) any {
	v, _ := o.Get(k)
	return v
}

func objStr(o *ordjson.Obj, k string) (string, bool) {
	v, _ := o.Get(k)
	s, ok := v.(string)
	return s, ok
}

func objChild(o *ordjson.Obj, k string) *ordjson.Obj {
	v, _ := o.Get(k)
	c, _ := v.(*ordjson.Obj)
	return c
}

func objList(o *ordjson.Obj, k string) []any {
	v, _ := o.Get(k)
	l, _ := v.([]any)
	return l
}

func objDel(o *ordjson.Obj, k string) bool {
	if !o.Has(k) {
		return false
	}
	o.Delete(k)
	return true
}

// firstParty reports whether the endpoint that ultimately receives the
// request is Anthropic's own API. The adapter's translator route fronts a
// loopback translator, so its route spec's upstream names the real endpoint;
// a shim started without a route uses its own Target.
func (s *Server) firstParty() bool {
	target := s.Target
	if s.Routes != nil && s.Routes.upstream != "" {
		target = s.Routes.upstream
	}
	u, err := url.Parse(target)
	if err != nil {
		return false
	}
	return netroute.IsFirstPartyHost(u.Hostname())
}

// dropServerTools rewrites body without its Anthropic server tools when a
// non-first-party target would refuse them. The fast span scan leaves every
// ordinary body byte-identical and parsed no extra time.
func (s *Server) dropServerTools(body []byte, d *doc) ([]byte, *doc) {
	if !serverToolBodyNeedsDrop(body, d) {
		return body, d
	}
	v, err := ordjson.Parse(body)
	p, ok := v.(*ordjson.Obj)
	if err != nil || !ok || !dropServerToolsObj(p, s.policy.KeepAdvisor) {
		return body, d
	}
	out := ordjson.Marshal(p, false)
	return out, reparse(out, d)
}

// serverToolBodyNeedsDrop reports whether body carries a server tool the
// non-first-party rewrite removes. It reads the spans the request was already
// parsed into, so untouched bodies keep their exact bytes and parse count.
func serverToolBodyNeedsDrop(b []byte, d *doc) bool {
	if d == nil {
		return false
	}
	if tsp, ok := lastMember(d.ms, "tools"); ok && b[tsp.Start] == '[' {
		decls, _ := Array(b, tsp.Start)
		for _, sp := range decls {
			if serverToolSpan(b, sp) {
				return true
			}
		}
	}
	return messagesHaveServerTool(b, d)
}

func messagesHaveServerTool(b []byte, d *doc) bool {
	msp, ok := lastMember(d.ms, "messages")
	if !ok || b[msp.Start] != '[' {
		return false
	}
	msgs, _ := Array(b, msp.Start)
	for _, msg := range msgs {
		if msgHasServerToolBlock(b, msg) {
			return true
		}
	}
	return false
}

func msgHasServerToolBlock(b []byte, msg Span) bool {
	if b[msg.Start] != '{' {
		return false
	}
	ms, _ := Object(b, msg.Start)
	csp, ok := lastMember(ms, "content")
	if !ok || b[csp.Start] != '[' {
		return false
	}
	blocks, _ := Array(b, csp.Start)
	for _, blk := range blocks {
		if b[blk.Start] != '{' {
			continue
		}
		bms, _ := Object(b, blk.Start)
		bsp, ok := lastMember(bms, "type")
		if !ok {
			continue
		}
		if typ, ok := str(b, bsp); ok && serverToolBlockType(typ) {
			return true
		}
	}
	return false
}

// serverToolSpan reports whether the value at sp is a typed server-tool
// declaration: type present and not "custom", input_schema absent or null.
func serverToolSpan(b []byte, sp Span) bool {
	if b[sp.Start] != '{' {
		return false
	}
	ms, _ := Object(b, sp.Start)
	if isp, ok := lastMember(ms, "input_schema"); ok && !isJSONNull(b, isp) {
		return false
	}
	tsp, ok := lastMember(ms, "type")
	if !ok || isJSONNull(b, tsp) {
		return false
	}
	if t, ok := str(b, tsp); ok && t == "custom" {
		return false
	}
	return true
}

func isJSONNull(b []byte, sp Span) bool {
	return sp.End-sp.Start == 4 && string(b[sp.Start:sp.End]) == "null"
}
