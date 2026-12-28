package rc

import (
	"errors"
	"fmt"
)

// AdapterSession is the per-invocation adapter startup state for RC. It owns
// profile lookup reporting and paths, so the package keeps no mutable globals.
type AdapterSession struct {
	StateRoot string
	Report    func(string)
}

// NewAdapterSession creates an AdapterSession bound to rt's resolved state
// root and report writer. A nil Runtime produces an unconfigured session
// suitable for tests that inject the fields directly.
func NewAdapterSession(rt *Runtime) *AdapterSession {
	s := &AdapterSession{}
	if rt == nil {
		return s
	}
	if rt.StateRoot != nil {
		s.StateRoot = rt.StateRoot()
	}
	if rt.Stderr != nil {
		stderr := rt.Stderr
		s.Report = func(line string) {
			fmt.Fprintln(stderr, line)
		}
	}
	return s
}

// ProviderEndpoint returns the route's own Anthropic endpoint when it is a
// provider profile. A provider needs no adapter because its bridge already
// speaks the Anthropic API; a missing or empty route endpoint is refused.
// Every other profile reports direct=false so callers fall through to the
// shared daemon.
func (s *AdapterSession) ProviderEndpoint(route string, routeEnv map[string]string) (endpoint string, direct bool, err error) {
	if s == nil {
		return "", false, errors.New("rc: nil adapter session")
	}
	p := LookupProfile(s.StateRoot, route, s.Report)
	if p.Type != "provider" {
		return "", false, nil
	}
	endpoint = routeEnv["ANTHROPIC_BASE_URL"]
	if endpoint == "" {
		return endpoint, true, &DiagnosticError{
			Program: ProgramLauncher,
			Message: fmt.Sprintf("profile '%s' has no endpoint", route),
		}
	}
	return endpoint, true, nil
}
