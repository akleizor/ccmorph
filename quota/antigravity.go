package quota

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strings"

	"github.com/akleizor/ccmorph/util"
)

// antigravityModelsURL is Antigravity's own model list, the one its IDE and
// cliproxyapi call; it names each model's id and display name. The plan's
// weekly window is not in it.
var antigravityModelsURL = "https://cloudcode-pa.googleapis.com/v1internal:fetchAvailableModels"

// antigravityQuotaURL is the plan's own quota summary, the pools the IDE's
// usage view shows: each group carries a weekly and a five-hour window.
var antigravityQuotaURL = "https://cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary"

// antigravityAnswer is one endpoint's reply.
type antigravityAnswer struct {
	body   []byte
	status int
	err    error
}

// ServedLister answers, for the Antigravity profile name whose auth dir the
// caller passed as dir, the exact chat ids the same profile's unfiltered
// `models` verb prints, or the reason no listing came. It is the coverage
// seam: the bridge listing is the only answer to "which models does this
// profile actually serve", and the quota reader must not pace a narrower set
// than it without saying so (#1250).
type ServedLister func(name, dir string) ([]string, error)

// readAntigravity reads one Antigravity (Google AI plan) profile's quota
// pools. served is the coverage seam above; nil keeps the pre-#1250 read
// whole — the pools alone, no per-id inventory.
func readAntigravity(client *http.Client, name, dir string, served ServedLister) Entry {
	e := Entry{Profile: name, Kind: "antigravity", Windows: []Window{}}
	a, err := clipAuthFile(dir, "antigravity")
	if errors.Is(err, errSignInExpired) {
		return stale(e.Profile, e.Kind, e.Plan, "sign-in expired", "sign-in expired; run `ccmorph login "+name+"` to sign in again")
	}
	if err != nil {
		e.Error = err.Error()
		return e
	}
	quota, list := antigravityAnswers(client, a)
	// The list is judged first: its sign-in rung is the whole read's, and it
	// must fire before the summary's degrade can turn a refused sign-in into
	// a stale row — the summary verdict's premise is this call order (#1241).
	if v, ok := usageVerdict(e, list.status, list.err); !ok {
		return v
	}
	if v, ok := antigravitySummaryVerdict(e, quota); !ok {
		return v
	}
	// The served listing is asked after both endpoints answered: a read the
	// plan itself refused or degraded never brings up a bridge to list
	// models it will not report on (#1250).
	var servedIDs []string
	var serr error
	if served != nil {
		servedIDs, serr = served(name, dir)
	}
	models, merr := antigravityModels(list.body)
	if merr != nil {
		e.Error = merr.Error()
		return e
	}
	ws, perr := antigravitySummaryReading(quota.body, antigravityCatalogue(models, servedIDs, dir))
	if perr != nil {
		e.Error = perr.Error()
		return e
	}
	if served != nil && serr == nil {
		servedIDs = sortedUnique(servedIDs)
	}
	ws = append(ws, antigravityPerIDWindows(models, servedIDs, ws)...)
	if served == nil {
		e.Windows = ws
		save(name, Reading{Windows: ws, ReadAt: now().Unix()})
		fresh(&e)
		return e
	}
	if serr != nil || len(servedIDs) == 0 {
		// The listing failed: the windows the plan answered stand, but no
		// complete inventory or exemptions are published, and the cache's
		// last good coverage reading keeps its place.
		e.Windows = ws
		e.CoverageError = "coverage unknown: " + coverageFailure(serr)
		prev, _ := load(name)
		save(name, Reading{Windows: ws, ServedModels: prev.ServedModels,
			PacingExemptions: prev.PacingExemptions, ReadAt: now().Unix()})
		fresh(&e)
		return e
	}
	e.Windows = ws
	e.ServedModels = servedIDs
	e.PacingExemptions = antigravityCoverage(servedIDs, ws)
	save(name, Reading{Windows: ws, ServedModels: servedIDs,
		PacingExemptions: e.PacingExemptions, ReadAt: now().Unix()})
	fresh(&e)
	return e
}

