package cli

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/akleizor/ccmorph/adapter"
	"github.com/akleizor/ccmorph/util/modelid"
)

// isScriptCore reports whether libexec/ccmorph-core is a shell-script test
// double rather than a compiled core.
func isScriptCore(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var hdr [2]byte
	n, _ := f.Read(hdr[:])
	return n == 2 && hdr[0] == '#' && hdr[1] == '!'
}

// startScriptDaemon starts a supervised in-process daemon for tests whose
// libexec/ccmorph-core is a script double. Its leases run the script's
// `adapter` subcommand and translate the script's readiness protocol
// (PORT=, NATIVE=1, EXIT=) into daemon responses, so launch tests keep their
// script fixtures without a production script-core path.
func startScriptDaemon(t *testing.T, state, profiles, libexec string) {
	t.Helper()
	core := filepath.Join(libexec, "ccmorph-core")
	if !isScriptCore(core) {
		return
	}
	ds := newDaemonServer(state, profiles, true, nil)
	var mu sync.Mutex
	var procs []*exec.Cmd
	ds.startInst = func(o adapter.InstanceOptions) (*adapter.Instance, error) {
		bare := modelid.TrimWindowMarker(o.Model)
		argv := []string{"adapter", o.Profile, "--auto"}
		if bare != "" {
			argv = append(argv, "--model", bare)
		}
		cmd := exec.Command(core, argv...)
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			return nil, err
		}
		cmd.Stderr = nil
		if err := cmd.Start(); err != nil {
			return nil, fmt.Errorf("'%s': adapter exited before readiness; session not started.", o.Profile)
		}
		mu.Lock()
		procs = append(procs, cmd)
		mu.Unlock()
		line, readErr := bufio.NewReader(stdout).ReadString('\n')
		line = strings.TrimRight(line, "\r\n")
		if line == "" || (readErr != nil && line == "") {
			return nil, fmt.Errorf("'%s': adapter exited before readiness; session not started.", o.Profile)
		}
		switch {
		case strings.HasPrefix(line, "PORT="):
			port, err := strconv.Atoi(strings.TrimPrefix(line, "PORT="))
			if err != nil || port <= 0 {
				return nil, fmt.Errorf("'%s': adapter named no port; session not started.", o.Profile)
			}
			return &adapter.Instance{Profile: o.Profile, Port: port}, nil
		case line == "NATIVE=1":
			return &adapter.Instance{Profile: o.Profile, Port: 1}, nil
		case strings.HasPrefix(line, "EXIT="):
			return nil, &adapter.RefusalError{Message: strings.TrimPrefix(line, "EXIT="), Refused: true}
		default:
			return nil, fmt.Errorf("'%s': adapter exited before readiness; session not started.", o.Profile)
		}
	}
	if err := ds.StartControl(); err != nil {
		t.Fatalf("script daemon StartControl: %v", err)
	}
	if f, err := os.OpenFile(daemonLogPath(state), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
		f.Close()
	}
	t.Cleanup(func() {
		ds.Close()
		mu.Lock()
		for _, cmd := range procs {
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
			_ = cmd.Wait()
		}
		mu.Unlock()
	})
}
