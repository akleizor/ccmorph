package agentproxy

import (
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util/paths"
	"github.com/akleizor/ccmorph/util/proc"
	"github.com/akleizor/ccmorph/util/wire"
)

// The Remote Control edge's routing rules that need no request: which words
// name a target, which file names a session's, which edge a handoff is for.
// The rc launcher publishes edge records and switch words; agentproxy writes
// held.<pid>.json as proof of a handoff. EdgeName and ProcStarted define the
// record naming and process identity shared with rc.

var (
	// A switch word: "account", "route" or a profile name.
	// (switchWord is picks.go's: one rule for both.)
	profileName = regexp.MustCompile(`^[A-Za-z0-9_]{1,200}$`)
	notNamePart = regexp.MustCompile(`[^A-Za-z0-9]+`)
	eventsPath  = regexp.MustCompile(`^/v1/code/sessions/[A-Za-z0-9_]+/worker/events$`)
)

// SafePart is any token as one file-name part: every run of characters a path
// segment cannot hold becomes a single dash.
func SafePart(s string) string { return strings.Trim(notNamePart.ReplaceAllString(s, "-"), "-") }

// EdgeName is a route as the file-name part of its edge's record: a valid
// profile name whole (the only route whose edge can have run), any other route
// cleaned and carrying a digest of the whole route so no two share a file.
func EdgeName(route string) string {
	if profileName.MatchString(route) {
		return route
	}
	part := strings.Trim(truncate(SafePart(route), 64), "-")
	if part == "" {
		part = "route"
	}
	sum := sha256.Sum256([]byte(route))
	return part + "-" + hex.EncodeToString(sum[:])[:32]
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

const bridgeDirName = ".rc-bridge"

// BridgeDir returns the shared Remote Control bridge directory under stateRoot.
func BridgeDir(stateRoot string) string {
	return filepath.Join(stateRoot, "profiles", bridgeDirName)
}

// IsBridgePath reports whether path lies inside a Remote Control bridge directory.
func IsBridgePath(path string) bool {
	return slices.Contains(strings.Split(filepath.ToSlash(path), "/"), bridgeDirName)
}

// EdgesDir returns the directory containing edge records.
func EdgesDir(bridge string) string { return filepath.Join(bridge, "edges") }

// EdgeRecordPath returns the route's record within edges.
func EdgeRecordPath(edges, route string) string {
	return filepath.Join(edges, EdgeName(route)+".json")
}

// HostedPath returns the supervisor's published state file.
func HostedPath(bridge string) string { return filepath.Join(bridge, "hosted.json") }

// SessionsDir returns the directory containing per-session switch words.
func SessionsDir(bridge string) string { return filepath.Join(bridge, "sessions") }

// InferencePath returns the shared switch-word file, resolving symlink parents
// before collapsing any ".." components in bridge.
func InferencePath(bridge string) string {
	return filepath.Join(paths.AnchorPath(bridge), "inference")
}

// BridgeCAPath returns the CA certificate used by the shared edge.
func BridgeCAPath(bridge string) string { return filepath.Join(bridge, "edge-ca", "ca.pem") }

// AccountTiersPath returns the account's tier map for its own turns.
func AccountTiersPath(bridge string) string { return filepath.Join(bridge, "account-tiers.json") }

const (
	switchPrefix = "switch-"
	switchSuffix = ".json"
)

// SwitchPath returns the pending handoff path for profile.
func SwitchPath(bridge, profile string) string {
	return filepath.Join(bridge, switchPrefix+profile+switchSuffix)
}

// SwitchProfile extracts the profile from a pending handoff filename.
func SwitchProfile(name string) (string, bool) {
	profile, ok := strings.CutPrefix(name, switchPrefix)
	if !ok {
		return "", false
	}
	return strings.CutSuffix(profile, switchSuffix)
}

// IsSwitchTempFile reports whether name is an orphaned temporary switch handoff file.
func IsSwitchTempFile(name string) bool {
	return strings.HasPrefix(name, switchPrefix) && strings.HasSuffix(name, ".tmp")
}

// ProcStarted is when the process at pid started, exactly enough that no later
// process the OS gives the same number can share it, spelled as the Remote
// Control add-on spells it ("darwin:<sec>.<usec>", "<boot id>:<ticks>").
//
// A number no process can hold has no start, the way proc.Probe answers Gone
// for one: on macOS `kern.proc.pid` with pid 0 describes the kernel itself and
// returned a mark for it, so a record naming pid 0 — one written before a pid
// was known, or a truncated one read as 0 — compared equal to that mark on
// every later read and passed for a live edge's identity. The add-on's own
// copy of this rule refused pid <= 0 and the Go rule did not; the refusal is
// the right one and is now the only one (#595: identity is pid and start).
func ProcStarted(pid int) (string, bool) {
	tok, ok := proc.StartToken(pid)
	if !ok {
		return "", false
	}
	if runtime.GOOS == "darwin" {
		return "darwin:" + tok, true
	}
	return tok, true
}

const (
	heldArtifact       = "held"
	servedArtifact     = "served"
	takenArtifact      = "taken"
	routeKeyArtifact   = "route-key"
	proxyReadyArtifact = "proxy-ready"
	startTagLength     = 16
)

// RouteKeyTempPattern names the temporary key for a proxy launch.
func RouteKeyTempPattern(pid int, tag string) string {
	return fmt.Sprintf("%s.%d.%s.*", routeKeyArtifact, pid, tag)
}

// ProxyReadyTempPattern names the temporary readiness file for a proxy launch.
func ProxyReadyTempPattern(pid int, tag string) string {
	return fmt.Sprintf("%s.%d.%s.*", proxyReadyArtifact, pid, tag)
}

// ParsePIDArtifact returns the owner PID and optional process-start tag of a
// bridge artifact. A zero PID means the name is not a PID artifact.
func ParsePIDArtifact(name string) (int, string) {
	parts := strings.SplitN(name, ".", 4)
	if len(parts) < 3 {
		return 0, ""
	}
	tagged := len(parts) == 4
	switch parts[0] {
	case heldArtifact, servedArtifact:
		tagged = false
	case takenArtifact:
		tagged = tagged && len(parts[2]) == startTagLength && strings.HasSuffix(parts[3], ".json")
	case routeKeyArtifact, proxyReadyArtifact:
	default:
		return 0, ""
	}
	pid, err := strconv.Atoi(parts[1])
	if err != nil || pid <= 0 {
		return 0, ""
	}
	if tagged {
		if _, err := hex.DecodeString(parts[2]); err == nil {
			return pid, parts[2]
		}
	}
	return pid, ""
}

// StartTag is a process start as one file-name part: the first 16 hex digits
// of its sha256, or "unknown" when the start could not be read.
func StartTag(started string) string {
	if started == "" {
		return "unknown"
	}
	sum := sha256.Sum256([]byte(started))
	return hex.EncodeToString(sum[:])[:startTagLength]
}

// edgeServes is the shared edge a record describes if it can serve right now:
// its process is alive, its proxy answers on loopback and its CA file is still
// there. With route, the record must also be that route's: one naming another
// route is a case twin's, and one naming none counts only when its directory
// lists it spelled exactly as the record's name.
func edgeServes(record, route string) map[string]any {
	b, err := paths.ReadRegularFile(record)
	if err != nil {
		return nil
	}
	var edge map[string]any
	if json.Unmarshal(b, &edge) != nil || edge == nil {
		return nil
	}
	if !edgeRecordMatches(edge, record, route) {
		return nil
	}
	pid, ok1 := edge["pid"].(float64)
	port, ok2 := edge["port"].(float64)
	ca, ok3 := edge["ca"].(string)
	if !ok1 || !ok2 || !ok3 || proc.Probe(int(pid)) != proc.Alive {
		return nil
	}
	c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port))), time.Second)
	if err != nil {
		return nil
	}
	c.Close()
	if _, err := os.Stat(ca); err != nil {
		return nil
	}
	return edge
}

