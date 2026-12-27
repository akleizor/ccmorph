package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func newInstallHintContext(t *testing.T) installHintContext {
	t.Helper()
	base := t.TempDir()
	home := filepath.Join(base, "home with space")
	config := filepath.Join(home, ".config", "ccmorph")
	bin := filepath.Join(home, ".local", "bin")
	return installHintContext{
		configRoot: config,
		binRoot:    bin,
		osName:     "Linux",
		home:       home,
		shell:      "/bin/zsh",
		pathEnv:    bin + ":/usr/bin",
	}
}

func TestInstallHintsPathMatchAndOffPath(t *testing.T) {
	t.Run("literal colon-delimited match suppresses the hint", func(t *testing.T) {
		ctx := newInstallHintContext(t)
		for _, pathEnv := range []string{
			ctx.binRoot,
			"/usr/bin:" + ctx.binRoot,
			ctx.binRoot + ":/usr/bin",
			"/usr/bin:" + ctx.binRoot + ":/bin",
		} {
			ctx.pathEnv = pathEnv
			var out bytes.Buffer
			if got := installPathHint(&out, ctx); got != "ccmorph" {
				t.Errorf("PATH=%q: command = %q, want bare ccmorph", pathEnv, got)
			}
			if out.Len() != 0 {
				t.Errorf("PATH=%q: output = %q, want empty", pathEnv, out.String())
			}
		}
	})

	t.Run("substring and resolved path do not count as on PATH", func(t *testing.T) {
		ctx := newInstallHintContext(t)
		aliasParent := t.TempDir()
		alias := filepath.Join(aliasParent, "bin alias")
		if err := os.Symlink(ctx.binRoot, alias); err != nil {
			t.Fatal(err)
		}
		for _, pathEnv := range []string{
			"/usr/bin/prefix" + ctx.binRoot + "/suffix",
			ctx.binRoot + "/nested",
			alias,
		} {
			ctx.pathEnv = pathEnv
			var out bytes.Buffer
			if got := installPathHint(&out, ctx); got != ctx.binRoot+"/ccmorph" {
				t.Errorf("PATH=%q: command = %q, want absolute path", pathEnv, got)
			}
			if !strings.Contains(out.String(), ctx.binRoot+" is not on your PATH") {
				t.Errorf("PATH=%q: missing literal PATH warning:\n%s", pathEnv, out.String())
			}
		}
	})

	t.Run("shell table picks the startup file and syntax", func(t *testing.T) {
		base := t.TempDir()
		home := filepath.Join(base, "home with space")
		zdot := filepath.Join(base, "zdot dir")
		bin := filepath.Join(home, ".local", "bin")
		exportLine := `export PATH="` + bin + `:$PATH"`
		cases := []struct {
			name    string
			shell   string
			osName  string
			zdotdir string
			rcFile  string
			rcLine  string
		}{
			{"fish", "/usr/local/bin/fish", "Linux", "", filepath.Join(home, ".config/fish/config.fish"), "fish_add_path " + bin},
			{"fish ignores ZDOTDIR", "/usr/local/bin/fish", "Linux", zdot, filepath.Join(home, ".config/fish/config.fish"), "fish_add_path " + bin},
			{"bash linux", "/bin/bash", "Linux", "", filepath.Join(home, ".bashrc"), exportLine},
			{"bash linux ignores ZDOTDIR", "/bin/bash", "Linux", zdot, filepath.Join(home, ".bashrc"), exportLine},
			{"bash darwin", "/bin/bash", "Darwin", "", filepath.Join(home, ".bash_profile"), exportLine},
			{"bash darwin case-insensitive", "/bin/bash", "darwin", "", filepath.Join(home, ".bash_profile"), exportLine},
			{"zsh home", "/bin/zsh", "Linux", "", filepath.Join(home, ".zshrc"), exportLine},
			{"zsh ZDOTDIR", "/bin/zsh", "Linux", zdot, filepath.Join(zdot, ".zshrc"), exportLine},
			{"empty shell", "", "Linux", "", filepath.Join(home, ".zshrc"), exportLine},
			{"empty shell ZDOTDIR", "", "Linux", zdot, filepath.Join(zdot, ".zshrc"), exportLine},
			{"unknown shell", "/bin/tcsh", "Linux", "", filepath.Join(home, ".zshrc"), exportLine},
			{"unknown shell ZDOTDIR", "/bin/tcsh", "Linux", zdot, filepath.Join(zdot, ".zshrc"), exportLine},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				ctx := installHintContext{
					configRoot: filepath.Join(home, ".config", "ccmorph"),
					binRoot:    bin,
					osName:     tc.osName,
					home:       home,
					shell:      tc.shell,
					pathEnv:    "/usr/bin:/bin",
					zdotdir:    tc.zdotdir,
				}
				var out bytes.Buffer
				if got, want := installPathHint(&out, ctx), bin+"/ccmorph"; got != want {
					t.Fatalf("command = %q, want %q", got, want)
				}
				want := "\n" +
					bin + " is not on your PATH, so 'ccmorph' will not be found yet.\n" +
					"  Add this line to " + tc.rcFile + " yourself, then open a new terminal:\n" +
					"  " + tc.rcLine + "\n"
				if out.String() != want {
					t.Errorf("output = %q, want exact %q", out.String(), want)
				}
				if _, err := os.Lstat(tc.rcFile); !os.IsNotExist(err) {
					t.Errorf("hint created or touched %s (err=%v)", tc.rcFile, err)
				}
			})
		}
	})

	t.Run("existing rc files stay byte-identical", func(t *testing.T) {
		ctx := newInstallHintContext(t)
		const sentinel = "# user owned\nno trailing newline"
		for _, shell := range []string{"/usr/local/bin/fish", "/bin/bash", "/bin/zsh"} {
			switch filepath.Base(shell) {
			case "fish":
				ctx.shell = shell
				rc := filepath.Join(ctx.home, ".config/fish/config.fish")
				writeInstallFile(t, rc, sentinel, 0o640)
				var out bytes.Buffer
				installPathHint(&out, ctx)
				if got := readInstallFile(t, rc); got != sentinel {
					t.Errorf("fish rc = %q, want unchanged", got)
				}
			case "bash":
				ctx.shell = shell
				rc := filepath.Join(ctx.home, ".bashrc")
				writeInstallFile(t, rc, sentinel, 0o640)
				var out bytes.Buffer
				installPathHint(&out, ctx)
				if got := readInstallFile(t, rc); got != sentinel {
					t.Errorf("bash rc = %q, want unchanged", got)
				}
			default:
				ctx.shell = shell
				rc := filepath.Join(ctx.home, ".zshrc")
				writeInstallFile(t, rc, sentinel, 0o640)
				var out bytes.Buffer
				installPathHint(&out, ctx)
				if got := readInstallFile(t, rc); got != sentinel {
					t.Errorf("zsh rc = %q, want unchanged", got)
				}
			}
		}
	})
}

