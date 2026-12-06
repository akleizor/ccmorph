package quota

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/akleizor/ccmorph/util"
)

// readAgy reads a provider=agy profile's plan windows from the CLI's own
// `agy usage --json`. The plan keeps separate pools (Gemini models; Claude and
// GPT models), each with a weekly and a five-hour window, and the CLI reports
// the fraction remaining, which the view carries as the fraction used. A group
// names its models by display name while routing matches ids, so `agy models`
// maps each listed name to the ids of its effort variants.
func readAgy(name, agyPath string) Entry {
	e := Entry{Profile: name, Kind: "agy", Windows: []Window{}}
	// An agent CLI's own read is not instant; the whole view still runs each
	// profile's read at once, so the bound only guards a hung process.
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	var (
		usage  []byte
		models []util.AgyModel
		uerr   error
		merr   error
	)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		usage, uerr = exec.CommandContext(ctx, agyPath, "usage", "--json").Output()
	}()
	go func() {
		defer wg.Done()
		models, merr = util.AgyModels(ctx, agyPath)
	}()
	wg.Wait()
	if uerr != nil {
		return stale(name, e.Kind, "", "unreadable", "not read yet: "+agyError(uerr))
	}
	if merr != nil {
		return stale(name, e.Kind, "", "unreadable", "not read yet: agy models: "+agyError(merr))
	}
	ws, perr := agyReading(usage, models)
	if perr != nil {
		e.Error = perr.Error()
		return e
	}
	e.Windows = ws
	save(name, Reading{Windows: ws, ReadAt: now().Unix()})
	fresh(&e)
	return e
}

// agyError words a failure the way the row shows it: a missing CLI has a
// working fix, and anything else keeps the CLI's own words.
func agyError(err error) string {
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist) {
		return "agy not found — install the Antigravity CLI"
	}
	// Output keeps a failed run's stderr: the CLI's own last line is the
	// reason, where "exit status 2" is not.
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if line := lastLine(string(exit.Stderr)); line != "" {
			return line
		}
	}
	return err.Error()
}

// lastLine is the last non-empty line of a CLI's stderr.
func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if l := strings.TrimSpace(lines[i]); l != "" {
			return l
		}
	}
	return ""
}

// agyBucket is one window of a pool, and agyGroup is a pool: its buckets share
// one set of models.
type agyBucket struct {
	Name              string   `json:"name"`
	Window            string   `json:"window"`
	RemainingFraction *float64 `json:"remaining_fraction"`
	ResetTime         string   `json:"reset_time"`
}

type agyGroup struct {
	Name        string      `json:"name"`
	Description string      `json:"description"`
	Buckets     []agyBucket `json:"buckets"`
}

// agyReading parses the Antigravity CLI's usage reply and maps its pools to
// windows.
func agyReading(out []byte, models []util.AgyModel) ([]Window, error) {
	var r struct {
		Status  string `json:"status"`
		Error   string `json:"error"`
		Command struct {
			Data struct {
				Groups []agyGroup `json:"groups"`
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
	return groupWindows(r.Command.Data.Groups, models)
}

// groupWindows turns a plan's pools into windows, shared by the CLI's usage
// reply and Antigravity's own quota summary. A pool whose models do not
// resolve cannot be paced: its windows are left out, never emitted with an
// empty list (which means every model).
func groupWindows(groups []agyGroup, models []util.AgyModel) ([]Window, error) {
	var ws []Window
	for _, g := range groups {
		covered, err := agyGroupModels(g, models)
		if err != nil {
			continue
		}
		ws = append(ws, agyGroupWindows(g, covered)...)
	}
	return planWindows(ws)
}

// agyGroupWindows turns one resolved pool's buckets into windows. Ids are the
// router's lengths — "7d" for the weekly window, "5h" for the five-hour one —
// and each window carries the ids its group covers, as a pool reports one
// fraction for every model that draws on it. covered is that pool's resolved
// ids, never empty.
func agyGroupWindows(g agyGroup, covered []string) []Window {
	var ws []Window
	for _, b := range g.Buckets {
		var id string
		switch b.Window {
		case "weekly":
			id = "7d"
		case "5h":
			id = "5h"
		default:
			continue
		}
		if b.RemainingFraction == nil {
			continue
		}
		// The label names the pool by its first model's family ("7d claude"),
		// so the 8-column label leaves room for the bar, the percent and the
		// reset.
		label := id
		if family, _, _ := strings.Cut(covered[0], "-"); family != "" {
			label += " " + family
		}
		used := 1 - *b.RemainingFraction
		w := Window{ID: id, Label: label, Used: &used, Models: covered}
		// A zero reset is the CLI's "no reset in play": no window to pace.
		if at := epoch(b.ResetTime); at != nil && *at > 0 {
			w.ResetsAt = at
		}
		ws = append(ws, w)
	}
	return ws
}

// planWindows ends one reply's mapping: pools that produced no window carry
// nothing the router can pace, which is an error, never an empty answer.
func planWindows(ws []Window) ([]Window, error) {
	if len(ws) == 0 {
		return nil, errors.New("the plan carried no window")
	}
	return ws, nil
}

// modelMarker introduces the models a plan pool covers in its description.
const modelMarker = "Models within this group:"

// The reasons a pool's models cannot resolve, named once so both readers of a
// group's marker — the CLI's listing, which skips such a pool, and the quota
// summary, whose read fails naming it — answer from one judgement and neither
// can invent a third: above all not "every model", which an empty id list
// would mean.
var (
	errPoolNamesNoModel = errors.New("names no model")
	errPoolMatchesNone  = errors.New("matches no served model")
)

// agyGroupModels names the model ids a pool covers ("Models within this group:
// Gemini 4 Carbon, …"), or why it cannot: a missing marker names no model.
// With the marker present, a pool with no catalogue match (including an
// empty list) matches no served model. The
// catalogue's display names carry the effort suffix, so a bare listed name
// covers its suffixed variants and nothing else: "Gemini 4 Carbon" must not
// take "Gemini 4 Carbon Mini". The answer is never an empty list — an empty
// list means every model to the router, and that would pace one pool on
// another's quota.
func agyGroupModels(g agyGroup, models []util.AgyModel) ([]string, error) {
	_, list, ok := strings.Cut(g.Description, modelMarker)
	if !ok {
		return nil, errPoolNamesNoModel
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
			if m.Name == n || strings.HasPrefix(m.Name, n+" (") {
				ids = append(ids, m.ID)
				break
			}
		}
	}
	if len(ids) == 0 {
		return nil, errPoolMatchesNone
	}
	sort.Strings(ids)
	return ids, nil
}
