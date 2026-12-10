package util

import (
	"context"
	"os/exec"
	"strings"

	"github.com/akleizor/ccmorph/profile"
)

// AgyModel is one row of the Antigravity CLI's `agy models`: the id a request
// names and its display name.
type AgyModel struct{ ID, Name string }

// AgyModels runs `agy models` and reads its tab-separated rows. The core's
// adapter serves this catalogue and the quota reader maps pools onto it, so one
// reader owns the format.
func AgyModels(ctx context.Context, agy string) ([]AgyModel, error) {
	out, err := exec.CommandContext(ctx, agy, "models").Output()
	if err != nil {
		return nil, err
	}
	return ParseAgyModels(out), nil
}

// ParseAgyModels reads the CLI's tab-separated catalogue. The CLI prints a
// progress line first; every line without an id separator is skipped.
func ParseAgyModels(out []byte) []AgyModel {
	var models []AgyModel
	for _, line := range strings.Split(string(out), "\n") {
		id, name, ok := strings.Cut(strings.TrimSpace(line), "\t")
		id = strings.TrimSpace(id)
		if !ok || id == "" || strings.ContainsAny(id, " \t") {
			continue
		}
		models = append(models, AgyModel{ID: id, Name: strings.TrimSpace(name)})
	}
	return models
}

// agyEffortLevels extends profile.Efforts (the repo's SSOT for effort levels)
// with "none", which agy accepts when thinking is disabled.
var agyEffortLevels = append([]string{"none"}, profile.Efforts...)

// IsAgyEffort reports whether level is an effort value agy's --effort accepts.
func IsAgyEffort(level string) bool {
	for _, lvl := range agyEffortLevels {
		if level == lvl {
			return true
		}
	}
	return false
}

// StripAgyEffortSuffix splits an effort-suffixed agy model id (such as
// "gemini-4-neon-medium") into its bare base id ("gemini-4-neon"). The base id
// accepts `--effort <level>` / ACP `thought_level`, letting Claude Code's
// /effort control drive the thinking tier directly.
func StripAgyEffortSuffix(model string) (string, bool) {
	low := strings.ToLower(model)
	for _, lvl := range agyEffortLevels {
		s := "-" + lvl
		if len(model) > len(s) && strings.HasSuffix(low, s) {
			return model[:len(model)-len(s)], true
		}
	}
	return model, false
}

// StripAgyEffortLabel removes a trailing parenthesized effort tier from an agy
// display name (e.g. "Gemini 4 Neon (Medium)" -> "Gemini 4 Neon").
func StripAgyEffortLabel(name string) string {
	low := strings.ToLower(name)
	for _, lvl := range agyEffortLevels {
		s := " (" + lvl + ")"
		if strings.HasSuffix(low, s) {
			return strings.TrimSpace(name[:len(name)-len(s)])
		}
	}
	return name
}
