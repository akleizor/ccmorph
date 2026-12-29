package rc

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestRuntimeDependenciesAndSnapshot(t *testing.T) {
	root, script, core := repoLayout(t)
	stateDir := filepath.Join(t.TempDir(), "rc-state")
	env := map[string]string{
		"CCMORPH_STATE_DIR": stateDir,
		"XDG_CONFIG_HOME":   "/xdg-should-not-win",
		"HOME":              "/home/should-not-win",
	}
	var seen []string
	getenv := func(key string) string {
		seen = append(seen, key)
		return env[key]
	}
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	var out, errBuf bytes.Buffer
	rt, err := newRuntime(script, &out, &errBuf, getenv, func() time.Time { return now })
	if err != nil {
		t.Fatalf("newRuntime: %v", err)
	}

	for _, key := range seen {
		switch key {
		case "CCMORPH_LIB_DIR", "CCMORPH_STATE_DIR", "XDG_CONFIG_HOME", "HOME":
		default:
			t.Errorf("newRuntime read unexpected env key %q", key)
		}
	}
	if rt.Stdout != &out || rt.Stderr != &errBuf {
		t.Error("Runtime writers are not the injected stdout/stderr")
	}
	if _, err := rt.Stdout.Write([]byte("out")); err != nil || out.String() != "out" {
		t.Errorf("Stdout write = %q, %v", out.String(), err)
	}
	if _, err := rt.Stderr.Write([]byte("err")); err != nil || errBuf.String() != "err" {
		t.Errorf("Stderr write = %q, %v", errBuf.String(), err)
	}
	if got := rt.Now(); !got.Equal(now) {
		t.Errorf("Now() = %v, want %v", got, now)
	}
	if rt.Getenv == nil || rt.Getenv("CCMORPH_STATE_DIR") != stateDir {
		t.Errorf("Getenv did not read injected environment")
	}

	if got, want := rt.install.Here, filepath.Join(root, "addons", "remote-control"); got != want {
		t.Errorf("Here = %q, want %q", got, want)
	}
	if got, want := rt.install.InstallRoot, root; got != want {
		t.Errorf("InstallRoot = %q, want %q", got, want)
	}
	if got, want := rt.install.LibDir, filepath.Join(root, "lib"); got != want {
		t.Errorf("LibDir = %q, want %q", got, want)
	}
	wantCore := filepath.Join(root, "libexec", "ccmorph-core")
	if rt.CorePath != wantCore {
		t.Errorf("CorePath = %q, want canonical logical path %q", rt.CorePath, wantCore)
	}
	if got, want := rt.install.ResolvedCore, canonicalPath(t, core); got != want {
		t.Errorf("ResolvedCore = %q, want %q", got, want)
	}

	rootWant := stateDir
	bridge := filepath.Join(rootWant, "profiles", ".rc-bridge")
	if got := rt.StateRoot(); got != rootWant {
		t.Errorf("StateRoot() = %q, want %q", got, rootWant)
	}
	if got := rt.ConfigRoot(); got != rootWant {
		t.Errorf("ConfigRoot() = %q, want %q", got, rootWant)
	}
	if got, want := rt.ConfigPath(), filepath.Join(rootWant, "rc-hosts"); got != want {
		t.Errorf("ConfigPath() = %q, want %q", got, want)
	}
	if got, want := rt.EdgesRoot(), filepath.Join(bridge, "edges"); got != want {
		t.Errorf("EdgesRoot() = %q, want %q", got, want)
	}
	if got, want := rt.LogRoot(), filepath.Join(bridge, "logs"); got != want {
		t.Errorf("LogRoot() = %q, want %q", got, want)
	}

	// Path resolvers are an invocation snapshot: later env changes must not
	// move the roots of an in-flight runtime.
	env["CCMORPH_STATE_DIR"] = filepath.Join(t.TempDir(), "moved")
	env["CCMORPH_LIB_DIR"] = filepath.Join(t.TempDir(), "moved-lib")
	if got := rt.StateRoot(); got != rootWant {
		t.Errorf("StateRoot() changed after env mutation: %q", got)
	}
	if got := rt.ConfigPath(); got != filepath.Join(rootWant, "rc-hosts") {
		t.Errorf("ConfigPath() changed after env mutation: %q", got)
	}
	if got := rt.EdgesRoot(); got != filepath.Join(bridge, "edges") {
		t.Errorf("EdgesRoot() changed after env mutation: %q", got)
	}
	if got := rt.LogRoot(); got != filepath.Join(bridge, "logs") {
		t.Errorf("LogRoot() changed after env mutation: %q", got)
	}

	// Callers may inject replacements through the resolver fields.
	rt.StateRoot = func() string { return "/injected/state" }
	if got := rt.StateRoot(); got != "/injected/state" {
		t.Errorf("overridden StateRoot() = %q, want /injected/state", got)
	}
}