func TestInstallHintsLegacyBlock(t *testing.T) {
	const marker = "# >>> ccmorph >>>\nexport PATH=\"/old:$PATH\"\n# <<< ccmorph <<<\n"

	t.Run("regular rc reports exact Found line and stays unchanged", func(t *testing.T) {
		ctx := newInstallHintContext(t)
		rc := filepath.Join(ctx.home, ".zshrc")
		writeInstallFile(t, rc, marker, 0o644)
		var out bytes.Buffer
		if !installLegacyBlockHint(&out, ctx) {
			t.Fatal("regular marker rc: hint = false, want true")
		}
		want := "Found a legacy ccmorph block in " + rc + "; remove it by hand if desired.\n"
		if out.String() != want {
			t.Errorf("output = %q, want %q", out.String(), want)
		}
		if got := readInstallFile(t, rc); got != marker {
			t.Errorf("rc changed: %q", got)
		}
	})

	t.Run("symlink to marker rc reports the rc path and leaves link intact", func(t *testing.T) {
		ctx := newInstallHintContext(t)
		target := filepath.Join(t.TempDir(), "real zshrc")
		writeInstallFile(t, target, marker, 0o644)
		rc := filepath.Join(ctx.home, ".zshrc")
		if err := os.MkdirAll(filepath.Dir(rc), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, rc); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if !installLegacyBlockHint(&out, ctx) {
			t.Fatal("symlink marker rc: hint = false, want true")
		}
		want := "Found a legacy ccmorph block in " + rc + "; remove it by hand if desired.\n"
		if out.String() != want {
			t.Errorf("output = %q, want %q", out.String(), want)
		}
		info, err := os.Lstat(rc)
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("rc is no longer a symlink: info=%v err=%v", info, err)
		}
		if got := readInstallFile(t, target); got != marker {
			t.Errorf("symlink target changed: %q", got)
		}
	})

	t.Run("ZDOTDIR wins over HOME", func(t *testing.T) {
		ctx := newInstallHintContext(t)
		writeInstallFile(t, filepath.Join(ctx.home, ".zshrc"), marker, 0o644)
		ctx.zdotdir = filepath.Join(t.TempDir(), "zdot with space")
		var out bytes.Buffer
		if installLegacyBlockHint(&out, ctx) {
			t.Fatalf("home marker with empty ZDOTDIR reported: %q", out.String())
		}
		if out.Len() != 0 {
			t.Errorf("output = %q, want empty", out.String())
		}
		zrc := filepath.Join(ctx.zdotdir, ".zshrc")
		writeInstallFile(t, zrc, marker, 0o644)
		if !installLegacyBlockHint(&out, ctx) {
			t.Fatal("ZDOTDIR marker not reported")
		}
		want := "Found a legacy ccmorph block in " + zrc + "; remove it by hand if desired.\n"
		if out.String() != want {
			t.Errorf("output = %q, want %q", out.String(), want)
		}
	})

	t.Run("absent, directory, broken link and plain rc report nothing", func(t *testing.T) {
		cases := []struct {
			name  string
			setup func(t *testing.T, rc string)
		}{
			{"absent", func(t *testing.T, rc string) {}},
			{"directory", func(t *testing.T, rc string) {
				if err := os.MkdirAll(rc, 0o755); err != nil {
					t.Fatal(err)
				}
			}},
			{"broken symlink", func(t *testing.T, rc string) {
				if err := os.MkdirAll(filepath.Dir(rc), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(t.TempDir(), "missing"), rc); err != nil {
					t.Fatal(err)
				}
			}},
			{"plain rc", func(t *testing.T, rc string) {
				writeInstallFile(t, rc, "export FOO=bar\n", 0o644)
			}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				ctx := newInstallHintContext(t)
				rc := filepath.Join(ctx.home, ".zshrc")
				tc.setup(t, rc)
				var out bytes.Buffer
				if installLegacyBlockHint(&out, ctx) {
					t.Fatalf("hint = true, want false; output=%q", out.String())
				}
				if out.Len() != 0 {
					t.Errorf("output = %q, want empty", out.String())
				}
			})
		}
	})
}

