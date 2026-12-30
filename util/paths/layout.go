package paths

import "path/filepath"

const (
	ReswitchPrefix      = ".reswitch."
	PrivateViewPrefix   = "ccmorph-private."
	SessionEnvPrefix    = "ccmorph-session-env."
	SessionEndPrefix    = "ccmorph-session-end."
	AgentProxyRunPrefix = "agent-proxy."
	RefreshDirPrefix    = "ccmorph-refresh-"
)

// RunDir returns the runtime directory under stateDir.
func RunDir(stateDir string) string { return filepath.Join(AnchorPath(stateDir), "run") }
