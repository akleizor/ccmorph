package ops

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/akleizor/ccmorph/util/paths"
)

// ErrNoRelay is the normal end of a launch: no hop request was left behind.
var ErrNoRelay = errors.New("no relay signal")

// Relay is a session's hop or reload request.
type Relay struct {
	Profile, Session, Model, Effort string
	Reload                          bool
}

// ReadRelay consumes the hop request a session left behind, removing the file.
// No file (or a symlink) is ErrNoRelay; a malformed one is an error with the
// reason. The fields are only parsed here: the profile's existence is the
// caller's check.
func ReadRelay(path string) (Relay, error) {
	if !paths.IsRegular(path) {
		os.Remove(path)
		return Relay{}, ErrNoRelay
	}
	raw, err := paths.ReadRegularFile(path)
	os.Remove(path)
	if err != nil {
		return Relay{}, errors.New("invalid relay signal")
	}
	fields := map[string]string{"profile": "", "session": "", "model": "", "effort": "", "reload": ""}
	seen := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n") {
		k, v, _ := strings.Cut(line, "=")
		if _, ok := fields[k]; !ok || strings.Contains(v, "\r") {
			return Relay{}, errors.New("invalid relay signal")
		}
		if seen[k] {
			return Relay{}, fmt.Errorf("duplicate relay field '%s'", k)
		}
		seen[k], fields[k] = true, v
	}
	if fields["session"] == "" {
		return Relay{}, errors.New("invalid relay signal")
	}
	reload := false
	switch fields["reload"] {
	case "", "0":
	case "1":
		reload = true
	default:
		return Relay{}, errors.New("invalid relay signal")
	}
	return Relay{
		Profile: fields["profile"],
		Session: fields["session"],
		Model:   fields["model"],
		Effort:  fields["effort"],
		Reload:  reload,
	}, nil
}
