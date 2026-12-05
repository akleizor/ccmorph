package router

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/akleizor/ccmorph/agentproxy"
	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/quota"
	"github.com/akleizor/ccmorph/shim"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/modelid"
	"github.com/akleizor/ccmorph/util/paths"
)

// QuotaInput is `ccmorph quota`'s stdin for these profiles, built by the cli,
// which owns how each profile's sign-in reaches the quota reader.
var QuotaInput func(names []string) string

const quotaTTL = 300

// subscriptionModels: what a Claude subscription serves through Claude Code's aliases.
var subscriptionModels = []string{"opus", "sonnet", "haiku"}

type served struct {
	name, class string
	// explicit is the profile's own router_class declaration, empty when the
	// named conf carries none the router may take (#1211).
	explicit string
	models   []string
}

// Class sources, as `router status` shows them: where the class was decided.
const (
	ClassFromProfile = "profile setting" // router_class in the profile's own conf
	ClassFromRouter  = "router.json"     // profiles.<name>.class, the legacy override
	ClassAutomatic   = "automatic"       // inferred from the profile's kind and fields
)

// profileNames is every valid, non-symlinked conf in the profile root,
// the one scan util.ValidConfs holds for both its readers (#848).
func profileNames() []string {
	var names []string
	for _, conf := range util.ValidConfs(paths.ProfileRoot()) {
		names = append(names, strings.TrimSuffix(filepath.Base(conf), ".conf"))
	}
	return names
}

// confOverrideError preserves the file that failed, not the nominal profile.
// Removing the nominal profile would not repair a refused override.
type confOverrideError struct {
	path string
	err  error
}

func (e *confOverrideError) Error() string { return e.err.Error() }
func (e *confOverrideError) Unwrap() error { return e.err }

// namedConfPath is the conf the profile's name itself spells in the profile
// root — the file rm and mv move with the profile, and the only file whose
// router_class line classes it (#1211).
func namedConfPath(name string) string {
	return filepath.Join(paths.ProfileRoot(), name+".conf")
}

func readProfileConf(name string) (string, map[string]string, error) {
	path, err := ctxwindow.ProfilePath(name)
	if err != nil {
		return "", nil, err
	}
	_, fields, err := ctxwindow.ReadConf(path)
	if err != nil && path != namedConfPath(name) {
		return path, nil, &confOverrideError{path: path, err: err}
	}
	return path, fields, err
}

func profileRefusalNotice(name string, err error) string {
	var override *confOverrideError
	if errors.As(err, &override) {
		return util.SkipNotice(name, fmt.Sprintf("MODEL_WINDOW_PROFILE_CONF=%q: %v; fix that file or unset MODEL_WINDOW_PROFILE_CONF", override.path, override.err))
	}
	return util.SkipNotice(name, profile.Repair(err, name))
}

// readServed reads one profile's class and served IDs without using the network.
func readServed(name string) (served, error) {
	path, f, err := readProfileConf(name)
	if err != nil {
		return served{}, err
	}
	s := served{name: name, class: "api"}
	typ := f["type"]
	// The class a profile declares for itself is read from its own named conf
	// only: a MODEL_WINDOW_PROFILE_CONF points the served-model and inference
	// reads at another file, and that file's class line must not class every
	// profile. Only API-key confs (the folded proxy among them) may carry it,
	// as the conf validator accepts it for those types alone (#1211).
	if typ == "apikey" || typ == "proxy" {
		src := f
		if path != namedConfPath(name) {
			_, alt, err := ctxwindow.ReadConf(namedConfPath(name))
			if err != nil {
				alt = nil // a named conf the router cannot read declares no class
			}
			src = alt
		}
		if v := src["router_class"]; profile.ValidRouterClass(v) {
			s.explicit = v
		}
	}
	switch {
	case typ == "sub" || typ == "token":
		s.class, s.models = "subscription", subscriptionModels
		return s, nil
	case typ == "provider" && (f["provider"] == "codex" || f["provider"] == "antigravity"):
		s.class = "subscription"
	case f["monthly_budget_usd"] != "":
		s.class = "budget"
	}
	set := map[string]bool{}
	for m := range ctxwindow.DiscoveredValues(f) {
		set[m] = true
	}
	for _, k := range modelid.TierWords {
		set[f["env."+modelid.TierEnvKey(k)]] = true
	}
	set[f["model"]] = true
	for m := range set {
		m = modelid.TrimWindowMarker(m)
		if m != "" && !ctxwindow.IsExcluded(f, m) && !slices.Contains(s.models, m) {
			s.models = append(s.models, m)
		}
	}
	sort.Strings(s.models)
	if len(s.models) == 0 && f["provider"] == "codex" {
		s.models = []string{"luna", "terra", "sol"}
	}
	return s, nil
}