func edgeRecordMatches(edge map[string]any, record, route string) bool {
	if r, ok := edge["route"]; ok {
		return r == route
	}
	names, err := os.ReadDir(filepath.Dir(record))
	if err != nil {
		return false
	}
	for _, n := range names {
		if n.Name() == filepath.Base(record) {
			return true
		}
	}
	return false
}

// RouteEdge is route's shared edge under edges if it can serve now.
func RouteEdge(edges, route string) map[string]any {
	return edgeServes(EdgeRecordPath(edges, route), route)
}

// SwitchEdge is the shared edge `ccmorph-rc <profile> --switch` hands a profile
// to: how many edges under edges serve, and that edge's record with its start
// added, or nil unless exactly one serves and its start can be read.
func SwitchEdge(edges string) (int, map[string]any) {
	files, _ := filepath.Glob(filepath.Join(paths.GlobQuote(edges), "*.json"))
	sort.Strings(files)
	var live []map[string]any
	for _, f := range files {
		if e := RouteEdge(edges, strings.TrimSuffix(filepath.Base(f), ".json")); e != nil {
			live = append(live, e)
		}
	}
	if len(live) != 1 {
		return len(live), nil
	}
	started, ok := ProcStarted(int(live[0]["pid"].(float64)))
	if !ok {
		return 1, nil
	}
	live[0]["started"] = started
	return 1, live[0]
}