func TestInstallHintsCompletionBranches(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "home with space")
	configRoot := filepath.Join(home, ".config", "ccmorph")
	binRoot := filepath.Join(home, ".local", "bin")
	zshrc := filepath.Join(home, ".zshrc")
	compDir := configRoot + "/share/zsh/site-functions"
	quoted := "'" + compDir + "'"
	newCtx := func() installHintContext {
		return installHintContext{
			configRoot: configRoot,
			binRoot:    binRoot,
			osName:     "Linux",
			home:       home,
			shell:      "/bin/zsh",
			pathEnv:    binRoot + ":/usr/bin",
		}
	}

	t.Run("compinit runs but fpath is not bound", func(t *testing.T) {
		ctx := newCtx()
		writeInstallFile(t, zshrc, "autoload -Uz compinit && compinit\n", 0o644)
		var out bytes.Buffer
		if !installCompletionHint(&out, ctx) {
			t.Fatal("hint = false, want true")
		}
		want := "\n" +
			"Tab completion for ccmorph is in " + compDir + ", which zsh does not search yet.\n" +
			"  Add this line to " + zshrc + " yourself, above the line that runs compinit (or loads Oh My Zsh); Tab completes in the next zsh you start:\n" +
			"  fpath=(" + quoted + " $fpath)\n"
		if out.String() != want {
			t.Errorf("output = %q, want exact %q", out.String(), want)
		}
	})

	t.Run("fpath bound but compinit does not run", func(t *testing.T) {
		ctx := newCtx()
		writeInstallFile(t, zshrc, "fpath=("+compDir+" $fpath)\n", 0o644)
		var out bytes.Buffer
		if !installCompletionHint(&out, ctx) {
			t.Fatal("hint = false, want true")
		}
		want := "\n" +
			zshrc + " puts " + compDir + " on fpath, but nothing in it starts zsh's completion system.\n" +
			"  Add this line to " + zshrc + " yourself, under the fpath line; Tab completes in the next zsh you start:\n" +
			"  autoload -Uz compinit && compinit\n"
		if out.String() != want {
			t.Errorf("output = %q, want exact %q", out.String(), want)
		}
	})

	t.Run("neither half present", func(t *testing.T) {
		ctx := newCtx()
		writeInstallFile(t, zshrc, "# empty rc\n", 0o644)
		var out bytes.Buffer
		if !installCompletionHint(&out, ctx) {
			t.Fatal("hint = false, want true")
		}
		want := "\n" +
			"Tab completion for ccmorph is in " + compDir + ", which zsh does not search — and nothing starts zsh's completion system.\n" +
			"  Add these two lines to " + zshrc + " yourself; Tab completes in the next zsh you start:\n" +
			"  fpath=(" + quoted + " $fpath)\n" +
			"  autoload -Uz compinit && compinit\n"
		if out.String() != want {
			t.Errorf("output = %q, want exact %q", out.String(), want)
		}
	})

	t.Run("both halves present suppresses the hint", func(t *testing.T) {
		ctx := newCtx()
		writeInstallFile(t, zshrc, "fpath=("+compDir+" $fpath)\nautoload -Uz compinit && compinit\n", 0o644)
		var out bytes.Buffer
		if installCompletionHint(&out, ctx) {
			t.Fatalf("hint = true, want false; output=%q", out.String())
		}
		if out.Len() != 0 {
			t.Errorf("output = %q, want empty", out.String())
		}
	})

	t.Run("absent rc takes the neither-known branch", func(t *testing.T) {
		ctx := newCtx()
		if err := os.Remove(zshrc); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if !installCompletionHint(&out, ctx) {
			t.Fatal("hint = false, want true")
		}
		want := "\n" +
			"Tab completion for ccmorph is in " + compDir + ", which zsh does not search — and nothing starts zsh's completion system.\n" +
			"  Add these two lines to " + zshrc + " yourself; Tab completes in the next zsh you start:\n" +
			"  fpath=(" + quoted + " $fpath)\n" +
			"  autoload -Uz compinit && compinit\n"
		if out.String() != want {
			t.Errorf("output = %q, want exact %q", out.String(), want)
		}
	})

	t.Run("bash and fish are suppressed", func(t *testing.T) {
		if err := os.Remove(zshrc); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		for _, shell := range []string{"/bin/bash", "/usr/local/bin/fish", "bash", "fish"} {
			ctx := newCtx()
			ctx.shell = shell
			ctx.readFile = func(string) ([]byte, error) {
				t.Fatal("completion hint read an rc for bash/fish")
				return nil, nil
			}
			var out bytes.Buffer
			if installCompletionHint(&out, ctx) {
				t.Errorf("shell %q: hint = true, want false", shell)
			}
			if out.Len() != 0 {
				t.Errorf("shell %q: output = %q, want empty", shell, out.String())
			}
		}
	})

	t.Run("live FPATH and _ccmorph file satisfy FpathBound", func(t *testing.T) {
		writeInstallFile(t, zshrc, "autoload -Uz compinit && compinit\n", 0o644)
		t.Run("matching FPATH directory", func(t *testing.T) {
			ctx := newCtx()
			ctx.fpath = compDir
			var out bytes.Buffer
			if installCompletionHint(&out, ctx) {
				t.Fatalf("hint = true with live FPATH match; output=%q", out.String())
			}
		})
		t.Run("other FPATH directory with _ccmorph", func(t *testing.T) {
			fpathDir := filepath.Join(base, "fpath with space")
			writeInstallFile(t, filepath.Join(fpathDir, "_ccmorph"), "#compdef ccmorph\n", 0o644)
			ctx := newCtx()
			ctx.fpath = filepath.Join(base, "other fpath dir") + ":" + fpathDir
			var out bytes.Buffer
			if installCompletionHint(&out, ctx) {
				t.Fatalf("hint = true with FPATH _ccmorph; output=%q", out.String())
			}
		})
		t.Run("FPATH directory without _ccmorph stays unbound", func(t *testing.T) {
			fpathDir := filepath.Join(base, "plain fpath")
			if err := os.MkdirAll(fpathDir, 0o755); err != nil {
				t.Fatal(err)
			}
			ctx := newCtx()
			ctx.fpath = fpathDir
			var out bytes.Buffer
			if !installCompletionHint(&out, ctx) {
				t.Fatal("hint = false, want true when FPATH lacks _ccmorph")
			}
			if !strings.Contains(out.String(), "which zsh does not search yet") {
				t.Errorf("output missing compinit-only branch:\n%s", out.String())
			}
		})
		t.Run("rc naming ccmorph site-functions binds fpath", func(t *testing.T) {
			writeInstallFile(t, zshrc, "fpath=(/opt/ccmorph/share/zsh/site-functions $fpath)\nautoload -Uz compinit && compinit\n", 0o644)
			ctx := newCtx()
			var out bytes.Buffer
			if installCompletionHint(&out, ctx) {
				t.Fatalf("hint = true for rc site-functions mention; output=%q", out.String())
			}
		})
	})
}

