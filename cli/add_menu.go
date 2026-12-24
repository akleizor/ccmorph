package cli

import (
	"strconv"
	"strings"
)

// signInInputEnded is what the first add menu says to a piped stream that ends
// before it answers: the same refusal every other picker prints for a selection
// no terminal is there to carry, with the shape of the pipe that works on that
// one line (#1246). A reader told only that a terminal is needed has nothing to
// run instead — INTENT promise 8 wants the reason and the next step together,
// since a refusal the reader cannot act on is the same silence in another font.
//
// The example is `2`, the Claude token: that row is second whatever the machine
// carries, while the gateway rows after it move with the bridge's own list
// (#414), and the numbers this line teaches are the ones the menu above prints.
// The credential is named and never spelled, so the sentence a reader copies
// out of the scrollback cannot carry a secret into their shell history or this
// run's log (INTENT promise 5).
func signInInputEnded(name string) string {
	return "selection needs a terminal; pass the value directly: pipe one answer per line to ccmorph add " +
		name + " (for example, 2 then the Claude token)"
}

// methodAction is what a sign-in menu answer chooses: the row's kind and, for
// a browser login, its provider. The old inline switch's order is kept whole —
// the fixed rows answer first, then a provider number, then a provider name,
// then a "sub…" prefix — so a name a provider could also answer with keeps
// resolving to the row it always did. Only the rows the menu prints are
// answers: the More sign-ins row exists without the bridge alone, so `more`
// with the bridge on PATH re-asks like any unlisted word (#727).
func methodAction(choice string, providers []string, haveBridge bool) (kind, provider string, ok bool) {
	if !haveBridge && choice == strconv.Itoa(4+len(providers)) {
		choice = "more"
	}
	switch choice {
	case "1", "sub", "subscription":
		return "sub", "", true
	case "2", "token", "oauth_token", "oauth-token":
		return "token", "", true
	case "3", "apikey", "api_key", "api-key":
		return "apikey", "", true
	case "more":
		if haveBridge {
			return "", "", false
		}
		return "more", "", true
	}
	if n, err := strconv.Atoi(choice); err == nil && n >= 4 && n < 4+len(providers) {
		return "provider", providers[n-4], true
	}
	for _, p := range providers {
		if strings.EqualFold(choice, p) {
			return "provider", p, true
		}
	}
	if strings.HasPrefix(choice, "sub") {
		return "sub", "", true
	}
	return "", "", false
}
