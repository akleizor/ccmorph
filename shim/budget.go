package shim

import (
	"errors"
	"math"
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
	// peak is the largest cost a metered lease has settled to. A settled
	// request is evidence of what one request really costs this session, so
	// from then on admission requires at least that much headroom — a fixed
	// reserve below the observed per-request cost would still let one
	// request bill through the budget (#2292).
	peak int64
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
// the next attempt cannot pay for. A metered balance can sit below zero when
// a settle overran its hold while other holds were still out (#2301);
// presentation floors that debt at zero — the conserved internal balance
// keeps it, so an exhausted-ticket probe on left() still denies, and
// admission reads the conserved value under the lock.
func (a *TicketAllowance) left() int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return max(0, a.remaining)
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
// is final, even if the attempt never returns a response. A metered lease
// must cover the whole headroom — the larger of the reserve and the largest
// settled request cost — and never part of it: a partial hold leaves the
// difference free for one request to bill through the budget (#2292).
func (a *TicketAllowance) Acquire() (*Lease, bool) {
	if a.hold == 0 {
		return nil, a.reserve()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	need := max(a.hold, a.peak)
	if a.remaining < need {
		return nil, false
	}
	a.remaining -= need
	return &Lease{pool: a, hold: need}, true
}

func (l *Lease) settle(cost int64, known bool) {
	l.once.Do(func() {
		if !known || cost < 0 {
			return
		}
		a := l.pool
		a.mu.Lock()
		defer a.mu.Unlock()
		a.peak = max(a.peak, cost)
		// One conserved balance covers outstanding holds and settled costs:
		// the balance may sit below zero when a settle exceeds its own hold
		// while other holds are still out, and later refunds repay that debt
		// before they restore credit. Clamping at zero here discarded the
		// overage, and the refunds then re-sold it to the next request
		// (#2301). Bounded arithmetic: this hold was deducted at Acquire and
		// conservation keeps remaining+l.hold at or below the initial
		// balance, so no positive overflow is reachable; but a provider
		// reported cost is attacker-visible up to MaxInt64, so overlapping
		// settles can exceed what a negative int64 holds — the debt then
		// saturates at -MaxInt64 (deny-forever) instead of wrapping into a
		// huge positive balance that would re-open admission.
		a.remaining += l.hold
		if a.remaining < cost-math.MaxInt64 {
			a.remaining = -math.MaxInt64
		} else {
			a.remaining -= cost
		}
	})
}

func (a *TicketAllowance) Deny(w http.ResponseWriter) {
	(&request{w: w}).errorBody(http.StatusPaymentRequired, budgetDeniedBody(a))
}
