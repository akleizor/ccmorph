package adapter

import "github.com/akleizor/ccmorph/util/bridge"

// GatewayHooks returns the cliproxyapi backend facts this tier owns: the
// version banner reader and the install step. Callers install them explicitly
// via bridge.SetGatewayHooks at process startup so util/bridge never imports
// adapter (.go-arch-lint.yml, docs/ARCHITECTURE.md "Import boundaries").
func GatewayHooks() bridge.GatewayHooks {
	return bridge.GatewayHooks{
		Banner:      ClipBanner,
		Below:       BannerBelow,
		InstallStep: ClipInstallStep,
	}
}
