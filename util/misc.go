package util

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/util/modelid"
)

// modelsCountDoc is the length of data in a decoded model listing; false when
// the reply is not a listing — a 200 error envelope, data absent or not a list
// — which is no endpoint's empty one (#767).
func modelsCountDoc(payload any) (int, bool) {
	rows, verdict := ctxwindow.ListingShape(payload)
	return len(rows), verdict != ctxwindow.ListingNotAListing
}

var pythonName = regexp.MustCompile(`(?i)^python(?:\d+(?:\.\d+)*)?$`)

func execIndex(args []string) int {
	if len(args) == 0 {
		return -1
	}
	if pythonName.MatchString(filepath.Base(args[0])) {
		if len(args) > 1 {
			return 1
		}
		return -1
	}
	return 0
}

// runningAdapter is "<pid>\t<holder>:<name>,..." for the profile's running adapter,
// "" when there is none, and __UNKNOWN__ when the process table cannot be read.
// The holders are the spawned children worth checking (`ccmorph-core translator`;
// a CCMORPH_SHIM_HOOKS build, any other child) and, when no hooks child exists,
// the adapter process itself as "shim": the stock shim is served in-process, so
// its listener is the adapter's own.
func runningAdapter(profile string) string {
	// Bounded at a second (GH-467): the sysctl read is the kernel's own cost,
	// but the ps it falls back to makes three passes — an answer past the bound
	// is SKIP, never a hang and never a half report. The goroutine cannot be
	// joined, so the same deadline bounds the work itself (GH-515): the ps it is
	// in is killed with the context, not left running behind the answer.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	done := make(chan map[int]psRow, 1)
	go func() { done <- processTableWithin(ctx) }()
	select {
	case t := <-done:
		if t == nil {
			return "__UNKNOWN__"
		}
		return adapterSession(t, profile)
	case <-ctx.Done():
		return "__UNKNOWN__"
	}
}

// adapterSession is runningAdapter's answer from a table already read: the
// adapter's pid and the children worth a listener check, in the pid order the
// table itself prints.
func adapterSession(t map[int]psRow, profile string) string {
	pid := findAdapter(t, profile)
	if pid == 0 {
		return ""
	}
	return adapterChildren(t, pid, argvOf)
}

func adapterChildren(t map[int]psRow, pid int, readArgv func(int) ([]string, bool)) string {
	var children []string
	shimChild := false
	for _, cpid := range sortedPids(t) {
		if t[cpid].ppid != pid {
			continue
		}
		argv, ok := readArgv(cpid)
		if !ok {
			continue
		}
		if ci := execIndex(argv); ci >= 0 {
			base := filepath.Base(argv[ci])
			if isLauncherComm(base) {
				if ci+1 < len(argv) && argv[ci+1] == "translator" {
					children = append(children, fmt.Sprintf("%d:translator", cpid))
				}
				continue
			}
			children = append(children, fmt.Sprintf("%d:%s", cpid, base))
			shimChild = true
		}
	}
	// The stock shim is served inside the adapter process, not spawned (only
	// a CCMORPH_SHIM_HOOKS build runs as a child): with no such
	// child, the adapter's own pid is the listener doctor must be told to
	// check — the port a live session's base_url points at.
	if !shimChild {
		children = append(children, fmt.Sprintf("%d:shim", pid))
	}
	return fmt.Sprintf("%d\t%s", pid, strings.Join(children, ","))
}

// listenerOf is the first TCP listen address of a pid, __UNKNOWN__ when lsof cannot say.
func listenerOf(pid string) string {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	raw, err := exec.CommandContext(ctx, "lsof", "-nP", "-a", "-p", pid, "-iTCP", "-sTCP:LISTEN").Output()
	if err != nil {
		return "__UNKNOWN__"
	}
	rows := strings.Split(string(raw), "\n")
	for _, row := range rows[min(1, len(rows)):] {
		if f := strings.Fields(row); len(f) > 0 {
			return f[max(len(f)-2, 0)]
		}
	}
	return ""
}

// listing returns the data list of a /v1/models payload, ok=false when the
// reply is not a listing — a 200 error envelope, data absent or not a list —
// which says nothing rather than serving an empty listing (#767).
func listing(payload any) ([]any, bool) {
	rows, verdict := ctxwindow.ListingShape(payload)
	if verdict == ctxwindow.ListingNotAListing {
		return nil, false
	}
	return rows, true
}

// DeniedForChat is whether a listing row's own capabilities deny it for chat —
// the chat_completion: false a catalogue writes on an embed-only model (#562).
// The models verb, the not-served refusal and the picker read this one rule;
// the adapter's listing walk spells it for its own JSON decoder and
// TestTheListingWalkAndDeniedForChatDenyTheSameRowsIssue617 pins the two
// spellings to the same verdict on every capabilities shape.
func DeniedForChat(row *ordjson.Obj) bool {
	if caps := asObj(getKey(row, "capabilities")); caps != nil {
		if v, ok := caps.Get("chat_completion"); ok && v == false {
			return true
		}
	}
	return false
}