func TestInstallHintsCompletionDetectionAndUnknownScan(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "home with space")
	configRoot := filepath.Join(home, ".config", "ccmorph")
	binRoot := filepath.Join(home, ".local", "bin")
	zshrc := filepath.Join(home, ".zshrc")
	compDir := configRoot + "/share/zsh/site-functions"
	quoted := "'" + compDir + "'"
	newCtx := func() installHintContext {
		return installHintContext{
			configRoot: configRoot,
			binRoot:    binRoot,
			osName:     "Linux",
			home:       home,
			shell:      "/bin/zsh",
			pathEnv:    binRoot + ":/usr/bin",
		}
	}
	boundLine := "fpath=(" + compDir + " $fpath)\n"
	boundOnly := "\n" +
		zshrc + " puts " + compDir + " on fpath, but nothing in it starts zsh's completion system.\n" +
		"  Add this line to " + zshrc + " yourself, under the fpath line; Tab completes in the next zsh you start:\n" +
		"  autoload -Uz compinit && compinit\n"

	t.Run("CompinitRuns shapes through the hint", func(t *testing.T) {
		cases := []struct {
			name string
			body string
			runs bool
		}{
			{"commented out", "# autoload -Uz compinit && compinit\n", false},
			{"quoted mention with quoted hash", "print -r -- \"run # compinit yourself\"\n", true},
			{"Oh My Zsh loader", "source $ZSH/oh-my-zsh.sh\n", true},
			{"Oh My Zsh directory name only", "export ZSH=\"$HOME/.oh-my-zsh\"\n", false},
			{"bare autoload only", "autoload -Uz compinit\n", false},
			{"autoload then call", "autoload -Uz compinit; compinit\n", true},
			{"unterminated last line", "autoload -Uz compinit && compinit", true},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				writeInstallFile(t, zshrc, boundLine+tc.body, 0o644)
				ctx := newCtx()
				var out bytes.Buffer
				got := installCompletionHint(&out, ctx)
				if tc.runs {
					if got {
						t.Fatalf("hint = true, want suppression; output=%q", out.String())
					}
					if out.Len() != 0 {
						t.Errorf("output = %q, want empty", out.String())
					}
					return
				}
				if !got {
					t.Fatal("hint = false, want true")
				}
				if out.String() != boundOnly {
					t.Errorf("output = %q, want exact %q", out.String(), boundOnly)
				}
			})
		}
	})

	t.Run("unknown compinit scan prints could-not-be-checked wording", func(t *testing.T) {
		t.Run("bound only", func(t *testing.T) {
			writeInstallFile(t, zshrc, boundLine+"# user line\n", 0o644)
			ctx := newCtx()
			scanned := false
			ctx.compinitScan = func(rc []byte) (bool, bool) {
				scanned = true
				if string(rc) != boundLine+"# user line\n" {
					t.Errorf("scan got rc %q", rc)
				}
				return false, false
			}
			var out bytes.Buffer
			if !installCompletionHint(&out, ctx) {
				t.Fatal("hint = false, want true")
			}
			if !scanned {
				t.Fatal("compinitScan was not called for an existing rc")
			}
			want := "\n" +
				zshrc + " puts " + compDir + " on fpath, but whether it starts zsh's completion system could not be checked.\n" +
				"  Add this line to " + zshrc + " yourself, under the fpath line; Tab completes in the next zsh you start:\n" +
				"  autoload -Uz compinit && compinit\n"
			if out.String() != want {
				t.Errorf("output = %q, want exact %q", out.String(), want)
			}
		})

		t.Run("neither bound", func(t *testing.T) {
			writeInstallFile(t, zshrc, "# user line\n", 0o644)
			ctx := newCtx()
			scanned := false
			ctx.compinitScan = func(rc []byte) (bool, bool) {
				scanned = true
				return false, false
			}
			var out bytes.Buffer
			if !installCompletionHint(&out, ctx) {
				t.Fatal("hint = false, want true")
			}
			if !scanned {
				t.Fatal("compinitScan was not called for an existing rc")
			}
			want := "\n" +
				"Tab completion for ccmorph is in " + compDir + ", which zsh does not search — and whether zsh's completion system starts could not be checked.\n" +
				"  Add these two lines to " + zshrc + " yourself; Tab completes in the next zsh you start:\n" +
				"  fpath=(" + quoted + " $fpath)\n" +
				"  autoload -Uz compinit && compinit\n"
			if out.String() != want {
				t.Errorf("output = %q, want exact %q", out.String(), want)
			}
		})
	})

	t.Run("shell quoting for spaces, single quotes and metacharacters", func(t *testing.T) {
		cases := []struct{ in, want string }{
			{"", "''"},
			{"plain/path_1.2:3@4%5+6-7=8", "plain/path_1.2:3@4%5+6-7=8"},
			{"with space", "'with space'"},
			{"it's", `'it'\''s'`},
			{"$HOME;rm -rf /", "'$HOME;rm -rf /'"},
			{`a"b`, `'a"b'`},
			{`a\b`, `'a\b'`},
			{"~user", "'~user'"},
		}
		for _, tc := range cases {
			if got := installShellQuote(tc.in); got != tc.want {
				t.Errorf("installShellQuote(%q) = %q, want %q", tc.in, got, tc.want)
			}
		}

		specialConfig := filepath.Join(base, "it's $dir; x")
		specialComp := specialConfig + "/share/zsh/site-functions"
		specialQuote := "'" + strings.ReplaceAll(specialComp, "'", `'\''`) + "'"
		if !strings.Contains(specialQuote, `'\''`) {
			t.Fatalf("test setup quote %q lacks embedded single-quote escape", specialQuote)
		}
		writeInstallFile(t, zshrc, "# rc\n", 0o644)
		ctx := installHintContext{
			configRoot: specialConfig,
			binRoot:    binRoot,
			osName:     "Linux",
			home:       home,
			shell:      "/bin/zsh",
			pathEnv:    binRoot,
		}
		var out bytes.Buffer
		if !installCompletionHint(&out, ctx) {
			t.Fatal("hint = false, want true")
		}
		wantLine := "  fpath=(" + specialQuote + " $fpath)\n"
		if !strings.Contains(out.String(), wantLine) {
			t.Errorf("output missing quoted fpath line %q:\n%s", wantLine, out.String())
		}
		if strings.Contains(out.String(), "  fpath=("+specialComp+" $fpath)") {
			t.Errorf("output left fpath unquoted:\n%s", out.String())
		}
	})
}

