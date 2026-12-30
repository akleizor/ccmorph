package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/adapter"
	"github.com/akleizor/ccmorph/cli/ops"
	"github.com/akleizor/ccmorph/cli/store"
	"github.com/akleizor/ccmorph/cli/ui"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/router"
	"github.com/akleizor/ccmorph/settingscompose"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/bridge"
	"github.com/akleizor/ccmorph/util/daemonclient"
	"github.com/akleizor/ccmorph/util/modelid"
	"github.com/akleizor/ccmorph/util/paths"
)

// authStatusDeadline bounds doctor's and hop's `claude auth status`: Claude
// Code owns the sign-in and can wait on a person (a keychain prompt) or wedge,
// and neither may hang. A variable so the test can shorten it.
var authStatusDeadline = 10 * time.Second

// doctorVerb is `ccmorph doctor [--verbose] [profile|-i]` and
// `ccmorph doctor check <profile> <model> [--json]`. Plain doctor is read-only,
// so it runs before the state dirs are secured.
func (flow *doctorRunner) doctorVerb(args []string) int {
	if len(args) > 0 && args[0] == "check" {
		if !(cliDispatcher{env: flow.env}).secureDirs(true) {
			flow.env.err("cannot secure ccmorph directories")
			return 1
		}
		return flow.check(args[1:])
	}
	if len(args) > 2 {
		return (profileGuard{env: flow.env}).extraArg("doctor", args[2])
	}
	verbose := false
	rest := make([]string, 0, len(args))
	for _, a := range args {
		if a == "-v" || a == "--verbose" {
			verbose = true
			continue
		}
		rest = append(rest, a)
	}
	args = rest
	if len(args) > 1 {
		return (profileGuard{env: flow.env}).extraArg("doctor", args[1])
	}
	name := ""
	if len(args) == 1 {
		name = args[0]
	}
	if interactive(name) {
		picked, ok := (&configFlow{env: flow.env}).menuProfile()
		if !ok {
			return 1
		}
		name = picked
	}
	return flow.diagnose(name, verbose)
}

func (flow *doctorRunner) diagnose(name string, verbose bool) int {
	if _, err := checkStateDirs(flow.env, true); err != nil {
		var pathErr *os.PathError
		if errors.As(err, &pathErr) && pathErr.Path == flow.env.profileDirs {
			d := doctorDiagnosis{name: name}
			d.reportHomeBlocker(pathErr)
			return d.verdict()
		}
		printStatus("FAIL", "state directory: "+err.Error())
		return 1
	}
	if !flow.reportDaemonFiles() {
		return 1
	}
	flow.reportRouter()
	return flow.diagnoseProfile(name, verbose)
}

func (flow *doctorRunner) reportRouter() {
	if _, err := router.Enabled(flow.env.dir); err != nil {
		printStatus("WARN", "router: "+err.Error()+"; routing is disabled until restored")
	}
}

// reportDaemonFiles checks the paths serve needs without starting or locking it.
func (flow *doctorRunner) reportDaemonFiles() bool {
	state := flow.env.dir
	runDir := paths.RunDir(state)
	fi, err := os.Lstat(runDir)
	if err == nil {
		if !fi.IsDir() {
			printStatus("FAIL", "daemon runtime directory: "+runDir+" is not a directory; remove it so ccmorph can create the daemon runtime directory")
			return false
		}
		err = checkWritableDir(runDir)
	} else if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	if err != nil {
		printStatus("FAIL", "daemon runtime directory: "+runDir+" is not accessible ("+err.Error()+"); restore read/write/execute permissions")
		return false
	}
	socketOK := reportDaemonSocket(daemonclient.DaemonSocketPath(state))
	lockOK := reportDaemonLock(daemonclient.DaemonLockPath(state))
	return socketOK && lockOK
}

func checkWritableDir(dir string) error {
	f, err := paths.OpenDir(dir)
	if err != nil {
		return err
	}
	f.Close()
	const writeSearch = 0x3 // W_OK | X_OK
	return syscall.Access(dir, writeSearch)
}

func reportDaemonSocket(path string) bool {
	fi, err := os.Lstat(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return true
	case err != nil:
		printStatus("FAIL", "daemon socket: "+path+" cannot be inspected ("+err.Error()+"); restore access")
	case fi.Mode()&os.ModeSocket == 0:
		printStatus("FAIL", "daemon socket: "+path+" is not a usable Unix socket; remove or relocate the obstruction")
	default:
		return true
	}
	return false
}

