package util

// GatewayHooks are the backend facts the gateway tier (adapter) supplies to
// util's generic bridge lifecycle and managed-bridge driver. adapter registers
// them in init so util never imports adapter, keeping the engine tier generic
// (docs/ARCHITECTURE.md "Import boundaries"). Tests and tools that link util
// without the gateway tier leave them unset: an unreadable banner then counts as
// a current bridge, and no install step is named.
type GatewayHooks struct {
	Banner      func(path string) string
	Below       func(out string, major, minor, patch int) bool
	InstallStep func() string
}

var gateway GatewayHooks

// RegisterGateway installs the gateway tier's hooks. adapter calls it from init.
func RegisterGateway(h GatewayHooks) { gateway = h }

// gatewayBanner reads path's version banner; an unset hook reads as empty.
func gatewayBanner(path string) string {
	if gateway.Banner == nil {
		return ""
	}
	return gateway.Banner(path)
}

// gatewayBelow reports whether out names a version older than major.minor.patch;
// an unset hook counts the bridge as current (false).
func gatewayBelow(out string, major, minor, patch int) bool {
	if gateway.Below == nil {
		return false
	}
	return gateway.Below(out, major, minor, patch)
}

// gatewayInstallStep is the gateway backend's install command on this machine.
func gatewayInstallStep() string {
	if gateway.InstallStep == nil {
		return ""
	}
	return gateway.InstallStep()
}
