package shim

import (
	"errors"
	"net/http"
	"strconv"
	"sync"

	"github.com/akleizor/ccmorph/util/budget"
)

// TicketAllowance is a guarded launch's remaining budget: a mutex-protected
// integer count of micro-USD (issue #1285). A session's receipts arrive after
// a provider has already billed — a launch-only guard cannot bound what the
// same session spends afterwards — so the guard sits at the one point every
// paid attempt passes: before the upstream request begins.
//
// In static mode the bound is a reservation, not a meter: before each potentially billable
// upstream attempt the guard takes the launch's declared hard maximum charge
// off the remaining allowance. A stream can be billed before any usage is
// visible, and cancelling it does not undo a charge, so an estimate could
// under-reserve and a soft limit would sell a bound the provider does not
// honour. Reserving the maximum is what makes "at most floor(remaining/max)
// attempts" a fact about the guard rather than a hope about the receipt
// stream. No reservation is ever refunded — not even on a successful settle:
// a failed, truncated or cancelled attempt may still have been billed, and a
// guard that guessed which failures were free would be guessing about money.
// That deliberately trades unused credit for a bound that never depends on
// timely receipts.
type TicketAllowance struct {
	mu        sync.Mutex
	remaining int64
	max       int64
	hold      int64
	// highest is the largest cost a metered lease has actually settled. It
	// raises the admission floor once observed: a response that bills above
	// the declared reserve proves the reserve smaller than what this
	// ticket's requests really cost, so admitting below it would bill past
	// the cap exactly the way a partial hold does.
	highest int64
}

// NewTicketAllowance is the guard for one launch, seeded from the caller's
// validated pair. max is strictly positive (the parser refuses otherwise), so
// reserve always terminates on progress or refusal.
func NewTicketAllowance(remaining, max int64) *TicketAllowance {
	return &TicketAllowance{remaining: remaining, max: max}
}

// reserve takes the worst-case charge of one attempt. It compares before it
// subtracts, so the remaining total can never go negative: with one
// reservation left, exactly one of any number of racing attempts wins it.
func (a *TicketAllowance) reserve() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.remaining < a.max {
		return false
	}
	a.remaining -= a.max
	return true
}

// left is the allowance remaining, for messages that must not promise what
// the next attempt cannot pay for.
func (a *TicketAllowance) left() int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.remaining
}

// errTicketBudget is the guard's local denial. It is not a transport failure:
// no bytes went upstream, so the caller must not retry it, must not let the
// retry/repair loop consume it, must not count it as an upstream failure for
// the breaker, and must not write a receipt for it.
var errTicketBudget = errors.New("ticket budget: remaining allowance cannot cover one attempt")

// budgetDeniedBody is the guard's answer to the client: a terminal HTTP 402 in
// the Anthropic error shape, naming what the caller must do. Nothing was sent,
// so the message says so — and names the reconciliation the caller owns, not
// a retry the session could make (INTENT 8).
func budgetDeniedBody(a *TicketAllowance) []byte {
	if a.hold > 0 {
		return errorJSON("billing_error", "No metered ticket allowance is available. Nothing was sent to the provider. Reconcile spend before relaunching with "+budget.MeteredBudgetEnv+".")
	}
	return errorJSON("billing_error",
		"ccmorph refused this request locally: the ticket's remaining budget ("+
			strconv.FormatInt(a.left(), 10)+" micro-USD) cannot cover this launch's guaranteed "+
			"maximum charge of one attempt ("+strconv.FormatInt(a.max, 10)+" micro-USD). Nothing was sent to the provider. "+
			"Reconcile the ticket's actual spend, then relaunch the session with a valid remaining allowance, resuming the conversation: "+
			"CCMORPH_REMAINING_BUDGET_MICRO_USD=<micro-USD> CCMORPH_MAX_ATTEMPT_MICRO_USD=<micro-USD> ccmorph run <profile> --resume <session-id>")
}

// guardPathRefusedBody is the answer to a request the guard cannot judge: an
// operation it has no rule for is potentially billable until proven not to
// be, and a guarded launch forwards nothing it cannot price. This is the
// opt-in's own boundary, so the message says which knob to drop or which
// client to use — never a silent fallback to unguarded sending.
func guardPathRefusedBody(method, path string) []byte {
	return errorJSON("billing_error",
		"ccmorph refused this request locally: a guarded launch forwards only the "+
			"operations it can meter (POST /v1/messages, POST /v1/messages/count_tokens, GET /v1/models), and "+method+" "+path+" is not one of them. "+
			"Nothing was sent to the provider. Run this session without the budget knobs, or send only supported requests.")
}

// NewLaunchAllowance keeps the static maximum and the metered hold mutually
// exclusive. The latter is an admission limit, not a provider-side price cap.
func NewLaunchAllowance(b *budget.TicketBudget) *TicketAllowance {
	if !b.Metered() {
		return NewTicketAllowance(b.Remaining, b.MaxAttempt)
	}
	return &TicketAllowance{remaining: b.Remaining, hold: b.Reserve}
}

type Lease struct {
	pool *TicketAllowance
	hold int64
	once sync.Once
}

// Acquire returns a lease only for a refundable hold. A static reservation
// is final, even if the attempt never returns a response.
//
// A metered hold is taken whole or not at all: the free balance must cover
// the declared reserve and any settled cost above it before a single byte
// goes out. An admission that could only cover part of a hold would bill
// the difference against money the ticket no longer has, so the bound is
// kept by refusing early rather than by discounting the attempt.
func (a *TicketAllowance) Acquire() (*Lease, bool) {
	if a.hold == 0 {
		return nil, a.reserve()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.remaining < max(a.hold, a.highest) {
		return nil, false
	}
	a.remaining -= a.hold
	return &Lease{pool: a, hold: a.hold}, true
}

func (l *Lease) settle(cost int64, known bool) {
	l.once.Do(func() {
		if !known || cost < 0 {
			return
		}
		a := l.pool
		a.mu.Lock()
		defer a.mu.Unlock()
		a.highest = max(a.highest, cost)
		// Outstanding holds plus the free balance never exceed the initial balance.
		a.remaining = max(0, a.remaining+l.hold-cost)
	})
}

func (a *TicketAllowance) Deny(w http.ResponseWriter) {
	(&request{w: w}).errorBody(http.StatusPaymentRequired, budgetDeniedBody(a))
}