func reportDaemonLock(path string) bool {
	if err := checkOptionalRegularFile(path, os.O_RDWR); err != nil {
		printStatus("FAIL", "daemon startup lock: "+err.Error()+"; restore read/write access or remove the obstruction with serve stopped")
		return false
	}
	return true
}

func (flow *doctorRunner) diagnoseProfile(name string, verbose bool) int {
	if name == "" {
		read, err := flow.env.profiles.readActiveFile()
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			printStatus("FAIL", err.Error())
			return 1
		}
		name, _ = flow.env.profiles.resolveActiveName(read)
	}
	if name == "" {
		return flow.diagnoseNoProfile()
	}
	if !profile.ValidName(name) {
		return flow.env.badName("doctor", name)
	}
	conf := filepath.Join(flow.env.dir, name+".conf")
	recreate := "edit " + conf + " to fix it, or re-create the profile: ccmorph rm " + name + " && ccmorph add " + name
	f, ok := flow.readDoctorProfile(name, conf, recreate)
	if !ok {
		return 1
	}
	typ, base := f["type"], f["base_url"]
	key, keyField := f["api_key"], "api_key"
	if key == "" {
		key, keyField = f["token"], "token"
	}
	if typ == "" {
		printStatus("FAIL", "config: missing type")
		printStatus("FAIL", "not ready: "+recreate)
		return 1
	}
	d := doctorDiagnosis{env: flow.env, name: name, conf: conf, f: f, typ: typ, base: base, key: key, keyField: keyField}
	d.reportProfile(recreate)
	d.home = filepath.Join(flow.env.profileDirs, name)
	d.reportHome()
	d.reportProfileFiles()
	if f["private"] == "1" {
		d.report("INFO", "history: deleted when the session ends (private=1)")
	}
	d.reportSettings()
	d.reportRoute(verbose)
	flow.doctorCompinit(flow.doctorCompletion())
	d.reportMasking()
	flow.doctorRemoteControl(name, f)
	return d.verdict()
}

func (flow *doctorRunner) diagnoseNoProfile() int {
	if len(flow.env.profiles.confNames()) == 0 {
		return flow.doctorEnvironment()
	}
	printStatus("FAIL", "profile: no profile selected (use: ccmorph doctor <profile>)")
	flow.doctorDaemonBinary()
	(profileGuard{env: flow.env}).accountsHint()
	return 1
}

func (flow *doctorRunner) readDoctorProfile(name, conf, recreate string) (map[string]string, bool) {
	l := flow.env
	// GH-259: on a volume that ignores letter case present(conf) is true for a
	// name typed with the wrong case, and doctor read tok.conf as TOK and
	// recommended `ccmorph run TOK`. Only a directory entry spelled as typed is
	// this profile; every other verb decides the same way.
	if !l.exists(name) {
		if paths.IsSymlink(conf) {
			printStatus("FAIL", "profile: missing or symlinked config ("+conf+")")
		} else {
			printStatus("FAIL", "profile: "+profileGuard{env: l}.noProfileMsg(name))
		}
		return nil, false
	}
	f, readErr := l.profiles.readProfile(name, func(line string) { fmt.Fprintln(os.Stderr, line) })
	if readErr != nil {
		l.err(readErr.Error())
		printStatus("FAIL", "config: invalid profile schema (launch would reject it)")
		if f["type"] == "sub" && f["email"] == "" {
			// GH-649: a sign-in interrupted before its email line is this
			// conf's whole story, and `login` is the one repair every other
			// verb already names for it — doctor may not point elsewhere.
			printStatus("FAIL", "not ready: sign in again: ccmorph login "+name)
		} else if repair := profile.RepairOf(readErr); repair != "" {
			// GH-839: the conf refusal already names the one edit that repairs
			// it (`set … effort`, remove the unknown key), so the verdict
			// repeats it instead of a re-create that throws the profile away.
			printStatus("FAIL", "not ready: "+repair)
		} else {
			printStatus("FAIL", "not ready: "+recreate)
		}
		return nil, false
	}
	return f, true
}

