package cli

// Remote Control health: what doctor says about the hosted supervisor record.
// Whether the supervisor that published a route still runs, and for the
// profile that record names, whether the hosted edge still pins the tiers the
// profile maps and whether recent session turns were served by the endpoint
// their pick chose. Moved verbatim from doctor.go (GH-1719); behavior
// unchanged.

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/modelid"
	"github.com/akleizor/ccmorph/util/paths"
)

// hostedSupervisor is the identity a supervisor stamps into hosted.json since
// #926: the pid it wrote the record from, and that process's start mark
// exactly as the record's writer spelled it (`ccmorph-core util
// rc-proc-started`, which is agentproxy ProcStarted). Both
// halves together are the identity — the OS hands a dead process's number to a
// later one, which answers to the pid alone (#206).
type hostedSupervisor struct {
	Pid     int    `json:"pid"`
	Started string `json:"started"`
}

// hostedSupervisorRuns reports whether the supervisor a hosted record names
// still runs: its pid must hold a process and that process's kernel start mark
// must be the one the record carries. A nil stamp is a record written before
// #926 — no identity to check — and keeps the behavior that record always had.
// A stamp missing either half can prove nothing, so it is not believed. The
// mark is spelled `darwin:seconds.microseconds` by rc's hostedRecord method and
// `seconds.microseconds` by util.ProcStartToken, so its platform prefix is
// the only difference to normalize.
func hostedSupervisorRuns(s *hostedSupervisor) bool {
	if s == nil {
		return true
	}
	if s.Pid <= 0 || s.Started == "" {
		return false // a stamp without both halves is not identity, and tests nothing
	}
	cur, ok := util.ProcStartToken(s.Pid)
	return ok && strings.TrimPrefix(s.Started, "darwin:") == cur
}

// doctorRemoteControl compares the tiers a hosted edge publishes it pins against
// the ones this profile itself maps (GH-881): until #815 the hosts supervisor
// kept its own hand-kept copy of the route profile's tier map, and a drifted
// copy served phone sessions model ids the route does not serve — the gateway
// 400 reached Alex as an adapter error on the phone before any machine said a
// word. The supervisor reconciles pins per tick now, so a row that still
// disagrees names a state the loop cannot clear (a stopped supervisor, a route
// profile whose read keeps failing): requested-vs-served for Remote Control,
// on the check that promises a plain reason for a broken route. The requested
// side is resolveTier, the one spelling launch uses (#517), overlaid by the
// `tier.` overrides the supervisor published. What is hosted is the
// supervisor's own parse() answer, read from hosted.json, because a Go copy of
// that grammar missed a shape in each of three review rounds — the supervisor
// publishes what only it knows (#881).
// An alias mapped to its own Claude family is not a pin (the native id is what
// the phone sends and the route serves), a `[1m]` marker names one model with
// or without it (ccmorph-rc's pinned_tiers), and a record naming another route
// is not this edge (#846). A drift warns without weighing on the verdict — the
// profile itself still launches, only the hosted route is stale (the masking
// rule of #293).
//
// The record can outlive the supervisor that wrote it: unpublish_hosted runs
// only on the clean return after the tick loop, so a SIGKILL, a crash loop
// under KeepAlive (a config parse() keeps dying, nothing republishes) or a
// reboot before any GUI login leaves the file behind, and the state root
// survives reboots (#926). Since #926 the record also carries its writer's
// identity — the pid and the kernel's mark of its start — and when that exact
// process is gone (its pid holds nothing, or the number belongs to a later
// process whose start mark moved) doctor names the stale record and prints no
// row that claims hosted: the claim is exactly what the stamp disproves. A
// record written before the stamp existed keeps the behavior it had: nobody's
// doctor goes quiet merely because their supervisor has not restarted yet.
func (flow *doctorRunner) doctorRemoteControl(name string, f map[string]string) {
	raw, err := paths.ReadRegularFile(filepath.Join(flow.env.dir, "profiles", ".rc-bridge", "hosted.json"))
	if err != nil {
		return // nothing published (no supervisor ran, or it stopped cleanly), or no regular file: no row, no waiting
	}
	var hosted struct {
		Routes     []string          `json:"routes"`
		Overrides  map[string]string `json:"overrides"`
		Supervisor *hostedSupervisor `json:"supervisor"`
	}
	if json.Unmarshal(raw, &hosted) != nil || !slices.Contains(hosted.Routes, name) {
		return
	}
	if !hostedSupervisorRuns(hosted.Supervisor) {
		printStatus("INFO", "remote control: not hosted; the record was left by supervisor "+
			strconv.Itoa(hosted.Supervisor.Pid)+", which is not running — start it with "+
			"launchctl kickstart -k gui/$(id -u)/com.ccmorph.rc-hosts")
		return
	}
	served, edgePID, published := flow.readHostedEdge(name)
	want := flow.remoteControlRequestedTiers(name, f, hosted.Overrides)
	if !published {
		// Nothing to compare: no edge has published for this route (or only a
		// twin's record, which is no one's live edge), and a fresh edge starts
		// on the current map — nothing is stale yet.
		printStatus("INFO", "remote control: hosted; no edge record to compare (a running edge publishes one)")
		return
	}
	flow.reportRemoteControlTurns(edgePID)
	if reportHostedTierDrift(flow, want, served) {
		printStatus("WARN", "remote control: restart the supervisor to repin every host: "+
			"launchctl kickstart -k gui/$(id -u)/com.ccmorph.rc-hosts")
		return
	}
	printStatus("OK", "remote control: hosted; the edge pins the tiers this profile maps")
}

