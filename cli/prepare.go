package cli

import (
	"os"
	"os/exec"
)

// prepare runs a profile's prepare_cmd before activation (`ccmorph use`) or
// session launch, so profiles backed by a local server or tunnel can bring
// their endpoint up before ccmorph probes it. Stdout goes to stderr so a
// caller reading ccmorph's stdout (`use`, `-p`) never sees hook noise.
func (l *launcher) prepare(name, cmd string) bool {
	if cmd == "" {
		return true
	}
	c := exec.Command("/bin/sh", "-c", cmd)
	c.Env = append(os.Environ(), "CCMORPH_PROFILE="+name)
	c.Stdin = os.Stdin
	c.Stdout = os.Stderr
	c.Stderr = os.Stderr
	if err := c.Run(); err != nil {
		l.err("prepare_cmd for '" + name + "' failed: " + err.Error())
		return false
	}
	return true
}