type doctorDiagnosis struct {
	env                      *runtimeEnv
	name, conf, home         string
	f                        map[string]string
	typ, base, key, keyField string
	savedModel, model        string
	warns                    []string
	// firstFix is the command or step that repairs the first failed check: the
	// verdict names it instead of pointing at the rows above (#282). It is also
	// the exit status's only other judge besides warns: the verdict below, not a
	// parallel counter, decides the code a script reads (#970).
	firstFix string
	// warnFix is the step the first warning that names one carries: a WARN
	// verdict names it instead of the launch that warning would fail (#841).
	warnFix string
}

// report prints one line and remembers its subject (the text before the
// first colon) so a warning can be named in the verdict without repeating it.
func (d *doctorDiagnosis) report(kind, msg string, fix ...string) {
	subject, _, _ := strings.Cut(msg, ":")
	switch kind {
	case "FAIL":
		step := "fix " + subject
		if len(fix) > 0 && fix[0] != "" {
			step = fix[0]
		}
		if d.firstFix == "" {
			d.firstFix = step
		}
	case "WARN":
		if !slices.Contains(d.warns, subject) {
			d.warns = append(d.warns, subject)
		}
		if d.warnFix == "" && len(fix) > 0 {
			d.warnFix = fix[0]
		}
	}
	printStatus(kind, msg)
}

func (d *doctorDiagnosis) reportProfile(recreate string) {
	l, name, typ, key, f := d.env, d.name, d.typ, d.key, d.f
	switch typ {
	case "apikey", "sub", "token", "provider":
	default:
		d.report("FAIL", "config: unsupported profile type '"+typ+"'", recreate)
	}
	if typ == "apikey" && key == "" {
		d.report("FAIL", "config: API key profile has no credential (value not displayed)",
			"set the API key: ccmorph config "+name)
	}
	d.report("OK", "profile: "+name+" ("+profile.KindLabel(typ, f["provider"])+")")
	d.report("OK", "ccmorph: "+l.version+" (command: ccmorph)")
	(&doctorRunner{env: l}).doctorDaemonBinary()
	if !(&doctorRunner{env: l}).doctorClaude() && d.firstFix == "" {
		d.firstFix = ops.ClaudeMissing
	}
	if typ == "provider" {
		// The launch's own refusal, in its words (providerStartRefusal, which
		// hop asks too): a bridge that cannot start is a profile that is not
		// ready (#787).
		if why := bridge.BridgeRefusal(l.dir, name); why != "" {
			d.report("FAIL", "provider bridge: "+why, why)
		} else {
			driver := bridge.BridgeDriverForIn(l.dir, f["provider"])
			status := "provider bridge: " + driver.DisplayBinary() + " installed"
			if driver.UsesAuthDir {
				status += ", auth directory present"
			}
			d.report("OK", status)
		}
	}
}

func (d *doctorDiagnosis) reportHomeBlocker(pathErr *os.PathError) {
	path := pathErr.Path
	blocker, fix := pathErr.Error(), "check the permissions on "+path
	switch pathErr.Err {
	case syscall.ELOOP:
		blocker, fix = path+" is a symlink", "replace the symlink at "+path+" with a directory"
	case syscall.ENOTDIR:
		blocker, fix = path+" is not a directory", "remove "+path+" so the first launch can create the profile home"
		if d.name != "" {
			fix += ": ccmorph run " + d.name
		}
	}
	d.report("FAIL", "profile home: cannot be created — "+blocker, fix)
}

func (d *doctorDiagnosis) reportHome() {
	name, home := d.name, d.home
	switch err := checkStateDirectory(home); {
	case err != nil:
		d.reportHomeBlocker(err)
	case paths.IsDir(home):
		d.report("OK", "profile home: "+home)
	default:
		// GH-291: the home is the launch's own artefact — run makes it, and so
		// does the login a refused key or a signed-out account needs — so a
		// profile copied in or hand-written, never yet launched, is ready: the
		// missing folder is a note, not a failed check.
		d.report("INFO", "profile home: not created yet ("+home+"); the first launch makes it: ccmorph run "+name)
	}
}

func (d *doctorDiagnosis) reportProfileFiles() {
	for _, file := range []string{"config.json", ".claude.json"} {
		path := filepath.Join(d.home, file)
		if err := store.ValidateProfileAuthFile(path); err != nil {
			d.report("FAIL", "profile state: "+err.Error(), "restore a readable JSON object at "+path)
		}
	}
	d.reportProfileLocks()
	if err := store.ValidateSharedLinks(d.home); err != nil {
		d.report("FAIL", "shared store: "+err.Error(), "fix the shared store link")
	}
}

