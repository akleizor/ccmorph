package quota

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os/exec"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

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
	// Usage answered, so its measured fractions are readable even when the
	// catalogue is not. Without ids no pool can be attributed: every window
	// keeps its numbers as display-only, the row names the failed command,
	// and the last good attributed cache is left as it was.
	ws, perr := agyReading(usage, models)
	if perr != nil {
		e.Error = perr.Error()
		return e
	}
	e.Windows = ws
	if merr != nil {
		e.Error = "agy models: " + agyError(merr)
	} else {
		save(name, Reading{Windows: ws, ReadAt: now().Unix()})
	}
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
// windows, each named after the pool the provider reports. A pool whose models
// do not resolve keeps its measured windows as display-only: the view shows
// them, and the router never paces a model on them.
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
	var ws []Window
	for _, g := range r.Command.Data.Groups {
		covered, err := agyPlanGroupModels(g, models)
		ws = append(ws, agyBucketWindows(g, agyPoolName(g.Name), covered, err != nil)...)
	}
	return planWindows(ws)
}

// groupWindows maps a plan's pools through the shared model resolver and
// leaves out every pool it cannot attribute: the omission shape a reader that
// refuses to show an unattributed pool pins. The CLI's own read keeps such a
// pool visible as display-only instead (agyReading), never paced.
func groupWindows(groups []agyGroup, models []util.AgyModel) ([]Window, error) {
	var ws []Window
	for _, g := range groups {
		covered, err := agyPlanGroupModels(g, models)
		if err != nil {
			continue
		}
		ws = append(ws, agyGroupWindows(g, covered)...)
	}
	return planWindows(ws)
}

// agyGroupWindows turns one resolved pool's buckets into windows by the
// summary's own label: the pool's first model's family ("7d claude"). Ids are
// the router's lengths — "7d" for the weekly window, "5h" for the five-hour
// one — and each window carries the ids its group covers, as a pool reports
// one fraction for every model that draws on it. covered is that pool's
// resolved ids, never empty.
func agyGroupWindows(g agyGroup, covered []string) []Window {
	suffix := ""
	if family, _, _ := strings.Cut(covered[0], "-"); family != "" {
		suffix = family
	}
	return agyBucketWindows(g, suffix, covered, false)
}

// agyBucketWindows is the shared bucket conversion: the weekly and five-hour
// buckets become the router's "7d" and "5h" windows, with the fraction
// remaining reported as the fraction used and a zero reset left unset. suffix
// names the pool after the length; models is what the pool paces, nil for a
// display-only pool.
func agyBucketWindows(g agyGroup, suffix string, models []string, displayOnly bool) []Window {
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
		label := id
		if suffix != "" {
			label += " " + suffix
		}
		used := 1 - *b.RemainingFraction
		w := Window{ID: id, Label: label, Used: &used, Models: models, DisplayOnly: displayOnly}
		// A zero reset is the CLI's "no reset in play": no window to pace.
		if at := epoch(b.ResetTime); at != nil && *at > 0 {
			w.ResetsAt = at
		}
		ws = append(ws, w)
	}
	return ws
}

// agyPoolName is a pool's provider-reported name as the view spells it:
// whitespace trimmed and collapsed, control characters dropped, and "unnamed
// pool" when nothing is left. A pool keeps the provider's name; no family or
// model name is invented for one the provider left unnamed.
func agyPoolName(name string) string {
	var b strings.Builder
	space := false
	for _, r := range name {
		switch {
		case unicode.IsSpace(r):
			space = true
		case unicode.IsControl(r):
			continue
		default:
			if space && b.Len() > 0 {
				b.WriteByte(' ')
			}
			space = false
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "unnamed pool"
	}
	return b.String()
}

// planWindows rejects a reply with no measured window.
func planWindows(ws []Window) ([]Window, error) {
	if len(ws) == 0 {
		return nil, errors.New("the plan carried no window")
	}
	return ws, nil
}

// modelMarker introduces the models a plan pool covers in its description.
const modelMarker = "Models within this group:"

// The reasons a pool's models cannot resolve, named once so both readers of a
// group's marker — the CLI, which displays the pool without pacing, and the quota
// summary, whose read fails naming it — answer from one judgement and neither
// can invent a third: above all not "every model", which an empty id list
// would mean.
var (
	errPoolNamesNoModel = errors.New("names no model")
	errPoolMatchesNone  = errors.New("matches no served model")
)

// agyGroupModels names the model ids a pool's catalogue rows carry ("Models
// within this group: Gemini 4 Carbon, …"), or why it cannot: a missing marker
// names no model. With the marker present, a pool with no catalogue match
// (including an
// empty list) matches no served model. The
// catalogue's display names carry the effort suffix, so a bare listed name
// covers its suffixed variants and nothing else: "Gemini 4 Carbon" must not
// take "Gemini 4 Carbon Mini". The answer is never an empty list — an empty
// list means every model to the router, and that would pace one pool on
// another's quota. The plan readers that pace the CLI's own ids ask
// agyPlanGroupModels instead; the antigravity provider asks this one
// directly: its catalogue is what that bridge serves, and an id it does not
// list must not become a routing candidate on another provider's strength.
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

// agyPlanGroupModels is the agy plan readers' pace list: the pool's resolved
// ids plus each family's bare base beside its suffixed variants (#1317 —
// #1315 made the bare ids selectable and a turn on one draws on the same
// plan pool, so pacing must never treat the bare spelling as unlimited
// headroom on a spent pool). A base is derived through
// util.StripAgyEffortSuffix, so an id whose suffix is not an effort level
// ("…-neon", "…-argon") gains nothing, and one entry per spelling however
// many rows name it. This enrichment belongs to the CLI plan only: the
// antigravity provider's summary names what its bridge catalogue lists.
func agyPlanGroupModels(g agyGroup, models []util.AgyModel) ([]string, error) {
	ids, err := agyGroupModels(g, models)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, 2*len(ids))
	for _, id := range ids {
		out = append(out, id)
		if base, ok := util.StripAgyEffortSuffix(id); ok && !slices.Contains(out, base) {
			out = append(out, base)
		}
	}
	sort.Strings(out)
	return out, nil
}