// lostEndpointNote is the per-turn line when the word names profile target and
// this proxy holds no endpoint for it. It names `ccmorph-rc <target> --switch`
// only where that command hands the endpoint to THIS proxy: exactly one shared
// edge serves, and this proxy is that edge's (parent is the pid it follows and
// parentStarted that process's start, the pair a handoff must name). Every
// other case says why nothing can be handed here, never a repair that cannot
// fix it.
func lostEndpointNote(target, bridgeDir string, parent int, session, parentStarted string) string {
	edges := EdgesDir(bridgeDir)
	how := "ccmorph-rc " + target + " --switch"
	if session != "" {
		how += " --session " + session
	}
	if RouteEdge(edges, target) != nil {
		return fmt.Sprintf("switch    %s has its own live edge, so `%s` writes the word 'route', which "+
			"each proxy serves from its own route; on this proxy's route meanwhile", target, how)
	}
	n, edge := SwitchEdge(edges)
	if edge != nil && int(edge["pid"].(float64)) == parent {
		switch {
		case edge["started"] == parentStarted && parentStarted != "":
			return fmt.Sprintf("switch    %s has no endpoint in this proxy; `%s` hands it over; on the route meanwhile", target, how)
		case parentStarted == "":
			return fmt.Sprintf("switch    %s has no endpoint in this proxy, which predates handoffs naming their "+
				"edge's start, so a switch can hand it nothing until edge %d restarts; on the route", target, parent)
		default:
			return fmt.Sprintf("switch    %s has no endpoint in this proxy, which follows an earlier process at "+
				"pid %d than the live shared edge: a switch hands profiles to that edge's own "+
				"proxy only; on the route", target, parent)
		}
	}
	if edge != nil {
		return fmt.Sprintf("switch    %s has no endpoint in this proxy, which is not the shared edge's: "+
			"a switch hands profiles to edge %d only; on the route", target, int(edge["pid"].(float64)))
	}
	if n == 1 {
		return fmt.Sprintf("switch    %s has no endpoint in this proxy, and the start of the one live shared "+
			"edge cannot be read here, so nothing can be handed to it; on the route", target)
	}
	return fmt.Sprintf("switch    %s has no endpoint in this proxy and no single live shared edge to hand "+
		"it to (%d live); on the route", target, n)
}

// parseSwitchChain parses a switch file's value ("account", "route", a profile,
// or a comma-separated fallback chain like "agy,codex") into an ordered,
// deduplicated target list. A standalone "account" stays ["account"]; any other
// valid value drops "account" (automatic fallback never reaches first-party)
// and terminates with "route". Empty or malformed input returns nil.
func parseSwitchChain(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	chain := make([]string, 0, len(parts)+1)
	seen := make(map[string]bool, len(parts)+1)
	for _, p := range parts {
		w := strings.TrimSpace(p)
		if !switchWord.MatchString(w) {
			return nil
		}
		if w == "account" {
			if len(parts) == 1 {
				return []string{"account"}
			}
			continue
		}
		if seen[w] {
			continue
		}
		seen[w] = true
		chain = append(chain, w)
		if w == "route" {
			return chain
		}
	}
	if len(chain) == 0 {
		return nil
	}
	return append(chain, "route")
}