// chatModel reports the id of a listing row that the endpoint does not deny for chat.
func chatModel(m any) (string, bool) {
	row := asObj(m)
	if row == nil {
		return "", false
	}
	if DeniedForChat(row) {
		return "", false
	}
	id, ok := getKey(row, "id").(string)
	return id, ok && id != ""
}

// ModelsFilteredJSON is the listing with only the chat-capable, non-excluded rows
// left, as JSON; false when the conf or listing cannot be read.
func ModelsFilteredJSON(conf, body string) (string, bool) {
	fields, err := readConf(conf)
	if err != nil {
		return "", false
	}
	payload, err := ordjson.Parse([]byte(body))
	if err != nil {
		return "", false
	}
	entries, ok := listing(payload)
	if !ok {
		return "", false
	}
	allowed := map[string]bool{}
	for _, m := range entries {
		if id, ok := chatModel(m); ok && !ctxwindow.IsExcluded(fields, id) {
			allowed[id] = true
		}
	}
	kept := []any{}
	for _, row := range entries {
		o := asObj(row)
		if o == nil {
			continue
		}
		switch id := getKey(o, "id").(type) {
		case []any, *ordjson.Obj:
			return "", false // unhashable: Python's `in` raises
		case string:
			if allowed[id] {
				kept = append(kept, row)
			}
		}
	}
	asObj(payload).Set("data", kept)
	return jsonOut(payload), true
}

// pyStr is str() of a decoded scalar.
func pyStr(v any) string {
	switch t := v.(type) {
	case nil:
		return "None"
	case string:
		return t
	case bool:
		if t {
			return "True"
		}
		return "False"
	case json.Number:
		return string(t)
	}
	return jsonOut(v)
}

// EffortRow is one model's effort override.
type EffortRow struct{ Model, Effort string }

// EffortRows are the per-model effort overrides of a projected model-settings
// document (JSON), by model name.
func EffortRows(doc string) []EffortRow {
	v, err := ordjson.Parse([]byte(doc))
	d := asObj(v)
	if err != nil || d == nil {
		return nil
	}
	rows := asObj(getKey(d, "modelSettings"))
	if rows == nil {
		return nil
	}
	keys := rows.Keys()
	sort.Strings(keys)
	var out []EffortRow
	for _, k := range keys {
		rv, _ := rows.Get(k)
		out = append(out, EffortRow{k, pyStr(getKey(asObj(rv), "effortLevel"))})
	}
	return out
}

// SavedProviderModels are the picker values saved in a provider's .claude.json.
func SavedProviderModels(claudeJSON string) (values []string) {
	var rows []any
	if v, err := loadJSON(claudeJSON); err == nil {
		rows, _ = getKey(asObj(v), "additionalModelOptionsCache").([]any)
	}
	for _, r := range rows {
		if value, ok := getKey(asObj(r), "value").(string); ok && value != "" && !hasSpace(value) {
			values = append(values, value)
		}
	}
	return values
}

// ModelRow is one model of a gateway listing and its label: the owner when the
// listing names one, else the display name.
type ModelRow struct{ ID, Label string }

// GwModels are the chat models of the listing, sorted; with picker the profile
// conf's excluded models are left out. False for an unreadable listing or one with
// no usable model.
func GwModels(conf string, picker bool, body string) ([]ModelRow, bool) {
	fields := map[string]string{}
	if picker {
		var err error
		if fields, err = readConf(conf); err != nil {
			return nil, false
		}
	}
	payload, err := ordjson.Parse([]byte(body))
	if err != nil {
		return nil, false
	}
	return gwModelsDoc(payload, fields)
}

// gwModelsDoc is GwModels over a decoded listing and the conf fields it already read.
func gwModelsDoc(payload any, fields map[string]string) ([]ModelRow, bool) {
	entries, ok := listing(payload)
	if !ok {
		return nil, false
	}
	var rows []ModelRow
	for _, m := range entries {
		id, ok := chatModel(m)
		if !ok || ctxwindow.IsExcluded(fields, id) {
			continue
		}
		label := ""
		if v := getKey(asObj(m), "owned_by"); ordjson.Truthy(v) {
			label = pyStr(v)
		} else if v := getKey(asObj(m), "display_name"); ordjson.Truthy(v) {
			label = pyStr(v)
		}
		rows = append(rows, ModelRow{id, label})
	}
	if len(rows) == 0 {
		return nil, false
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].ID != rows[j].ID {
			return rows[i].ID < rows[j].ID
		}
		return rows[i].Label < rows[j].Label
	})
	return rows, true
}

