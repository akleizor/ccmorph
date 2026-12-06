package quota

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"sort"
	"strings"
	"time"
)

// agyRun runs the Antigravity CLI; a var so tests answer without a process.
var agyRun = func(ctx context.Context, path string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, path, args...).Output()
}

// readAgy reads a provider=agy profile's plan windows from the CLI's own
// `agy usage --json`. The plan keeps separate pools (Gemini models; Claude and
// GPT models), each with a weekly and a five-hour window, and the CLI reports
// the fraction remaining, which the view carries as the fraction used. A group
// names its models by display name while routing matches ids, so `agy models`
// maps each listed name to every id whose display name starts with it (the ids
// carry an effort suffix).
func readAgy(name, agyPath string) Entry {
	e := Entry{Profile: name, Kind: "agy", Windows: []Window{}}
	if agyPath == "" {
		agyPath = "agy"
	}
	// An agent CLI's own read is not instant; the whole view still runs each
	// profile's read at once, so the bound only guards a hung process.
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	usage, err := agyRun(ctx, agyPath, "usage", "--json")
	if err != nil {
		return stale(name, e.Kind, "", "unreadable", "not read yet: "+agyError(err))
	}
	models, err := agyRun(ctx, agyPath, "models")
	if err != nil {
		return stale(name, e.Kind, "", "unreadable", "not read yet: "+agyError(err))
	}
	ws, perr := agyReading(usage, parseAgyModels(models))
	if perr != nil {
		e.Error = perr.Error()
		return e
	}
	e.Windows = ws
	save(name, Reading{Windows: ws, ReadAt: now().Unix()})
	fresh(&e)
	return e
}

// agyError words a failure the way the row shows it: a missing CLI has a working
// fix, and a refusal keeps the CLI's own words.
func agyError(err error) string {
	if errors.Is(err, exec.ErrNotFound) {
		return "agy not found — install the Antigravity CLI"
	}
	if msg := strings.TrimSpace(err.Error()); msg != "" {
		return msg
	}
	return "agy could not be read"
}

// agyModel is one row of `agy models`: the id a request names and its display
// name.
type agyModel struct{ ID, Name string }

// parseAgyModels reads the CLI's tab-separated catalogue. The CLI prints a
// progress line first; every line without an id separator is skipped.
func parseAgyModels(out []byte) []agyModel {
	var models []agyModel
	for _, line := range strings.Split(string(out), "\n") {
		id, name, ok := strings.Cut(strings.TrimSpace(line), "\t")
		id = strings.TrimSpace(id)
		if !ok || id == "" || strings.ContainsAny(id, " \t") {
			continue
		}
		models = append(models, agyModel{ID: id, Name: strings.TrimSpace(name)})
	}
	return models
}

// agyReading turns the CLI's usage reply into windows. Ids are the router's
// lengths — "7d" for the weekly window, "5h" for the five-hour one — and each
// window carries the ids its group covers, as the pools report one fraction for
// every model that draws on them.
func agyReading(out []byte, models []agyModel) ([]Window, error) {
	var r struct {
		Status  string `json:"status"`
		Error   string `json:"error"`
		Command *struct {
			Data *struct {
				Groups []struct {
					Name        string `json:"name"`
					Description string `json:"description"`
					Buckets     []struct {
						Name              string   `json:"name"`
						Window            string   `json:"window"`
						RemainingFraction *float64 `json:"remaining_fraction"`
						ResetTime         string   `json:"reset_time"`
					} `json:"buckets"`
				} `json:"groups"`
			} `json:"data"`
		} `json:"command"`
	}
	if json.Unmarshal(out, &r) != nil {
		return nil, errors.New("unreadable usage reply")
	}
	if r.Status != "SUCCESS" {
		if r.Error != "" {
			return nil, errors.New(r.Error)
		}
		return nil, errors.New("agy usage did not succeed")
	}
	if r.Command == nil || r.Command.Data == nil {
		return nil, errors.New("agy usage carried no groups")
	}
	ids := map[string]string{"weekly": "7d", "5h": "5h"}
	var ws []Window
	for _, g := range r.Command.Data.Groups {
		covered := agyGroupModels(g.Description, models)
		for _, b := range g.Buckets {
			id, known := ids[b.Window]
			if !known || b.RemainingFraction == nil {
				continue
			}
			used := 1 - *b.RemainingFraction
			w := Window{ID: id, Label: g.Name + " " + b.Name, Used: &used, Models: covered}
			// A zero reset is the CLI's "no reset in play": no window to pace.
			if at := epoch(b.ResetTime); at != nil && *at > 0 {
				w.ResetsAt = at
			}
			ws = append(ws, w)
		}
	}
	if len(ws) == 0 {
		return nil, errors.New("agy usage carried no window")
	}
	return ws, nil
}

// agyGroupModels names the model ids a group covers ("Models within this
// group: Gemini 4 Carbon, …"). A listed name carries no effort suffix, so it
// covers every id whose display name starts with it.
func agyGroupModels(description string, models []agyModel) []string {
	_, list, ok := strings.Cut(description, "Models within this group:")
	if !ok {
		return nil
	}
	var names []string
	for _, n := range strings.Split(list, ",") {
		if n = strings.TrimSpace(n); n != "" {
			names = append(names, n)
		}
	}
	var ids []string
	for _, m := range models {
		for _, n := range names {
			if m.Name == n || strings.HasPrefix(m.Name, n+" ") {
				ids = append(ids, m.ID)
				break
			}
		}
	}
	sort.Strings(ids)
	return ids
}