func TestRuntimeResolversFollowPrecedence(t *testing.T) {
	_, script, _ := repoLayout(t)
	cases := []struct {
		name string
		env  map[string]string
		want string
	}{
		{
			name: "state dir first",
			env:  map[string]string{"CCMORPH_STATE_DIR": "/state", "XDG_CONFIG_HOME": "/xdg", "HOME": "/home/h"},
			want: "/state",
		},
		{
			name: "xdg second",
			env:  map[string]string{"XDG_CONFIG_HOME": "/xdg", "HOME": "/home/h"},
			want: "/xdg/ccmorph",
		},
		{
			name: "home third",
			env:  map[string]string{"HOME": "/home/h"},
			want: "/home/h/.config/ccmorph",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rt, err := newRuntime(script, nil, nil, mapGetenv(tc.env), nil)
			if err != nil {
				t.Fatalf("newRuntime: %v", err)
			}
			bridge := filepath.Join(tc.want, "profiles", ".rc-bridge")
			if got := rt.StateRoot(); got != tc.want {
				t.Errorf("StateRoot() = %q, want %q", got, tc.want)
			}
			if got := rt.ConfigRoot(); got != tc.want {
				t.Errorf("ConfigRoot() = %q, want %q", got, tc.want)
			}
			if got, want := rt.ConfigPath(), filepath.Join(tc.want, "rc-hosts"); got != want {
				t.Errorf("ConfigPath() = %q, want %q", got, want)
			}
			if got, want := rt.EdgesRoot(), filepath.Join(bridge, "edges"); got != want {
				t.Errorf("EdgesRoot() = %q, want %q", got, want)
			}
			if got, want := rt.LogRoot(), filepath.Join(bridge, "logs"); got != want {
				t.Errorf("LogRoot() = %q, want %q", got, want)
			}
		})
	}
}

func TestRuntimeDefaults(t *testing.T) {
	root, script, _ := repoLayout(t)
	stateDir := filepath.Join(t.TempDir(), "state")
	t.Setenv("CCMORPH_STATE_DIR", stateDir)
	t.Setenv("CCMORPH_LIB_DIR", "")
	rt, err := NewRuntime(script, nil, nil)
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	if rt.Stdout == nil || rt.Stderr == nil {
		t.Fatal("nil default writer")
	}
	if _, err := rt.Stdout.Write([]byte("discarded")); err != nil {
		t.Errorf("discard stdout write: %v", err)
	}
	if _, err := rt.Stderr.Write([]byte("discarded")); err != nil {
		t.Errorf("discard stderr write: %v", err)
	}
	if rt.Now == nil || rt.Now().IsZero() {
		t.Error("NewRuntime did not install the wall clock")
	}
	if rt.Getenv == nil {
		t.Error("NewRuntime did not install the environment lookup")
	}
	if got, want := rt.install.InstallRoot, root; got != want {
		t.Errorf("InstallRoot = %q, want %q", got, want)
	}
	if got := rt.StateRoot(); got != stateDir {
		t.Errorf("StateRoot() = %q, want %q", got, stateDir)
	}
}

// Go RC is the production default since #2160; the add-on entrypoints are thin
// POSIX sh wrappers that exec ccmorph-core with zero Python runtime dependency.
func TestRCAddOnWrappersArePOSIXSh(t *testing.T) {
	for _, name := range []string{"ccmorph-rc", "ccmorph-rc-hosts"} {
		path := filepath.Join("..", "addons", "remote-control", name)
		fi, err := os.Lstat(path)
		if err != nil {
			t.Fatalf("lstat %s: %v", name, err)
		}
		if !fi.Mode().IsRegular() {
			t.Errorf("%s is not a regular file (mode %v); the add-on wrapper must remain a standalone POSIX sh script", name, fi.Mode())
		}
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if !strings.HasPrefix(string(body), "#!/bin/sh\n") {
			t.Errorf("%s must start with #!/bin/sh", name)
		}
		if !strings.Contains(string(body), "ccmorph-core") {
			t.Errorf("%s must exec ccmorph-core", name)
		}
	}
}

