package shim

import (
	"strconv"
	"strings"

	"github.com/akleizor/ccmorph/util/wire"
)

// TapReceipt configures wire-level schema-1 usage receipt persistence for an
// inference response that does not pass through a downstream gateway shim.
type TapReceipt struct {
	Profile        string // profile billed by this call (required to persist)
	Pricing        string // models.dev pricing slice ("anthropic" or "any")
	RequestedModel string // requested model from the outbound request body
	Session        string // Claude Code session id, when known
	Task           string // task tag, when known
	Parent         string // parent session id, when known
	Attempt        int    // attempt number, when known (defaults to 1)
}

func writeWireReceipt(rec *TapReceipt, responseID, model, startedAt string, w wireUsage, in, out int64, badCached, complete bool) {
	if rec == nil || rec.Profile == "" || responseID == "" || model == "" {
		return
	}
	usage := wireUsageRow(w, in, out, badCached)
	if len(usage) == 0 {
		return
	}
	s := newSidecar(rec.Profile, "proxy")
	s.tags = wireTaskTags(rec)
	pricing := rec.Pricing
	if pricing == "" {
		pricing = "any"
	}
	s.prices = CachedOwnedPriceBook(pricing)
	served := model
	s.served = &served
	reqModel := rec.RequestedModel
	if reqModel == "" {
		reqModel = model
	}
	row := s.start(responseID, &reqModel, &served, usage)
	if startedAt != "" {
		row.timestamp = startedAt
	}
	row.complete = complete
	_ = s.write(row)
}

func wireUsageRow(w wireUsage, in, out int64, badCached bool) usageRow {
	var row usageRow
	if w.Input != nil && in >= 0 {
		row = append(row, kv{"input_tokens", strconv.AppendInt(nil, in, 10)})
	}
	if w.Output != nil && out >= 0 {
		row = append(row, kv{"output_tokens", strconv.AppendInt(nil, out, 10)})
	}
	if w.Write > 0 {
		row = append(row, kv{"cache_creation_input_tokens", strconv.AppendInt(nil, w.Write, 10)})
	}
	if !badCached && w.Read > 0 {
		row = append(row, kv{"cache_read_input_tokens", strconv.AppendInt(nil, w.Read, 10)})
	}
	if len(w.Cost) > 0 {
		if f, fin := finiteNumber(w.Cost); fin && f >= 0 && f < costLimit {
			row = append(row, kv{"cost", append([]byte(nil), w.Cost...)})
		}
	}
	if nested := wireCacheCreation(w); len(nested) > 0 {
		row = append(row, kv{"cache_creation", nested.json()})
	}
	return row
}

func wireCacheCreation(w wireUsage) usageRow {
	var nested usageRow
	if w.Creation.Five > 0 {
		nested = append(nested, kv{"ephemeral_5m_input_tokens", strconv.AppendInt(nil, w.Creation.Five, 10)})
	}
	if w.Creation.Hour > 0 {
		nested = append(nested, kv{"ephemeral_1h_input_tokens", strconv.AppendInt(nil, w.Creation.Hour, 10)})
	}
	return nested
}

func wireTaskTags(rec *TapReceipt) taskTags {
	t := noTags
	if task := strings.TrimSpace(rec.Task); wire.ValidTaskTag(task) {
		t.task = &task
	}
	if sess := strings.TrimSpace(rec.Session); wire.ValidTaskTag(sess) {
		t.session = &sess
	}
	if parent := strings.TrimSpace(rec.Parent); wire.ValidTaskTag(parent) && (t.session == nil || parent != *t.session) {
		t.parent = &parent
	}
	if rec.Attempt > 0 && rec.Attempt < 1000 {
		t.attempt = rec.Attempt
	}
	return t
}