// inferenceChain reads the shared switch file as an ordered fallback chain,
// defaulting to ["route"] when missing, unreadable, or malformed. Read on every
// inference request, so a switch takes effect on the next turn with no restart.
func inferenceChain(switchFile string) []string {
	if switchFile == "" {
		return []string{"route"}
	}
	// Nonblocking: a FIFO planted under the switch name is not the word, and
	// the hook's read of this owner must never wait on one.
	b, err := paths.ReadRegularFile(switchFile)
	if err != nil {
		return []string{"route"}
	}
	if chain := parseSwitchChain(string(b)); len(chain) > 0 {
		return chain
	}
	return []string{"route"}
}

// Claude Code stamps every request with the session it belongs to, the same
// for its subagents. A Remote Control session child is started with
// `--sdk-url` pointing to the Anthropic session URL below, and Claude
// Code names its transcript, and so this header, by a UUIDv5 of that URL in
// its own namespace; the header is never the cse_ id the phone and
// `--switch --session` know.
const sdkSessionURL = wire.AnthropicBaseURL + "/v1/code/sessions/"

var transcriptNamespace = []byte{0x3a, 0xb1, 0x9d, 0x7e, 0x9f, 0x35, 0x45, 0xc2, 0x92, 0x6e, 0x75, 0xe2, 0x71, 0xcc, 0x60, 0xb3}