func TestRuntimeNoPackageInit(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read rc dir: %v", err)
	}
	files := 0
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		files++
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, decl := range file.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if d.Name.Name == "init" {
					t.Errorf("%s defines init(); rc must have zero global init", name)
				}
			case *ast.GenDecl:
				if d.Tok != token.VAR {
					continue
				}
				for _, spec := range d.Specs {
					vs, ok := spec.(*ast.ValueSpec)
					if !ok {
						continue
					}
					for _, ident := range vs.Names {
						if ident.Name != "ErrNoHome" {
							t.Errorf("%s defines package-level var %q; rc must have no mutable global state", name, ident.Name)
						}
					}
				}
			}
		}
	}
	if files < 2 {
		t.Fatalf("found %d production Go files in rc, want at least runtime.go and paths.go", files)
	}
}

func parseArchLint(t *testing.T, src string) (map[string]string, map[string][]string) {
	t.Helper()
	components, deps, _ := parseArchLintWithPolicy(t, src)
	return components, deps
}

func parseArchLintWithPolicy(t *testing.T, src string) (components map[string]string, deps, policy map[string][]string) {
	t.Helper()
	components = map[string]string{}
	deps = map[string][]string{}
	policy = map[string][]string{}
	section, cur := "", ""
	for _, raw := range strings.Split(src, "\n") {
		line := strings.TrimRight(raw, " \t\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if !strings.HasPrefix(line, " ") {
			section, cur = "", ""
			key, _, _ := strings.Cut(line, ":")
			switch key {
			case "components", "deps":
				section = key
			case "allow", "exclude", "excludeFiles":
				section = key
				policy[key] = append(policy[key], line)
			}
			continue
		}
		switch section {
		case "allow", "exclude", "excludeFiles":
			policy[section] = append(policy[section], line)
			continue
		}
		if section == "components" {
			switch {
			case strings.HasPrefix(line, "  ") && !strings.HasPrefix(line, "    ") && strings.HasSuffix(trimmed, ":"):
				cur = strings.TrimSuffix(trimmed, ":")
				if _, ok := components[cur]; !ok {
					components[cur] = ""
				}
			case strings.HasPrefix(line, "    ") && strings.HasPrefix(trimmed, "in:"):
				val := strings.TrimSpace(strings.TrimPrefix(trimmed, "in:"))
				if val != "" {
					if components[cur] == "" {
						components[cur] = val
					} else {
						components[cur] += " " + val
					}
				}
			case strings.HasPrefix(line, "      - "):
				val := strings.TrimSpace(strings.TrimPrefix(trimmed, "- "))
				if components[cur] == "" {
					components[cur] = val
				} else {
					components[cur] += " " + val
				}
			}
			continue
		}
		if section == "deps" {
			switch {
			case strings.HasPrefix(line, "  ") && !strings.HasPrefix(line, "    ") && strings.HasSuffix(trimmed, ":"):
				cur = strings.TrimSuffix(trimmed, ":")
			case strings.HasPrefix(line, "    ") && strings.HasPrefix(trimmed, "mayDependOn:"):
				val := strings.TrimSpace(strings.TrimPrefix(trimmed, "mayDependOn:"))
				if !strings.HasPrefix(val, "[") || !strings.HasSuffix(val, "]") {
					t.Fatalf("deps.%s.mayDependOn is not a flow list: %q", cur, val)
				}
				inner := strings.TrimSpace(val[1 : len(val)-1])
				if inner == "" {
					deps[cur] = []string{}
					continue
				}
				parts := strings.Split(inner, ",")
				list := make([]string, 0, len(parts))
				for _, part := range parts {
					if p := strings.TrimSpace(part); p != "" {
						list = append(list, p)
					}
				}
				deps[cur] = list
			case strings.HasPrefix(line, "    canUse:"):
				policy["vendor grants"] = append(policy["vendor grants"], cur+": "+trimmed)
			default:
				t.Errorf("unexpected deps entry: %q", line)
			}
		}
	}
	return components, deps, policy
}