type snapshot struct {
	ReadAt  float64       `json:"read_at"`
	Entries []quota.Entry `json:"entries"`
}

// readQuota is every profile's windows and spend as `ccmorph quota --json` reads
// them, kept for quotaTTL seconds. cachedOnly never starts a live sweep: it
// takes any stored reading, however old, so a hook never waits on a usage
// endpoint, and a fresh state dir answers with the missing-reading note.
func readQuota(names []string, refresh, cachedOnly bool) map[string]quota.Entry {
	path := filepath.Join(routerDir(), "quota.json")
	var snap snapshot
	have := readJSON(path, &snap)
	if cachedOnly && !have {
		byName := make(map[string]quota.Entry, len(names))
		for _, n := range names {
			byName[n] = quota.Entry{Profile: n, Error: "not read yet: no stored quota reading"}
		}
		return byName
	}
	if !cachedOnly && (refresh || !have || nowSec()-snap.ReadAt >= quotaTTL) && QuotaInput != nil {
		var out bytes.Buffer
		quota.Main([]string{"--json"}, strings.NewReader(QuotaInput(names)), &out, io.Discard)
		var got struct{ Profiles []quota.Entry }
		if json.Unmarshal(out.Bytes(), &got) == nil {
			snap = snapshot{ReadAt: nowSec(), Entries: got.Profiles}
			_ = writeJSON(path, snap)
		}
	}
	byName := map[string]quota.Entry{}
	for _, e := range snap.Entries {
		byName[e.Profile] = e
	}
	return byName
}

var windowLength = map[string]float64{"5h": 5 * 3600, "7d": 7 * 86400}

// windows turns a quota entry into router windows. A window past its reset
// starts again empty; a budget is one window over the calendar month.
func windows(e quota.Entry, now float64) []Window {
	var out []Window
	for _, w := range e.Windows {
		length := windowLength[w.ID[:min(2, len(w.ID))]]
		// A window with no share is not a reading to pace on: a budget month
		// whose cost is unknown carries none (#795).
		if length == 0 || w.ResetsAt == nil || w.Used == nil {
			continue
		}
		x := Window{Name: w.ID, Used: math.Max(0, math.Min(1, *w.Used)), ResetsAt: float64(*w.ResetsAt), Length: length, Models: w.Models}
		// Claude's per-model weekly windows ("7d_opus") pace only that alias.
		if _, model, ok := strings.Cut(w.ID, "_"); ok && len(x.Models) == 0 {
			x.Models = []string{model}
		}
		if x.ResetsAt <= now {
			x.ResetsAt += (math.Floor((now-x.ResetsAt)/length) + 1) * length
			x.Used = 0
		}
		out = append(out, x)
	}
	// A budget is the month's priced spend over the budget. When no turn this
	// month carried a price there is no share to show, so the bar carries no
	// number: the profile answers like one with no reading, quota-unknown,
	// never a 0% picture of a month with unknown spend (#301, #776).
	if s := e.Spend; s != nil && s.BudgetUSD != nil && *s.BudgetUSD > 0 && !s.AllUnpriced() {
		t := time.Unix(int64(now), 0)
		start := time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, t.Location())
		end := start.AddDate(0, 1, 0)
		out = append(out, Window{Name: "month", Used: math.Min(1, s.MonthUSD/(*s.BudgetUSD)),
			ResetsAt: float64(end.Unix()), Length: end.Sub(start).Seconds()})
	}
	return out
}

