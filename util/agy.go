package util

import (
	"context"
	"os/exec"
	"strings"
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
