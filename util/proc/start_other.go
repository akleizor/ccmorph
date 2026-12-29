//go:build !darwin && !linux && !(freebsd && amd64)

package proc

func startToken(int) (string, bool) { return "", false }
