package quota

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/akleizor/ccmorph/util/agymodel"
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

// readAntigravity reads one Antigravity (Google AI plan) profile's quota pools.
func readAntigravity(ctx context.Context, client *http.Client, name, dir string) Entry {
	e := Entry{Profile: name, Kind: "antigravity", Windows: []Window{}}
	a, err := clipAuthFile(ctx, dir, "antigravity")
	if errors.Is(err, errSignInExpired) {
		return stale(e.Profile, e.Kind, e.Plan, "sign-in expired", "sign-in expired; run `ccmorph login "+name+"` to sign in again")
	}
	if err != nil {
		e.Error = err.Error()
		return e
	}
	quota, list := antigravityAnswers(ctx, client, a)
	// The list is judged first: its sign-in rung is the whole read's, and it
	// must fire before the summary's degrade can turn a refused sign-in into
	// a stale row — the summary verdict's premise is this call order (#1241).
	if v, ok := usageVerdict(e, list.status, list.err); !ok {
		return v
	}
	if v, ok := antigravitySummaryVerdict(e, quota); !ok {
		return v
	}
	models, merr := antigravityModels(list.body)
	if merr != nil {
		e.Error = merr.Error()
		return e
	}
	ws, perr := antigravitySummaryReading(quota.body, antigravityCatalogue(models))
	if perr != nil {
		e.Error = perr.Error()
		return e
	}
	e.Windows = ws
	save(name, Reading{Windows: ws, ReadAt: now().Unix()})
	fresh(&e)
	return e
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
func antigravityAnswers(ctx context.Context, client *http.Client, a clipAuth) (quota, list antigravityAnswer) {
	quotaCh, listCh := make(chan antigravityAnswer, 1), make(chan antigravityAnswer, 1)
	go func() { quotaCh <- antigravityGet(ctx, client, a, antigravityQuotaURL) }()
	go func() { listCh <- antigravityGet(ctx, client, a, antigravityModelsURL) }()
	return <-quotaCh, <-listCh
}

// antigravityGet asks one of Antigravity's endpoints with the profile's token;
// the project names the plan the answer describes.
func antigravityGet(ctx context.Context, client *http.Client, a clipAuth, url string) antigravityAnswer {
	payload, _ := json.Marshal(map[string]string{"project": a.ProjectID})
	req, _ := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(payload))
	req.Header.Set("Authorization", "Bearer "+a.AccessToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "antigravity")
	body, status, err := fetch(client, req)
	return antigravityAnswer{body: body, status: status, err: err}
}

// antigravityModel is one entry of the model list: the name a pool's
// description spells it by.
type antigravityModel struct {
	DisplayName string `json:"displayName"`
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
// ids with the display names a pool's description spells out.
func antigravityCatalogue(models map[string]antigravityModel) []agymodel.AgyModel {
	out := make([]agymodel.AgyModel, 0, len(models))
	for id, m := range models {
		if m.DisplayName != "" {
			out = append(out, agymodel.AgyModel{ID: id, Name: m.DisplayName})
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
func antigravitySummaryReading(body []byte, models []agymodel.AgyModel) ([]Window, error) {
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
