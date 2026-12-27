package util

import (
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/settingscompose"
	"github.com/akleizor/ccmorph/util/paths"
)

// ConfigStore runs the operation. The result is its text and its status: 0 done,
// 1 failed (reasons to errw), 10+n settings-compose's own status n.
func ConfigStore(a StoreArgs, errw io.Writer) (string, int) {
	op, materialize := a.Op, a.Materialize
	var out strings.Builder
	// Launch-time idempotent ops (prepare-launch, seed-model-defaults) carry no user
	// Snapshot; two concurrent `ccmorph run <profile>` starts can race on the initial
	// profile conf write, so retry on a concurrent-write conflict (#1425).
	maxAttempts := 1
	if (op == "prepare-launch" || op == "seed-model-defaults") && a.Change.Snapshot == "" {
		maxAttempts = 4
	}
	if a.Wrote != nil {
		*a.Wrote = false
	}
	var (
		exit          int
		projectedJSON string
		err           error
	)
	for attempt := 0; attempt < maxAttempts; attempt++ {
		out.Reset()
		// A prepare-launch reads the profile layer and may remove model and
		// effortLevel from it. That whole-file write holds the profile's live lock
		// exclusively from the read to the rename; under a live session the lock is
		// busy, so the layer is left as it was and only the conf saves (#939).
		layerWrite := true
		var release func()
		if op == "prepare-launch" {
			if dir := layerProfileDir(a.Settings); dir != "" {
				var why error
				release, why = liveExclusiveLock(filepath.Dir(dir), filepath.Base(dir), "")
				layerWrite = release != nil
				if release == nil && why != nil && !errors.Is(why, ErrProfileInUse) {
					fmt.Fprintf(errw, "ccmorph: %v; the settings layer was left as it was\n", why)
				}
			}
		}
		exit, projectedJSON, err = func() (int, string, error) {
			if release != nil {
				defer release()
			}
			return configStoreRun(a, layerWrite, &out, errw)
		}()
		if err == nil || !errors.Is(err, errConcurrentStoreWrite) {
			break
		}
	}
	if err != nil {
		if a.Wrote != nil {
			*a.Wrote = true
		}
		var r *refusal
		if errors.As(err, &r) {
			fmt.Fprintf(errw, "ccmorph: %v\n", err)
		} else {
			fmt.Fprintf(errw, "ccmorph: could not save/read configuration: %v\n", err)
		}
		return out.String(), 1
	}
	if exit != 0 || len(materialize) == 0 || op != "prepare-launch" {
		return out.String(), exit
	}
	if a.Wrote != nil {
		*a.Wrote = true
	}
	// settings-compose's own statuses, shifted past the store's: exit 1 still means
	// "the store failed, do not start".
	argv := slices.Concat(materialize, []string{"--saved", projectedJSON})
	if rc := settingscompose.MainWithLive(argv, errw, a.Live); rc != 0 {
		return out.String(), 10 + rc
	}
	return out.String(), 0
}