func lastInstallNonblankLine(s string) string {
	lines := strings.Split(s, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.TrimSpace(lines[i]) != "" {
			return lines[i]
		}
	}
	return ""
}

func TestInstallHintsClosingReport(t *testing.T) {
	t.Run("fresh on PATH", func(t *testing.T) {
		ctx := newInstallHintContext(t)
		var out bytes.Buffer
		installClosingReport(&out, ctx, InstallSnapshot{}, "2.0.0", "ccmorph")
		want := "\n" +
			"Done. ccmorph is installed (no profiles — fresh install).\n" +
			"Check:  ccmorph doctor\n" +
			"Next:   ccmorph add <name>\n"
		if out.String() != want {
			t.Errorf("output = %q, want exact %q", out.String(), want)
		}
		if strings.Contains(out.String(), "new terminal") {
			t.Errorf("fresh on-PATH report has new-terminal line:\n%s", out.String())
		}
	})

	t.Run("fresh off PATH", func(t *testing.T) {
		ctx := newInstallHintContext(t)
		cmd := ctx.binRoot + "/ccmorph"
		var out bytes.Buffer
		installClosingReport(&out, ctx, InstallSnapshot{}, "2.0.0", cmd)
		want := "\n" +
			"Done. ccmorph is installed (no profiles — fresh install).\n" +
			"Check:  " + cmd + " doctor\n" +
			"Run the next step in the new terminal above — this one cannot find 'ccmorph' yet:\n" +
			"Next:   ccmorph add <name>\n"
		if out.String() != want {
			t.Errorf("output = %q, want exact %q", out.String(), want)
		}
	})

	t.Run("update version change preserves profiles and local.sh", func(t *testing.T) {
		ctx := newInstallHintContext(t)
		writeInstallFile(t, filepath.Join(ctx.configRoot, "local.sh"), "export FOO=1\n", 0o644)
		cmd := ctx.binRoot + "/ccmorph"
		var out bytes.Buffer
		installClosingReport(&out, ctx, InstallSnapshot{IsUpdate: true, PriorVersion: "1.0.0", PriorProfiles: 2}, "2.0.0", cmd)
		want := "\n" +
			"Done. Updated ccmorph 1.0.0 -> 2.0.0.\n" +
			"Preserved: 2 profile(s), local.sh overrides\n" +
			"The new code is live immediately — ccmorph reads it on each run.\n" +
			"Check:  " + cmd + " doctor\n"
		if out.String() != want {
			t.Errorf("output = %q, want exact %q", out.String(), want)
		}
		if strings.Contains(out.String(), "Next:") {
			t.Errorf("update report contains Next:\n%s", out.String())
		}
		if strings.Contains(out.String(), "new terminal") {
			t.Errorf("update report contains new-terminal line:\n%s", out.String())
		}
		if got, wantLast := lastInstallNonblankLine(out.String()), "Check:  "+cmd+" doctor"; got != wantLast {
			t.Errorf("last nonblank line = %q, want %q", got, wantLast)
		}
	})

	t.Run("update preserved list only includes present items", func(t *testing.T) {
		cases := []struct {
			name     string
			profiles int
			local    bool
			preserve string
		}{
			{"profiles only", 3, false, "Preserved: 3 profile(s)\n"},
			{"local only", 0, true, "Preserved: local.sh overrides\n"},
			{"neither", 0, false, ""},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				ctx := newInstallHintContext(t)
				if tc.local {
					writeInstallFile(t, filepath.Join(ctx.configRoot, "local.sh"), "x\n", 0o644)
				}
				var out bytes.Buffer
				installClosingReport(&out, ctx, InstallSnapshot{IsUpdate: true, PriorVersion: "1.0.0", PriorProfiles: tc.profiles}, "2.0.0", "ccmorph")
				want := "\n" +
					"Done. Updated ccmorph 1.0.0 -> 2.0.0.\n" +
					tc.preserve +
					"The new code is live immediately — ccmorph reads it on each run.\n" +
					"Check:  ccmorph doctor\n"
				if out.String() != want {
					t.Errorf("output = %q, want exact %q", out.String(), want)
				}
				if got, wantLast := lastInstallNonblankLine(out.String()), "Check:  ccmorph doctor"; got != wantLast {
					t.Errorf("last nonblank line = %q, want %q", got, wantLast)
				}
			})
		}
	})

	t.Run("same version and profile-only prior state reinstall in place", func(t *testing.T) {
		cases := []struct {
			name     string
			snapshot InstallSnapshot
		}{
			{"same version", InstallSnapshot{IsUpdate: true, PriorVersion: "2.0.0", PriorProfiles: 1}},
			{"profiles with empty version", InstallSnapshot{IsUpdate: true, PriorVersion: "", PriorProfiles: 1}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				ctx := newInstallHintContext(t)
				var out bytes.Buffer
				installClosingReport(&out, ctx, tc.snapshot, "2.0.0", "ccmorph")
				want := "\n" +
					"Done. ccmorph 2.0.0 reinstalled in place.\n" +
					"Preserved: 1 profile(s)\n" +
					"The new code is live immediately — ccmorph reads it on each run.\n" +
					"Check:  ccmorph doctor\n"
				if out.String() != want {
					t.Errorf("output = %q, want exact %q", out.String(), want)
				}
				if strings.Contains(out.String(), "Next:") {
					t.Errorf("update report contains Next:\n%s", out.String())
				}
				if got, wantLast := lastInstallNonblankLine(out.String()), "Check:  ccmorph doctor"; got != wantLast {
					t.Errorf("last nonblank line = %q, want %q", got, wantLast)
				}
			})
		}
	})
}

