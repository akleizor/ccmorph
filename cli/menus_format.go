package cli

import (
	"strings"

	"github.com/akleizor/ccmorph/cli/ops"
	"github.com/akleizor/ccmorph/cli/ui"
	"github.com/akleizor/ccmorph/util/modelid"
)

// modelRows is the picker's text for gateway models: one
// "<id>\t<owner or display name>" per line.
func modelRows(rows []ops.ModelRow) string {
	lines := make([]string, len(rows))
	for i, r := range rows {
		lines[i] = r.ID + "\t" + r.Label
	}
	return strings.Join(lines, "\n")
}

// nativeAliases is the picker's rows for a subscription route's native tiers:
// one "<word>\tClaude Code <Word> alias" per tier word, in the list's order.
// Built from modelid.TierWords, so the picker cannot offer a word the store does
// not resolve and cannot miss one it does (#539).
func nativeAliases() string {
	words := modelid.TierWords()
	rows := make([]string, len(words))
	for i, w := range words {
		rows[i] = w + "\tClaude Code " + title(w) + " alias"
	}
	return strings.Join(rows, "\n")
}

// effortLabel is the picker's label for one effort level: the plain name,
// naming beside it the value the commands accept (#367).
func effortLabel(value string) string {
	label := strings.ToUpper(value[:1]) + strings.ToLower(value[1:])
	if value == "xhigh" {
		label = "Extra high (xhigh)"
	}
	return label
}

func title(s string) string { return strings.ToUpper(s[:1]) + s[1:] }

// menuRows is the list every model menu opens on: the current value first, as
// the Keep row, then the catalogue without it. keep offers that row even when
// nothing is set, as config can keep the unsaved state — worded as what
// keeping it means at launch (#381); custom adds the custom-ID escape, which
// belongs to the commands that can save one.
func menuRows(slot, current, typ, base, rows string, keep, custom bool) []string {
	menu := []string{}
	if keep {
		shown := current
		if shown == "" {
			shown = ui.UnsavedLabel(slot, ops.Maskable(typ, base))
		}
		menu = append(menu, "@keep\tKeep "+shown)
	}
	for _, row := range ui.SplitRows(rows) {
		value := ui.RowID(row)
		if value == current {
			continue
		}
		menu = append(menu, value+"\t"+value+"\t"+strings.TrimPrefix(row, value+"\t"))
	}
	if custom && slot == "model" {
		menu = append(menu, "@custom\tEnter a custom model ID…")
	}
	return menu
}