func configStoreRun(a StoreArgs, layerWrite bool, out, errw io.Writer) (int, string, error) {
	op, key, materialize, mappingKeys := a.Op, a.Key, a.Materialize, a.Mapping
	conf, settings := a.Conf, a.Settings
	if op == "snapshot" {
		// The snapshot answers before any parse: broken settings still snapshot,
		// the way a save still compares the bytes it started from.
		confBytes, err := content(conf)
		if err != nil {
			return 0, "", err
		}
		settingsBytes, err := content(settings)
		if err != nil {
			return 0, "", err
		}
		if confBytes == nil {
			return 0, "", fmt.Errorf("profile no longer exists")
		}
		fmt.Fprintln(out, fingerprint(confBytes, settingsBytes))
		return 0, "", nil
	}
	s, err := readStoreState(a)
	if err != nil {
		return 0, "", err
	}
	doc, defaults, projected, originals, lines := s.doc, s.defaults, s.projected, s.originals, s.lines
	if op == "get" {
		if err := checkSavedEfforts(conf, defaults); err != nil {
			return 0, "", err
		}
		var v any
		if key == "monthly_budget_usd" {
			v, _ = s.fields.Get(key)
		} else {
			v, _ = defaults.Get(key)
		}
		if v == nil {
			v = ""
		}
		fmt.Fprintln(out, v)
		return 0, "", nil
	}
	if op == "model-settings" {
		if err := checkSavedEfforts(conf, defaults); err != nil {
			return 0, "", err
		}
		fmt.Fprintln(out, jsonOut(projected))
		return 0, "", nil
	}
	if expected := a.Change.Snapshot; expected != "" && expected != fingerprint(originals[0], originals[1]) {
		return 0, "", fmt.Errorf("profile changed while configuring; nothing saved")
	}
	for _, name := range []string{"model", "effort"} {
		value := map[string]string{"model": a.Change.Model, "effort": a.Change.Effort}[name]
		if value == "" {
			continue
		}
		if name == "model" && !modelIDShape(value) {
			return 0, "", refuse("model must be a nonempty model id, not a flag or picker token")
		}
		if name == "effort" && !slices.Contains(profile.Efforts, value) {
			return 0, "", refuse("effort must be %s", profile.EffortList())
		}
		defaults.Set(name, value)
		if name == "model" {
			defaults.Set("model_source", "") // a saved model is the person's own choice; the imported marker goes
		}
	}
	switch op {
	case "set", "configure", "seed-model-defaults", "prepare-launch", "migrate-native":
	default:
		return 0, "", fmt.Errorf("unsupported configuration operation")
	}
	// The save is judged on the defaults it will leave behind: the change above
	// has already replaced the value it overwrites, so a set that repairs an
	// invalid saved effort passes, while one that leaves it in place names it.
	if err := checkSavedEfforts(conf, defaults); err != nil {
		return 0, "", err
	}
	if paths.IsSymlink(conf) || paths.IsSymlink(settings) {
		return 0, "", fmt.Errorf("model defaults require profile-local files")
	}
	changes := ordjson.Clone(defaults).(*ordjson.Obj)
	changes.Set("model_defaults", "1")
	if a.Change.MonthlyBudget != nil {
		v := strings.TrimSpace(*a.Change.MonthlyBudget)
		if v != "" {
			n, err := strconv.ParseFloat(v, 64)
			if err != nil || math.IsNaN(n) || math.IsInf(n, 0) || n <= 0 {
				return 0, "", refuse("monthly_budget_usd must be a positive number")
			}
		}
		changes.Set("monthly_budget_usd", v)
	}
	credentialField := ""
	if op == "configure" {
		switch a.Change.Type {
		case "apikey":
			changes.Set("base_url", a.Change.Endpoint)
			credentialField = "api_key"
		case "token":
			credentialField = "token"
		}
		if credentialField != "" && !a.Change.KeepCredential {
			changes.Set(credentialField, a.Change.Credential)
		}
	}
	for _, name := range changes.Keys() {
		if v, _ := changes.Get(name); strings.ContainsAny(fmt.Sprint(v), "\r\n") {
			return 0, "", fmt.Errorf("configuration values cannot contain CR/LF")
		}
	}
	var kept []string
	for _, line := range lines {
		k, _, _ := strings.Cut(line, "=")
		if !changes.Has(k) {
			kept = append(kept, line)
		}
	}
	for _, name := range changes.Keys() {
		if v, _ := changes.Get(name); ordjson.Truthy(v) {
			kept = append(kept, fmt.Sprintf("%s=%v", name, v))
		}
	}
	proposed := []byte(ctxwindow.CanonicalConf(strings.Join(kept, "\n")))

	type target struct {
		path          string
		before, after []byte
	}
	var targets []target
	if !sameBytes(proposed, originals[0]) {
		targets = append(targets, target{conf, originals[0], proposed})
	}
	if op == "prepare-launch" {
		doc.Delete("model")
		doc.Delete("effortLevel")
		rows, err := objField(doc, "modelSettings", "modelSettings must be an object")
		if err != nil {
			return 0, "", err
		}
		for _, k := range rows.Keys() {
			rv, _ := rows.Get(k)
			if row := asObj(rv); row != nil {
				row.Delete("effortLevel")
			}
		}
		if env := asObj(getKey(doc, "env")); env != nil {
			for _, name := range append([]string{"ANTHROPIC_MODEL", "CLAUDE_CODE_EFFORT_LEVEL"}, mappingKeys...) {
				env.Delete(name)
			}
		}
		if layerWrite && originals[1] != nil {
			orig, _ := ordjson.Parse(ordjson.StripBOM(originals[1]))
			if !ordjson.Equal(doc, orig) {
				targets = append(targets, target{settings, originals[1], []byte(string(ordjson.Marshal(doc, true)) + "\n")})
			}
		}
	}

	type staged struct {
		target
		temp string
	}
	var pending []staged
	var applied []target
	stage := func(path string, data []byte) (string, error) {
		if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
			return "", err
		}
		f, err := os.CreateTemp(filepath.Dir(path), ".configure.*")
		if err != nil {
			return "", err
		}
		_, werr := f.Write(data)
		f.Close()
		if werr != nil {
			os.Remove(f.Name())
			return "", werr
		}
		return f.Name(), nil
	}
	cleanup := func() {
		for _, p := range pending {
			os.Remove(p.temp)
		}
	}
	commit := func() error {
		for _, t := range targets {
			temp, err := stage(t.path, t.after)
			if err != nil {
				return err
			}
			pending = append(pending, staged{t, temp})
		}
		if c, err := content(conf); err != nil || !sameBytes(c, originals[0]) {
			return errors.Join(err, errConcurrentStoreWrite)
		}
		if layerWrite {
			if c, err := content(settings); err != nil || !sameBytes(c, originals[1]) {
				return errors.Join(err, errConcurrentStoreWrite)
			}
		}
		for _, p := range pending {
			if c, err := content(p.path); err != nil || !sameBytes(c, p.before) {
				return errors.Join(err, fmt.Errorf("%s changed while saving", filepath.Base(p.path)), errConcurrentStoreWrite)
			}
			if err := replaceFile(p.temp, p.path); err != nil {
				return err
			}
			applied = append(applied, p.target)
		}
		return nil
	}
	if cerr := commit(); cerr != nil {
		for i := len(applied) - 1; i >= 0; i-- {
			a := applied[i]
			if c, err := content(a.path); err != nil || !sameBytes(c, a.after) {
				fmt.Fprintf(errw, "ccmorph: %s changed externally; left untouched during rollback\n", filepath.Base(a.path))
				continue
			}
			if a.before == nil {
				os.Remove(a.path)
				continue
			}
			tmp, err := stage(a.path, a.before)
			if err == nil {
				err = os.Rename(tmp, a.path)
				os.Remove(tmp)
			}
			if err != nil {
				cleanup()
				return 0, "", err
			}
		}
		cleanup()
		return 0, "", cerr
	}
	cleanup()
	if a.Wrote != nil && len(applied) > 0 {
		*a.Wrote = true
	}
	// A replacement stops referencing the old login item. Remove it only
	// after the new conf is committed; a failed save still needs the old item.
	if runtime.GOOS == "darwin" && !a.Change.KeepCredential && credentialField != "" {
		for _, line := range lines {
			key, old, _ := strings.Cut(line, "=")
			if key == credentialField && old != a.Change.Credential && profile.IsLoginKeychainRef(old) {
				keychainDeleteRef(old)
			}
		}
	}
	switch {
	case op == "prepare-launch":
		if len(materialize) == 0 {
			fmt.Fprintln(out, jsonOut(projected))
		}
	case op == "seed-model-defaults" && key == "model":
		v, _ := defaults.Get("model")
		if v == nil {
			v = ""
		}
		fmt.Fprintln(out, v)
	}
	return 0, jsonOut(projected), nil
}
