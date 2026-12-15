package util

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util/proc"
)

// AgyModel is one row of the Antigravity CLI's `agy models`: the id a request
// names and its display name.
type AgyModel struct{ ID, Name string }

var agyCmdTermGrace = 2 * time.Second

// AgyOutput runs an `agy` subcommand in its own process group (Setpgid: true)
// and reaps the entire group (SIGTERM -> grace -> SIGKILL) if ctx expires or is
// cancelled, so descendant helpers spawned by `agy` cannot leak.
func AgyOutput(ctx context.Context, agy string, args ...string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cmd := exec.Command(agy, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	pgid := cmd.Process.Pid
	waitDone := make(chan error, 1)
	go func() {
		waitDone <- cmd.Wait()
	}()
	var err error
	select {
	case err = <-waitDone:
	case <-ctx.Done():
		_ = syscall.Kill(-pgid, syscall.SIGTERM)
		select {
		case err = <-waitDone:
		case <-time.After(agyCmdTermGrace):
			_ = syscall.Kill(-pgid, syscall.SIGKILL)
			err = <-waitDone
		}
		if proc.ProbeGroup(pgid) != proc.Gone {
			_ = syscall.Kill(-pgid, syscall.SIGKILL)
			deadline := time.Now().Add(time.Second)
			for proc.ProbeGroup(pgid) != proc.Gone && time.Now().Before(deadline) {
				time.Sleep(50 * time.Millisecond)
			}
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitErr.Stderr = stderr.Bytes()
		}
		return nil, err
	}
	return stdout.Bytes(), nil
}

// AgyModels runs `agy models` and reads its tab-separated rows. The core's
// adapter serves this catalogue and the quota reader maps pools onto it, so one
// reader owns the format.
func AgyModels(ctx context.Context, agy string) ([]AgyModel, error) {
	out, err := AgyOutput(ctx, agy, "models")
	if err != nil {
		return nil, err
	}
	return ParseAgyModels(out), nil
}

// ParseAgyModels reads the CLI's tab-separated catalogue. The CLI prints a
// progress line first; every line without an id separator is skipped.
func ParseAgyModels(out []byte) []AgyModel {
	var models []AgyModel
	for _, line := range strings.Split(string(out), "\n") {
		id, name, ok := strings.Cut(strings.TrimSpace(line), "\t")
		id = strings.TrimSpace(id)
		if !ok || id == "" || strings.ContainsAny(id, " \t") {
			continue
		}
		models = append(models, AgyModel{ID: id, Name: strings.TrimSpace(name)})
	}
	return models
}

// agyEffortLevels extends profile.Efforts (the repo's SSOT for effort levels)
// with "none", which agy accepts when thinking is disabled.
var agyEffortLevels = append([]string{"none"}, profile.Efforts...)

// IsAgyEffort reports whether level is an effort value agy's --effort accepts.
func IsAgyEffort(level string) bool {
	for _, lvl := range agyEffortLevels {
		if level == lvl {
			return true
		}
	}
	return false
}

// StripAgyEffortSuffix splits an effort-suffixed agy model id (such as
// "gemini-4-neon-medium") into its bare base id ("gemini-4-neon"). The base id
// accepts `--effort <level>` / ACP `thought_level`, letting Claude Code's
// /effort control drive the thinking tier directly.
func StripAgyEffortSuffix(model string) (string, bool) {
	low := strings.ToLower(model)
	for _, lvl := range agyEffortLevels {
		s := "-" + lvl
		if len(model) > len(s) && strings.HasSuffix(low, s) {
			return model[:len(model)-len(s)], true
		}
	}
	return model, false
}

// StripAgyEffortLabel removes a trailing parenthesized effort tier from an agy
// display name (e.g. "Gemini 4 Neon (Medium)" -> "Gemini 4 Neon").
func StripAgyEffortLabel(name string) string {
	low := strings.ToLower(name)
	for _, lvl := range agyEffortLevels {
		s := " (" + lvl + ")"
		if strings.HasSuffix(low, s) {
			return strings.TrimSpace(name[:len(name)-len(s)])
		}
	}
	return name
}