func TestRuntimeBoundariesConfig(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", ".go-arch-lint.yml"))
	if err != nil {
		t.Fatalf("read .go-arch-lint.yml: %v", err)
	}
	src := string(raw)
	components, deps, policy := parseArchLintWithPolicy(t, src)

	wantComponents := map[string]string{
		"leaf":           "ordjson util/paths util/modelid util/modelsdev util/proc util/argparse util/wire util/budget",
		"netroute":       "netroute",
		"domain":         "profile ctxwindow settingscompose",
		"util":           "util",
		"agymodel":       "util/agymodel",
		"bridge":         "util/bridge",
		"daemonclient":   "util/daemonclient",
		"shim":           "shim",
		"quota":          "quota",
		"agentproxy":     "agentproxy",
		"router":         "router",
		"quirks":         "quirks",
		"translator":     "[translator]",
		"adapter":        "adapter",
		"acpbridge":      "acpbridge",
		"agyadapter":     "agyadapter",
		"rc":             "rc",
		"gatewayd":       "cli/gatewayd",
		"store":          "cli/store",
		"ops":            "cli/ops",
		"ui":             "cli/ui",
		"install":        "cli/install",
		"cli":            "cli",
		"cmd":            "cmd/ccmorph-core",
		"cmd-testdata":   "cmd/testdata/**",
		"cmd-driver-agy": "cmd/ccmorph-driver-agy",
	}
	if !reflect.DeepEqual(components, wantComponents) {
		t.Errorf("components = %#v\nwant %#v", components, wantComponents)
	}

	wantDeps := map[string][]string{
		"leaf":           {"leaf"},
		"netroute":       {},
		"domain":         {"leaf", "netroute", "domain"},
		"util":           {"leaf", "domain"},
		"agymodel":       {"leaf", "domain"},
		"bridge":         {"leaf", "netroute", "domain", "util"},
		"daemonclient":   {"leaf", "domain", "bridge"},
		"shim":           {"leaf", "netroute", "domain"},
		"quota":          {"leaf", "netroute", "domain", "util", "agymodel", "bridge", "shim"},
		"agentproxy":     {"leaf", "netroute", "domain", "util", "daemonclient", "shim", "quota"},
		"router":         {"leaf", "netroute", "domain", "util", "agymodel", "shim", "quota", "agentproxy"},
		"quirks":         {"leaf", "shim"},
		"translator":     {"leaf", "netroute", "domain", "shim"},
		"adapter":        {"leaf", "netroute", "domain", "util", "bridge", "shim", "quirks", "translator"},
		"gatewayd":       {"leaf", "netroute", "domain", "util", "bridge", "daemonclient", "quota", "agentproxy", "adapter"},
		"store":          {"leaf", "netroute", "domain", "util"},
		"ops":            {"leaf", "netroute", "domain", "util", "store"},
		"ui":             {"leaf"},
		"install":        {"leaf", "domain", "util", "store", "ops", "adapter"},
		"cli":            {"leaf", "netroute", "domain", "util", "bridge", "daemonclient", "shim", "quota", "agentproxy", "router", "adapter", "gatewayd", "store", "ops", "ui", "install"},
		"cmd":            {"leaf", "domain", "util", "bridge", "shim", "quota", "agentproxy", "quirks", "adapter", "translator", "gatewayd", "ops", "cli", "rc"},
		"acpbridge":      {"leaf", "domain", "bridge"},
		"agyadapter":     {"leaf", "agymodel", "bridge", "acpbridge"},
		"rc":             {"leaf", "domain", "util", "bridge", "daemonclient", "agentproxy"},
		"cmd-driver-agy": {"leaf", "agymodel", "bridge", "agyadapter"},
	}
	if !reflect.DeepEqual(deps, wantDeps) {
		t.Errorf("deps = %#v\nwant %#v", deps, wantDeps)
	}
	if got := deps["rc"]; !reflect.DeepEqual(got, []string{"leaf", "domain", "util", "bridge", "daemonclient", "agentproxy"}) {
		t.Errorf("rc deps = %v, want [leaf domain util bridge daemonclient agentproxy]", got)
	}
	for name, list := range deps {
		if name == "cmd" {
			continue
		}
		for _, dep := range list {
			if dep == "rc" {
				t.Errorf("component %q may import rc; only cmd may", name)
			}
		}
	}
	for field, want := range map[string][]string{
		"allow":         {"allow:", "  depOnAnyVendor: false"},
		"exclude":       {"exclude:", "  - .claude"},
		"excludeFiles":  {"excludeFiles:", `  - '^.*_test\.go$'`},
		"vendor grants": {"netroute: canUse: [httpproxy]"}, // v3 spells the vendor grant canUse.
	} {
		if got := policy[field]; !slices.Equal(got, want) {
			t.Errorf("%s = %q, want %q", field, got, want)
		}
	}
}