// coverageFailure words the listing's own failure for the coverage line; a
// listing that answered no models is named as such, since an empty serve is
// not a complete inventory either.
func coverageFailure(err error) string {
	if err != nil {
		return err.Error()
	}
	return "the profile's model listing answered no models"
}

// sortedUnique is the served set as the row publishes it: every exact id once,
// in order, so the JSON reads identically from run to run.
func sortedUnique(ids []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, id := range ids {
		if id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

// antigravityPerIDWindows covers the served ids the plan's summary never
// placed in a pool: the plan's own model list carries a per-id quotaInfo,
// which #1236 identifies as five-hour data. It becomes a 5h window for that
// exact id — used = 1 - the reported remaining fraction, the reported reset,
// and one model in the list — only when the fraction is finite and in [0,1]
// and the reset parses positive. No weekly window is ever inferred from a
// reset's distance, and no id borrows another's quota: an id without a valid
// reading of its own is left to the coverage exemption below.
// antigravityPerIDWindows covers the served ids no summary window placed in a
// pool at all. An id the summary placed keeps the pool's own windows: even a
// pool whose five-hour bucket is missing or nameless is that pool's answer for
// its members, and a Claude or GPT model never gains a window the plan did
// not give it. An unplaced id with a valid reading of its own becomes a
// window naming exactly that id.
func antigravityPerIDWindows(models map[string]antigravityModel, servedIDs []string, ws []Window) []Window {
	assigned := map[string]bool{}
	for _, w := range ws {
		for _, m := range w.Models {
			assigned[m] = true
		}
	}
	var out []Window
	for _, id := range servedIDs {
		if id == "" || assigned[id] {
			continue
		}
		m, ok := models[id]
		if !ok || m.QuotaInfo == nil {
			continue
		}
		q := m.QuotaInfo
		if q.RemainingFraction == nil || math.IsNaN(*q.RemainingFraction) || math.IsInf(*q.RemainingFraction, 0) ||
			*q.RemainingFraction < 0 || *q.RemainingFraction > 1 {
			continue
		}
		at := epoch(q.ResetTime)
		if at == nil || *at <= 0 {
			continue
		}
		used := 1 - *q.RemainingFraction
		label := "5h"
		if fam, _, _ := strings.Cut(id, "-"); fam != "" {
			label += " " + fam
		}
		out = append(out, Window{ID: "5h", Label: label, Used: &used, ResetsAt: at, Models: []string{id}})
	}
	return out
}

// antigravitySummaryVerdict is the quota summary's own ladder. Its premise —
// a refusal here is not a refused sign-in, the same token answered the model
// list — is enforced by readAntigravity calling it only after that list's
// usageVerdict passed; on this rung the row names the endpoint and keeps its
// last good reading, the way a rate-limited or unreachable read does.
func antigravitySummaryVerdict(e Entry, a antigravityAnswer) (Entry, bool) {
	const what = "the plan's quota summary"
	switch {
	case a.err != nil:
		return stale(e.Profile, e.Kind, e.Plan, "unreachable", "not read yet: "+what+" is unreachable"), false
	case a.status == http.StatusOK:
		return e, true
	case a.status == http.StatusTooManyRequests:
		return stale(e.Profile, e.Kind, e.Plan, "rate-limited", "not read yet: "+what+" is rate-limiting"), false
	default:
		return stale(e.Profile, e.Kind, e.Plan, "endpoint error", fmt.Sprintf("not read yet: %s answered %d", what, a.status)), false
	}
}

// antigravityAnswers asks both of the plan's endpoints at once: the quota
// summary that carries its windows, and the model list that names their ids.
func antigravityAnswers(client *http.Client, a clipAuth) (quota, list antigravityAnswer) {
	quotaCh, listCh := make(chan antigravityAnswer, 1), make(chan antigravityAnswer, 1)
	go func() { quotaCh <- antigravityGet(client, a, antigravityQuotaURL) }()
	go func() { listCh <- antigravityGet(client, a, antigravityModelsURL) }()
	return <-quotaCh, <-listCh
}

// antigravityGet asks one of Antigravity's endpoints with the profile's token;
// the project names the plan the answer describes.
func antigravityGet(client *http.Client, a clipAuth, url string) antigravityAnswer {
	payload, _ := json.Marshal(map[string]string{"project": a.ProjectID})
	req, _ := http.NewRequest("POST", url, bytes.NewReader(payload))
	req.Header.Set("Authorization", "Bearer "+a.AccessToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "antigravity")
	body, status, err := fetch(client, req)
	return antigravityAnswer{body: body, status: status, err: err}
}

// antigravityModel is one entry of the model list: the name a pool's
// description spells it by, and the id's own quota reading.
type antigravityModel struct {
	DisplayName string `json:"displayName"`
	QuotaInfo   *struct {
		RemainingFraction *float64 `json:"remainingFraction"`
		ResetTime         string   `json:"resetTime"`
	} `json:"quotaInfo"`
}

// antigravityModels parses the model list, keyed by the model id routing uses.
func antigravityModels(body []byte) (map[string]antigravityModel, error) {
	var u struct {
		Models map[string]antigravityModel `json:"models"`
	}
	if json.Unmarshal(body, &u) != nil {
		return nil, errors.New("unreadable model list")
	}
	return u.Models, nil
}

// antigravityCatalogue is the model list as the shared pool mapping reads it:
// ids with the display names a pool's description spells out. Upstream names
// stand first; an id the Antigravity bridge itself lists but upstream names
// without one takes its display_name from the embedded catalogue — the same
// list the bridge starts on, and only for an auth dir the bridge's own
// all-Antigravity check passes, so a mixed profile never attributes on a
// catalogue the bridge was never started with (#1250).
func antigravityCatalogue(models map[string]antigravityModel, servedIDs []string, dir string) []util.AgyModel {
	out := make([]util.AgyModel, 0, len(models))
	named := map[string]bool{}
	for id, m := range models {
		if m.DisplayName != "" {
			out = append(out, util.AgyModel{ID: id, Name: m.DisplayName})
			named[id] = true
		}
	}
	if !util.AntigravityAuthDir(dir) {
		return out
	}
	for _, id := range servedIDs {
		if id == "" || named[id] {
			continue
		}
		if name, ok := util.AntigravityCatalogName(id); ok {
			out = append(out, util.AgyModel{ID: id, Name: name})
			named[id] = true
		}
	}
	return out
}

// antigravitySummaryReading maps the plan's quota summary into windows through
// the same pool mapping the Antigravity CLI's reply uses: each group names its
// models by display name and reports a weekly and a five-hour window. The
// reply describes one plan, so a pool that names no model, or names one the
// served list does not have, fails the read with the shared judgement's own
// reason rather than becoming a window over every model: an empty list means
// the router paces the whole profile on one pool.
func antigravitySummaryReading(body []byte, models []util.AgyModel) ([]Window, error) {
	var s struct {
		Groups []struct {
			DisplayName string `json:"displayName"`
			Description string `json:"description"`
			Buckets     []struct {
				Window            string   `json:"window"`
				RemainingFraction *float64 `json:"remainingFraction"`
				ResetTime         string   `json:"resetTime"`
			} `json:"buckets"`
		} `json:"groups"`
	}
	if json.Unmarshal(body, &s) != nil {
		return nil, errors.New("unreadable quota summary")
	}
	var ws []Window
	for _, g := range s.Groups {
		buckets := make([]agyBucket, 0, len(g.Buckets))
		for _, b := range g.Buckets {
			buckets = append(buckets, agyBucket{Window: b.Window, RemainingFraction: b.RemainingFraction, ResetTime: b.ResetTime})
		}
		group := agyGroup{Name: g.DisplayName, Description: g.Description, Buckets: buckets}
		// One resolution per pool, from the same judgement the CLI's listing
		// asks, so the two readers cannot give one plan two answers about its
		// marker; what the listing skips here the read fails naming.
		covered, err := agyGroupModels(group, models)
		if err != nil {
			return nil, fmt.Errorf("the plan's %q pool %w", group.Name, err)
		}
		ws = append(ws, agyGroupWindows(group, covered)...)
	}
	return planWindows(ws)
}
