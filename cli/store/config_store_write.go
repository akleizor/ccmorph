package store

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
		exit, projectedJSON, err = configStoreAttempt(a, &out, errw)
		if err == nil || !errors.Is(err, errConcurrentStoreWrite) {
			break
		}
	}
	if err != nil {
		reportStoreError(a.Wrote, err, errw)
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

func reportStoreError(wrote *bool, err error, errw io.Writer) {
	if wrote != nil {
		*wrote = true
	}
	var r *refusal
	if errors.As(err, &r) {
		fmt.Fprintf(errw, "ccmorph: %v\n", err)
	} else {
		fmt.Fprintf(errw, "ccmorph: could not save/read configuration: %v\n", err)
	}
}

func configStoreAttempt(a StoreArgs, out, errw io.Writer) (int, string, error) {
	// A prepare-launch reads the profile layer and may remove model and
	// effortLevel from it. That whole-file write holds the profile's live lock
	// exclusively from the read to the rename; under a live session the lock is
	// busy, so the layer is left as it was and only the conf saves (#939).
	layerWrite := true
	if a.Op == "prepare-launch" {
		if dir := layerProfileDir(a.Settings); dir != "" {
			release, why := liveExclusiveLock(filepath.Dir(dir), filepath.Base(dir), "")
			layerWrite = release != nil
			if release != nil {
				defer release()
			} else if why != nil && !errors.Is(why, ErrProfileInUse) {
				fmt.Fprintf(errw, "ccmorph: %v; the settings layer was left as it was\n", why)
			}
		}
	}
	return configStoreRun(a, layerWrite, out, errw)
}

func configStoreRun(a StoreArgs, layerWrite bool, out, errw io.Writer) (int, string, error) {
	if a.Op == "snapshot" {
		// The snapshot answers before any parse: broken settings still snapshot,
		// the way a save still compares the bytes it started from.
		originals, err := readStoreOriginals(a.Conf, a.Settings)
		if err != nil {
			return 0, "", err
		}
		fmt.Fprintln(out, fingerprint(originals[0], originals[1]))
		return 0, "", nil
	}
	s, err := readStoreState(a)
	if err != nil {
		return 0, "", err
	}
	switch a.Op {
	case "get", "model-settings":
		if err := checkSavedEfforts(a.Conf, s.defaults); err != nil {
			return 0, "", err
		}
		if a.Op == "get" {
			fields := s.defaults
			if a.Key == "monthly_budget_usd" {
				fields = s.fields
			}
			printStoreValue(out, fields, a.Key)
		} else {
			fmt.Fprintln(out, ordjson.CompactString(s.projected))
		}
		return 0, "", nil
	}
	if err := saveStoreState(a, s, layerWrite, errw); err != nil {
		return 0, "", err
	}
	switch {
	case a.Op == "prepare-launch":
		if len(a.Materialize) == 0 {
			fmt.Fprintln(out, ordjson.CompactString(s.projected))
		}
	case a.Op == "seed-model-defaults" && a.Key == "model":
		printStoreValue(out, s.defaults, "model")
	}
	return 0, ordjson.CompactString(s.projected), nil
}

func printStoreValue(out io.Writer, fields *ordjson.Obj, key string) {
	v, _ := fields.Get(key)
	if v == nil {
		v = ""
	}
	fmt.Fprintln(out, v)
}

func saveStoreState(a StoreArgs, s *storeState, layerWrite bool, errw io.Writer) error {
	if err := validateStoreSave(a, s); err != nil {
		return err
	}
	changes, credentialField, err := buildStoreChanges(a, s.defaults)
	if err != nil {
		return err
	}
	targets, err := storeSaveTargets(a, s, changes, layerWrite)
	if err != nil {
		return err
	}
	wrote, err := commitStoreTargets(a, s.originals, targets, layerWrite, errw)
	if err != nil {
		return err
	}
	if a.Wrote != nil && wrote {
		*a.Wrote = true
	}
	removeReplacedStoreCredential(a, s.fields, credentialField)
	return nil
}

func validateStoreSave(a StoreArgs, s *storeState) error {
	conf, settings := a.Conf, a.Settings
	defaults, originals := s.defaults, s.originals
	if expected := a.Change.Snapshot; expected != "" && expected != fingerprint(originals[0], originals[1]) {
		return fmt.Errorf("profile changed while configuring; nothing saved")
	}
	for _, name := range []string{"model", "effort"} {
		value := map[string]string{"model": a.Change.Model, "effort": a.Change.Effort}[name]
		if value == "" {
			continue
		}
		if name == "model" && !ModelIDShape(value) {
			return refuse("model must be a nonempty model id, not a flag or picker token")
		}
		if name == "effort" && !slices.Contains(profile.Efforts(), value) {
			return refuse("effort must be %s", profile.EffortList())
		}
		defaults.Set(name, value)
		if name == "model" {
			defaults.Set("model_source", "") // a saved model is the person's own choice; the imported marker goes
		}
	}
	switch a.Op {
	case "set", "configure", "seed-model-defaults", "prepare-launch", "migrate-native":
	default:
		return fmt.Errorf("unsupported configuration operation")
	}
	// The save is judged on the defaults it will leave behind: the change above
	// has already replaced the value it overwrites, so a set that repairs an
	// invalid saved effort passes, while one that leaves it in place names it.
	if err := checkSavedEfforts(conf, defaults); err != nil {
		return err
	}
	if paths.IsSymlink(conf) || paths.IsSymlink(settings) {
		return fmt.Errorf("model defaults require profile-local files")
	}
	return nil
}

func buildStoreChanges(a StoreArgs, defaults *ordjson.Obj) (*ordjson.Obj, string, error) {
	changes := ordjson.Clone(defaults).(*ordjson.Obj)
	changes.Set("model_defaults", "1")
	if a.Change.MonthlyBudget != nil {
		v := strings.TrimSpace(*a.Change.MonthlyBudget)
		if v != "" {
			n, err := strconv.ParseFloat(v, 64)
			if err != nil || math.IsNaN(n) || math.IsInf(n, 0) || n <= 0 {
				return nil, "", refuse("monthly_budget_usd must be a positive number")
			}
		}
		changes.Set("monthly_budget_usd", v)
	}
	credentialField := ""
	if a.Op == "configure" {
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
			return nil, "", fmt.Errorf("configuration values cannot contain CR/LF")
		}
	}
	return changes, credentialField, nil
}

