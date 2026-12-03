//go:build !darwin

package util

import "errors"

// newSigninBackend exists so the portable orchestration compiles everywhere.
// SigninMove answers its no-op before ever reaching it: off macOS there is no
// Security framework, and a profile's sign-in is the .credentials.json that
// already travels with its directory. This must never run an external command.
func newSigninBackend() (signinBackend, error) {
	return nil, errors.New("sign-in items are a macOS keychain feature")
}
