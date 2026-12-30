package agentproxy

import (
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/akleizor/ccmorph/netroute"
	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/shim"
)

type receiptTags struct {
	session string
	task    string
	parent  string
	attempt int
}

type decisionReceipt struct {
	inference      bool
	requestedModel string
	tags           receiptTags
}

func headerReceiptTags(h http.Header) receiptTags {
	if h == nil {
		return receiptTags{}
	}
	n, _ := strconv.Atoi(strings.TrimSpace(h.Get("X-CCMorph-Attempt")))
	return receiptTags{
		session: strings.TrimSpace(h.Get(SessionHeader)),
		task:    strings.TrimSpace(h.Get("X-CCMorph-Task")),
		parent:  strings.TrimSpace(h.Get("X-CCMorph-Parent")),
		attempt: n,
	}
}

func sessionReceiptTags(h http.Header) receiptTags {
	t := headerReceiptTags(h)
	if t.session == "" {
		t.session = strings.TrimSpace(os.Getenv("_CCMORPH_USAGE_SESSION"))
	}
	if t.task == "" {
		t.task = firstNonEmpty(os.Getenv("_CCMORPH_USAGE_TASK"), os.Getenv("CCMORPH_TASK"))
	}
	if t.parent == "" {
		t.parent = strings.TrimSpace(os.Getenv("_CCMORPH_USAGE_PARENT"))
	}
	if t.attempt <= 0 {
		t.attempt, _ = strconv.Atoi(firstNonEmpty(os.Getenv("_CCMORPH_USAGE_ATTEMPT"), os.Getenv("CCMORPH_ATTEMPT")))
	}
	return t
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func receiptPricing(t *Target, origin *url.URL) string {
	if t != nil {
		if t.FirstParty() {
			return "anthropic"
		}
		return "any"
	}
	if origin == nil || netroute.IsFirstPartyHost(origin.Hostname()) {
		return "anthropic"
	}
	return "any"
}

func bodyModel(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	v, err := ordjson.Parse(raw)
	if err != nil {
		return ""
	}
	obj, ok := v.(*ordjson.Obj)
	if !ok {
		return ""
	}
	s, _ := ordjson.GetKey(obj, "model").(string)
	return strings.TrimSpace(s)
}

func (p *Proxy) wireReceipt(d *decision) *shim.TapReceipt {
	if d.billedProfile == "" {
		return nil
	}
	if d.edge != nil {
		if !d.edge.inference || d.edge.account || (d.target != nil && d.target.RecordsUsage) {
			return nil
		}
		reqModel := d.receipt.requestedModel
		if reqModel == "" {
			reqModel = d.edge.served.model
		}
		return &shim.TapReceipt{
			Profile:        d.billedProfile,
			Pricing:        receiptPricing(d.target, d.origin),
			RequestedModel: reqModel,
			Session:        firstNonEmpty(d.receipt.tags.session, d.edge.session),
			Task:           d.receipt.tags.task,
			Parent:         d.receipt.tags.parent,
			Attempt:        d.receipt.tags.attempt,
		}
	}
	if !d.receipt.inference {
		return nil
	}
	if d.target != nil {
		if d.target.RecordsUsage {
			return nil
		}
	} else if p.opts.OriginRecordsUsage {
		return nil
	}
	return &shim.TapReceipt{
		Profile:        d.billedProfile,
		Pricing:        receiptPricing(d.target, d.origin),
		RequestedModel: d.receipt.requestedModel,
		Session:        d.receipt.tags.session,
		Task:           d.receipt.tags.task,
		Parent:         d.receipt.tags.parent,
		Attempt:        d.receipt.tags.attempt,
	}
}

func gatewayReceipt(d *gatewayDecision) *shim.TapReceipt {
	if !d.inference || d.target.RecordsUsage || d.profile == "" {
		return nil
	}
	return &shim.TapReceipt{
		Profile:        d.profile,
		Pricing:        receiptPricing(&d.target, nil),
		RequestedModel: d.requestedModel,
		Session:        d.tags.session,
		Task:           d.tags.task,
		Parent:         d.tags.parent,
		Attempt:        d.tags.attempt,
	}
}