func renderStoreConf(lines []string, changes *ordjson.Obj) []byte {
	var kept []string
	for _, line := range lines {
		k, _, _ := profile.ParseConfLine("", line) // the store has already validated these lines
		if !changes.Has(k) {
			kept = append(kept, line)
		}
	}
	for _, name := range changes.Keys() {
		if v, _ := changes.Get(name); ordjson.Truthy(v) {
			kept = append(kept, fmt.Sprintf("%s=%v", name, v))
		}
	}
	return []byte(ctxwindow.CanonicalConf(strings.Join(kept, "\n")))
}

type storeTarget struct {
	path          string
	before, after []byte
}

func storeSaveTargets(a StoreArgs, s *storeState, changes *ordjson.Obj, layerWrite bool) ([]storeTarget, error) {
	var targets []storeTarget
	proposed := renderStoreConf(s.lines, changes)
	if !sameBytes(proposed, s.originals[0]) {
		targets = append(targets, storeTarget{a.Conf, s.originals[0], proposed})
	}
	if a.Op == "prepare-launch" {
		if err := clearLaunchStoreLayer(s.doc, a.Mapping); err != nil {
			return nil, err
		}
		if layerWrite && s.originals[1] != nil {
			orig, _ := ordjson.Parse(ordjson.StripBOM(s.originals[1]))
			if !ordjson.Equal(s.doc, orig) {
				targets = append(targets, storeTarget{a.Settings, s.originals[1], []byte(string(ordjson.Marshal(s.doc, true)) + "\n")})
			}
		}
	}
	return targets, nil
}

func clearLaunchStoreLayer(doc *ordjson.Obj, mappingKeys []string) error {
	doc.Delete("model")
	doc.Delete("effortLevel")
	rows, err := objField(doc, "modelSettings", "modelSettings must be an object")
	if err != nil {
		return err
	}
	for _, k := range rows.Keys() {
		rv, _ := rows.Get(k)
		if row := ordjson.AsObj(rv); row != nil {
			row.Delete("effortLevel")
		}
	}
	if env := ordjson.AsObj(ordjson.GetKey(doc, "env")); env != nil {
		for _, name := range append([]string{"ANTHROPIC_MODEL", "CLAUDE_CODE_EFFORT_LEVEL"}, mappingKeys...) {
			env.Delete(name)
		}
	}
	return nil
}

func commitStoreTargets(a StoreArgs, originals [2][]byte, targets []storeTarget, layerWrite bool, errw io.Writer) (bool, error) {
	conf, settings := a.Conf, a.Settings
	type staged struct {
		storeTarget
		temp string
	}
	var pending []staged
	var applied []storeTarget
	defer func() {
		for _, p := range pending {
			os.Remove(p.temp)
		}
	}()
	commit := func() error {
		for _, t := range targets {
			temp, err := stageStoreTarget(t.path, t.after)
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
			applied = append(applied, p.storeTarget)
		}
		return nil
	}
	if err := commit(); err != nil {
		if rollbackErr := rollbackStoreTargets(applied, errw); rollbackErr != nil {
			return false, rollbackErr
		}
		return false, err
	}
	return len(applied) > 0, nil
}

func stageStoreTarget(path string, data []byte) (string, error) {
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

func rollbackStoreTargets(applied []storeTarget, errw io.Writer) error {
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
		tmp, err := stageStoreTarget(a.path, a.before)
		if err == nil {
			err = os.Rename(tmp, a.path)
			os.Remove(tmp)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func removeReplacedStoreCredential(a StoreArgs, fields *ordjson.Obj, credentialField string) {
	// A replacement stops referencing the old login item. Remove it only
	// after the new conf is committed; a failed save still needs the old item.
	if runtime.GOOS == "darwin" && !a.Change.KeepCredential && credentialField != "" {
		old, _ := ordjson.GetKey(fields, credentialField).(string)
		if old != a.Change.Credential && profile.IsLoginKeychainRef(old) {
			keychainDeleteRef(old)
		}
	}
}
