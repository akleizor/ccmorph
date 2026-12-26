package rc

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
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

	if got, want := rt.Here, filepath.Join(root, "addons", "remote-control"); got != want {
		t.Errorf("Here = %q, want %q", got, want)
	}
	if got, want := rt.InstallRoot, root; got != want {
		t.Errorf("InstallRoot = %q, want %q", got, want)
	}
	if got, want := rt.LibDir, filepath.Join(root, "lib"); got != want {
		t.Errorf("LibDir = %q, want %q", got, want)
	}
	wantCore := filepath.Join(root, "libexec", "ccmorph-core")
	if rt.CorePath != wantCore {
		t.Errorf("CorePath = %q, want canonical logical path %q", rt.CorePath, wantCore)
	}
	if got, want := rt.ResolvedCore, canonicalPath(t, core); got != want {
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
	if got, want := rt.InstallRoot, root; got != want {
		t.Errorf("InstallRoot = %q, want %q", got, want)
	}
	if got := rt.StateRoot(); got != stateDir {
		t.Errorf("StateRoot() = %q, want %q", got, stateDir)
	}
}

func TestRuntimeNoProductionDispatch(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filepath.Join("..", "cmd", "ccmorph-core", "main.go"), nil, 0)
	if err != nil {
		t.Fatalf("parse cmd/ccmorph-core/main.go: %v", err)
	}
	for _, imp := range file.Imports {
		path, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			t.Fatal(err)
		}
		if path == "github.com/akleizor/ccmorph/rc" || strings.HasSuffix(path, "/rc") {
			t.Errorf("cmd/ccmorph-core/main.go imports rc package %q", path)
		}
	}
	ast.Inspect(file, func(n ast.Node) bool {
		lit, ok := n.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return true
		}
		val, err := strconv.Unquote(lit.Value)
		if err != nil {
			return true
		}
		switch val {
		case "rc", "rc-hosts", "remote-control":
			t.Errorf("cmd/ccmorph-core/main.go dispatches production RC literal %q", val)
		}
		return true
	})

	for _, name := range []string{"ccmorph-rc", "ccmorph-rc-hosts"} {
		path := filepath.Join("..", "addons", "remote-control", name)
		fi, err := os.Lstat(path)
		if err != nil {
			t.Fatalf("lstat %s: %v", name, err)
		}
		if !fi.Mode().IsRegular() {
			t.Errorf("%s is not a regular file (mode %v); Python RC must remain the production default", name, fi.Mode())
		}
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if !strings.HasPrefix(string(body), "#!/usr/bin/env python3\n") {
			t.Errorf("%s no longer has Python shebang", name)
		}
		if !strings.Contains(string(body), "def _script_dir") {
			t.Errorf("%s no longer carries the Python RC implementation", name)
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

func parseArchLint(t *testing.T, src string) (components map[string]string, deps map[string][]string) {
	t.Helper()
	components = map[string]string{}
	deps = map[string][]string{}
	section, cur := "", ""
	for _, raw := range strings.Split(src, "\n") {
		line := strings.TrimRight(raw, " \t\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if !strings.HasPrefix(line, " ") {
			switch {
			case strings.HasPrefix(line, "components:"):
				section, cur = "components", ""
			case strings.HasPrefix(line, "deps:"):
				section, cur = "deps", ""
			default:
				section, cur = "", ""
			}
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
			}
		}
	}
	return components, deps
}

func TestRuntimeBoundariesConfig(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", ".go-arch-lint.yml"))
	if err != nil {
		t.Fatalf("read .go-arch-lint.yml: %v", err)
	}
	src := string(raw)
	components, deps := parseArchLint(t, src)

	wantComponents := map[string]string{
		"leaf":           "netroute ordjson util/paths util/modelid util/modelsdev util/proc util/argparse",
		"domain":         "profile ctxwindow settingscompose",
		"util":           "util",
		"shim":           "shim",
		"quota":          "quota",
		"agentproxy":     "agentproxy",
		"router":         "router",
		"quirks":         "quirks",
		"translator":     "[translator]",
		"adapter":        "adapter",
		"agyadapter":     "agyadapter",
		"rc":             "rc",
		"cli":            "cli",
		"cmd":            "cmd/ccmorph-core cmd/testdata/**",
		"cmd-driver-agy": "cmd/ccmorph-driver-agy",
	}
	if !reflect.DeepEqual(components, wantComponents) {
		t.Errorf("components = %#v\nwant %#v", components, wantComponents)
	}

	wantDeps := map[string][]string{
		"leaf":           {"leaf"},
		"domain":         {"leaf", "domain"},
		"util":           {"leaf", "domain"},
		"shim":           {"leaf", "domain", "util"},
		"quota":          {"leaf", "domain", "util", "shim"},
		"agentproxy":     {"leaf", "domain", "util", "shim", "quota"},
		"router":         {"leaf", "domain", "util", "shim", "quota", "agentproxy"},
		"quirks":         {"shim"},
		"translator":     {"leaf", "domain", "shim"},
		"adapter":        {"leaf", "domain", "util", "shim", "quirks", "translator"},
		"cli":            {"leaf", "domain", "util", "shim", "quota", "agentproxy", "router", "adapter"},
		"cmd":            {"leaf", "domain", "util", "shim", "quota", "agentproxy", "quirks", "adapter", "translator", "cli", "rc"},
		"agyadapter":     {"leaf", "domain", "util"},
		"rc":             {"leaf", "domain", "util", "agentproxy"},
		"cmd-driver-agy": {"util", "agyadapter"},
	}
	if !reflect.DeepEqual(deps, wantDeps) {
		t.Errorf("deps = %#v\nwant %#v", deps, wantDeps)
	}
	if got := deps["rc"]; !reflect.DeepEqual(got, []string{"leaf", "domain", "util", "agentproxy"}) {
		t.Errorf("rc deps = %v, want [leaf domain util agentproxy]", got)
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
	if strings.Count(src, "excludeFiles") != 1 {
		t.Errorf("excludeFiles count = %d, want exactly one global exclusion", strings.Count(src, "excludeFiles"))
	}
	if !strings.Contains(src, "excludeFiles:\n  - '^.*_test\\.go$'") {
		t.Error("global test-file exclusion was changed; .go-arch-lint.yml exclusions must not be relaxed")
	}
	if !strings.Contains(src, "allow:\n  depOnAnyVendor: true") {
		t.Error("allow.depOnAnyVendor rule was changed")
	}
}

func TestRuntimeArchitectureDocsRecordRC(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "docs", "ARCHITECTURE.md"))
	if err != nil {
		t.Fatalf("read docs/ARCHITECTURE.md: %v", err)
	}
	doc := string(raw)
	for _, want := range []string{
		"| rc extension | `rc` | leaf, domain, util, `agentproxy` |",
		"| cmd | `cmd/ccmorph-core` | leaf, domain, util, core engine, `agentproxy`, gateway, `cli`, `rc` |",
		"only `cmd` may import it",
		"never import `rc`",
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("docs/ARCHITECTURE.md does not record %q", want)
		}
	}
}
