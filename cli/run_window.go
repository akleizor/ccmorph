package cli

import (
	"fmt"
	"os"
	"strings"

	"github.com/akleizor/ccmorph/cli/ops"
	"github.com/akleizor/ccmorph/cli/store"
	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/util/modelid"
)

// migrateCredentials avoids asking for Keychain access when no plain key remains.
func (flow *sessionRunner) migrateCredentials(confs []string) {
	if !isDarwin() || os.Getenv("CCMORPH_CONTEXT_LOCKED") != "" {
		return
	}
	for _, conf := range confs {
		b, err := os.ReadFile(conf)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(b), "\n") {
			key, value, _ := strings.Cut(line, "=")
			if (key == "api_key" || key == "token") && value != "" && !strings.HasPrefix(value, "keychain:") {
				if err := store.KeychainMigrate(flow.l.dir); err != nil {
					fmt.Fprintln(os.Stderr, err)
				}
				flow.l.cache.storeReads = nil
				flow.l.cache.confReads = nil
				return
			}
		}
	}
}

func isDarwin() bool { return strings.HasPrefix(goos, "darwin") }

// windowCall isolates profile reads and writes from ambient session overrides.
func windowCall[T any](l *launcher, what, name string, fn func() T) (T, bool) {
	return try(l, what, func() T {
		var out T
		withEnv([]string{"CCMORPH_STATE_DIR=" + l.dir, "MODEL_WINDOW_PROFILE_CONF=" + l.conf(name)}, []string{"CLAUDE_CODE_MAX_CONTEXT_TOKENS"}, func() {
			out = fn()
		})
		return out
	})
}

func (flow *sessionRunner) modelWindow(name, model string) ctxwindow.Record {
	rec, _ := try(flow.l, "resolve window", func() ctxwindow.Record {
		return ctxwindow.LoadInputs(flow.l.conf(name)).Resolve(model)
	})
	return rec
}

func windowLabel(r ctxwindow.Record) string {
	switch r.Source {
	case "conf-discovered-catalogue", "catalogue-bundled":
		return "catalogue-estimate"
	case "conf-manual":
		return "manual"
	default:
		return "probed"
	}
}

type launchWindowResult struct {
	fields       []string
	modelWindows map[string]int64
}

func (flow *sessionRunner) launchWindow(name, model string, withModelWindows bool) ([]string, map[string]int64) {
	res, ok := windowCall(flow.l, "launch-window", name, func() launchWindowResult {
		fields, mw := ops.LaunchWindow(name, model, flow.l.settingsSources(name), withModelWindows)
		return launchWindowResult{fields: fields, modelWindows: mw}
	})
	if !ok {
		return []string{""}, nil
	}
	return res.fields, res.modelWindows
}

func (flow *sessionRunner) tierAlias(name, tier string) (string, bool) {
	v, rc := flow.l.configStore("get", name, "env."+modelid.TierEnvKey(tier))
	return v, rc == 0 && v != ""
}
