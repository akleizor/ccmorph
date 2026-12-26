package util

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func forcePSProcessTable(t *testing.T) {
	t.Helper()
	orig := sysctlTable
	sysctlTable = func() (map[int]psRow, bool) { return nil, false }
	t.Cleanup(func() { sysctlTable = orig })
}

func installFakePS(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ps"), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
}

func TestProcessTableCompleteReadsAValidPSTable(t *testing.T) {
	forcePSProcessTable(t)
	installFakePS(t, "case \"$*\" in\n"+
		"*comm=*) printf '0 0 kernel_task\\n1001 1 claude\\n1002 1001 node\\n' ;;\n"+
		"*command=*) printf '0 kernel_task\\n1001 claude --settings \"/a b.json\"\\n1002 node /srv/app/index.js\\n' ;;\n"+
		"esac\n")

	tab, ok := ProcessTableComplete(context.Background())
	if !ok {
		t.Fatal("a complete ps table must be accepted")
	}
	if len(tab) != 3 {
		t.Fatalf("got %d rows, want 3: %+v", len(tab), tab)
	}
	if got := tab[0]; got.ppid != 0 || got.comm != "kernel_task" || got.args != "kernel_task" {
		t.Fatalf("row 0 = %+v", got)
	}
	if got := tab[1001]; got.ppid != 1 || got.comm != "claude" || got.args != `claude --settings "/a b.json"` {
		t.Fatalf("row 1001 = %+v", got)
	}
	if got := tab[1002]; got.ppid != 1001 || got.comm != "node" || got.args != "node /srv/app/index.js" {
		t.Fatalf("row 1002 = %+v", got)
	}
}

func TestProcessTableCompleteRejectsFailuresWithoutPartialRows(t *testing.T) {
	forcePSProcessTable(t)
	for _, tc := range []struct {
		name   string
		script string
	}{
		{
			name: "nonzero skeleton exit after valid rows",
			script: "case \"$*\" in\n" +
				"*comm=*) printf '1001 1 claude\\n'; exit 1 ;;\n" +
				"*command=*) printf '1001 claude --x\\n' ;;\n" +
				"esac\n",
		},
		{
			name: "nonzero command exit after valid rows",
			script: "case \"$*\" in\n" +
				"*comm=*) printf '1001 1 claude\\n' ;;\n" +
				"*command=*) printf '1001 claude --x\\n'; exit 1 ;;\n" +
				"esac\n",
		},
		{
			name: "malformed skeleton line after valid rows",
			script: "case \"$*\" in\n" +
				"*comm=*) printf '1001 1 claude\\nnot-a-pid 1 bad\\n' ;;\n" +
				"*command=*) printf '1001 claude --x\\n' ;;\n" +
				"esac\n",
		},
		{
			name: "skeleton header instead of rows",
			script: "case \"$*\" in\n" +
				"*comm=*) printf 'PID PPID COMM\\n' ;;\n" +
				"*command=*) printf '1001 claude --x\\n' ;;\n" +
				"esac\n",
		},
		{
			name: "skeleton line missing comm",
			script: "case \"$*\" in\n" +
				"*comm=*) printf '1001 1\\n' ;;\n" +
				"*command=*) printf '1001 claude --x\\n' ;;\n" +
				"esac\n",
		},
		{
			name: "duplicate skeleton pid",
			script: "case \"$*\" in\n" +
				"*comm=*) printf '1001 1 claude\\n1001 2 node\\n' ;;\n" +
				"*command=*) printf '1001 claude --x\\n' ;;\n" +
				"esac\n",
		},
		{
			name:   "empty skeleton output",
			script: "exit 0\n",
		},
		{
			name: "empty command output",
			script: "case \"$*\" in\n" +
				"*comm=*) printf '1001 1 claude\\n' ;;\n" +
				"*command=*) : ;;\n" +
				"esac\n",
		},
		{
			name: "malformed command line after valid rows",
			script: "case \"$*\" in\n" +
				"*comm=*) printf '1001 1 claude\\n1002 1001 node\\n' ;;\n" +
				"*command=*) printf '1001 claude --x\\n1002 node /srv/app.js\\nBROKEN line\\n' ;;\n" +
				"esac\n",
		},
		{
			name: "duplicate command pid after valid rows",
			script: "case \"$*\" in\n" +
				"*comm=*) printf '1001 1 claude\\n1002 1001 node\\n' ;;\n" +
				"*command=*) printf '1001 claude --x\\n1001 node /srv/app.js\\n' ;;\n" +
				"esac\n",
		},
		{
			name: "command pass matching no skeleton pid",
			script: "case \"$*\" in\n" +
				"*comm=*) printf '1001 1 claude\\n' ;;\n" +
				"*command=*) printf '2001 other proc\\n' ;;\n" +
				"esac\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			installFakePS(t, tc.script)
			tab, ok := ProcessTableComplete(context.Background())
			if ok || tab != nil {
				t.Fatalf("a failed read must answer nil, false, got %+v ok=%v", tab, ok)
			}
		})
	}
}

func TestProcessTableCompleteUsesTheKernelTableWhenItPasses(t *testing.T) {
	orig := sysctlTable
	want := map[int]psRow{123: {ppid: 1, comm: "claude", args: "claude --x"}}
	sysctlTable = func() (map[int]psRow, bool) { return want, true }
	t.Cleanup(func() { sysctlTable = orig })
	t.Setenv("PATH", t.TempDir())

	tab, ok := ProcessTableComplete(context.Background())
	if !ok || len(tab) != 1 || tab[123] != want[123] {
		t.Fatalf("the kernel table must be used whole, got %+v ok=%v", tab, ok)
	}
}
