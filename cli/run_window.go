package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/akleizor/ccmorph/cli/ops"
	"github.com/akleizor/ccmorph/cli/store"
	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util/modelid"
	"github.com/akleizor/ccmorph/util/paths"
)

// migrateCredentials avoids asking for Keychain access when no plain key remains.
func (d cliDispatcher) migrateCredentials(confs []string) {
	flow := d.env
	if !isDarwin() || os.Getenv("CCMORPH_CONTEXT_LOCKED") != "" {
		return
	}
	for _, conf := range confs {
		b, err := paths.ReadRegularFile(conf)
		if err != nil {
			continue
		}
		name := strings.TrimSuffix(filepath.Base(conf), ".conf")
		plain := false
		err = profile.ParseConf(name, string(b), func(key, value string) error {
			if (key == "api_key" || key == "token") && value != "" && !profile.IsKeychainRef(value) {
				plain = true
			}
			return nil
		})
		if err != nil || !plain {
			continue
		}
		if err := store.KeychainMigrate(flow.dir); err != nil {
			fmt.Fprintln(os.Stderr, err)
		}
		flow.profiles.cache.storeReads = nil
		flow.profiles.cache.confReads = nil
		return
	}
}

func isDarwin() bool { return strings.HasPrefix(goos, "darwin") }

// windowReader reads model context windows isolated from ambient session overrides.
type windowReader struct{ env *runtimeEnv }

// windowCall isolates profile reads and writes from ambient session overrides.
func windowCall[T any](w windowReader, what, name string, fn func() T) (T, bool) {
	l := w.env
	return try(l, what, func() T {
		var out T
		withEnv([]string{"CCMORPH_STATE_DIR=" + l.dir, "MODEL_WINDOW_PROFILE_CONF=" + l.conf(name)}, []string{"CLAUDE_CODE_MAX_CONTEXT_TOKENS"}, func() {
			out = fn()
		})
		return out
	})
}

func (w windowReader) modelWindow(name, model string) ctxwindow.Record {
	flow := w.env
	rec, _ := try(flow, "resolve window", func() ctxwindow.Record {
		return ctxwindow.LoadInputs(flow.conf(name)).Resolve(model)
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

func (w windowReader) launchWindow(name, model string, withModelWindows bool) ([]string, map[string]int64) {
	flow := w.env
	res, ok := windowCall(w, "launch-window", name, func() launchWindowResult {
		fields, mw := ops.LaunchWindow(name, model, flow.settingsSources(name), withModelWindows)
		return launchWindowResult{fields: fields, modelWindows: mw}
	})
	if !ok {
		return []string{""}, nil
	}
	return res.fields, res.modelWindows
}

func (flow *profileStore) tierAlias(name, tier string) (string, bool) {
	v, rc := flow.configStore("get", name, "env."+modelid.TierEnvKey(tier))
	return v, rc == 0 && v != ""
}
