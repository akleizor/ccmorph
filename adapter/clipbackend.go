package adapter

import "github.com/akleizor/ccmorph/util"

// init hands util's generic bridge lifecycle the cliproxyapi backend facts this
// tier owns: the version banner reader and the install step. util is imported by
// every engine package and must not import adapter (.go-arch-lint.yml,
// docs/ARCHITECTURE.md "Import boundaries"), so the dependency is inverted here.
func init() {
	util.RegisterGateway(util.GatewayHooks{
		Banner:      ClipBanner,
		Below:       BannerBelow,
		InstallStep: ClipInstallStep,
	})
}