func TestInstallHintsFlowOrderAndNoStartupWrites(t *testing.T) {
	f := newInstallFixture(t)
	t.Setenv("SHELL", "/bin/zsh")
	zshrc := filepath.Join(f.home, ".zshrc")
	const legacyMarker = "# >>> ccmorph >>>\nlegacy block stays\n# <<< ccmorph <<<\n"
	writeInstallFile(t, zshrc, legacyMarker, 0o640)
	const bashSentinel = "# user bashrc\n"
	bashrc := filepath.Join(f.home, ".bashrc")
	writeInstallFile(t, bashrc, bashSentinel, 0o600)
	fishConfig := filepath.Join(f.home, ".config", "fish", "config.fish")
	const fishSentinel = "# user fish\n"
	writeInstallFile(t, fishConfig, fishSentinel, 0o600)

	code, out, errOut := f.install(t)
	if code != 0 {
		t.Fatalf("install = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, out, errOut)
	}
	if errOut != "" {
		t.Errorf("stderr = %q, want empty", errOut)
	}

	compDir := filepath.Join(f.config, "share", "zsh", "site-functions")
	wantLines := []string{
		"Installed infrastructure to " + f.config + " and the ccmorph command to " + f.bin,
		"Found a legacy ccmorph block in " + zshrc + "; remove it by hand if desired.",
		f.bin + " is not on your PATH, so 'ccmorph' will not be found yet.",
		"Tab completion for ccmorph is in " + compDir + ", which zsh does not search — and nothing starts zsh's completion system.",
		"Done. ccmorph is installed (no profiles — fresh install).",
		"Check:  " + f.bin + "/ccmorph doctor",
		"Run the next step in the new terminal above — this one cannot find 'ccmorph' yet:",
		"Next:   ccmorph add <name>",
	}
	last := -1
	for _, line := range wantLines {
		idx := strings.Index(out, line+"\n")
		if idx < 0 {
			t.Fatalf("output missing exact line %q:\n%s", line, out)
		}
		if idx <= last {
			t.Errorf("line %q appears at %d, before previous line at %d", line, idx, last)
		}
		last = idx
	}

	if got := readInstallFile(t, zshrc); got != legacyMarker {
		t.Errorf(".zshrc changed: %q, want byte-identical legacy content", got)
	}
	if got := readInstallFile(t, bashrc); got != bashSentinel {
		t.Errorf(".bashrc changed: %q", got)
	}
	if got := readInstallFile(t, fishConfig); got != fishSentinel {
		t.Errorf("config.fish changed: %q", got)
	}
	assertNoFile(t, filepath.Join(f.home, ".bash_profile"))
	assertNoFile(t, filepath.Join(f.home, ".profile"))
}