func (d *doctorDiagnosis) reportProfileLocks() {
	l := d.env
	dir := paths.LocksDir(l.dir)
	fi, err := os.Lstat(dir)
	if err == nil {
		if !fi.IsDir() {
			d.report("FAIL", "profile locks: "+dir+" is not a directory", "remove it so ccmorph can create the profile lock directory")
			return
		}
		err = checkWritableDir(dir)
	} else if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	if err != nil {
		d.report("FAIL", "profile locks: "+dir+" is not accessible ("+err.Error()+")", "restore read/write/execute permissions on "+dir)
		return
	}
	live := paths.LiveLockPath(l.profileDirs, d.name)
	if err := checkOptionalRegularFile(live, os.O_WRONLY|syscall.O_NOFOLLOW); err != nil {
		d.report("FAIL", "profile lock: "+err.Error(), "remove what blocks "+live)
	}
	writer := paths.WriterLockPath(l.dir, d.name)
	if err := checkOptionalRegularFile(writer, os.O_WRONLY|syscall.O_NOFOLLOW); err != nil {
		if store.ProfileOK(l.profileDirs, d.name) && store.ProvisionOK(l.profileDirs, d.name, d.typ) {
			printStatus("WARN", "profile lock: "+err.Error()+" (affects set/rm/setup; remove what blocks "+writer+")")
		} else {
			d.report("FAIL", "profile lock: "+err.Error(), "remove what blocks "+writer)
		}
	}
}

func checkOptionalRegularFile(path string, flags int) error {
	if _, err := os.Lstat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
			return nil
		}
		return err
	}
	f, err := paths.OpenRegularFile(path, flags, 0)
	if err != nil {
		return err
	}
	return f.Close()
}

func (d *doctorDiagnosis) reportSettings() {
	l, name := d.env, d.name
	settings := l.profileLayer(name)
	// The effective model is named below and adjudicated by DoctorRoute when the
	// listing answers (#267); read it once, read-only.
	d.savedModel = l.profiles.accountModel(name)
	model, tierMissing := d.resolveModel()
	d.model = model
	cacheBlocked := d.reportSettingsLock()
	broken := d.reportSettingsFiles(settings, cacheBlocked)
	d.reportEffectiveDefaults(broken)
	if tierMissing != "" {
		// Launch's own refusal (adapterModel), in its words: the alias, where it
		// came from, and the one command that picks a served model (#475, #862).
		d.report("FAIL", "model: "+ops.UnservedTier(name, tierMissing, profileGuard{env: l}.modelOrigin(name), nil), ops.UnservedTierFix(name))
	}
}

// reportSettingsLock reports whether a cache directory obstruction was found.
func (d *doctorDiagnosis) reportSettingsLock() bool {
	lockPath := settingscompose.LockPath(d.home)
	cacheDir := filepath.Dir(lockPath)
	fi, err := os.Lstat(cacheDir)
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	if err != nil || !fi.IsDir() || checkWritableDir(cacheDir) != nil {
		printStatus("WARN", "profile settings lock: "+cacheDir+" is not a writable directory — launch cannot refresh settings.json; remove or fix "+cacheDir)
		return true
	}
	if err := checkOptionalRegularFile(lockPath, os.O_RDWR|syscall.O_NOFOLLOW); err != nil {
		printStatus("WARN", "profile settings lock: "+lockPath+" cannot be opened ("+err.Error()+") — launch cannot refresh settings.json; remove what blocks "+lockPath)
	}
	return false
}

func (d *doctorDiagnosis) resolveModel() (model, tierMissing string) {
	l, name, savedModel, typ, base, f := d.env, d.name, d.savedModel, d.typ, d.base, d.f
	model = savedModel
	// A tier word is a valid saved model (#475), and a launch resolves it to a
	// gateway id before it classifies one — resolveTier, the one spelling of
	// that rule, which this mirrored by hand until #517. The rows below ask
	// about that id, the one launch classifies; asking about the tier word left
	// a chat-dialect gateway behind an alias with no adapter row and a ready
	// verdict (#412, one branch over).
	if bare := modelid.TierWord(savedModel); modelid.IsTier(bare) && typ == "apikey" && !util.NativeBase(base) {
		if resolved, ok := resolveTier(savedModel,
			func(key string) (string, bool) { v, ok := f["env."+key]; return v, ok },
			func(tier string) (string, bool) { return l.profiles.tierAlias(name, tier) }); ok {
			model = resolved
		} else {
			tierMissing = bare
		}
	}
	return model, tierMissing
}

