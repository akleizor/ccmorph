package quota

// Window is one plan window as both the text view and `--json` carry it: Used
// is the fraction of the window spent (0.12 is 12%), nil when there is no share
// to show — a budget month whose turns all carried no price, so its cost is
// unknown, never 0 — and ResetsAt the Unix second the provider says it resets,
// nil when the provider did not say.
type Window struct {
	ID       string   `json:"id"`
	Label    string   `json:"label"`
	Used     *float64 `json:"used"`
	ResetsAt *int64   `json:"resets_at"`
	// Models names the models that draw on this window when the plan keeps
	// separate pools (Antigravity); empty means every model on the profile.
	Models []string `json:"models,omitempty"`
}

// Reading is what one usage endpoint answered, and when. It is also what the
// cache holds, so a later rate limit can show the last good numbers.
type Reading struct {
	Plan    string   `json:"plan,omitempty"`
	Windows []Window `json:"windows"`
	ReadAt  int64    `json:"read_at"`
	// ServedModels and PacingExemptions are the Antigravity coverage fields:
	// the exact ids the profile's own listing printed at this reading, and
	// the per-id exemptions from local pacing for those the windows do not
	// cover. Both stand empty until a coverage read completes; a coverage
	// failure leaves the last good ones standing (#1250).
	ServedModels     []string          `json:"served_models,omitempty"`
	PacingExemptions map[string]string `json:"pacing_exemptions,omitempty"`
}

// Spend is a gateway or budget profile's billed total from its receipts.
// Estimated is true when any counted row carried only a list-price estimate.
// Turns and Tokens count every completed turn the profile served in the window
// and the tokens those turns carried, priced or not, and UnpricedTurns is how
// many of the month's turns carried no cost at all — their price was unknown,
// so they add to the counts and never to the money.
type Spend struct {
	TodayUSD  float64  `json:"today_usd"`
	MonthUSD  float64  `json:"month_usd"`
	Estimated bool     `json:"estimated"`
	BudgetUSD *float64 `json:"budget_usd,omitempty"`
	// TodayTurns and MonthTurns are the completed responses the profile served
	// in the window; TodayTokens and MonthTokens the tokens they carried.
	TodayTurns    int   `json:"today_turns"`
	MonthTurns    int   `json:"month_turns"`
	TodayTokens   int64 `json:"today_tokens"`
	MonthTokens   int64 `json:"month_tokens"`
	UnpricedTurns int   `json:"unpriced_turns"`
	// UnreadableReceipts is how many receipts the store still holds that this
	// run could not read: their cost and profile are unknown, so every total
	// above leaves them out, and the entry's error names them (#654).
	UnreadableReceipts int `json:"unreadable_receipts,omitempty"`
	// NoReceiptsYet answers that no receipt has ever been written here: the
	// receipts folder the reader resolves does not exist, so a zero above is
	// a machine that never launched a session, not a month used for free
	// (#1033). The text view says the cause and names the launch; every
	// reading an absent store leaves — the zeros, the budget window — stands.
	NoReceiptsYet bool `json:"no_receipts_yet,omitempty"`
}

// AllUnpriced reports whether the profile served turns this month and not one
// of them carried a price: the money lines then say the cost is unknown (#234),
// and a budget bar has no share to show, so it says so too instead of 0% (#301).
// It is the exported owner of that answer: quota's own lines and the router's
// month bar consult it, and no reader re-derives it from the counts (#776).
// A nil spend — a plan window's entry, never a spend's — is never all-unpriced.
func (s *Spend) AllUnpriced() bool {
	return s != nil && s.MonthTurns > 0 && s.UnpricedTurns == s.MonthTurns
}

// GatewayProbeError is what a gateway's listing probe learned from an answer
// that was not health: a refused credential (401) or a server error (5xx). It
// carries the HTTP status, the reason a person reads, and the command that
// changes the state — a refused key is the commonest first-run mistake, and
// quota is the screen people read to ask whether the profile works. A
// transport error is not this: it keeps checked:false and the unreachable
// pair, since no HTTP answer was heard.
type GatewayProbeError struct {
	Status   int    `json:"status"`
	Reason   string `json:"reason"`
	NextStep string `json:"next_step"`
}

// Entry is one profile's row. Kind is "claude", "codex", "antigravity", "agy", "budget" or "gateway";
// budget and gateway entries carry Spend and never a network reading.
type Entry struct {
	Profile    string   `json:"profile"`
	Kind       string   `json:"kind"`
	Plan       string   `json:"plan"`
	Windows    []Window `json:"windows"`
	ReadAt     *int64   `json:"read_at"`
	AgeSeconds *int64   `json:"age_seconds"`
	Stale      bool     `json:"stale"`
	Error      string   `json:"error"`
	Spend      *Spend   `json:"spend"`
	// Balance is what is left on the account behind an API key, "¥40.75", where
	// the provider publishes it (balance.go); empty otherwise.
	Balance string `json:"balance"`
	// Checked answers, for a gateway or budget row, whether the endpoint
	// answered healthily this run. false says it answered nothing, refused the
	// key (401) or reported a server error (5xx): the spend beside it comes
	// from local receipts alone, the text row says which state it is, and
	// `--json` carries the same honesty — the row's zero is not a reading that
	// found no spend (#726, #1213). true says the endpoint answered without
	// either error (any other answer proves it is there) while the receipts
	// stay the only spend. nil, and absent from the JSON, says the row has no
	// endpoint to ask: no base URL, no key, Anthropic's own base, or a plan
	// row, which carries its own reading and its own Stale.
	Checked *bool `json:"checked,omitempty"`
	// GatewayProbeError is the diagnostic an HTTP refusal (401) or server
	// error (5xx) earns: the status, the reason and the command that changes
	// the state, printed and carried in JSON beside checked:false. Absent for
	// a healthy answer, a transport error (the unreachable pair says that) and
	// a skipped probe.
	GatewayProbeError *GatewayProbeError `json:"gateway_probe_error,omitempty"`
	// ServedModels is the sorted deduplicated set of exact chat ids the same
	// profile's unfiltered `models` verb printed at this reading, and
	// PacingExemptions names, for each of those ids no usable window covers,
	// the reason local pacing steps aside. They answer, per id, "paced or
	// explicitly exempt?" so a served model is never silently unpaced
	// (#1250). An exemption is ccmorph's reading, not Google's: it never
	// claims the provider imposes no limit. Both stand empty on every other
	// kind's row, and on an Antigravity row whose listing could not be read —
	// that row carries CoverageError instead, and no complete inventory.
	ServedModels     []string          `json:"served_models,omitempty"`
	PacingExemptions map[string]string `json:"pacing_exemptions,omitempty"`
	// CoverageError names a coverage read that could not complete: the
	// profile's model listing failed or answered none, so no per-id verdict
	// can be published this run. The windows the plan itself answered stand
	// beside it; the row is not a complete coverage report.
	CoverageError string `json:"coverage_error,omitempty"`
}