// modelInListing is model-known over a listing body: 0 served, 1 not, 2 cannot tell.
func modelInListing(listing, want, mapJSON string) int {
	payload, err := ordjson.Parse([]byte(listing))
	if err != nil {
		return 2
	}
	return modelInListingDoc(payload, want, mapJSON)
}

// modelInListingDoc is modelInListing over a decoded listing.
func modelInListingDoc(payload any, want, mapJSON string) int {
	// A reply that is not the object a /v1/models listing is cannot be walked for
	// the model either: ignorance, not absence, so the carried model survives.
	if asObj(payload) == nil {
		return 2
	}
	if mapJSON == "" {
		mapJSON = "{}"
	}
	mv, err := ordjson.Parse([]byte(mapJSON))
	modelMap := asObj(mv)
	if err != nil || modelMap == nil {
		return 1
	}
	if mapped, has := modelMap.Get(want); has && mapped != nil {
		s, ok := mapped.(string)
		if !ok {
			return 1
		}
		want = modelid.TrimWindowMarker(s)
	}
	uncertain := false
	// A listing that does not list cannot prove a model absent: keep the carried
	// one. A reply with no usable data list — a proxy's error object, a wrapped
	// reply, a 3xx body curl -f passes through, since it fails only an HTTP
	// error — is the same ignorance (#558); only a data list, empty or not, is
	// a route's own answer. The picker and the adapter inventory read the same
	// verdict for the same body (#747).
	entries, verdict := ctxwindow.ListingShape(payload)
	if verdict == ctxwindow.ListingNotAListing {
		return 2
	}
	for _, m := range entries {
		row := asObj(m)
		if row == nil {
			uncertain = true
			continue
		}
		id, ok := getKey(row, "id").(string)
		if !ok || id == "" {
			uncertain = true
			continue
		}
		if id != want {
			continue
		}
		if DeniedForChat(row) {
			return 1
		}
		return 0
	}
	if uncertain || getKey(asObj(payload), "has_more") == true {
		return 2
	}
	return 1
}

// modelIDShape is whether v can be a model id at all: the store's own rule for a
// saved model, so a flag or picker token keeps its dedicated refusal instead of
// being misdescribed as "not served".
func modelIDShape(v string) bool {
	return v != "" && v != "?" && !strings.HasPrefix(v, "-") && !strings.HasPrefix(v, "@") && !hasSpace(v)
}

// ServedRefusal is the one message set, run and doctor print when a requested
// model id is not served by a reachable listing (#267): the id as the person
// spelled it, the closest listed ids, and every chat-capable id the listing
// serves. who names the route -- a profile name, or "this gateway". ok is false
// when the listing cannot adjudicate the id -- it is served or mapped to a
// served target, it is a tier alias, it is not shaped like a model id, or the
// listing is unreadable or paged -- so the caller proceeds as before.
func ServedRefusal(body, want, mapJSON, who string) (string, bool) {
	payload, err := ordjson.Parse([]byte(body))
	if err != nil {
		return "", false
	}
	return servedRefusalDoc(payload, want, mapJSON, who)
}

// servedRefusalDoc is ServedRefusal over a listing the caller already decoded.
func servedRefusalDoc(payload any, want, mapJSON, who string) (string, bool) {
	if !modelIDShape(want) {
		return "", false
	}
	orig := want
	// The word is modelid.TierWord's and the strip modelid.TrimWindowMarker's — the one answer
	// each gives everywhere a model is named — so a tier word in either case,
	// with or without its marker, declines here exactly as it resolves
	// elsewhere (#539).
	if word := modelid.TierWord(want); word == "" || modelid.IsTier(word) {
		return "", false
	}
	want = modelid.TrimWindowMarker(want)
	// A readable, complete listing proves absence even when it serves nothing; a
	// malformed or paged one cannot (modelInListing answers 2 for those).
	if _, ok := modelsCountDoc(payload); !ok {
		return "", false
	}
	if modelInListingDoc(payload, want, mapJSON) != 1 {
		return "", false
	}
	rows, _ := gwModelsDoc(payload, nil)
	var ids []string
	seen := map[string]bool{}
	for _, r := range rows {
		if seen[r.ID] {
			continue
		}
		seen[r.ID] = true
		ids = append(ids, r.ID)
	}
	msg := "'" + orig + "' is not served by " + who
	if closest := ctxwindow.ClosestMatches(want, ids, 3); len(closest) > 0 {
		msg += " (closest: " + strings.Join(closest, ", ") + ")"
	}
	served := "(none)"
	if len(ids) > 0 {
		served = strings.Join(ids, ", ")
	}
	msg += "; served: " + served
	return msg, true
}
