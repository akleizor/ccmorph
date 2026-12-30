package main

import (
	"bufio"
	"encoding/json"
	"go/ast"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"regexp"
	"strings"
	"testing"
)

var (
	featureText = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9 .,/()'_-]*$`)
	featureItem = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)
)

// Use a small YAML subset: plain one-line scalars and two-space block lists.
// Reject other syntax rather than silently interpreting it as a path or prose.
func readFeatureMap(t *testing.T, tree fs.FS, file string) map[string][]string {
	t.Helper()
	f, err := tree.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	fields := map[string][]string{}
	var list string
	scanner := bufio.NewScanner(f)
	for n := 1; scanner.Scan(); n++ {
		line := strings.TrimRight(scanner.Text(), " ")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if item, ok := strings.CutPrefix(line, "  - "); ok && list != "" && featureItem.MatchString(item) {
			fields[list] = append(fields[list], item)
			continue
		}
		key, value, ok := strings.Cut(line, ":")
		if _, seen := fields[key]; seen || !ok {
			t.Fatalf("%s:%d: expected a unique field or a list item, got %q", file, n, line)
		}
		list = ""
		switch key {
		case "feature_name", "purpose", "user_flow":
			text, ok := strings.CutPrefix(value, " ")
			if !ok || !featureText.MatchString(text) {
				t.Fatalf("%s:%d: %s must be a plain, non-empty string", file, n, key)
			}
			switch strings.ToLower(text) {
			case "true", "false", "null":
				t.Fatalf("%s:%d: %s must be a string, not %q", file, n, key, text)
			}
			fields[key] = []string{text}
		case "entry_points", "packages", "related_features":
			if value != "" {
				t.Fatalf("%s:%d: %s must use a two-space block list", file, n, key)
			}
			fields[key], list = nil, key
		default:
			t.Fatalf("%s:%d: unknown field %q", file, n, key)
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("%s: %v", file, err)
	}
	for _, key := range []string{"feature_name", "purpose", "user_flow", "entry_points", "packages"} {
		if len(fields[key]) == 0 {
			t.Fatalf("%s: %s is required and must not be empty", file, key)
		}
	}
	if related, present := fields["related_features"]; present && len(related) == 0 {
		t.Fatalf("%s: related_features must be a non-empty list when present", file)
	}
	return fields
}

func TestFeatureMapPathsAndCoverage(t *testing.T) {
	t.Parallel()
	tree := os.DirFS(repoRoot(t))
	files, err := fs.Glob(tree, ".features/*.yaml")
	if err != nil || len(files) == 0 {
		t.Fatalf("expected feature maps in .features/: %v", err)
	}
	slugs := map[string]bool{}
	for _, file := range files {
		slugs[strings.TrimSuffix(path.Base(file), ".yaml")] = true
	}

	packages := map[string]bool{}
	_, err = walkNonTestGo(tree, func(file string, _ *ast.File, _ *token.FileSet) {
		packages[path.Dir(file)] = false
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		slug := strings.TrimSuffix(path.Base(file), ".yaml")
		t.Run(slug, func(t *testing.T) {
			fields := readFeatureMap(t, tree, file)
			if name := fields["feature_name"][0]; name != slug {
				t.Errorf("%s: feature_name %q must match %q", file, name, slug)
			}
			for _, entry := range fields["entry_points"] {
				info, err := fs.Stat(tree, entry)
				if err != nil || !info.Mode().IsRegular() {
					t.Errorf("%s: entry point %q is not a file", file, entry)
				}
			}
			for _, pkg := range fields["packages"] {
				if _, ok := packages[pkg]; !ok {
					t.Errorf("%s: package %q has no production Go files", file, pkg)
					continue
				}
				packages[pkg] = true
			}
			for _, related := range fields["related_features"] {
				if related == slug || !slugs[related] {
					t.Errorf("%s: related feature %q must be another .features/*.yaml slug", file, related)
				}
			}
		})
	}
	for pkg, mapped := range packages {
		if !mapped {
			t.Errorf("production Go package %q is not listed in .features/", pkg)
		}
	}
}

func TestVerifyFeatureRoutingPathsExist(t *testing.T) {
	t.Parallel()
	const table = ".agents/skills/verify-ccmorph/features.json"
	root := repoRoot(t)
	tree := os.DirFS(root)
	raw, err := fs.ReadFile(tree, table)
	if err != nil {
		t.Fatal(err)
	}
	var config struct {
		Features []struct {
			Name  string   `json:"name"`
			Paths []string `json:"paths"`
		} `json:"features"`
	}
	if err := json.Unmarshal(raw, &config); err != nil {
		t.Fatalf("%s: %v", table, err)
	}

	cmd := exec.Command("git", "ls-files", "-z")
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%s: git ls-files: %v", table, err)
	}
	trackedDirs := map[string]bool{}
	for file := range strings.SplitSeq(string(out), "\x00") {
		if file == "" {
			continue
		}
		if _, err := fs.Lstat(tree, file); err == nil {
			for dir := path.Dir(file); dir != "."; dir = path.Dir(dir) {
				trackedDirs[dir] = true
			}
		}
	}
	for _, feature := range config.Features {
		for _, route := range feature.Paths {
			name := strings.TrimSuffix(route, "/")
			// The checked-in bin/ccmorph symlink is valid before its target is built.
			info, err := fs.Lstat(tree, name)
			if err != nil || (strings.HasSuffix(route, "/") && !info.IsDir()) || (info.IsDir() && !trackedDirs[name]) {
				t.Errorf("%s: %s path %q must be a file or a directory containing a tracked file", table, feature.Name, route)
			}
		}
	}
}