func TestRuntimeArchitectureDocsRecordRC(t *testing.T) {
	config, err := os.ReadFile(filepath.Join("..", ".go-arch-lint.yml"))
	if err != nil {
		t.Fatalf("read .go-arch-lint.yml: %v", err)
	}
	components, deps := parseArchLint(t, string(config))
	if !slices.Contains(deps["cmd"], "rc") {
		t.Error("deps.cmd.mayDependOn is missing rc")
	}
	for name, allowed := range deps {
		if name != "cmd" && slices.Contains(allowed, "rc") {
			t.Errorf("deps.%s.mayDependOn allows rc; only cmd may depend on rc", name)
		}
	}

	raw, err := os.ReadFile(filepath.Join("..", "docs", "ARCHITECTURE.md"))
	if err != nil {
		t.Fatalf("read docs/ARCHITECTURE.md: %v", err)
	}
	doc := string(raw)
	_, boundaries, ok := strings.Cut(doc, "\n### Import boundaries\n")
	if !ok {
		t.Fatal("docs/ARCHITECTURE.md is missing the Import boundaries section")
	}
	boundaries, _, _ = strings.Cut(boundaries, "\n## ")
	boundaries, _, _ = strings.Cut(boundaries, "\n### ")
	rows := make(map[string][]string)
	for _, line := range strings.Split(boundaries, "\n") {
		if !strings.HasPrefix(line, "|") || !strings.HasSuffix(line, "|") {
			continue
		}
		cells := strings.Split(line[1:len(line)-1], "|")
		if len(cells) != 3 {
			continue
		}
		tier := strings.TrimSpace(cells[0])
		if _, found := rows[tier]; found {
			t.Fatalf("Import boundaries table repeats the %q row", tier)
		}
		rows[tier] = cells[1:]
	}
	for tier, component := range map[string]string{"rc extension": "rc", "cmd": "cmd"} {
		row, found := rows[tier]
		if !found {
			t.Errorf("Import boundaries table is missing the %q row", tier)
			continue
		}
		if pkg := strings.Trim(strings.TrimSpace(row[0]), "`"); pkg != components[component] {
			t.Errorf("%s Packages = %q, want %q", tier, pkg, components[component])
		}
		var documented []string
		for _, entry := range strings.Split(row[1], ",") {
			name := strings.Trim(strings.TrimSpace(entry), "`")
			if name == "core engine" || name == "gateway" {
				// These cells name a tier; its Packages column lists its members.
				group, found := rows[name]
				if !found {
					t.Fatalf("Import boundaries table references missing tier %q", name)
				}
				for _, pkg := range strings.Split(group[0], ",") {
					documented = append(documented, archComponentName(components, pkg))
				}
				continue
			}
			documented = append(documented, archComponentName(components, entry))
		}
		if want := deps[component]; !slices.Equal(slices.Sorted(slices.Values(documented)), slices.Sorted(slices.Values(want))) {
			t.Errorf("%s May import = %v, want deps.%s.mayDependOn = %v", tier, documented, component, want)
		}
	}
	for _, claim := range []string{"only `cmd` may import it", "never import `rc`"} {
		if !strings.Contains(boundaries, claim) {
			t.Errorf("Import boundaries does not record %q", claim)
		}
	}
}

func archComponentName(components map[string]string, entry string) string {
	name := strings.Trim(strings.TrimSpace(entry), "`")
	if _, found := components[name]; found {
		return name
	}
	for component, path := range components {
		if strings.Trim(path, "[]") == name {
			return component
		}
	}
	return name
}
