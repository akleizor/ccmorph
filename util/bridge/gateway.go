package bridge

import "context"

// GatewayHooks are the backend facts the adapter supplies to a bridge launch.
type GatewayHooks struct {
	Banner      func(ctx context.Context, path string) string
	Below       func(out string, major, minor, patch int) bool
	InstallStep func() string
}
