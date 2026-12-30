package agentproxy

import (
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// backoffKey scopes a 429 quota cooldown to one resolved upstream model on a
// switched profile (empty model acts as a profile-wide wildcard when a request
// carried no model field).
type backoffKey struct {
	profile string
	model   string
}

// Quota fallback cooldown bounds for a switched profile that answered 429.
// Variables so tests can shorten them.
var (
	fallbackCooldown    = 5 * time.Minute
	minFallbackCooldown = 10 * time.Second
	maxFallbackCooldown = 15 * time.Minute
)

// edgeBackoff owns the cooldowns independently of handoff state.
type edgeBackoff struct {
	mu    sync.Mutex
	until map[backoffKey]time.Time
}

func (b *edgeBackoff) clear(profile string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for k := range b.until {
		if k.profile == profile {
			delete(b.until, k)
		}
	}
}

func (b *edgeBackoff) isBackedOffLocked(profile, model string, now time.Time) bool {
	check := func(k backoffKey) bool {
		until, ok := b.until[k]
		if !ok {
			return false
		}
		if !now.Before(until) {
			delete(b.until, k)
			return false
		}
		return true
	}
	return check(backoffKey{profile: profile, model: model}) ||
		(model != "" && check(backoffKey{profile: profile, model: ""}))
}

// isBackedOff reports whether (profile, model) — or a profile-wide wildcard
// entry with empty model — is inside its 429 quota cooldown window, pruning
// expired entries.
func (b *edgeBackoff) isBackedOff(profile, model string, now time.Time) bool {
	if !isSwitchedProfile(profile) {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.isBackedOffLocked(profile, model, now)
}

func parseRetryAfter(hdr string, now time.Time) time.Duration {
	hdr = strings.TrimSpace(hdr)
	d := fallbackCooldown
	if secs, err := strconv.Atoi(hdr); err == nil && secs > 0 {
		d = time.Duration(secs) * time.Second
	} else if t, err := http.ParseTime(hdr); err == nil && t.After(now) {
		d = t.Sub(now)
	}
	if d < minFallbackCooldown {
		return minFallbackCooldown
	}
	if d > maxFallbackCooldown {
		return maxFallbackCooldown
	}
	return d
}

// noteAndLog puts (profile, model) — or the whole profile when model is empty —
// on cooldown after a fallback-triggering status (429 quota/balance or 402) and
// logs the cooldown window.
func (b *edgeBackoff) noteAndLog(profile, model, retryAfter string, status int, now time.Time, logf func(string, ...any)) {
	d := b.note(profile, model, retryAfter, now)
	suffix := ""
	if model != "" {
		suffix = " (" + model + ")"
	}
	logf("fallback  %s%s returned %d (cooldown %s)", profile, suffix, status, d.Round(time.Second))
}

func (b *edgeBackoff) note(profile, model, retryAfter string, now time.Time) time.Duration {
	d := parseRetryAfter(retryAfter, now)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.until == nil {
		b.until = make(map[backoffKey]time.Time)
	}
	b.until[backoffKey{profile: profile, model: model}] = now.Add(d)
	return d
}