// headerID is the X-Claude-Code-Session-Id a Remote Control session cse sends.
func headerID(cse string) string {
	sum := sha1.Sum(append(append([]byte{}, transcriptNamespace...), sdkSessionURL+cse...))
	d := sum[:16]
	d[6] = d[6]&0x0f | 0x50
	d[8] = d[8]&0x3f | 0x80
	h := hex.EncodeToString(d)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// sessionChain is the ordered fallback chain `ccmorph-rc <profile[,...]>
// --switch --session <id>` chose for this one session, else nil: the session
// follows the switch every host shares. session is the request's header; a file
// is named by the cse_ id, so the header is matched against each file's derived
// id. Read on every inference request, like the switch.
func sessionChain(sessions, session string) []string {
	if sessions == "" || !sessionID.MatchString(session) {
		return nil
	}
	entries, err := os.ReadDir(sessions)
	if err != nil {
		return nil
	}
	for _, e := range entries {
		if n := e.Name(); n == session || headerID(n) == session {
			b, err := paths.ReadRegularFile(filepath.Join(sessions, n))
			if err != nil {
				continue
			}
			return parseSwitchChain(string(b))
		}
	}
	return nil
}

// sessionsBeside is the per-session words' folder beside a switch file; ""
// when there is no switch file to be beside.
func sessionsBeside(switchFile string) string {
	if switchFile == "" {
		return ""
	}
	return SessionsDir(filepath.Dir(switchFile))
}

// switchChain is the ordered preference chain on disk: this session's own chain
// when it has one, else the chain every host shares, with the via label.
func switchChain(switchFile, session string) (chain []string, via string) {
	if own := sessionChain(sessionsBeside(switchFile), session); len(own) > 0 {
		return own, " (session)"
	}
	return inferenceChain(switchFile), ""
}

// edgePortRec holds the route and metadata from one record claiming a proxy port.
type edgePortRec struct {
	route    string
	pid      int
	tiers    map[string]string
	modelMap map[string]string
	hasTiers bool
}

// edgeRecordAtPort finds the single usable record claiming the proxy port.
// A record must have a valid filename base; any explicit route must match it.
// This identifies the route without checking whether its process is alive.
func edgeRecordAtPort(bridge string, port int) (edgePortRec, bool) {
	files, _ := filepath.Glob(filepath.Join(paths.GlobQuote(EdgesDir(bridge)), "*.json"))
	sort.Strings(files)
	var out edgePortRec
	claim := 0
	for _, f := range files {
		b, err := paths.ReadRegularFile(f)
		if err != nil {
			continue
		}
		var rec struct {
			Port     int                `json:"port"`
			PID      int                `json:"pid"`
			Route    *string            `json:"route"`
			Tiers    *map[string]string `json:"tiers"`
			ModelMap map[string]string  `json:"model_map"`
		}
		if json.Unmarshal(b, &rec) != nil || rec.Port != port {
			continue
		}
		base := strings.TrimSuffix(filepath.Base(f), ".json")
		if rec.Route != nil {
			if !profileName.MatchString(*rec.Route) || *rec.Route != base {
				continue
			}
		} else if !profileName.MatchString(base) {
			continue
		}
		switch claim {
		case 0:
			out = edgePortRec{route: base, pid: rec.PID, modelMap: rec.ModelMap}
			if rec.Tiers != nil {
				out.tiers = *rec.Tiers
				out.hasTiers = true
			}
		case 1:
			return edgePortRec{}, false // two usable rows claim this port: no single route
		}
		claim++
	}
	return out, claim == 1
}

func edgeAtPort(bridge string, port int) (route string, pid int, ok bool) {
	rec, ok := edgeRecordAtPort(bridge, port)
	return rec.route, rec.pid, ok
}

// EdgeRoute is the route whose edge record alone holds this proxy port, ""
// when no single usable record claims it — the one port lookup, read by the
// hook's router as well as by EdgeSessionProfile below (#1187).
func EdgeRoute(bridge string, port int) string {
	route, _, _ := edgeAtPort(bridge, port)
	return route
}

// EdgeRouteTiers returns the tiers and model_map published by the single edge
// record claiming port under bridge/edges/. ok is false when no single record
// claims port or the record carries no tiers field.
func EdgeRouteTiers(bridge string, port int) (tiers, modelMap map[string]string, ok bool) {
	rec, found := edgeRecordAtPort(bridge, port)
	if !found || !rec.hasTiers {
		return nil, nil, false
	}
	return rec.tiers, rec.modelMap, true
}

// edgeHolds is whether the edge the record at this port describes has
// acknowledged word's handoff: held.<pid>.json — published by that edge's own
// proxy (PublishHeld) — naming that exact pid and the start it has right now,
// with a nonempty handoff id for word. Missing, malformed, stale or empty
// evidence is no hold: the word then names a profile this proxy stopped
// serving or never started. A pending handoff (switch-<profile>.json) is not
// proof either — no proxy has said it took one — and is never read here.
func edgeHolds(bridge, word string, pid int, started string) bool {
	b, err := paths.ReadRegularFile(HeldPath(bridge, pid))
	if err != nil {
		return false
	}
	var h struct {
		Edge        int            `json:"edge"`
		EdgeStarted string         `json:"edge_started"`
		Profiles    map[string]any `json:"profiles"`
	}
	if json.Unmarshal(b, &h) != nil || started == "" {
		return false
	}
	id, isStr := h.Profiles[word].(string)
	return h.Edge == pid && h.EdgeStarted == started && isStr && id != ""
}

// EdgeSessionProfile is the hook's read-only view of where this edge's proxy
// answers inference, decided with the evidence a request-free reader can see:
// the chain switchChain reads (this session's own chain when it has one, else
// the switch every host shares) — "account" the account profile; the first name
// in the chain the edge's proxy published a hold for, that profile; "route", a missing or
// malformed word, a word that is not a profile name, and a name with no held
// evidence, the route whose record holds this proxy port ("" when no single
// record does). It dials nothing, takes no handoff, starts nothing and reads
// no credential: the hold is the proxy's published snapshot, its last word on
// what it took, not a live guarantee — a handoff that waits after this read
// or a pin inside a running loop stays the proxy's to honour on the request,
// as it is today.
func EdgeSessionProfile(bridge, session, account string, port int) string {
	chain, _ := switchChain(InferencePath(bridge), session)
	if len(chain) == 1 && chain[0] == "account" {
		return account
	}
	route, pid, have := edgeAtPort(bridge, port)
	if !have {
		return ""
	}
	started := ""
	if pid > 0 {
		started, _ = ProcStarted(pid)
	}
	for _, word := range chain {
		if word == "route" {
			return route
		}
		if profile.ValidName(word) && started != "" && edgeHolds(bridge, word, pid, started) {
			return word
		}
	}
	return route
}