func (d *doctorDiagnosis) reportSettingsFiles(settings string, cacheBlocked bool) bool {
	broken, layerPresent := false, false
	generated := filepath.Join(d.home, settingscompose.GeneratedFile)
	base := filepath.Join(d.home, settingscompose.BaseFile)
	for _, path := range []string{d.env.canonical(), settings, base, generated, filepath.Join(d.home, settingscompose.PolicyFile)} {
		// Do not count a base made unreachable by the already-reported cache blocker twice.
		if cacheBlocked && path == base && !paths.Lexists(base) {
			continue
		}
		err := checkDoctorSettings(path, path == settings || path == generated)
		if errors.Is(err, os.ErrNotExist) && !paths.Lexists(path) {
			continue
		}
		if err != nil {
			var readErr *os.PathError
			fix := "fix the JSON in " + path
			if errors.As(err, &readErr) {
				fix = "restore a readable regular file at " + path
			}
			d.report("FAIL", "profile settings: "+err.Error(), fix)
			broken = true
		} else if path == settings {
			layerPresent = true
		}
	}
	if !broken {
		if layerPresent {
			d.report("OK", "profile settings: valid JSON ("+settings+")")
		} else {
			d.report("INFO", "profile settings: none yet (a launch writes them)")
		}
	}
	return broken
}

func checkDoctorSettings(path string, rejectLink bool) error {
	if rejectLink && paths.IsSymlink(path) {
		return &os.PathError{Op: "cannot read", Path: path, Err: errors.New("profile settings must not be a symlink")}
	}
	return store.ValidateSettingsFile(path)
}

func (d *doctorDiagnosis) reportEffectiveDefaults(broken bool) {
	l, name, typ, base := d.env, d.name, d.typ, d.base
	model, savedModel := d.model, d.savedModel
	// The effective rows answer what a plain launch of this profile runs with, in
	// the words every screen shares for the unsaved state (#381). They stand with
	// or without a settings file — a profile never launched is ready (#291) — and
	// only a broken file above, or a store that cannot answer, leaves them out.
	if broken {
		return
	}
	var diagnostic strings.Builder
	read, rc := l.profiles.storeRead(name, &diagnostic)
	if rc != 0 {
		d.report("FAIL", "profile settings: "+strings.TrimSpace(diagnostic.String()), "repair the profile configuration")
		return
	}
	top := read.Values["effort"]
	if model != "" {
		d.report("INFO", "effective model: "+model+" (profile default)")
	} else {
		d.report("INFO", "effective model: "+ui.UnsavedModelWords(ops.Maskable(typ, base))+" (no saved model)")
	}
	// The level is the one a plain launch passes (#356): the override saved
	// for the model it carries — a 1M claude model is sent under its [1m]
	// send id, and the launch keys this lookup by that id (runLaunch), so
	// doctor asks the resolver's own rule for it in place, as the launch's
	// window lookup does — else the profile's own default (#449).
	effortModel := savedModel
	if strings.HasPrefix(effortModel, "claude-") &&
		(typ == "provider" || (typ == "apikey" && !util.NativeBase(base))) {
		if send := (windowReader{env: l}).modelWindow(name, effortModel).SendID; send != "" {
			effortModel = send
		}
	}
	switch effort := l.profiles.savedEffort(name, effortModel); effort {
	case "":
		d.report("INFO", "effective effort: "+ui.UnsavedEffortWords+" (no saved effort)")
	case top:
		d.report("INFO", "effective effort: "+effort+" (profile default)")
	default:
		d.report("INFO", "effective effort: "+effort+" (profile override for "+effortModel+")")
	}
}

