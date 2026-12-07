package quota

// PacingExemption is the reason an Antigravity profile's served model carries
// when no usable window covers it: this reading has no usable Antigravity
// quota window to pace the model with. It names what ccmorph could read, not
// what Google imposes — an exempt model is not an unlimited one, it is one
// the local router declines to pace on borrowed evidence (#1250).
const PacingExemption = "no usable Antigravity quota window reported"

// WindowPaces answers whether one window paces one exact model id: it names
// the id (an empty model list is never a wildcard — that would pace one
// pool's quota across every model), carries a period the router knows how to
// pace ("5h" or "7d"), reports a used share in [0,1], and names a positive
// reset. This is the single judgement the coverage report and the router's
// per-model verdicts share, so a window the reader never counted as covering
// an id cannot reappear as pacing in the router (#1250).
func WindowPaces(w Window, id string) bool {
	if id == "" || len(w.Models) == 0 {
		return false
	}
	switch w.ID {
	case "5h", "7d":
	default:
		return false
	}
	if w.Used == nil || !(*w.Used >= 0 && *w.Used <= 1) {
		return false
	}
	if w.ResetsAt == nil || *w.ResetsAt <= 0 {
		return false
	}
	for _, m := range w.Models {
		if m == id {
			return true
		}
	}
	return false
}

// WindowPacesAny is WindowPaces for a whole window: whether it paces anything
// at all — the filter the router applies before converting an Antigravity
// reading's windows, so a legacy row's wildcard window never paces models it
// never named.
func WindowPacesAny(w Window) bool {
	if len(w.Models) == 0 {
		return false
	}
	for _, m := range w.Models {
		if WindowPaces(w, m) {
			return true
		}
	}
	return false
}

// antigravityCoverage is the per-id verdict over one coverage read: for every
// served id, a usable window or an exemption naming its reason. An empty
// result means every served id is covered and the map stays nil, so an
// absent exemption block and an empty one say the same thing.
func antigravityCoverage(served []string, ws []Window) map[string]string {
	var ex map[string]string
	for _, id := range served {
		covered := false
		for _, w := range ws {
			if WindowPaces(w, id) {
				covered = true
				break
			}
		}
		if !covered {
			if ex == nil {
				ex = map[string]string{}
			}
			ex[id] = PacingExemption
		}
	}
	return ex
}
