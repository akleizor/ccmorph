package agentproxy

import (
	"context"
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/util/modelid"
)

// What the Remote Control edge does to a request body: which model it names
// under a target's tiers, the fields only first party accepts made portable,
// and the event uploads the phone downloads lightened.

// A pinned tier (`tier.fable=gpt-6-astra` in rc-hosts) reaches the session as
// the tier's env key (modelid.TierEnvKey), which only covers the bare alias. The phone's
// model picker sends the full id (claude-fable-5-1), so the proxy pins the
// whole family.
var claudeFamily = regexp.MustCompile(`^claude-(` + strings.Join(modelid.TierWords, "|") + `)-\d`)

// mappedModel is the exact-ID override a profile's model_map sends model to,
// "" when none matches. Checked before family-tier pinning so an explicit
// model_map entry (e.g. claude-opus-4-8 -> gpt-6-astra) wins over the family
// tier while unmapped models still fall through to tiers or passthrough.
func mappedModel(model string, modelMap map[string]string) string {
	if len(modelMap) == 0 {
		return ""
	}
	return modelid.TrimWindowMarker(modelMap[modelid.TrimWindowMarker(model)])
}

// pinnedModel is the model a pinned tier sends model to, "" when none does.
func pinnedModel(model string, tiers map[string]string) string {
	key := tierKey(model)
	if m := claudeFamily.FindStringSubmatch(model); m != nil {
		key = m[1]
	}
	// `[1m]` is Claude Code's own context marker, stripped before a request is
	// sent; a profile's tier carries it (claude-opus-5-5[1m]) and the backend
	// 404s on it.
	return modelid.TrimWindowMarker(tiers[key])
}

// routeAliases are the route's aliases whose model is model, in a stable
// order: the four tier words in the picker's order first, then any other alias
// alphabetically. A route may pin several aliases to one model while a body
// carries only the model, so a stable order is what makes reading one back (the
// account's own model for that alias) the same on every turn.
func routeAliases(model string, routeTiers map[string]string) []string {
	model = modelid.TrimWindowMarker(model)
	if model == "" {
		return nil
	}
	var out []string
	for _, a := range modelid.TierWords {
		if v := modelid.TrimWindowMarker(routeTiers[a]); v != "" && v == model {
			out = append(out, a)
		}
	}
	var rest []string
	for a, v := range routeTiers {
		if modelid.IsTier(a) {
			continue
		}
		if v := modelid.TrimWindowMarker(v); v != "" && v == model {
			rest = append(rest, a)
		}
	}
	sort.Strings(rest)
	return append(out, rest...)
}

// modelRule is how a body's model is read: the target's tiers and exact-ID
// model_map, the route's own tiers (the edge's, from its start), whether this
// target is that route, whether a real Claude id the phone picked is pinned
// by family too, and whether this target is the first-party account.
type modelRule struct {
	tiers, routeTiers, modelMap map[string]string
	isRoute                     bool
	family                      bool
	account                     bool
}

// served is the model a request for model is served as, "" when it stays.
//
// An exact-ID override in modelMap wins first so a specific model picked in
// Remote Control (e.g. claude-opus-4-8) can map to its own target instead of
// being collapsed into its Claude family tier. Otherwise, a session's env pins
// the route's out-of-family tiers on the bare alias, so under another target
// its fable arrives as the route's model (gpt-6-astra): that id is read back to
// its alias first, then served as the target's own model for it. family=false
// stops there: a real Claude id the phone picked stays as picked.
//
// account=true resolves what the first-party account should receive, so a
// router can decide before it mutates anything: the account's own model for
// the alias a route pin or a bare tier word gives, else the id the phone
// picked with its window marker removed. A route-pinned id the account holds
// no tier for is "" — nothing there can serve it — unless the id is itself a
// full first-party one.
func (r modelRule) served(model string) string {
	asked := modelid.TrimWindowMarker(model)
	if m := mappedModel(asked, r.modelMap); m != "" {
		return m
	}
	if len(r.routeTiers) > 0 && !r.isRoute {
		aliases := routeAliases(asked, r.routeTiers)
		for _, a := range aliases {
			if own := pinnedModel(a, r.tiers); own != "" {
				return own
			}
		}
		if len(aliases) > 0 && r.account && !claudeFamily.MatchString(asked) {
			return ""
		}
	}
	if r.account {
		if w := modelid.TierWord(asked); modelid.IsTier(w) {
			if own := pinnedModel(w, r.tiers); own != "" {
				return own
			}
		}
		return asked
	}
	if r.family {
		return pinnedModel(asked, r.tiers)
	}
	return ""
}

