package agentproxy

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
)

const (
	// EdgeEnvLog is the optional path for request method and path logs.
	EdgeEnvLog = "RC_LOG"
	// EdgeEnvRouteProfile names the profile for the initial route.
	EdgeEnvRouteProfile = "RC_ROUTE_PROFILE"
	// EdgeEnvDaemonCore is the core binary path for daemon-backed leases.
	EdgeEnvDaemonCore = "RC_DAEMON_CORE"
	// EdgeEnvDaemonState is the daemon state directory.
	EdgeEnvDaemonState = "RC_DAEMON_STATE"
	// EdgeEnvDaemonProfiles is the daemon profile directory.
	EdgeEnvDaemonProfiles = "RC_DAEMON_PROFILES"
	// EdgeEnvDaemonLease selects whether to lease the initial route from the daemon.
	EdgeEnvDaemonLease = "RC_DAEMON_LEASE"
	// EdgeEnvRouteModel is the default model for the initial daemon lease.
	EdgeEnvRouteModel = "RC_ROUTE_MODEL"
	// EdgeEnvUpstream is the initial route URL when not leasing from the daemon.
	EdgeEnvUpstream = "RC_UPSTREAM"
	// EdgeEnvKeyFile is the credential file path; the proxy removes it after reading.
	EdgeEnvKeyFile = "RC_KEY_FILE"
	// EdgeEnvParentPID is the PID the proxy follows for its lifecycle.
	EdgeEnvParentPID = "RC_PARENT_PID"
	// EdgeEnvParentStarted is the parent process's start marker for handoffs.
	EdgeEnvParentStarted = "RC_PARENT_STARTED"
	// EdgeEnvTiers is the optional JSON map of tier aliases to models.
	EdgeEnvTiers = "RC_TIERS"
	// EdgeEnvModelMap is the optional JSON map of exact model ID overrides.
	EdgeEnvModelMap = "RC_MODEL_MAP"
	// EdgeEnvInference is the optional inference switch file path.
	EdgeEnvInference = "RC_INFERENCE"
	// EdgeDaemonLeaseEnabled is the value that enables initial route leasing.
	EdgeDaemonLeaseEnabled = "1"

	edgeReadyFormat    = "READY pid=%d port=%d"
	edgeUpstreamPrefix = "UPSTREAM "
)

// FormatEdgeReady returns the newline-terminated edge readiness line.
func FormatEdgeReady(pid, port int) string {
	return fmt.Sprintf(edgeReadyFormat+"\n", pid, port)
}

// FormatEdgeUpstream returns the newline-terminated leased upstream line.
func FormatEdgeUpstream(upstream string) string {
	return edgeUpstreamPrefix + upstream + "\n"
}

// EdgeReadinessExpect describes the child and route the launcher expects.
type EdgeReadinessExpect struct {
	PID        int
	Port       int    // Zero accepts any valid port.
	DaemonMode bool   // Require a second line reporting the leased upstream.
	Upstream   string // Configured upstream for direct routes.
}

// ParseEdgeReadiness validates the child's readiness output. An unfinished
// record returns complete=false with no error so the launcher can poll again.
func ParseEdgeReadiness(data []byte, want EdgeReadinessExpect) (port int, upstream string, complete bool, err error) {
	line, rest, ok := strings.Cut(string(data), "\n")
	if !ok {
		return 0, "", false, nil
	}
	var childPID, actualPort int
	if n, _ := fmt.Sscanf(line, edgeReadyFormat, &childPID, &actualPort); n != 2 ||
		childPID != want.PID || actualPort < 1 || actualPort > 65535 || (want.Port != 0 && want.Port != actualPort) {
		return 0, "", false, errors.New("proxy gave an invalid readiness line")
	}
	if !want.DaemonMode {
		return actualPort, want.Upstream, true, nil
	}
	upLine, _, ok := strings.Cut(rest, "\n")
	if !ok {
		return 0, "", false, nil
	}
	got, isUp := strings.CutPrefix(upLine, edgeUpstreamPrefix)
	u, err := url.Parse(got)
	if !isUp || err != nil || u.Host == "" {
		return 0, "", false, errors.New("proxy gave an invalid upstream line")
	}
	return actualPort, got, true, nil
}
