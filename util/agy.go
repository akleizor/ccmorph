package util

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util/proc"
)

// ChildEnv passes only OS, locale, proxy, CA and explicitly requested variables.
// Backend credentials and session markers never cross this boundary.
func ChildEnv(env, extraKeys, extraPrefixes []string) []string {
	return filterEnv(env, func(k string) bool {
		if reservedChildKey(k) {
			return false
		}
		return baseChildKey(k) || slices.Contains(extraKeys, k) || slices.ContainsFunc(extraPrefixes, func(prefix string) bool { return prefix != "" && strings.HasPrefix(k, prefix) })
	})
}

func reservedChildKey(k string) bool {
	return slices.Contains(profile.BackendEnv, k) || k == "CLAUDECODE" || k == "CLAUDE_CODE_SIMPLE" || k == "AGENT_DISPATCH_JOB"
}

var agyPrefixes = []string{"AGY_", "ANTIGRAVITY_"}

func AgyChildEnv(env []string) []string { return ChildEnv(env, nil, agyPrefixes) }

func AgyServeEnv(env []string, key string) []string {
	out := ChildEnv(env, []string{"CCMORPH_STATE_DIR", "CCMORPH_LIB_DIR", "CCMORPH_AGY_SYSTEM_PROMPT", "GOCOVERDIR"}, agyPrefixes)
	return append(out, "CCMORPH_AGY_KEY="+key)
}

func filterEnv(env []string, keep func(string) bool) []string {
	out := make([]string, 0, len(env))
	for _, entry := range env {
		k, _, ok := strings.Cut(entry, "=")
		if ok && keep(k) {
			out = append(out, entry)
		}
	}
	return out
}

func baseChildKey(k string) bool {
	if slices.Contains(profile.SessionProxyEnv, k) {
		return true
	}
	switch k {
	case "PATH", "HOME", "USER", "LOGNAME", "SHELL",
		"TMPDIR", "TEMP", "TMP",
		"TERM", "COLORTERM", "TZ", "LANG", "LANGUAGE", "SYSTEMROOT",
		"SSL_CERT_FILE", "SSL_CERT_DIR", "NODE_EXTRA_CA_CERTS",
		"CURL_CA_BUNDLE", "REQUESTS_CA_BUNDLE":
		return true
	}
	return strings.HasPrefix(k, "LC_") ||
		strings.HasPrefix(k, "XDG_")
}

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
	cmd.Env = AgyChildEnv(os.Environ())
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

// SplitAgyEffortSuffix splits an effort-suffixed agy model id (such as
// "model-alpha-medium") into its bare base id ("model-alpha") and lowercased
// effort level ("medium").
func SplitAgyEffortSuffix(model string) (base, level string, ok bool) {
	low := strings.ToLower(model)
	for _, lvl := range agyEffortLevels {
		s := "-" + lvl
		if len(model) > len(s) && strings.HasSuffix(low, s) {
			return model[:len(model)-len(s)], lvl, true
		}
	}
	return model, "", false
}

// StripAgyEffortSuffix splits an effort-suffixed agy model id into its bare
// base id. The base id accepts `--effort <level>` / ACP `thought_level`,
// letting Claude Code's /effort control drive the thinking tier directly.
func StripAgyEffortSuffix(model string) (string, bool) {
	base, _, ok := SplitAgyEffortSuffix(model)
	return base, ok
}

// AgyEffortBaseCounts counts how many catalogue rows strip to each candidate
// base id, so callers can distinguish true multi-variant effort families from
// standalone models whose own name happens to end in "-max" or "-low".
func AgyEffortBaseCounts(models []AgyModel) map[string]int {
	counts := make(map[string]int, len(models))
	for _, m := range models {
		if base, _, ok := SplitAgyEffortSuffix(m.ID); ok {
			counts[base]++
		}
	}
	return counts
}

// AgyEffortVariantBase returns the bare base id for m when m is an effort
// variant: either its display name ends with the matching "(<Level>)" label or
// at least two catalogue rows share that base id. Standalone models whose own
// id happens to end in an effort word (e.g. "model-alpha-max" / "Model Alpha Max")
// return ("", false).
func AgyEffortVariantBase(m AgyModel, counts map[string]int) (string, bool) {
	base, lvl, ok := SplitAgyEffortSuffix(m.ID)
	if !ok {
		return "", false
	}
	if strings.HasSuffix(strings.ToLower(strings.TrimSpace(m.Name)), " ("+lvl+")") {
		return base, true
	}
	if counts[base] >= 2 {
		return base, true
	}
	return "", false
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
