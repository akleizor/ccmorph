package cli

// Context helpers: the engine-integer spelling the launch reads windows and
// reserves with (engineInt), the fatal-withhold flag read the diagnostics
// answer for (withheld), the projection argv the launch's options and env keys
// build into (projectionArgs), and the disguised-id and refuse-before-
// compaction warnings the invariant half prints (reportInvariant).
// Moved verbatim from context.go (GH-1737); behavior unchanged.

import (
	"os"
	"strconv"
	"strings"

	"github.com/akleizor/ccmorph/cli/ops"
)

func engineInt(v string) string {
	if n, ok := ops.EngineInt(v); ok {
		return strconv.FormatInt(n, 10)
	}
	return ""
}

func withheld() string {
	if v := os.Getenv("CCMORPH_WITHHOLD_FATAL"); v != "" {
		return v
	}
	return "0"
}

// projectionArgs is _ccm_projection_args: the launch's options, then a --strip
// for every key the launch env sets.
func projectionArgs(opts, penv []string) []string {
	out := append([]string{}, opts...)
	for _, e := range penv {
		if k, _, ok := strings.Cut(e, "="); ok {
			out = append(out, "--strip", k)
		}
	}
	return out
}

// reportInvariant prints the disguised-id and refuse-before-compaction warnings,
// in the order the diagnostics produced them. A warning, never a refusal.
func (flow *contextProjector) reportInvariant(name string, records []ops.Record) {
	for _, rec := range records {
		kind, text := rec.Kind, rec.Text
		switch kind {
		case "disguised":
			flow.env.warn("'" + name + "' uses a disguised model id (capped at 200k) — select " + text)
		case "unsafe":
			for _, line := range strings.Split(text, "\n") {
				if line != "" {
					flow.env.warn("'" + name + "': " + line)
				}
			}
		}
	}
}