// Profiles is every ccmorph profile as the router sees it, with the notes a
// missing reading left.
func Profiles(c Config, refresh, cachedOnly bool, only []string) ([]Profile, []string) {
	names := profileNames()
	readings := readQuota(names, refresh, cachedOnly) // the stored snapshot always covers every profile
	if only != nil {
		names = slices.DeleteFunc(names, func(n string) bool { return !slices.Contains(only, n) })
	}
	now := nowSec()
	var out []Profile
	var notes []string
	for _, n := range names {
		s, err := readServed(n)
		if err != nil {
			notes = append(notes, profileRefusalNotice(n, err))
			continue
		}
		pc := c.Profiles[n]
		// A class is decided by the most specific source that speaks: the
		// profile's own declaration, then the legacy router.json override it
		// preserves, then inference. A declaration the validator would refuse
		// never reaches here (readServed checked it); a router.json class is
		// applied as written, as it always was (#1211).
		class, source := s.class, ClassAutomatic
		if pc.Class != "" {
			class, source = pc.Class, ClassFromRouter
		}
		if s.explicit != "" {
			class, source = s.explicit, ClassFromProfile
		}
		p := Profile{Name: n, Class: class, ClassSource: source, Reserved: pc.Reserved, Enabled: !pc.Disabled,
			UnavailableUntil: unavailableUntil(n)}
		for _, m := range s.models {
			if !slices.Contains(c.DisabledModels, m) && !slices.Contains(pc.DisabledModels, m) &&
				!advisor(m, c.AdvisorOnly) && unavailableUntil(n+"/"+m) <= now {
				p.Models = append(p.Models, m)
			}
		}
		if e, ok := readings[n]; ok && (p.Class == "subscription" || p.Class == "budget") {
			p.Windows = windows(e, now)
			if e.Error != "" {
				notes = append(notes, n+": "+e.Error)
			}
		}
		out = append(out, p)
	}
	return out, notes
}

func advisor(model string, fragments []string) bool {
	for _, a := range fragments {
		if a != "" && strings.Contains(strings.ToLower(model), strings.ToLower(a)) {
			return true
		}
	}
	return false
}

// blendedPrices is list price in $ per 1M tokens at an agent's usual 3 input : 1 output.
func blendedPrices(models []string) map[string]float64 {
	book := shim.CachedOwnedPriceBook("")
	out := map[string]float64{}
	for _, m := range models {
		if in, outp, ok := book.Lookup(m); ok {
			out[m] = (3*in + outp) / 4
		}
	}
	return out
}

// labeler is every routable model's label: aliases by their own words, other
// IDs by a cached decider label, the user's labels over both, and prices from
// ccmorph's price book. A deadline stops new decider calls (the hook's budget).
func labeler(c Config, profiles []Profile, d *Decider, deadline time.Time) func(string, string) (Label, bool) {
	labels := map[string]Label{}
	var models []string
	for _, p := range profiles {
		if p.Reserved || !p.Enabled {
			continue
		}
		for _, m := range p.Models {
			if _, done := labels[m]; done {
				continue
			}
			models = append(models, m)
			if p.Class == "subscription" && namedTier(m) {
				labels[m] = HeuristicLabel(m)
				continue
			}
			left := time.Until(deadline)
			if deadline.IsZero() {
				left = 3 * time.Second
			}
			labels[m] = labelModel(m, d, min(left, 3*time.Second))
		}
	}
	prices := blendedPrices(models)
	for m, l := range labels {
		if fixed, ok := c.Labels[m]; ok {
			if fixed.Family != "" {
				l.Family = fixed.Family
			}
			if fixed.Tier != "" {
				l.Tier = fixed.Tier
			}
			if fixed.Vision != nil {
				l.Vision = fixed.Vision
			}
			l.ImageGen = l.ImageGen || fixed.ImageGen
		}
		if p, ok := prices[m]; ok {
			l.Price = p
		}
		labels[m] = l
	}
	return func(_, m string) (Label, bool) { l, ok := labels[m]; return l, ok }
}

// SessionProfile is the profile this Claude Code session's inference runs on.
// Its config dir names the Claude account profile; inside a Remote Control edge
// session the edge's word decides, asked of its owner: agentproxy's shared
// switch selection answers this session's own word when it has one, and
// believes a switched-in profile's word only on that edge's published hold
// (held.<pid>.json), so a word a restart left behind answers the edge's route,
// never a profile whose aliases the hook would build for nothing (#1187; the
// ported reader this replaced was kind 59's 2026-11-24 incident). The hold is
// the proxy's last published snapshot, not a live lock: a handoff that waits
// after this read, or a pin inside a running loop, stays the proxy's to
// honour on the request itself.
func SessionProfile() string { return sessionProfile("") }

// sessionProfile is SessionProfile asked for one session id, so the hook's
// answer honours `--switch --session` the way the proxy's own routing does.
func sessionProfile(sessionID string) string {
	n := filepath.Base(os.Getenv("CLAUDE_CONFIG_DIR"))
	if port, ok := edgePort(); ok {
		n = agentproxy.EdgeSessionProfile(rcBridge(), sessionID, n, port)
	}
	if profile.ValidName(n) {
		return n
	}
	return ""
}