// Known foreign reasoning markers: a signature that names its producer (an
// adapter's fixed placeholder, a translator's carrier for another backend's
// thought state) and that no endpoint but that producer can verify.
const (
	placeholderSignature = "agy-thought"
	carrierSignature     = "cliproxy-reasoning-details:"
)

// foreignThinking is whether a thinking block's signature is one of those
// markers.
func foreignThinking(signature string) bool {
	return signature == placeholderSignature || strings.HasPrefix(signature, carrierSignature)
}

// placeholderBlock is a turn's content when every block was removed: neither
// API accepts an empty message, and a text placeholder keeps the turn's place.
func placeholderBlock() *ordjson.Obj {
	o := ordjson.New()
	o.Set("type", "text")
	o.Set("text", ".")
	return o
}

// stripThinking removes reasoning blocks from assistant turns and reports
// whether it changed one. all=false removes only blocks whose signature is a
// known foreign marker — what the first-party account needs, since it must keep
// its own thinking. all=true removes every thinking and redacted_thinking block
// (a known producer change: no target verifies another producer's reasoning).
// A turn emptied by the removal keeps a text placeholder. Nothing inside
// tool_use.input or a tool_result's content is read.
func stripThinking(p *ordjson.Obj, all bool) bool {
	return stripThinkingPrefix(p, -1, all)
}

// stripThinkingPrefix is stripThinking bounded to messages[:prefix] when
// prefix >= 0, so a cross-producer fork subagent drops inherited parent
// reasoning blocks without touching its own assistant turns.
func stripThinkingPrefix(p *ordjson.Obj, prefix int, all bool) bool {
	return filterMessageBlocksPrefix(p, prefix, true, func(blk *ordjson.Obj) bool {
		t, _ := str(blk, "type")
		switch t {
		case "thinking":
			sig, _ := str(blk, "signature")
			return all || foreignThinking(sig)
		case "redacted_thinking":
			return all
		default:
			return false
		}
	})
}

// stripPlaceholderThinking removes only placeholder thinking signatures
// ("agy-thought") while preserving translator carrier signatures
// ("cliproxy-reasoning-details:") required on non-first-party gateway routes.
func stripPlaceholderThinking(p *ordjson.Obj) bool {
	return filterMessageBlocksPrefix(p, -1, true, func(blk *ordjson.Obj) bool {
		t, _ := str(blk, "type")
		if t != "thinking" {
			return false
		}
		sig, _ := str(blk, "signature")
		return sig == placeholderSignature
	})
}

// The phone opens a session by downloading every event the host ever uploaded,
// so event weight is open time (one session: 139 MB, 80 s). The app only
// renders this copy; the model reads its local transcript, which this never
// touches. What can go without changing what the phone shows:
//   - each app open re-uploads the full command and agent list (~55 KB, 927
//     times); names stay, descriptions go
//   - thinking signatures: only the model API checks them, from the local copy
//   - tool_use_result's copies of the output (stdout, file text, the whole file
//     before an edit), already in the message; its diffs stay
//   - wire_tool_inputs: a second copy of the tool inputs already in the message
//   - tool output past textMax and full-size screenshots: unreadable on a phone
const (
	textMax  = 4000    // chars of tool output kept per block
	imageMin = 100_000 // base64 chars; smaller images are left as they are
	cutNote  = "\n… [trimmed for Remote Control; full output is on the Mac]"
)

var (
	cutLen          = utf8.RuneCountInString(cutNote)
	duplicateOutput = []string{"originalFile", "stdout", "stderr", "file", "content"}
)

// shrinker is a smaller (base64, media type) of a base64 image, ok false when it cannot.
type shrinker func(data, mediaType string) (string, string, bool)

func cut(s string) (string, bool) {
	if len(s) <= textMax+cutLen { // bytes are at least chars: short text needs no count
		return s, false
	}
	if utf8.RuneCountInString(s) <= textMax+cutLen {
		return s, false
	}
	return string([]rune(s)[:textMax]) + cutNote, true
}

// slimResult is a tool result's content with long text cut and big screenshots
// shrunk; (content, changed).
func slimResult(node any, shrink shrinker) (any, bool) {
	switch n := node.(type) {
	case string:
		return cut(n)
	case []any:
		out, changed := make([]any, len(n)), false
		for i, item := range n {
			var c bool
			out[i], c = slimResult(item, shrink)
			changed = changed || c
		}
		return out, changed
	case *ordjson.Obj:
		if t, _ := str(n, "type"); t == "image" {
			if src := child(n, "source"); src != nil {
				data, _ := str(src, "data")
				if st, _ := str(src, "type"); st == "base64" && len(data) > imageMin {
					mt, _ := str(src, "media_type")
					if small, kind, ok := shrink(data, mt); ok && len(small) < len(data) {
						s := ordjson.Clone(src).(*ordjson.Obj)
						s.Set("data", small)
						s.Set("media_type", kind)
						c := ordjson.Clone(n).(*ordjson.Obj)
						c.Set("source", s)
						return c, true
					}
				}
			}
			return n, false
		}
		if t, _ := str(n, "type"); t == "text" {
			if text, ok := str(n, "text"); ok {
				if cutText, changed := cut(text); changed {
					c := ordjson.Clone(n).(*ordjson.Obj)
					c.Set("text", cutText)
					return c, true
				}
			}
		}
	}
	return node, false
}

