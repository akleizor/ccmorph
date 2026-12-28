package paths

import "time"

// setLockWait shortens the launch path's lock wait for one test.
func setLockWait(d time.Duration) (restore func()) {
	old := LockWait
	LockWait = d
	return func() { LockWait = old }
}