func reportHostedTierDrift(flow *doctorRunner, want, served map[string]string) bool {
	aliases := make([]string, 0, len(want)+len(served))
	for alias := range want {
		aliases = append(aliases, alias)
	}
	for alias := range served {
		if _, held := want[alias]; !held {
			aliases = append(aliases, alias)
		}
	}
	slices.Sort(aliases)
	drifted := false
	for _, alias := range aliases {
		w, wanted := want[alias]
		s, pinned := served[alias]
		w, s = modelid.TrimWindowMarker(w), modelid.TrimWindowMarker(s)
		switch {
		case wanted && pinned && w != s:
			flow.status("WARN", "remote control: the hosted edge pins "+alias+"="+s+
				"; this profile maps "+alias+"="+w+" — phone sessions start on the old map")
			drifted = true
		case wanted && !pinned:
			flow.status("WARN", "remote control: the hosted edge pins no "+alias+" model; this profile maps "+
				alias+"="+w+" — phone sessions send the native id instead")
			drifted = true
		case pinned && !wanted:
			flow.status("WARN", "remote control: the hosted edge pins "+alias+"="+s+
				"; this profile maps no "+alias+" model — phone sessions get a model the profile does not name")
			drifted = true
		}
	}
	return drifted
}

func (flow *doctorRunner) readHostedEdge(name string) (served map[string]string, edgePID int, published bool) {
	l := flow.env
	// The served side is what the launcher published about its own edge; a
	// record naming another route is that route's, never this one's (#846).
	// Read through the store's nonblocking regular-file reader: a FIFO left
	// under either name must not hold doctor's verdict (the #654 rule).
	served = map[string]string{}
	if b, err := paths.ReadRegularFile(filepath.Join(l.dir, "profiles", ".rc-bridge", "edges", name+".json")); err == nil {
		var rec map[string]any
		if json.Unmarshal(b, &rec) == nil {
			if r, named := rec["route"].(string); !named || r == name {
				if p, ok := rec["pid"].(float64); ok {
					edgePID = int(p)
				}
				if tiers, ok := rec["tiers"].(map[string]any); ok {
					published = true
					for alias, model := range tiers {
						if m, ok := model.(string); ok {
							served[alias] = m
						}
					}
				}
			}
		}
	}
	return served, edgePID, published
}

func (flow *doctorRunner) remoteControlRequestedTiers(name string, f, overrides map[string]string) map[string]string {
	l := flow.env
	want := map[string]string{}
	words := modelid.TierWords()
	for _, tier := range words {
		if m, ok := resolveTier(tier,
			func(key string) (string, bool) { v, ok := f["env."+key]; return v, ok },
			func(t string) (string, bool) { return l.profiles.tierAlias(name, t) }); ok &&
			!strings.HasPrefix(strings.ToLower(m), "claude-"+tier) {
			want[tier] = m
		}
	}
	for alias, model := range overrides {
		if slices.Contains(words, alias) {
			want[alias] = model
		}
	}
	return want
}

func (flow *doctorRunner) reportRemoteControlTurns(edgePID int) {
	l := flow.env
	// GH-977: every session turn's reply answers asked-vs-served (the #920 audit),
	// and the proxy keeps this edge run's outcome in served.<edge pid>.json beside
	// its held record, so the profile picked in Stark either served or said so
	// before the phone called it a miss — no --debug, no human reading logs. The
	// record is believed only as what held.<pid>.json says this proxy is: served by
	// an earlier process at this pid answers for a different edge run (#595, #206).
	// The row warns without weighing on the verdict, the masking rule of #293.
	edgeRun := ""
	if b, err := paths.ReadRegularFile(filepath.Join(l.dir, "profiles", ".rc-bridge", "held."+strconv.Itoa(edgePID)+".json")); err == nil {
		var h struct {
			EdgeStarted string `json:"edge_started"`
		}
		if json.Unmarshal(b, &h) == nil {
			edgeRun = h.EdgeStarted
		}
	}
	// The record speaks only for the edge that runs now: its start stamp must be
	// the live process's own, not just the stamp the held record carries (a record
	// a killed edge left behind agrees with itself, and says nothing about today).
	if cur, ok := util.ProcStartToken(edgePID); edgeRun != "" && ok && strings.TrimPrefix(edgeRun, "darwin:") == cur {
		if b, err := paths.ReadRegularFile(filepath.Join(l.dir, "profiles", ".rc-bridge", "served."+strconv.Itoa(edgePID)+".json")); err == nil {
			var out struct {
				EdgeStarted string `json:"edge_started"`
				Turns       int    `json:"turns"`
				Misses      int    `json:"misses"`
				LastMiss    struct {
					Line string `json:"line"`
				} `json:"last_miss"`
			}
			if json.Unmarshal(b, &out) == nil && out.EdgeStarted == edgeRun && out.Turns > 0 {
				if out.Misses > 0 {
					printStatus("WARN", fmt.Sprintf("remote control: %d of %d session turns since this edge started were served by another endpoint than the pick chose; last: %s",
						out.Misses, out.Turns, out.LastMiss.Line))
				} else {
					printStatus("INFO", fmt.Sprintf("remote control: all %d session turns since this edge started were served by the endpoint their pick chose", out.Turns))
				}
			}
		}
	}
}