// filled is Python's truth of a JSON value, for the signature field.
func filled(v any) bool {
	if o, ok := v.(*ordjson.Obj); ok {
		return o.Len() > 0
	}
	return ordjson.Truthy(v)
}

// slimPayload lightens one event payload in place; true if it changed.
func slimPayload(payload *ordjson.Obj, shrink shrinker) bool {
	changed := false
	kind, _ := str(payload, "type")
	if resp := child(payload, "response"); kind == "control_response" && resp != nil {
		if listing := child(resp, "response"); listing != nil {
			for _, key := range []string{"commands", "agents"} {
				for _, item := range list(listing, key) {
					if m, ok := item.(*ordjson.Obj); ok && del(m, "description") {
						changed = true
					}
				}
			}
		}
	}
	var content []any
	if msg := child(payload, "message"); msg != nil {
		content = list(msg, "content")
	}
	if kind == "assistant" {
		if del(payload, "wire_tool_inputs") {
			changed = true
		}
		for _, b := range content {
			if m, ok := b.(*ordjson.Obj); ok && filled(field(m, "signature")) {
				m.Set("signature", "")
				changed = true
			}
		}
	}
	if kind == "user" {
		for _, b := range content {
			m, ok := b.(*ordjson.Obj)
			if !ok {
				continue
			}
			if t, _ := str(m, "type"); t != "tool_result" {
				continue
			}
			// A tool_result written without `content` has always gained it (as
			// null); a present one is rewritten only when slimming changed it.
			_, has := m.Get("content")
			slimmed, c := slimResult(field(m, "content"), shrink)
			if !has || c {
				m.Set("content", slimmed)
				changed = true
			}
		}
		switch r := field(payload, "tool_use_result").(type) {
		case *ordjson.Obj:
			for _, k := range duplicateOutput {
				if del(r, k) {
					changed = true
				}
			}
		case string:
			if c, ok := cut(r); ok {
				payload.Set("tool_use_result", c)
				changed = true
			}
		}
	}
	return changed
}

// slimEvents lightens a worker/events upload in place; true if anything
// changed. The flag comes from the walk itself: encoding a multi-MB body a
// second time just to diff it against the first doubled the cost of every
// session open.
func slimEvents(body any, shrink shrinker) bool {
	top, ok := body.(*ordjson.Obj)
	if !ok {
		return false
	}
	changed := false
	for _, e := range list(top, "events") {
		if ev, ok := e.(*ordjson.Obj); ok {
			if p := child(ev, "payload"); p != nil {
				changed = slimPayload(p, shrink) || changed
			}
		}
	}
	return changed
}

// imageSlots is how many images the edge shrinks at once, across every upload:
// each is a sips process, and a phone opening a long session uploads many.
var imageSlots = make(chan struct{}, 2)

// sips is the command that shrinks an image (a test points it elsewhere).
var sips = "sips"

// sipsShrink is a 1000 px JPEG of a base64 image, through macOS sips; ok false
// where sips is not there, fails, or ctx ends first (waiting for a slot or
// while it runs).
func sipsShrink(ctx context.Context, data, _ string) (string, string, bool) {
	if runtime.GOOS != "darwin" {
		return "", "", false
	}
	select {
	case imageSlots <- struct{}{}:
		defer func() { <-imageSlots }()
	case <-ctx.Done():
		return "", "", false
	}
	raw, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		return "", "", false
	}
	tmp, err := os.MkdirTemp("", "rc-shrink.*")
	if err != nil {
		return "", "", false
	}
	defer os.RemoveAll(tmp)
	src, dst := filepath.Join(tmp, "in"), filepath.Join(tmp, "out.jpg")
	if os.WriteFile(src, raw, 0o600) != nil {
		return "", "", false
	}
	cmd := exec.CommandContext(ctx, sips, "-s", "format", "jpeg", "-s", "formatOptions", "70", "-Z", "1000", src, "--out", dst)
	cmd.WaitDelay = time.Second // a killed sips's pipes never hold the upload
	if cmd.Run() != nil || ctx.Err() != nil {
		return "", "", false
	}
	out, err := os.ReadFile(dst)
	if err != nil {
		return "", "", false
	}
	return base64.StdEncoding.EncodeToString(out), "image/jpeg", true
}