func (d *doctorDiagnosis) reportRoute(verbose bool) {
	l, name, typ, base, model, key, home, f := d.env, d.name, d.typ, d.base, d.model, d.key, d.home, d.f
	// The route rows are computed before the api-key lines print, because the
	// endpoint's own verdict decides whether Claude Code's locally stored answer
	// is worth a line: an approval says the key was accepted locally, which a
	// rejection below would contradict two lines later (GH-272). The translator
	// verdict comes from what a launch itself reads without inference (the
	// classification cache and the listing's declared protocols), so doctor
	// reports what launch would actually do, never a guess. A tier word above is
	// already the id a launch resolves it to; then launch strips its window
	// marker (modelid.TrimWindowMarker) before the adapter sees it (util/adapter_start), translates
	// that wire id through model_map, and classifies the target; so the verdict
	// is asked about that id. A row decided for a model the launch never
	// classifies would call a profile ready that dies at adapter start (#412,
	// #475). A map that does not parse is launch's to reject; doctor then asks
	// about the wire id rather than inventing a translation.
	wire := modelid.TrimWindowMarker(model)
	var modelMap map[string]any
	if raw := strings.TrimSpace(f["model_map"]); raw != "" {
		if err := json.Unmarshal([]byte(raw), &modelMap); err != nil {
			modelMap = nil
		}
	}
	classified := adapter.LaunchModel(wire, modelMap)
	need := func(listing string) ops.TranslatorNeed {
		needed, known := adapter.TranslatorVerdict(base, l.profileDirs, classified, listing)
		return ops.TranslatorNeed{Known: known, Needed: needed}
	}
	rows, _, keyRejected, listing := ops.DoctorRoute(name, typ, base, model, f["model_map"], need, key, home, verbose)
	d.reportCredentials(keyRejected)
	d.reportPicker(listing, need)
	for _, r := range rows {
		d.report(r.Kind, r.Msg, r.Fix)
	}
}

func (d *doctorDiagnosis) reportCredentials(keyRejected bool) {
	l, name, typ, key, home := d.env, d.name, d.typ, d.key, d.home
	if key != "" {
		// The endpoint refused it (a FAIL row below): "present" would call a
		// rejected credential fine above its FAIL (GH-272). A conf-held
		// credential is a choice with a consequence, not an OK line: plaintext
		// is neither the healthy state nor a broken one (GH-1085).
		if !keyRejected {
			kind, msg := credentialStorageRow(d.conf, d.keyField)
			d.report(kind, msg)
		}
	} else {
		switch typ {
		case "sub":
			// Claude Code owns this sign-in state, so ask it the same way add
			// does after a browser login — bounded, because a claude that
			// never answers must not hold the verdict. A real signed-out
			// status still prints its JSON and exits 1, so the answer is read
			// from the output, not the exit code.
			out, answered := (&doctorRunner{env: l}).signInStatus(name)
			kind, msg, fix := subSignInVerdict(name, out, answered)
			d.report(kind, msg, fix)
		case "provider":
			if driver := bridge.BridgeDriverForIn(l.dir, d.f["provider"]); driver.VerifyLogin != nil {
				d.report("INFO", "credentials: "+driver.CLIName+" login (check or switch: ccmorph login "+name+")")
			} else {
				d.report("INFO", "credentials: provider login (renew it: ccmorph login "+name+")")
			}
		default:
			d.report("SKIP", "credentials: none stored")
		}
	}
	if typ == "apikey" && key != "" && !keyRejected {
		// A refused key is stored by Claude Code, not by ccmorph: the credential
		// is present and the route may be healthy, yet every launch opens the
		// login menu instead of using it. Any other stored answer — or none yet
		// — means a launch uses the key without asking, which is all a reader
		// needs to know.
		switch store.KeyResponse(home, key) {
		case store.KeyRefused:
			d.report("FAIL", "api key: Claude Code was told not to use it, so a launch would open its login menu — fix: ccmorph login "+name,
				"let Claude Code use the key again: ccmorph login "+name)
		default:
			d.report("OK", "api key: Claude Code will use it without asking")
		}
	}
}

func (d *doctorDiagnosis) reportPicker(listing string, need func(string) ops.TranslatorNeed) {
	name, conf, typ, base, savedModel := d.name, d.conf, d.typ, d.base, d.savedModel
	// Run's model stops, asked of the listing above (#862). They come before
	// the adapter row because a launch stops at the picker before any adapter
	// starts: the model repair, not the adapter row, is the first stop the
	// verdict names. The no-model note promises a terminal picker, so it is
	// printed only when the listing leaves a row to pick. A listing that leaves
	// none, with no model saved, stops every terminal launch at the picker, and
	// one without a terminal too unless a model is cached: doctor's verdict is
	// for the person who types ccmorph run, so it fails either way (#862).
	if typ == "apikey" && !util.NativeBase(base) && listing != "" {
		_, pickable := ops.GwModels(conf, true, listing)
		switch {
		case ops.ExclusionsLeaveNone(conf, listing):
			d.report("FAIL", "model: "+ops.ExclusionsRefusal(name, conf), ops.ExclusionsFix(name, conf))
		case savedModel == "" && ops.NoModelToPick(conf, listing):
			d.report("FAIL", "model: "+ops.NoUsableModel(name), ops.NoUsableModelFix(name))
		case savedModel == "" && !need(listing).Known && pickable:
			d.report("INFO", "model: none saved; in a terminal, ccmorph run asks which model first, and without one it stops: "+util.NoModelReason(name))
		}
	}
}

func (d *doctorDiagnosis) reportMasking() {
	name, typ, base, f := d.name, d.typ, d.base, d.f
	// A masking mismatch is a privacy gap, not a start failure: the profile
	// still runs, so the row warns without weighing on the verdict (#293).
	// A value the shim refuses is different: the launch stops in the shim, so
	// the row fails and the verdict names the value to replace (#411).
	maskOn, maskBad := ops.MaskOn(f["env.CCMORPH_MASK"])
	maskable := ops.Maskable(typ, base)
	switch {
	case maskable && maskBad:
		d.report("FAIL", "masking: env.CCMORPH_MASK="+f["env.CCMORPH_MASK"]+
			" is refused — a launch stops in the shim before a session starts (must be 1 or 0)",
			"set env.CCMORPH_MASK=1 or 0: ccmorph config "+name)
	case maskOn && !maskable:
		printStatus("WARN", "masking: env.CCMORPH_MASK="+f["env.CCMORPH_MASK"]+
			" is set but nothing is masked — this route reaches its backend without ccmorph's shim; masking covers gateway (apikey) routes only")
	}
}

func (d *doctorDiagnosis) verdict() int {
	name := d.name
	// The verdict is the report's last line and answers the only question a
	// person has: is this profile ready to run, or what must be fixed first.
	// Its severity is also doctor's exit status (#970): a headless reader (cron,
	// CI, an agent dispatcher) can read nothing else, so 0 must mean the ready
	// verdict and nothing else — while the report itself names a fix or says the
	// profile may not start, `&&` has to see the failure. Rows the verdict
	// deliberately does not carry (#293, #881) weigh on neither, as before.
	switch {
	case d.firstFix != "":
		printStatus("FAIL", "not ready: "+d.firstFix)
	case len(d.warns) > 0:
		next := "then: ccmorph run " + name
		if d.warnFix != "" {
			next = d.warnFix
		}
		printStatus("WARN", "may not start: check "+strings.Join(d.warns, ", ")+" (see above); "+next)
	default:
		printStatus("OK", "ready: start it with ccmorph run "+name)
		return 0
	}
	return 1
}

// doctorDaemonBinary reports the single daemon's binary staleness (GH-2209):
// a daemon never restarted after an upgrade keeps serving sessions on the old
// code, which is how #2205 lost a supervised daemon silently. It is called
// from every doctor report — the profile report, the environment report and
// the no-profile-selected refusal — because `ccmorph serve` runs the daemon
// without needing any profile, so a profile-free invocation still has one to
// answer for. When no daemon answers there is nothing to say. Like the
// masking row (#293) this warns without weighing on the verdict: the daemon
// runs and the profile starts — the fix is a daemon restart, not a profile
// edit.
func (flow *doctorRunner) doctorDaemonBinary() {
	h, err := probeDaemon(daemonclient.DaemonSocketPath(flow.env.dir))
	if err != nil {
		return
	}
	ver := h.Version
	if ver == "" {
		ver = "unknown"
	}
	switch {
	case h.Outdated:
		printStatus("WARN", "daemon: v"+ver+" runs a binary the on-disk ccmorph has since replaced — restart the daemon to pick up the upgrade")
	case bridge.IsCoreIdentityOlder(h.Binary, bridge.CurrentCoreIdentity(Version)):
		printStatus("WARN", "daemon: v"+ver+" is older than this ccmorph (v"+flow.env.version+") — restart the daemon to pick up the upgrade")
	}
}
